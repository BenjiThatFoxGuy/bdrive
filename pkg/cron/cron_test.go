package cron

import (
	"context"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tgdrive/teldrive/internal/config"
	"github.com/tgdrive/teldrive/internal/database"
	"go.uber.org/zap"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

type deletion struct {
	channel int64
	ids     []int
}

func cleanupFixture(t *testing.T) (*CronService, *gorm.DB, *[]deletion) {
	dsn := os.Getenv("TELDRIVE_DB_DATASOURCE")
	if dsn == "" || os.Getenv("BDRIVE_TEST_DATABASE") != "1" {
		t.Skip("requires disposable TELDRIVE_DB_DATASOURCE and BDRIVE_TEST_DATABASE=1")
	}
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, database.MigrateDB(db))
	for _, table := range []string{"files", "uploads", "upload_staging", "sessions", "users"} {
		require.NoError(t, db.Exec("DELETE FROM teldrive."+table).Error)
	}
	cnf := &config.ServerCmdConfig{}
	cnf.TG.Uploads.Retention = 24 * time.Hour
	deleted := &[]deletion{}
	c := &CronService{db: db, cnf: cnf, logger: zap.NewNop(), remove: func(_ context.Context, channel int64, ids []int) error {
		sorted := slices.Clone(ids)
		slices.Sort(sorted)
		*deleted = append(*deleted, deletion{channel, sorted})
		return nil
	}}
	return c, db, deleted
}

func addUser(t *testing.T, db *gorm.DB, id int64, session bool) {
	require.NoError(t, db.Exec("INSERT INTO teldrive.users (user_id, name, user_name, is_premium) VALUES (?, 'n', 'u', false)", id).Error)
	if session {
		require.NoError(t, db.Exec("INSERT INTO teldrive.sessions (user_id, hash, session_date, session) VALUES (?, 'test', 0, 's')", id).Error)
	}
}

func count(t *testing.T, db *gorm.DB, query string, args ...any) (n int64) {
	require.NoError(t, db.Raw(query, args...).Scan(&n).Error)
	return n
}

func TestCleanFilesDeletesOnlyWhatNothingElseUses(t *testing.T) {
	c, db, deleted := cleanupFixture(t)
	addUser(t, db, 1, false) // logged out: must not block anyone else
	addUser(t, db, 2, true)
	file := func(user int64, name, status string, channel any, parts any) {
		require.NoError(t, db.Exec(`INSERT INTO teldrive.files (name, type, mime_type, user_id, status, channel_id, parts, updated_at)
			VALUES (?, 'file', 'x/y', ?, ?, ?, ?::jsonb, now())`, name, user, status, channel, parts).Error)
	}
	file(1, "logged-out", "pending_deletion", 50, `[{"id":1}]`)
	file(2, "gone", "pending_deletion", 55, `[{"id":10},{"id":11}]`)
	file(2, "twin", "active", 55, `[{"id":10}]`)
	file(2, ".DS_Store", "pending_deletion", nil, nil) // inline: no Telegram payload

	require.NoError(t, db.Exec(`INSERT INTO teldrive.thumbnails(file_id,user_id,channel_id,message_id)
 SELECT id,2,66,99 FROM teldrive.files WHERE name='gone'`).Error)
	c.cleanFiles(context.Background())
	require.ElementsMatch(t, []deletion{{55, []int{11}}, {66, []int{99}}}, *deleted)
	require.Zero(t, count(t, db, "SELECT COUNT(*) FROM teldrive.files WHERE user_id = 2 AND status = 'pending_deletion'"))
	require.EqualValues(t, 1, count(t, db, "SELECT COUNT(*) FROM teldrive.files WHERE user_id = 1"), "kept until it can be cleaned")
}

func TestCleanUploadsSparesUnfinishedSessions(t *testing.T) {
	c, db, deleted := cleanupFixture(t)
	addUser(t, db, 2, true)
	old, fresh := time.Now().UTC().Add(-48*time.Hour), time.Now().UTC()
	row := func(uploadID string, part int, at time.Time) {
		require.NoError(t, db.Exec(`INSERT INTO teldrive.uploads (upload_id, name, user_id, part_no, part_id, channel_id, size, created_at)
			VALUES (?, 'x', 2, 1, ?, 55, 1, ?)`, uploadID, part, at).Error)
	}
	row("orphan:a", 20, old)
	row("orphan:b", 21, old) // still used by a file
	row("abandoned", 22, old)
	row("unfinished", 23, old) // has staged bytes waiting
	row("running", 24, fresh)
	require.NoError(t, db.Exec(`INSERT INTO teldrive.upload_staging (user_id, upload_id, part_no, stage_key, name, size, created_at)
		VALUES (2, 'unfinished', 2, 'k', 'x', 1, ?)`, old).Error)
	require.NoError(t, db.Exec(`INSERT INTO teldrive.files (name, type, mime_type, user_id, status, channel_id, parts, updated_at)
		VALUES ('keeper', 'file', 'x/y', 2, 'active', 55, '[{"id":21}]', now())`).Error)

	// An unfinished session's message survives even a file deletion naming it.
	free, err := UnreferencedMessages(db, 55, []int{23}, time.Now().Add(-time.Hour))
	require.NoError(t, err)
	require.Empty(t, free)

	c.cleanUploads(context.Background())

	require.Equal(t, []deletion{{55, []int{20, 22}}}, *deleted)
	require.EqualValues(t, 2, count(t, db, "SELECT COUNT(*) FROM teldrive.uploads"), "unfinished and running stay")
}

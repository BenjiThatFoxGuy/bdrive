package cron

import (
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tgdrive/teldrive/internal/database"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func TestUnreferencedMessagesProtectsSharedPayloads(t *testing.T) {
	dsn := os.Getenv("TELDRIVE_DB_DATASOURCE")
	if dsn == "" || os.Getenv("BDRIVE_TEST_DATABASE") != "1" {
		t.Skip("requires disposable TELDRIVE_DB_DATASOURCE and BDRIVE_TEST_DATABASE=1")
	}
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, database.MigrateDB(db))
	require.NoError(t, db.Exec("DELETE FROM teldrive.files WHERE user_id = 991").Error)

	insert := func(name, status, parts string) {
		require.NoError(t, db.Exec(`INSERT INTO teldrive.files
			(name, type, mime_type, user_id, status, channel_id, parts, updated_at)
			VALUES (?, 'file', 'x/y', 991, ?, 55, ?::jsonb, now())`, name, status, parts).Error)
	}
	insert("gone", "pending_deletion", `[{"id":10},{"id":11}]`)
	insert("twin", "active", `[{"id":10}]`)
	since := time.Now().Add(-time.Hour)
	require.NoError(t, db.Exec("DELETE FROM teldrive.uploads WHERE user_id = 991").Error)
	for part, uploadID := range map[int]string{13: "in-progress", 14: "orphan:in-progress"} {
		require.NoError(t, db.Exec(`INSERT INTO teldrive.uploads (upload_id, name, user_id, part_no, part_id, channel_id, size, created_at)
			VALUES (?, 'x', 991, 1, ?, 55, 1, timezone('utc', now()))`, uploadID, part).Error)
	}

	got, err := UnreferencedMessages(db, 55, []int{10, 11, 12, 12, 13, 14, 0}, since)
	require.NoError(t, err)
	require.Equal(t, []int{11, 12, 14}, got, "a live upload keeps 13, a superseded one does not keep 14")

	many := make([]int, 70000)
	for i := range many {
		many[i] = i + 100
	}
	free, err := UnreferencedMessages(db, 55, many, since)
	require.NoError(t, err)
	require.Len(t, free, len(many))

	other, err := UnreferencedMessages(db, 56, []int{10}, since)
	require.NoError(t, err)
	require.Equal(t, []int{10}, other, "message ids are per channel")
}

package cron

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tgdrive/teldrive/internal/database"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func TestUnreferencedMessagesProtectsSharedPayloads(t *testing.T) {
	dsn := os.Getenv("TELDRIVE_DB_DATASOURCE")
	if dsn == "" {
		t.Skip("TELDRIVE_DB_DATASOURCE not set")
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

	got, err := UnreferencedMessages(db, 55, []int{10, 11, 12, 12, 0})
	require.NoError(t, err)
	require.Equal(t, []int{11, 12}, got)

	other, err := UnreferencedMessages(db, 56, []int{10})
	require.NoError(t, err)
	require.Equal(t, []int{10}, other, "message ids are per channel")
}

package services

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tgdrive/teldrive/internal/utils"
	"github.com/tgdrive/teldrive/pkg/models"
)

func TestCommittedUploadRejectsMissingPayload(t *testing.T) {
	db := openUploadReplayTestDB(t)
	ctx := context.Background()
	a := &apiService{db: db}
	file := models.File{
		Name: "lost.flac", Type: "file", MimeType: "audio/flac",
		Size: utils.Ptr(int64(100)), UserId: uploadReplayTestUser, Status: "active",
	}
	require.NoError(t, db.Create(&file).Error)
	rows := []models.Upload{{
		UploadId: "broken-commit", UserId: uploadReplayTestUser, Name: file.Name,
		PartNo: 1, PartId: 777, ChannelId: 12345, Size: 100,
	}}
	require.NoError(t, recordUploadCommit(db, uploadReplayTestUser, "broken-commit", file.ID, 100, rows))
	// A late retry restored a stale row. Neither it nor the commit may block repair.
	require.NoError(t, db.Create(&rows).Error)
	got, err := a.committedUploadFile(ctx, uploadReplayTestUser, "broken-commit")
	require.NoError(t, err)
	require.Nil(t, got, "catalogue presence is not proof of a readable payload")
	restored, err := a.restoreCommittedParts(ctx, uploadReplayTestUser, "broken-commit")
	require.NoError(t, err)
	require.Empty(t, restored, "a broken commit must not resurrect stale parts")
	var remaining int64
	require.NoError(t, db.Model(&models.Upload{}).Where("upload_id = ?", "broken-commit").Count(&remaining).Error)
	require.Zero(t, remaining)
	// Keep the file ID and its links until replacement content is committed.
	require.NoError(t, db.First(&models.File{}, "id = ?", file.ID).Error)
}

func TestFindDeduplicateSkipsBrokenMetadata(t *testing.T) {
	db := openUploadReplayTestDB(t)
	a := &apiService{db: db}
	file := models.File{
		Name: "lost.flac", Type: "file", MimeType: "audio/flac",
		Size: utils.Ptr(int64(100)), UserId: uploadReplayTestUser, Status: "active",
		Hash: utils.Ptr("same-hash"), Encrypted: utils.Ptr(false),
	}
	require.NoError(t, db.Create(&file).Error)
	got, err := a.FindDeduplicateFile(context.Background(), uploadReplayTestUser, "same-hash")
	require.NoError(t, err)
	require.Nil(t, got, "never deduplicate a new upload onto missing payload metadata")
}

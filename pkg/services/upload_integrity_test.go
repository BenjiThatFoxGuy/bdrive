package services

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tgdrive/teldrive/internal/api"
	"github.com/tgdrive/teldrive/internal/auth"
	"github.com/tgdrive/teldrive/internal/config"
	"github.com/tgdrive/teldrive/internal/crypt"
	"github.com/tgdrive/teldrive/internal/utils"
	"github.com/tgdrive/teldrive/pkg/models"
	"github.com/tgdrive/teldrive/pkg/types"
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

func uploadIntegrityContext() context.Context {
	claims := &types.JWTClaims{}
	claims.Subject = strconv.FormatInt(uploadReplayTestUser, 10)
	return auth.WithClaims(context.Background(), claims)
}

func TestResumeListReuploadsOnlyLostParts(t *testing.T) {
	db := openUploadReplayTestDB(t)
	ctx := uploadIntegrityContext()
	rows := []models.Upload{
		{UploadId: "resume", UserId: uploadReplayTestUser, Name: "song.flac", PartNo: 1, PartId: 777, ChannelId: 12345, Size: 100},
		{UploadId: "resume", UserId: uploadReplayTestUser, Name: "song.flac", PartNo: 2, PartId: 778, ChannelId: 12345, Size: 100},
	}
	for i := range rows {
		rows[i].CreatedAt = time.Now().Add(-time.Minute)
	}
	require.NoError(t, db.Create(&rows).Error)
	a := &apiService{db: db, cnf: &config.ServerCmdConfig{}, lookupFileParts: func(ctx context.Context, f *models.File) ([]types.Part, error) {
		if (*f.Parts)[0].ID == 777 {
			return nil, models.ErrInvalidFile // deleted Telegram message
		}
		return testPayloadLookup(ctx, f)
	}}
	got, err := a.UploadsPartsById(ctx, api.UploadsPartsByIdParams{ID: "resume"})
	require.NoError(t, err)
	require.Len(t, got, 1, "a lost Telegram part must be omitted so the client sends it again")
	require.Equal(t, 778, got[0].PartId)
	// A successful retry of a healthy part still avoids a second upload.
	part, err := a.UploadsUpload(ctx, nil, api.UploadsUploadParams{ID: "resume", PartNo: 2, ContentLength: 100})
	require.NoError(t, err)
	require.Equal(t, 778, part.PartId)
	var left int64
	require.NoError(t, db.Model(&models.Upload{}).Where("part_id = 777").Count(&left).Error)
	require.Zero(t, left)
}

func TestResumeCheckPreservesStateOnTransientFailure(t *testing.T) {
	db := openUploadReplayTestDB(t)
	ctx := uploadIntegrityContext()
	file := testPayloadFile()
	file.Status = "active"
	require.NoError(t, db.Create(file).Error)
	rows := []models.Upload{{UploadId: "offline", UserId: uploadReplayTestUser, PartNo: 1, PartId: 777, ChannelId: 12345, Size: 100}}
	require.NoError(t, db.Create(&rows).Error)
	require.NoError(t, recordUploadCommit(db, uploadReplayTestUser, "offline", file.ID, 100, rows))
	offline := errors.New("Telegram unavailable")
	a := &apiService{db: db, cnf: &config.ServerCmdConfig{}, lookupFileParts: func(context.Context, *models.File) ([]types.Part, error) {
		return nil, offline
	}}
	got, err := a.UploadsPartsById(ctx, api.UploadsPartsByIdParams{ID: "offline"})
	require.Error(t, err)
	require.Empty(t, got)
	part, err := a.UploadsUpload(ctx, nil, api.UploadsUploadParams{ID: "offline", PartNo: 1, ContentLength: 100})
	require.Error(t, err)
	require.Nil(t, part, "an uncertain existence check is not success")
	_, err = a.committedUploadFile(ctx, uploadReplayTestUser, "offline")
	require.ErrorIs(t, err, offline)
	var count int64
	require.NoError(t, db.Model(&models.UploadCommit{}).Count(&count).Error)
	require.EqualValues(t, 1, count)
	require.NoError(t, db.Model(&models.Upload{}).Count(&count).Error)
	require.EqualValues(t, 1, count)
}

func TestEncryptedResumeKeepsValidCiphertextParts(t *testing.T) {
	db := openUploadReplayTestDB(t)
	ctx := uploadIntegrityContext()
	cipherSize := crypt.EncryptedSize(100)
	row := models.Upload{UploadId: "encrypted", UserId: uploadReplayTestUser, PartNo: 1, PartId: 777, ChannelId: 12345, Size: cipherSize, Encrypted: true, Salt: "salt", CreatedAt: time.Now().Add(-time.Minute)}
	require.NoError(t, db.Create(&row).Error)
	a := &apiService{db: db, cnf: &config.ServerCmdConfig{}, lookupFileParts: func(context.Context, *models.File) ([]types.Part, error) {
		return []types.Part{{ID: 777, Size: cipherSize, DecryptedSize: 100, Salt: "salt"}}, nil
	}}
	a.cnf.TG.Uploads.EncryptionKey = "enabled"
	parts, err := a.UploadsPartsById(ctx, api.UploadsPartsByIdParams{ID: "encrypted"})
	require.NoError(t, err)
	require.Len(t, parts, 1)
	part, err := a.UploadsUpload(ctx, nil, api.UploadsUploadParams{ID: "encrypted", PartNo: 1, ContentLength: 100, Encrypted: api.NewOptBool(true)})
	require.NoError(t, err)
	require.Equal(t, cipherSize, part.Size)
}

func TestDedupTriesHealthyCandidateAfterLostMessage(t *testing.T) {
	db := openUploadReplayTestDB(t)
	old := time.Now().Add(-time.Hour)
	broken := testPayloadFile()
	broken.Hash, broken.Status, broken.Encrypted, broken.CreatedAt = utils.Ptr("same"), "active", utils.Ptr(false), &old
	require.NoError(t, db.Create(broken).Error)
	healthy := testPayloadFile()
	healthy.Name = "healthy.flac"
	healthy.Hash, healthy.Status, healthy.Encrypted = utils.Ptr("same"), "active", utils.Ptr(false)
	require.NoError(t, db.Create(healthy).Error)
	a := &apiService{db: db, lookupFileParts: func(ctx context.Context, f *models.File) ([]types.Part, error) {
		if f.ID == broken.ID {
			return nil, models.ErrInvalidFile
		}
		return testPayloadLookup(ctx, f)
	}}
	got, err := a.FindDeduplicateFile(context.Background(), uploadReplayTestUser, "same")
	require.NoError(t, err)
	require.NotNil(t, got)
	require.Equal(t, healthy.ID, got.ID)
}

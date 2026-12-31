package services

import (
	"github.com/stretchr/testify/require"
	"github.com/tgdrive/teldrive/pkg/models"
	"testing"
	"time"
)

func TestAcceptedRecoveryMustMatchExactFile(t *testing.T) {
	f := newCommitFixture(t)
	f.sendPart(t, "job", "fresh")
	size := int64(12)
	state := "accepted"
	file := models.File{Name: "report.txt", Type: "file", MimeType: "text/plain", UserId: uploadReplayTestUser, Status: "active", Size: &size, UploadState: &state, ParentId: &f.folder}
	require.NoError(t, f.db.Create(&file).Error)
	job := models.UploadFinalization{UploadId: "job", UserId: file.UserId, Status: "pending", FileId: file.ID, NextAttemptAt: time.Now()}
	require.NoError(t, f.db.Create(&job).Error)
	_, err := f.a.commitRecovered(f.ctx, file.UserId, "job")
	require.Error(t, err)
	require.Zero(t, f.sends.Load())
	require.NoError(t, f.db.Model(&file).Update("size", 5).Error)
	require.NoError(t, f.db.Exec(`INSERT INTO teldrive.file_metadata (file_id,key,value) VALUES (?, 'inline_content', 'bytes')`, file.ID).Error)
	_, err = f.a.commitRecovered(f.ctx, file.UserId, "job")
	require.Error(t, err, "must not adopt an inline file")
	require.Zero(t, f.sends.Load())
	require.NoError(t, f.db.Exec(`DELETE FROM teldrive.file_metadata WHERE file_id=?`, file.ID).Error)
	result, err := f.a.commitRecovered(f.ctx, file.UserId, "job")
	require.NoError(t, err)
	require.Equal(t, file.ID, result.ID.Value)
	var got models.File
	require.NoError(t, f.db.First(&got, "id = ?", file.ID).Error)
	require.Nil(t, got.UploadState)
	require.Equal(t, "report.txt", got.Name)
	var jobs int64
	require.NoError(t, f.db.Model(&models.UploadFinalization{}).Where("file_id = ?", file.ID).Count(&jobs).Error)
	require.Zero(t, jobs)
}

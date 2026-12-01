package services

import (
	"context"
	"errors"
	"time"

	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/tgdrive/teldrive/internal/api"
	"github.com/tgdrive/teldrive/pkg/mapper"
	"github.com/tgdrive/teldrive/pkg/models"
)

// uploadPartsAreContiguous reports whether the rows can form a valid upload
// session: every part number from 1..n appears exactly once. Late retries of a
// part POST can leave two rows with the same part number and none with the
// next one; such a set can never be committed and would 409 forever.
func uploadPartsAreContiguous(uploads []models.Upload) bool {
	seen := make(map[int]bool, len(uploads))
	for _, upload := range uploads {
		if upload.PartNo < 1 || seen[upload.PartNo] {
			return false
		}
		seen[upload.PartNo] = true
	}
	for i := 1; i <= len(uploads); i++ {
		if !seen[i] {
			return false
		}
	}
	return true
}

// retireStaleUploadSession drops live rows that cannot belong to a valid
// upload. Keeping them would leave duplicate part numbers in the session and
// make every create fail with "expected part N, found M" forever.
func (a *apiService) retireStaleUploadSession(ctx context.Context, userId int64, uploadId string) error {
	return a.db.WithContext(ctx).
		Where("upload_id = ? AND user_id = ?", uploadId, userId).
		Delete(&models.Upload{}).Error
}

// committedUploadFile looks up the file an upload session was folded into.
// Only an active file counts: once the file is deleted the session is free to
// be reused by a genuinely new upload.
func (a *apiService) committedUploadFile(ctx context.Context, userId int64, uploadId string) (*models.File, error) {
	if uploadId == "" {
		return nil, nil
	}
	var commit models.UploadCommit
	if err := a.db.WithContext(ctx).
		Where("user_id = ? AND upload_id = ?", userId, uploadId).
		First(&commit).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	var file models.File
	if err := a.db.WithContext(ctx).
		Where("id = ? AND user_id = ? AND status = ?", commit.FileId, userId, "active").
		First(&file).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	if err := a.checkFilePayload(ctx, &file); err != nil {
		if errors.Is(err, models.ErrInvalidFile) {
			return nil, a.discardUploadCommit(ctx, &commit)
		}
		return nil, err
	}
	return &file, nil
}

// discardUploadCommit forgets only the rejected snapshot and its replay rows.
// Fresh replacement parts and the file catalogue entry must survive repair.
func (a *apiService) discardUploadCommit(ctx context.Context, commit *models.UploadCommit) error {
	return a.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		deleted := tx.Where("user_id = ? AND upload_id = ? AND file_id = ? AND created_at = ?",
			commit.UserId, commit.UploadId, commit.FileId, commit.CreatedAt).Delete(&models.UploadCommit{})
		if deleted.Error != nil {
			return deleted.Error
		}
		if deleted.RowsAffected == 0 {
			return nil // A concurrent replacement already recorded a newer commit.
		}
		ids := make([]int, 0, len(commit.Parts))
		for _, part := range commit.Parts {
			ids = append(ids, part.PartId)
		}
		if len(ids) == 0 {
			return nil
		}
		return tx.Where("user_id = ? AND upload_id = ? AND part_id IN ?", commit.UserId, commit.UploadId, ids).
			Delete(&models.Upload{}).Error
	})
}

// restoreCommittedParts puts a completed session's part rows back into the
// uploads table. The part ids already point at the bytes on Telegram, so no
// upload is performed. Callers must only invoke this when the session has no
// live rows: a session with live rows is an active (possibly fresh) upload and
// must not be mixed with an earlier commit's parts.
func (a *apiService) restoreCommittedParts(ctx context.Context, userId int64, uploadId string) ([]models.Upload, error) {
	if uploadId == "" {
		return nil, nil
	}
	var commit models.UploadCommit
	if err := a.db.WithContext(ctx).
		Where("user_id = ? AND upload_id = ?", userId, uploadId).
		First(&commit).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	file, err := a.committedUploadFile(ctx, userId, uploadId)
	if err != nil {
		return nil, err
	}
	if file == nil || len(commit.Parts) == 0 {
		return nil, nil
	}

	rows := make([]models.Upload, 0, len(commit.Parts))
	for _, part := range commit.Parts {
		rows = append(rows, models.Upload{
			UploadId:    uploadId,
			UserId:      userId,
			Name:        part.Name,
			PartNo:      part.PartNo,
			PartId:      part.PartId,
			Encrypted:   part.Encrypted,
			Salt:        part.Salt,
			BlockHashes: part.BlockHashes,
			ChannelId:   part.ChannelId,
			Size:        part.Size,
			CreatedAt:   time.Now().UTC(),
		})
	}
	if !uploadPartsAreContiguous(rows) {
		return nil, a.discardUploadCommit(ctx, &commit)
	}
	checked, err := a.checkedUploadParts(ctx, rows)
	if err != nil {
		return nil, err
	}
	if len(checked) != len(rows) {
		return nil, a.discardUploadCommit(ctx, &commit)
	}
	if err := a.db.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).Create(&rows).Error; err != nil {
		return nil, err
	}

	var out []models.Upload
	if err := a.db.WithContext(ctx).
		Where("upload_id = ? AND user_id = ?", uploadId, userId).
		Order("part_no").Find(&out).Error; err != nil {
		return nil, err
	}
	return out, nil
}

// recordUploadCommit snapshots the session's parts inside the same transaction
// that creates the file, so a commit is never recorded for a file that did not
// land. An upsert keeps the record correct when a session id is reused.
func recordUploadCommit(tx *gorm.DB, userId int64, uploadId string, fileID string, fileSize int64, uploads []models.Upload) error {
	if uploadId == "" {
		return nil
	}
	parts := make([]models.CommittedPart, 0, len(uploads))
	for _, upload := range uploads {
		parts = append(parts, models.CommittedPart{
			PartNo:      upload.PartNo,
			PartId:      upload.PartId,
			Name:        upload.Name,
			ChannelId:   upload.ChannelId,
			Size:        upload.Size,
			Encrypted:   upload.Encrypted,
			Salt:        upload.Salt,
			BlockHashes: upload.BlockHashes,
		})
	}
	commit := models.UploadCommit{
		UserId:    userId,
		UploadId:  uploadId,
		FileId:    fileID,
		FileSize:  fileSize,
		Parts:     datatypes.NewJSONSlice(parts),
		CreatedAt: time.Now().UTC(),
	}
	return tx.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "user_id"}, {Name: "upload_id"}},
		DoUpdates: clause.AssignmentColumns([]string{"file_id", "file_size", "parts", "created_at"}),
	}).Create(&commit).Error
}

// replayUploadPart builds the response for a part that is already on Telegram.
// It is deliberately the same shape as a fresh upload response: the client
// must not be able to tell that the bytes were not sent again.
func replayUploadPart(upload models.Upload) *api.UploadPart {
	out := mapper.ToUploadOut([]models.Upload{upload})
	return &out[0]
}

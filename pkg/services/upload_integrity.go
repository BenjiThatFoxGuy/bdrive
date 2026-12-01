package services

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/tgdrive/teldrive/internal/api"
	"github.com/tgdrive/teldrive/internal/auth"
	"github.com/tgdrive/teldrive/internal/cache"
	"github.com/tgdrive/teldrive/internal/crypt"
	"github.com/tgdrive/teldrive/internal/logging"
	"github.com/tgdrive/teldrive/internal/tgc"
	"github.com/tgdrive/teldrive/internal/utils"
	"github.com/tgdrive/teldrive/pkg/models"
	"github.com/tgdrive/teldrive/pkg/types"
	"go.uber.org/zap"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

// checkFilePayload is an uncached, bounded preflight, not a full content hash.
// A stored hash does not prove the referenced Telegram messages still exist.
// Only ErrInvalidFile proves an unusable payload; auth/network failures must
// not retire replay state or be reported as a successful existing upload.
func (a *apiService) checkFilePayload(ctx context.Context, file *models.File) (err error) {
	if err := file.ValidateStream(); err != nil {
		return err
	}
	if *file.Size == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	defer func() {
		if recover() != nil {
			logging.FromContext(ctx).Error("upload.payload_check_panic", zap.String("file_id", file.ID))
			err = errors.New("file payload check failed")
		}
	}()

	lookup := a.lookupFileParts
	if lookup == nil {
		lookup = a.lookupPayloadParts
	}
	parts, err := lookup(ctx, file)
	if err != nil {
		return err
	}
	if len(parts) != len(*file.Parts) {
		return models.ErrInvalidFile
	}
	var total, unit int64
	for i, part := range parts {
		size := part.Size
		if file.IsEncrypted() {
			size = part.DecryptedSize
		}
		if part.ID != int64((*file.Parts)[i].ID) || size <= 0 || part.Size <= 0 || size > *file.Size-total {
			return models.ErrInvalidFile
		}
		if i == 0 {
			unit = size
		}
		// The stream reader requires equal-sized chunks except for the last.
		if (i < len(parts)-1 && size != unit) || size > unit {
			return models.ErrInvalidFile
		}
		total += size
	}
	if total != *file.Size {
		return models.ErrInvalidFile
	}
	return nil
}

func (a *apiService) lookupPayloadParts(ctx context.Context, file *models.File) ([]types.Part, error) {
	if a.cnf == nil || a.channelManager == nil || a.botSelector == nil {
		return nil, errors.New("payload checker is unavailable")
	}
	var session string
	if claims := auth.GetJWTUser(ctx); claims != nil {
		session = claims.TgSession
	}
	client, token, _, err := ResolveUserClient(ctx, a.db, a.cache, &a.cnf.TG,
		a.channelManager, a.botSelector, file.UserId, session)
	if err != nil {
		return nil, err
	}
	var parts []types.Part
	err = tgc.RunWithAuth(ctx, client, token, func(ctx context.Context) error {
		var err error
		// Never trust the normal hour-long stream cache for an existence check.
		parts, err = getParts(ctx, client, cache.NewNoopCache(), file)
		return err
	})
	return parts, err
}

// checkedUploadParts checks resume rows independently: gaps are normal during
// an in-progress multipart upload. Defer deletion until all probes succeed so
// an outage does not destroy a resumable session. Fresh rows are never mixed
// with a prior commit's rejected parts.
func (a *apiService) checkedUploadParts(ctx context.Context, rows []models.Upload) ([]models.Upload, error) {
	valid := make([]models.Upload, 0, len(rows))
	var broken []models.Upload
	for _, row := range rows {
		file := &models.File{
			Type: "file", UserId: row.UserId, Size: &row.Size,
			ChannelId: &row.ChannelId, Encrypted: &row.Encrypted,
			Parts: utils.Ptr(datatypes.NewJSONSlice([]api.Part{{ID: row.PartId, Salt: api.NewOptString(row.Salt)}})),
		}
		err := models.ErrInvalidFile
		size := row.Size
		if row.Encrypted {
			var derr error
			size, derr = crypt.DecryptedSize(row.Size)
			if derr != nil {
				broken = append(broken, row)
				continue
			}
		}
		file.Size = &size
		if row.PartNo > 0 && row.PartId > 0 && size > 0 {
			err = a.checkFilePayload(ctx, file)
		}
		if errors.Is(err, models.ErrInvalidFile) {
			broken = append(broken, row)
		} else if err != nil {
			return nil, fmt.Errorf("check upload part: %w", err)
		} else {
			valid = append(valid, row)
		}
	}
	for _, row := range broken {
		if err := a.db.WithContext(ctx).Where("user_id = ? AND upload_id = ? AND part_id = ?", row.UserId, row.UploadId, row.PartId).
			Delete(&models.Upload{}).Error; err != nil {
			return nil, err
		}
	}
	return valid, nil
}

func (a *apiService) findReadableDuplicate(ctx context.Context, db *gorm.DB, userID int64, fileHash, excludeID string) (*models.File, error) {
	if fileHash == "" {
		return nil, nil
	}
	var candidates []models.File
	query := db.WithContext(ctx).Where("user_id = ? AND hash = ? AND encrypted = false AND status = 'active' AND type = 'file'", userID, fileHash)
	if excludeID != "" {
		query = query.Where("id != ?", excludeID)
	}
	if err := query.Order("referenced_file_id IS NOT NULL, created_at ASC").Find(&candidates).Error; err != nil {
		return nil, err
	}
	for i := range candidates {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := a.checkFilePayload(ctx, &candidates[i]); err == nil {
			return &candidates[i], nil
		} else {
			// Fresh uploaded parts are retained on any failed probe. An
			// uncertain candidate is no reason to discard known fresh content.
			logging.FromContext(ctx).Warn("dedup.skipping_unverified_payload", zap.String("file_id", candidates[i].ID), zap.Error(err))
		}
	}
	return nil, nil
}

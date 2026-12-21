package services

import (
	"context"
	"fmt"
	"io"
	"regexp"
	"time"

	"github.com/gotd/td/telegram/message"
	"github.com/gotd/td/telegram/uploader"
	"github.com/gotd/td/tg"
	"github.com/tgdrive/teldrive/internal/api"
	"github.com/tgdrive/teldrive/internal/cache"
	"github.com/tgdrive/teldrive/internal/config"
	"github.com/tgdrive/teldrive/internal/filecache"
	"github.com/tgdrive/teldrive/internal/logging"
	"github.com/tgdrive/teldrive/internal/tgc"
	"github.com/tgdrive/teldrive/pkg/models"
	"go.uber.org/zap"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

var botTokenRe = regexp.MustCompile(`\b[0-9]{5,}:[A-Za-z0-9_-]{20,}\b`)

// FinalizationService materializes staged uploads in the background.
// It is designed to be called from the cron scheduler.
type FinalizationService struct {
	db                 *gorm.DB
	cache              cache.Cacher
	cnf                *config.ServerCmdConfig
	uploadStagingCache *filecache.Cache
	channelManager     *tgc.ChannelManager
	botSelector        tgc.BotSelector
}

// NewFinalizationService creates a FinalizationService from the same
// dependencies the apiService uses.
func NewFinalizationService(db *gorm.DB, cacher cache.Cacher, cnf *config.ServerCmdConfig, uploadStagingCache *filecache.Cache, channelManager *tgc.ChannelManager, botSelector tgc.BotSelector) *FinalizationService {
	return &FinalizationService{
		db:                 db,
		cache:              cacher,
		cnf:                cnf,
		uploadStagingCache: uploadStagingCache,
		channelManager:     channelManager,
		botSelector:        botSelector,
	}
}

// ProcessOne picks the oldest actionable finalization row and materializes it.
// Returns true if work was done, false when nothing was actionable.
func (fs *FinalizationService) ProcessOne(ctx context.Context) (bool, error) {
	logger := logging.Component("FINALIZATION")

	// 1. Pick the next finalization job.
	var fin models.UploadFinalization
	err := fs.db.WithContext(ctx).
		Where("status IN ? AND next_attempt_at <= ?", []string{"pending", "retrying"}, time.Now().UTC()).
		Order("next_attempt_at ASC").
		Limit(1).
		First(&fin).Error
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			return false, nil
		}
		return false, fmt.Errorf("query finalization: %w", err)
	}

	logger.Info("finalization.processing",
		zap.String("upload_id", fin.UploadId),
		zap.Int64("user_id", fin.UserId),
		zap.String("file_id", fin.FileId),
		zap.Int("attempt", fin.Attempts+1))

	// 2. Load staged parts.
	var stages []models.UploadStage
	if err := fs.db.WithContext(ctx).
		Where("user_id = ? AND upload_id = ?", fin.UserId, fin.UploadId).
		Order("part_no").
		Find(&stages).Error; err != nil {
		return false, fmt.Errorf("load staging rows: %w", err)
	}

	if len(stages) == 0 {
		fs.failFinalization(&fin, "no staged parts found", logger)
		return true, nil
	}

	// 3. Resolve a Telegram client - same approach as cleanUploads in cron.go.
	var session string
	if err := fs.db.WithContext(ctx).
		Table("teldrive.sessions").
		Select("session").
		Where("user_id = ?", fin.UserId).
		Order("created_at DESC").
		Limit(1).
		Pluck("session", &session).Error; err != nil || session == "" {
		fs.retryFinalization(&fin, "no telegram session available for user", logger)
		return true, nil
	}

	middlewares := tgc.NewMiddleware(&fs.cnf.TG, tgc.WithFloodWait(), tgc.WithRateLimit())
	client, cerr := tgc.AuthClient(ctx, &fs.cnf.TG, session, middlewares...)
	if cerr != nil {
		fs.retryFinalization(&fin, fmt.Sprintf("auth client: %v", cerr), logger)
		return true, nil
	}

	// 4. Materialize each staged part to Telegram.
	uploads := stagesToUploads(stages)
	matErr := tgc.RunWithAuth(ctx, client, "", func(ctx context.Context) error {
		return fs.materializeAll(ctx, client.API(), fin.UserId, fin.UploadId, stages[0].Name, uploads)
	})
	if matErr != nil {
		fs.retryFinalization(&fin, matErr.Error(), logger)
		return true, nil
	}

	// 5. Success: update file, snapshot commit, clean up.
	logger.Info("finalization.success",
		zap.String("upload_id", fin.UploadId),
		zap.String("file_id", fin.FileId))

	parts := make([]api.Part, 0, len(uploads))
	for _, u := range uploads {
		p := api.Part{ID: u.PartId}
		p.Salt = api.NewOptString(u.Salt)
		parts = append(parts, p)
	}

	if err := fs.db.Transaction(func(tx *gorm.DB) error {
		// Update the file row: set Parts and UploadState=completed.
		if err := tx.Model(&models.File{}).
			Where("id = ? AND user_id = ?", fin.FileId, fin.UserId).
			Updates(map[string]any{
				"parts":        datatypes.NewJSONSlice(mapParts(parts)),
				"upload_state": "completed",
			}).Error; err != nil {
			return err
		}

		// Snapshot commit.
		if err := recordUploadCommit(tx, fin.UserId, fin.UploadId, fin.FileId, uploadsTotal(uploads), uploads); err != nil {
			return err
		}

		// Delete staging rows.
		if err := tx.Where("user_id = ? AND upload_id = ?", fin.UserId, fin.UploadId).
			Delete(&models.UploadStage{}).Error; err != nil {
			return err
		}

		// Mark finalization completed.
		return tx.Model(&fin).Updates(map[string]any{
			"status":     "completed",
			"updated_at": time.Now().UTC(),
		}).Error
	}); err != nil {
		return false, fmt.Errorf("finalization commit: %w", err)
	}

	// Clean up staging cache.
	for _, stage := range stages {
		fs.uploadStagingCache.DeletePinned(stage.StageKey)
	}

	return true, nil
}

// materializeAll uploads each staged part to Telegram. Called inside RunWithAuth.
func (fs *FinalizationService) materializeAll(ctx context.Context, tgClient *tg.Client, userID int64, uploadID, fileName string, uploads []models.Upload) error {
	for i := range uploads {
		if uploads[i].PartId != 0 {
			continue
		}
		stageKey := uploadStageKey(userID, uploadID, uploads[i].PartNo)
		entry, ok := fs.uploadStagingCache.OpenPinned(stageKey)
		if !ok {
			return fmt.Errorf("staged upload part %d is missing from cache", uploads[i].PartNo)
		}

		channelId := uploads[i].ChannelId
		if channelId == 0 {
			var cErr error
			channelId, cErr = fs.channelManager.CurrentChannel(ctx, userID)
			if cErr != nil {
				_ = entry.Close()
				return fmt.Errorf("resolve channel: %w", cErr)
			}
		}

		channel, gErr := tgc.GetChannelById(ctx, tgClient, channelId)
		if gErr != nil {
			_ = entry.Close()
			return fmt.Errorf("get channel: %w", gErr)
		}

		u := uploader.NewUploader(tgClient).WithThreads(fs.cnf.TG.Uploads.Threads).WithPartSize(512 * 1024)
		upload, uErr := u.Upload(ctx, uploader.NewUpload(uploads[i].Name, entry, uploads[i].Size))
		closeErr := entry.Close()
		if uErr != nil {
			return fmt.Errorf("upload part %d: %w", uploads[i].PartNo, uErr)
		}
		if closeErr != nil {
			return fmt.Errorf("close staged part %d: %w", uploads[i].PartNo, closeErr)
		}

		doc := message.UploadedDocument(upload).Filename(uploads[i].Name).ForceFile(true)
		sender := message.NewSender(tgClient)
		target := sender.To(&tg.InputPeerChannel{ChannelID: channel.ChannelID, AccessHash: channel.AccessHash})
		res, sErr := target.Media(ctx, doc)
		if sErr != nil {
			return fmt.Errorf("send part %d: %w", uploads[i].PartNo, sErr)
		}

		msgID := extractMessageID(res)
		if msgID == 0 {
			return fmt.Errorf("upload part %d: no message ID in response", uploads[i].PartNo)
		}

		uploads[i].PartId = msgID
		uploads[i].ChannelId = channelId

		// Delete the staging row for this part now that it's materialized.
		if err := fs.db.WithContext(ctx).
			Where("user_id = ? AND upload_id = ? AND part_no = ?", userID, uploadID, uploads[i].PartNo).
			Delete(&models.UploadStage{}).Error; err != nil {
			return err
		}
		fs.uploadStagingCache.DeletePinned(stageKey)
	}
	return nil
}

// extractMessageID pulls the message ID from a Telegram updates response.
func extractMessageID(res tg.UpdatesClass) int {
	updates, ok := res.(*tg.Updates)
	if !ok {
		return 0
	}
	for _, update := range updates.Updates {
		if cm, ok := update.(*tg.UpdateNewChannelMessage); ok {
			if msg, ok := cm.Message.AsNotEmpty(); ok {
				if m, ok := msg.(*tg.Message); ok && m.ID != 0 {
					return m.ID
				}
			}
		}
	}
	return 0
}

// retryFinalization increments attempts and schedules the next retry with
// exponential backoff, or marks as permanently failed.
func (fs *FinalizationService) retryFinalization(fin *models.UploadFinalization, errMsg string, logger *zap.Logger) {
	maxAttempts := fs.cnf.TG.Uploads.FinalizationMaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = 20
	}
	backoffCap := fs.cnf.TG.Uploads.FinalizationBackoffCap
	if backoffCap <= 0 {
		backoffCap = 6 * time.Hour
	}

	sanitized := botTokenRe.ReplaceAllString(errMsg, "[REDACTED]")
	fin.Attempts++
	fin.LastError = sanitized

	if fin.Attempts >= maxAttempts {
		fin.Status = "failed"
		logger.Error("finalization.permanently_failed",
			zap.String("upload_id", fin.UploadId),
			zap.String("file_id", fin.FileId),
			zap.Int("attempts", fin.Attempts),
			zap.String("last_error", sanitized))

		fs.db.Model(fin).Updates(map[string]any{
			"status":     "failed",
			"attempts":   fin.Attempts,
			"last_error": sanitized,
			"updated_at": time.Now().UTC(),
		})
		// Mark the file as failed too.
		fs.db.Model(&models.File{}).
			Where("id = ? AND user_id = ?", fin.FileId, fin.UserId).
			Update("upload_state", "failed")
		return
	}

	delay := time.Minute * time.Duration(1<<(fin.Attempts-1))
	if delay > backoffCap {
		delay = backoffCap
	}
	fin.NextAttemptAt = time.Now().UTC().Add(delay)
	fin.Status = "retrying"

	logger.Warn("finalization.retrying",
		zap.String("upload_id", fin.UploadId),
		zap.String("file_id", fin.FileId),
		zap.Int("attempts", fin.Attempts),
		zap.Duration("next_delay", delay),
		zap.String("last_error", sanitized))

	fs.db.Model(fin).Updates(map[string]any{
		"status":          "retrying",
		"attempts":        fin.Attempts,
		"last_error":      sanitized,
		"next_attempt_at": fin.NextAttemptAt,
		"updated_at":      time.Now().UTC(),
	})
}

// failFinalization permanently fails a finalization with no retry.
func (fs *FinalizationService) failFinalization(fin *models.UploadFinalization, errMsg string, logger *zap.Logger) {
	sanitized := botTokenRe.ReplaceAllString(errMsg, "[REDACTED]")
	logger.Error("finalization.failed_no_retry",
		zap.String("upload_id", fin.UploadId),
		zap.String("file_id", fin.FileId),
		zap.String("error", sanitized))

	fs.db.Model(fin).Updates(map[string]any{
		"status":     "failed",
		"last_error": sanitized,
		"updated_at": time.Now().UTC(),
	})
	fs.db.Model(&models.File{}).
		Where("id = ? AND user_id = ?", fin.FileId, fin.UserId).
		Update("upload_state", "failed")
}

func stagesToUploads(stages []models.UploadStage) []models.Upload {
	uploads := make([]models.Upload, 0, len(stages))
	for _, stage := range stages {
		uploads = append(uploads, models.Upload{
			UploadId: stage.UploadId, UserId: stage.UserId, Name: stage.Name,
			PartNo: stage.PartNo, PartId: 0, ChannelId: stage.ChannelId,
			Size: stage.Size, Encrypted: stage.Encrypted, Salt: stage.Salt,
			BlockHashes: stage.BlockHashes,
		})
	}
	return uploads
}

func uploadsTotal(uploads []models.Upload) int64 {
	var s int64
	for _, u := range uploads {
		s += u.Size
	}
	return s
}

// StagedUploadReader opens a staged upload's cache entries as a contiguous reader.
// Exported for use by the recovery API download endpoint.
func StagedUploadReader(cache *filecache.Cache, stages []models.UploadStage, start, end int64) (io.ReadCloser, error) {
	return openStagedUploadRange(cache, stages, start, end)
}

package services

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"sort"
	"time"

	"github.com/tgdrive/teldrive/internal/activity"
	"github.com/tgdrive/teldrive/internal/api"
	"github.com/tgdrive/teldrive/internal/auth"
	"github.com/tgdrive/teldrive/internal/crypt"
	"github.com/tgdrive/teldrive/internal/hash"
	"github.com/tgdrive/teldrive/internal/logging"
	"github.com/tgdrive/teldrive/internal/pool"
	"github.com/tgdrive/teldrive/internal/tgc"
	"go.uber.org/zap"

	"github.com/gotd/td/telegram/message"
	"github.com/gotd/td/telegram/uploader"
	"github.com/gotd/td/tg"
	"github.com/tgdrive/teldrive/pkg/mapper"
	"github.com/tgdrive/teldrive/pkg/models"
	"gorm.io/gorm"
)

var (
	saltLength      = 32
	ErrUploadFailed = errors.New("upload failed")
)

func uploadStageKey(userID int64, uploadID string, partNo int) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%d:%s:%d", userID, uploadID, partNo)))
	return hex.EncodeToString(sum[:])
}

type uploadStageMaterializationKey struct{}

func isUploadStageMaterialization(ctx context.Context) bool {
	materializing, _ := ctx.Value(uploadStageMaterializationKey{}).(bool)
	return materializing
}

func (a *apiService) cachedUploadStages(ctx context.Context, userID int64, uploadID string) ([]models.UploadStage, error) {
	var stages []models.UploadStage
	if a.uploadStagingCache == nil {
		return nil, nil
	}
	retention := a.cnf.TG.Uploads.Retention
	if retention <= 0 {
		retention = 7 * 24 * time.Hour
	}
	cutoff := time.Now().UTC().Add(-retention)
	if err := a.db.WithContext(ctx).
		Where("user_id = ? AND upload_id = ?", userID, uploadID).
		Order("part_no").Find(&stages).Error; err != nil {
		return nil, err
	}
	valid := stages[:0]
	for _, stage := range stages {
		if stage.CreatedAt.Before(cutoff) {
			a.uploadStagingCache.DeletePinned(stage.StageKey)
			if err := a.db.WithContext(ctx).Where("user_id = ? AND upload_id = ? AND part_no = ?", userID, uploadID, stage.PartNo).
				Delete(&models.UploadStage{}).Error; err != nil {
				return nil, err
			}
			continue
		}
		entry, ok := a.uploadStagingCache.OpenPinned(stage.StageKey)
		if ok {
			_ = entry.Close()
			valid = append(valid, stage)
			continue
		}
		if err := a.db.WithContext(ctx).Where("user_id = ? AND upload_id = ? AND part_no = ?", userID, uploadID, stage.PartNo).
			Delete(&models.UploadStage{}).Error; err != nil {
			return nil, err
		}
	}
	return valid, nil
}

func (a *apiService) UploadsDelete(ctx context.Context, params api.UploadsDeleteParams) error {
	userId := auth.GetUser(ctx)
	// Scoped to the caller: the upload id is chosen by the client, so without this
	// anyone could delete another user's in-progress upload by naming its id.
	var stages []models.UploadStage
	if err := a.db.Where("upload_id = ? AND user_id = ?", params.ID, userId).Find(&stages).Error; err != nil {
		return &api.ErrorStatusCode{StatusCode: 500, Response: api.Error{Message: err.Error(), Code: 500}}
	}
	if err := a.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("upload_id = ? AND user_id = ?", params.ID, userId).Delete(&models.Upload{}).Error; err != nil {
			return err
		}
		return tx.Where("upload_id = ? AND user_id = ?", params.ID, userId).Delete(&models.UploadStage{}).Error
	}); err != nil {
		return &api.ErrorStatusCode{StatusCode: 500, Response: api.Error{Message: err.Error(), Code: 500}}
	}
	for _, stage := range stages {
		if a.uploadStagingCache != nil {
			a.uploadStagingCache.DeletePinned(stage.StageKey)
		}
	}
	return nil
}

func (a *apiService) UploadsPartsById(ctx context.Context, params api.UploadsPartsByIdParams) ([]api.UploadPart, error) {
	userId := auth.GetUser(ctx)
	parts := []models.Upload{}
	// Scoped to the caller: the upload id is chosen by the client, so without this
	// anyone could read another user's part ids, channel ids and salts. An id that
	// belongs to someone else returns an empty list, exactly as an unknown id does,
	// so the response never reveals whether an upload id is in use.
	if err := a.db.Model(&models.Upload{}).Order("part_no").Where("upload_id = ? AND user_id = ?", params.ID, userId).
		Where("created_at < ?", time.Now().UTC().Add(a.cnf.TG.Uploads.Retention)).
		Find(&parts).Error; err != nil {
		return nil, &apiError{err: err}
	}
	stages, err := a.cachedUploadStages(ctx, userId, params.ID)
	if err != nil {
		return nil, &apiError{err: err}
	}
	hadLiveParts := len(parts) > 0 || len(stages) > 0
	checked, err := a.checkedUploadParts(ctx, parts)
	if err != nil {
		return nil, &apiError{err: err}
	}
	parts = checked
	for _, stage := range stages {
		parts = append(parts, models.Upload{
			UploadId: stage.UploadId, UserId: stage.UserId, Name: stage.Name,
			PartNo: stage.PartNo, ChannelId: stage.ChannelId, Size: stage.Size,
			Encrypted: stage.Encrypted, Salt: stage.Salt, BlockHashes: stage.BlockHashes,
		})
	}
	// A completed session has its upload rows deleted. If the client replayed
	// the upload after losing a response, restore committed parts so it can
	// resume instead of pushing the same bytes to Telegram again.
	if !hadLiveParts {
		restored, err := a.restoreCommittedParts(ctx, userId, params.ID)
		if err != nil {
			return nil, &apiError{err: err}
		}
		parts = restored
	}
	sort.Slice(parts, func(i, j int) bool { return parts[i].PartNo < parts[j].PartNo })
	return mapper.ToUploadOut(parts), nil
}

func (a *apiService) UploadsStats(ctx context.Context, params api.UploadsStatsParams) ([]api.UploadStats, error) {
	userId := auth.GetUser(ctx)
	var stats []api.UploadStats
	err := a.db.Raw(`
    SELECT
    dates.upload_date::date AS upload_date,
    COALESCE(SUM(files.size), 0)::bigint AS total_uploaded
    FROM
        generate_series(
            (CURRENT_TIMESTAMP AT TIME ZONE 'UTC')::date - INTERVAL '1 day' * @days,
            (CURRENT_TIMESTAMP AT TIME ZONE 'UTC')::date,
            '1 day'
        ) AS dates(upload_date)
    LEFT JOIN
    teldrive.files AS files
    ON
        dates.upload_date = DATE_TRUNC('day', files.created_at)::date
        AND files.type = 'file'
        AND files.user_id = @userId
    GROUP BY
        dates.upload_date
    ORDER BY
        dates.upload_date
  `, sql.Named("days", params.Days-1), sql.Named("userId", userId)).Scan(&stats).Error

	if err != nil {
		return nil, &apiError{err: err}

	}
	return stats, nil
}

func (a *apiService) prepareEncryption(params *api.UploadsUploadParams, fileStream io.Reader, fileSize int64, logger *zap.Logger) (io.Reader, int64, string, error) {
	if !params.Encrypted.Value {
		return fileStream, fileSize, "", nil
	}
	salt, err := generateRandomSalt()
	if err != nil {
		return nil, 0, "", err
	}
	cipher, err := crypt.NewCipher(a.cnf.TG.Uploads.EncryptionKey, salt)
	if err != nil {
		return nil, 0, "", err
	}
	fileSize = crypt.EncryptedSize(fileSize)
	fileStream, err = cipher.EncryptData(fileStream)
	if err != nil {
		return nil, 0, "", err
	}
	return fileStream, fileSize, salt, nil
}

func (a *apiService) uploadToTelegram(ctx context.Context, client *tg.Client, channelId int64, params *api.UploadsUploadParams, fileStream io.Reader, fileSize int64, logger *zap.Logger, activityID string) (*tg.Message, error) {
	channel, err := tgc.GetChannelById(ctx, client, channelId)
	if err != nil {
		return nil, err
	}
	if a.activity != nil && activityID != "" {
		a.activity.Update(activityID, func(op *activity.Operation) { op.Phase = "telegram-upload" })
	}

	u := uploader.NewUploader(client).WithThreads(a.cnf.TG.Uploads.Threads).WithPartSize(512 * 1024)
	upload, err := u.Upload(ctx, uploader.NewUpload(params.PartName, withActivityProgress(fileStream, a.activity, activityID), fileSize))
	if err != nil {
		return nil, err
	}

	document := message.UploadedDocument(upload).Filename(params.PartName).ForceFile(true)
	sender := message.NewSender(client)
	target := sender.To(&tg.InputPeerChannel{ChannelID: channel.ChannelID, AccessHash: channel.AccessHash})
	if a.activity != nil && activityID != "" {
		a.activity.Update(activityID, func(op *activity.Operation) { op.Phase = "telegram-send" })
	}

	res, err := target.Media(ctx, document)
	if err != nil {
		return nil, err
	}

	updates := res.(*tg.Updates)
	var message *tg.Message
	for _, update := range updates.Updates {
		if channelMsg, ok := update.(*tg.UpdateNewChannelMessage); ok {
			if msg, ok := channelMsg.Message.AsNotEmpty(); ok {
				if m, ok := msg.(*tg.Message); ok {
					message = m
					break
				}
			}
		}
	}

	if message == nil || message.ID == 0 {
		return nil, fmt.Errorf("upload failed: invalid message ID 0 from telegram")
	}
	return message, nil
}

func (a *apiService) UploadsUpload(ctx context.Context, req *api.UploadsUploadReqWithContentType, params api.UploadsUploadParams) (result *api.UploadPart, retErr error) {
	if params.Encrypted.Value && a.cnf.TG.Uploads.EncryptionKey == "" {
		return nil, &apiError{err: errors.New("encryption is not enabled"), code: 400}
	}

	userId := auth.GetUser(ctx)
	activityID := ""
	if a.activity != nil && userId != 0 {
		activityID = a.activity.Start(activity.Operation{
			UserID: userId, Kind: "upload-part", Source: string(classifyActivitySource(auth.RequestUserAgent(ctx), false)),
			Phase: "receiving-part", UploadID: params.ID, FileName: params.FileName,
			PartNo: params.PartNo, BytesTotal: params.ContentLength, UserAgent: auth.RequestUserAgent(ctx),
		})
		defer func() {
			if retErr != nil {
				a.activity.Fail(activityID, retErr)
			} else {
				a.activity.Finish(activityID)
			}
		}()
	}
	// Create upload component logger with common fields
	logger := logging.Component("UPLOAD").With(
		zap.String("file_name", params.FileName),
		zap.String("part_name", params.PartName),
		zap.Int("part_no", params.PartNo),
		zap.Int64("size", params.ContentLength),
	)

	// Replay guard. A retry that lost the response to a successful part POST
	// (or to the final file create) must not push the same bytes to Telegram a
	// second time; that is what leaves duplicate messages in the channel.
	var liveParts []models.Upload
	if err := a.db.WithContext(ctx).
		Where("upload_id = ? AND user_id = ?", params.ID, userId).
		Find(&liveParts).Error; err != nil {
		return nil, &apiError{err: err}
	}
	if a.activity != nil && activityID != "" {
		a.activity.Update(activityID, func(op *activity.Operation) {
			op.ObservedParts = len(liveParts) + 1
		})
	}
	staleSession := false
	expectedSize := params.ContentLength
	if params.Encrypted.Value {
		expectedSize = crypt.EncryptedSize(expectedSize)
	}
	for _, part := range liveParts {
		if part.PartNo != params.PartNo {
			continue
		}
		// A size mismatch means the session id was reused for different
		// content, so the old part must not be returned as this one.
		if part.Size == expectedSize && part.Encrypted == params.Encrypted.Value {
			checked, err := a.checkedUploadParts(ctx, []models.Upload{part})
			if err != nil {
				return nil, &apiError{err: err}
			}
			if len(checked) > 0 {
				logger.Debug("upload.replay.part_exists", zap.Int("part_id", part.PartId))
				return replayUploadPart(part), nil
			}
			break // Confirmed lost: accept fresh bytes instead of replaying.
		}
		staleSession = true
		break
	}
	if staleSession {
		// Dropping only the conflicting row would leave two rows claiming
		// part 1 with different ids, and create would then 409 forever on
		// "expected part 2, found 1". Retire the whole live session instead;
		// the commit record is untouched, so replays still reconcile.
		logger.Debug("upload.replay.stale_session", zap.Int("part_no", params.PartNo))
		if err := a.retireStaleUploadSession(ctx, userId, params.ID); err != nil {
			return nil, &apiError{err: err}
		}
	} else if len(liveParts) == 0 {
		restored, err := a.restoreCommittedParts(ctx, userId, params.ID)
		if err != nil {
			return nil, &apiError{err: err}
		}
		for _, part := range restored {
			if part.PartNo == params.PartNo && part.Size == expectedSize && part.Encrypted == params.Encrypted.Value {
				logger.Debug("upload.replay.committed_part", zap.Int("part_id", part.PartId))
				return replayUploadPart(part), nil
			}
		}
	}

	// Unencrypted parts enter the durable staging cache first. The client sees
	// a successful part response, but Telegram is untouched until FilesCreate
	// has hashed the complete file and ruled out a readable canonical copy.
	if !isUploadStageMaterialization(ctx) && !params.Encrypted.Value && params.ContentLength > 0 {
		stages, err := a.cachedUploadStages(ctx, userId, params.ID)
		if err != nil {
			return nil, &apiError{err: err}
		}
		for _, stage := range stages {
			if stage.PartNo != params.PartNo {
				continue
			}
			if stage.Size == params.ContentLength {
				return replayUploadPart(models.Upload{
					Name: stage.Name, PartNo: stage.PartNo, PartId: 0, ChannelId: stage.ChannelId,
					Size: stage.Size, Encrypted: false, Salt: stage.Salt,
				}), nil
			}
			if err := a.retireStaleUploadSession(ctx, userId, params.ID); err != nil {
				return nil, &apiError{err: err}
			}
			break
		}
		if a.uploadStagingCache == nil {
			return nil, &apiError{err: errors.New("upload staging cache is unavailable; refusing an unprotected upload"), code: 503}
		}
		stageKey := uploadStageKey(userId, params.ID, params.PartNo)
		writer, err := a.uploadStagingCache.StorePinned(stageKey, params.ContentLength)
		if err != nil {
			return nil, &apiError{err: fmt.Errorf("stage upload part: %w", err), code: 507}
		}
		if a.activity != nil && activityID != "" {
			a.activity.Update(activityID, func(op *activity.Operation) {
				op.Phase = "staging-upload-part"
				op.CacheName = "upload-staging"
				op.CacheAction = "write"
				op.CacheTier = "disk"
			})
		}
		blockHasher := hash.NewBlockHasher()
		written, copyErr := io.Copy(io.MultiWriter(writer, blockHasher), withActivityProgress(req.Content.Data, a.activity, activityID))
		closeErr := writer.Close()
		if copyErr != nil || closeErr != nil || written != params.ContentLength {
			a.uploadStagingCache.DeletePinned(stageKey)
			if copyErr != nil {
				return nil, &apiError{err: copyErr}
			}
			if closeErr != nil {
				return nil, &apiError{err: closeErr}
			}
			return nil, &apiError{err: fmt.Errorf("upload part size mismatch: received %d, expected %d", written, params.ContentLength), code: 400}
		}
		stage := &models.UploadStage{
			UserId: userId, UploadId: params.ID, PartNo: params.PartNo, StageKey: stageKey,
			Name: params.PartName, ChannelId: params.ChannelId.Value, Size: written,
			BlockHashes: blockHasher.Sum(),
		}
		if err := a.db.WithContext(ctx).Create(stage).Error; err != nil {
			a.uploadStagingCache.DeletePinned(stageKey)
			return nil, &apiError{err: err}
		}
		out := &api.UploadPart{Name: stage.Name, PartId: 0, ChannelId: stage.ChannelId, PartNo: stage.PartNo, Size: stage.Size, Encrypted: false}
		logger.Debug("upload.staged", zap.String("upload_id", params.ID), zap.Int("part_no", params.PartNo), zap.Int64("size", written))
		return out, nil
	}

	channelId := params.ChannelId.Value
	if channelId == 0 {
		var err error
		channelId, err = a.channelManager.CurrentChannel(ctx, userId)
		if err != nil && err != tgc.ErrNoDefaultChannel {
			return nil, &apiError{err: err}
		}
		if err == tgc.ErrNoDefaultChannel || (a.cnf.TG.AutoChannelCreate && a.channelManager.ChannelLimitReached(channelId)) {
			newChannelId, err := a.channelManager.CreateNewChannel(ctx, "", userId, true)
			if err != nil {
				logger.Error("channel.create.failed", zap.Error(err))
				return nil, &apiError{err: err}
			}
			channelId = newChannelId
			logger.Debug("channel.created", zap.Int64("new_channel_id", channelId))
		}

	} else {
		channelId = params.ChannelId.Value
	}

	candidates, err := a.telegramClientCandidates(ctx, userId, tgc.BotOpUpload)
	if err != nil {
		return nil, &apiError{err: err}
	}
	var out api.UploadPart
	err = a.runTelegramWithAuthFallback(ctx, candidates, func(ctx context.Context, candidate telegramClientCandidate) error {
		logger.Debug("upload.started", zap.String("bot", candidate.botID), zap.Int("bot_no", candidate.index), zap.Int64("size", params.ContentLength))
		uploadPool := pool.NewPool(candidate.client, int64(a.cnf.TG.PoolSize), a.newMiddlewares(ctx, a.cnf.TG.Uploads.MaxRetries)...)
		defer uploadPool.Close()

		// Re-create the plaintext hasher and reader on each candidate. The
		// fallback helper only retries before this callback, so no body bytes
		// have been consumed when a bot is selected after user auth failure.
		var blockHasher *hash.BlockHasher
		var reader io.Reader = withActivityProgress(req.Content.Data, a.activity, activityID)
		if params.Hashing.Value {
			blockHasher = hash.NewBlockHasher()
			reader = io.TeeReader(reader, blockHasher)
		}

		fileStream, fileSize, salt, err := a.prepareEncryption(&params, reader, params.ContentLength, logger)
		if err != nil {
			return err
		}
		client := uploadPool.Default(ctx)
		if a.activity != nil && activityID != "" {
			a.activity.Update(activityID, func(op *activity.Operation) {
				op.Phase = "telegram-upload"
				op.BytesDone = 0
				op.BytesTotal = fileSize
				op.Telegram = a.telegramActivity(ctx, userId, &channelId, candidate.botID, "upload")
				if isUploadStageMaterialization(ctx) {
					op.CacheName = "upload-staging"
					op.CacheAction = "hit"
					op.CacheTier = "disk"
				} else {
					op.CacheName = "upload-staging"
					op.CacheAction = "bypass"
					op.CacheTier = ""
				}
			})
		}
		message, err := a.uploadToTelegram(ctx, client, channelId, &params, fileStream, fileSize, logger, activityID)
		if err != nil {
			return err
		}
		doc, ok := msgDocument(message)
		if !ok || (doc.Size == 0 && doc.Size != fileSize) {
			return ErrUploadFailed
		}

		var blockHashes []byte
		if blockHasher != nil {
			blockHashes = blockHasher.Sum()
		}
		partUpload := &models.Upload{
			Name: params.PartName, UploadId: params.ID, PartId: message.ID,
			ChannelId: channelId, Size: fileSize, PartNo: params.PartNo,
			UserId: userId, Encrypted: params.Encrypted.Value, Salt: salt,
			BlockHashes: blockHashes,
		}
		if err := a.db.Create(partUpload).Error; err != nil {
			return err
		}
		out = api.UploadPart{
			Name: partUpload.Name, PartId: partUpload.PartId, ChannelId: partUpload.ChannelId,
			PartNo: partUpload.PartNo, Size: partUpload.Size, Encrypted: partUpload.Encrypted,
		}
		out.SetSalt(api.NewOptString(partUpload.Salt))
		return nil
	})

	if err != nil {
		logger.Error("upload.failed", zap.String("file_name", params.FileName),
			zap.String("part_name", params.PartName),
			zap.Int("part_no", params.PartNo), zap.Error(err))
		return nil, &apiError{err: err}
	}
	logger.Debug("upload.complete", zap.Int("message_id", out.PartId), zap.Int64("final_size", out.Size), zap.Bool("encrypted", out.Encrypted))
	return &out, nil
}

func (a *apiService) materializeStagedUploads(ctx context.Context, userID int64, uploadID, fileName string, uploads []models.Upload) ([]models.Upload, error) {
	for i := range uploads {
		if uploads[i].PartId != 0 {
			continue
		}
		stageKey := uploadStageKey(userID, uploadID, uploads[i].PartNo)
		entry, ok := a.uploadStagingCache.OpenPinned(stageKey)
		if !ok {
			return nil, fmt.Errorf("staged upload part %d is missing; retry the part upload", uploads[i].PartNo)
		}
		part, err := a.UploadsUpload(context.WithValue(ctx, uploadStageMaterializationKey{}, true),
			&api.UploadsUploadReqWithContentType{
				ContentType: "application/octet-stream",
				Content:     api.UploadsUploadReq{Data: entry},
			}, api.UploadsUploadParams{
				ID: uploadID, ContentLength: uploads[i].Size,
				PartName: uploads[i].Name, FileName: fileName, PartNo: uploads[i].PartNo,
				ChannelId: api.NewOptInt64(uploads[i].ChannelId),
				Encrypted: api.NewOptBool(false), Hashing: api.NewOptBool(true),
			})
		closeErr := entry.Close()
		if err != nil {
			return nil, err
		}
		if closeErr != nil {
			return nil, closeErr
		}
		uploads[i].PartId = part.PartId
		uploads[i].ChannelId = part.ChannelId
		uploads[i].Size = part.Size
		uploads[i].Encrypted = part.Encrypted
		if part.Salt.IsSet() {
			uploads[i].Salt = part.Salt.Value
		}
		if err := a.db.WithContext(ctx).
			Where("user_id = ? AND upload_id = ? AND part_no = ?", userID, uploadID, uploads[i].PartNo).
			Delete(&models.UploadStage{}).Error; err != nil {
			return nil, err
		}
		a.uploadStagingCache.DeletePinned(stageKey)
	}
	return uploads, nil
}

func msgDocument(m tg.MessageClass) (*tg.Document, bool) {
	res, ok := m.AsNotEmpty()
	if !ok {
		return nil, false
	}
	msg, ok := res.(*tg.Message)
	if !ok {
		return nil, false
	}

	media, ok := msg.Media.(*tg.MessageMediaDocument)
	if !ok || media == nil {
		return nil, false
	}
	doc, ok := media.Document.AsNotEmpty()
	if !ok {
		return nil, false
	}
	return doc, true
}

func generateRandomSalt() (string, error) {
	randomBytes := make([]byte, saltLength)
	_, err := rand.Read(randomBytes)
	if err != nil {
		return "", err
	}

	hasher := sha256.New()
	hasher.Write(randomBytes)
	hashedSalt := base64.URLEncoding.EncodeToString(hasher.Sum(nil))

	return hashedSalt, nil
}

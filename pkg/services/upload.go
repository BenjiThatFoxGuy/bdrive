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
	"slices"
	"sort"
	"sync/atomic"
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

// cachedUploadStages lists the staged parts whose bytes are readable. It never
// deletes anything: staged bytes are the user's data, and a blob that cannot be
// opened right now may be readable later.
func (a *apiService) cachedUploadStages(ctx context.Context, userID int64, uploadID string) ([]models.UploadStage, error) {
	var stages []models.UploadStage
	if a.uploadStagingCache == nil {
		return nil, nil
	}
	if err := a.db.WithContext(ctx).
		Where("user_id = ? AND upload_id = ?", userID, uploadID).
		Order("part_no").Find(&stages).Error; err != nil {
		return nil, err
	}
	valid := stages[:0]
	for _, stage := range stages {
		entry, ok := a.uploadStagingCache.OpenPinned(stage.StageKey)
		if !ok {
			logging.FromContext(ctx).Warn("upload.stage_unreadable", zap.String("upload_id", uploadID), zap.Int("part_no", stage.PartNo))
			continue
		}
		_ = entry.Close()
		valid = append(valid, stage)
	}
	return valid, nil
}

func (a *apiService) UploadsDelete(ctx context.Context, params api.UploadsDeleteParams) error {
	userId := auth.GetUser(ctx)
	// A running commit owns the session; deleting it underneath would lose data.
	if a.commits.busy(sessionKey(userId, params.ID)) {
		return nil
	}
	unlock := a.commits.locks.lock(sessionKey(userId, params.ID))
	defer unlock()
	// An older version accepted this upload and has not finished it: these bytes
	// are the only copy of a file the client was told it had.
	var accepted int64
	if err := a.db.Model(&models.UploadFinalization{}).Where("user_id = ? AND upload_id = ? AND status <> ?", userId, params.ID, "completed").
		Count(&accepted).Error; err != nil {
		return &api.ErrorStatusCode{StatusCode: 500, Response: api.Error{Message: err.Error(), Code: 500}}
	}
	if accepted > 0 {
		return nil
	}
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
	checked, err := a.checkedUploadParts(ctx, parts)
	if err != nil {
		return nil, &apiError{err: err}
	}
	parts = checked
	for _, stage := range stages {
		if slices.ContainsFunc(parts, func(p models.Upload) bool { return p.PartNo == stage.PartNo }) {
			continue
		}
		channel := stage.ChannelId
		if channel == 0 && a.channelManager != nil {
			// Rows written by an earlier version. Best effort: a client must
			// still be able to see what the server holds.
			if current, err := a.resolveUploadChannel(ctx, userId); err == nil {
				channel = current
			}
		}
		parts = append(parts, models.Upload{
			UploadId: stage.UploadId, UserId: stage.UserId, Name: stage.Name,
			PartNo: stage.PartNo, PartId: stagedPartID(stage.PartNo), ChannelId: channel,
			Size: stage.Size, BlockHashes: stage.BlockHashes,
		})
	}
	// Parts of an already committed upload are deliberately not listed: a client
	// would skip them, and nothing here can tell that its content is unchanged.
	// Re-sent parts are matched by content as they arrive.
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
	if !isUploadStageMaterialization(ctx) {
		key := sessionKey(userId, params.ID)
		if a.commits.busy(key) {
			return nil, &apiError{err: errCommitRunning, code: 503}
		}
		unlock := a.commits.locks.acquire(key, true)
		defer unlock()
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	activityID := ""
	if a.activity != nil && userId != 0 {
		activityID = a.activity.Start(activity.Operation{
			UserID: userId, Kind: "upload-part", Source: string(classifyActivitySource(auth.RequestUserAgent(ctx), false)),
			Phase: "receiving-part", UploadID: params.ID, FileName: params.FileName,
			PartNo: params.PartNo, BytesTotal: params.ContentLength, UserAgent: auth.RequestUserAgent(ctx),
			Quiet: isUploadStageMaterialization(ctx),
		})
		ctx = activity.WithOperation(ctx, a.activity, activityID)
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

	// Unencrypted parts are staged until the whole file has been checked for a
	// duplicate; FilesCreate and FilesUpdate send them on to Telegram.
	if !isUploadStageMaterialization(ctx) && !params.Encrypted.Value && params.ContentLength > 0 {
		return a.stageUploadPart(ctx, userId, req, params, activityID)
	}

	channelId := params.ChannelId.Value
	if channelId == 0 {
		var err error
		if channelId, err = a.resolveUploadChannel(ctx, userId); err != nil {
			return nil, &apiError{err: err}
		}
	}

	candidates, err := a.telegramClientCandidates(ctx, userId, tgc.BotOpUpload)
	if err != nil {
		return nil, &apiError{err: err}
	}
	var out api.UploadPart
	body := &countingReader{reader: req.Content.Data}
	err = a.runTelegramWithAuthFallback(ctx, candidates, func(ctx context.Context, candidate telegramClientCandidate) (failed error) {
		defer func() {
			if failed != nil && body.read.Load() > 0 {
				failed = inputConsumed{failed}
			}
		}()
		logger.Debug("upload.started", zap.String("bot", candidate.botID), zap.Int("bot_no", candidate.index), zap.Int64("size", params.ContentLength))
		uploadPool := pool.NewPool(candidate.client, int64(a.cnf.TG.PoolSize), a.newMiddlewares(ctx, a.cnf.TG.Uploads.MaxRetries)...)
		defer uploadPool.Close()

		var blockHasher *hash.BlockHasher
		var reader io.Reader = body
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
			telegramInfo := a.telegramActivity(ctx, userId, &channelId, candidate.botID, "upload")
			a.activity.Update(activityID, func(op *activity.Operation) {
				op.Phase = "telegram-upload"
				op.BytesDone = 0
				op.BytesTotal = fileSize
				op.Telegram = telegramInfo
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
		if !ok || doc.Size != fileSize {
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
		// The message is sent: record it even if the request is going away,
		// replacing whatever an earlier attempt left for this part.
		unlock := a.commits.locks.lock(fmt.Sprintf("part|%s|%d", sessionKey(userId, params.ID), params.PartNo))
		defer unlock()
		if err := a.retirePart(context.WithoutCancel(ctx), userId, params.ID, params.PartNo); err != nil {
			return err
		}
		if err := a.db.WithContext(context.WithoutCancel(ctx)).Create(partUpload).Error; err != nil {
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

type countingReader struct {
	reader io.Reader
	read   atomic.Int64
}

func (r *countingReader) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	r.read.Add(int64(n))
	return n, err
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

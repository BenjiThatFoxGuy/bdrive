package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/tgdrive/teldrive/internal/activity"
	"github.com/tgdrive/teldrive/internal/api"
	"github.com/tgdrive/teldrive/internal/auth"
	"github.com/tgdrive/teldrive/internal/cache"
	"github.com/tgdrive/teldrive/internal/filecache"
	"github.com/tgdrive/teldrive/internal/logging"
	"github.com/tgdrive/teldrive/internal/tgstorage"
	"github.com/tgdrive/teldrive/pkg/models"
	"go.uber.org/zap"
)

const activityPollInterval = time.Second

func (a *apiService) ActivitySnapshot(ctx context.Context) (*api.ActivitySnapshot, error) {
	userID := auth.GetUser(ctx)
	if userID == 0 {
		return nil, &apiError{err: errors.New("unauthenticated"), code: 401}
	}

	operations := []api.ActivityOperation{}
	if a.activity != nil {
		for _, op := range a.activity.Snapshot(userID) {
			operations = append(operations, toAPIActivityOperation(op))
		}
	}
	recent := []api.ActivityOperation{}
	for _, op := range a.activity.Recent(userID) {
		recent = append(recent, toAPIActivityOperation(op))
	}
	return &api.ActivitySnapshot{
		Operations:  operations,
		Recent:      recent,
		Pending:     a.pendingUploads(ctx, userID),
		Connections: a.activityConnections(ctx, userID),
		Cache: api.ActivityCacheStats{
			Read:          cacheUsage(a.fileCache),
			UploadStaging: cacheUsage(a.uploadStagingCache),
		},
	}, nil
}

func (a *apiService) ActivityStream(ctx context.Context) (*api.ActivityStreamOKHeaders, error) {
	if auth.GetUser(ctx) == 0 {
		return nil, &apiError{err: errors.New("unauthenticated"), code: 401}
	}

	reader, writer := io.Pipe()
	go func() {
		defer writer.Close()
		ticker := time.NewTicker(activityPollInterval)
		defer ticker.Stop()
		for {
			snapshot, err := a.ActivitySnapshot(ctx)
			if err != nil {
				_ = writer.CloseWithError(err)
				return
			}
			data, err := json.Marshal(snapshot)
			if err != nil {
				_ = writer.CloseWithError(err)
				return
			}
			if _, err := fmt.Fprintf(writer, "data: %s\n\n", data); err != nil {
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()

	return &api.ActivityStreamOKHeaders{
		CacheControl: api.ActivityStreamOKCacheControlNoCache,
		Connection:   api.ActivityStreamOKConnectionKeepAlive,
		Response:     api.ActivityStreamOK{Data: reader},
	}, nil
}

func (e *extendedService) ActivityStream(w http.ResponseWriter, r *http.Request) {
	cookie, err := r.Cookie(authCookieName)
	if err != nil {
		http.Error(w, "missing token or authash", http.StatusUnauthorized)
		return
	}
	claims, err := auth.VerifyUser(r.Context(), e.api.db, e.api.cache, e.api.cnf.JWT.Secret, cookie.Value)
	if err != nil {
		http.Error(w, "invalid token", http.StatusUnauthorized)
		return
	}
	ctx := auth.WithClaims(r.Context(), claims)
	serveActivityStream(w, ctx, func() (*api.ActivitySnapshot, error) {
		return e.api.ActivitySnapshot(ctx)
	})
}

func serveActivityStream(w http.ResponseWriter, ctx context.Context, snapshot func() (*api.ActivitySnapshot, error)) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "Streaming not supported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	writeSnapshot := func() error {
		value, err := snapshot()
		if err != nil {
			return err
		}
		data, err := json.Marshal(value)
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(w, "data: %s\n\n", data); err != nil {
			return err
		}
		flusher.Flush()
		return nil
	}
	if err := writeSnapshot(); err != nil {
		return
	}

	ticker := time.NewTicker(activityPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := writeSnapshot(); err != nil {
				return
			}
		}
	}
}

func toAPIActivityOperation(op activity.Operation) api.ActivityOperation {
	result := api.ActivityOperation{
		ID:        op.ID,
		Kind:      api.ActivityKind(op.Kind),
		Source:    api.ActivitySource(op.Source),
		Phase:     op.Phase,
		StartedAt: op.StartedAt,
		BytesDone: op.BytesDone,
	}
	if op.FileID != "" {
		result.FileId = api.NewOptString(op.FileID)
	}
	if op.FileName != "" {
		result.FileName = api.NewOptString(op.FileName)
	}
	if op.FileSize > 0 {
		result.FileSize = api.NewOptInt64(op.FileSize)
	}
	if op.UploadID != "" {
		result.UploadId = api.NewOptString(op.UploadID)
	}
	if op.PartNo > 0 {
		result.PartNo = api.NewOptInt32(int32(op.PartNo))
	}
	if op.ObservedParts > 0 {
		result.ObservedParts = api.NewOptInt32(int32(op.ObservedParts))
	}
	if op.TotalParts > 0 {
		result.TotalParts = api.NewOptInt32(int32(op.TotalParts))
	}
	if op.BytesTotal > 0 {
		result.BytesTotal = api.NewOptInt64(op.BytesTotal)
	}
	if op.UserAgent != "" {
		result.UserAgent = api.NewOptString(op.UserAgent)
	}
	if op.Telegram != nil {
		telegram := api.ActivityTelegram{Direction: api.ActivityTelegramDirection(op.Telegram.Direction)}
		if op.Telegram.BotID != "" {
			telegram.BotId = api.NewOptString(op.Telegram.BotID)
		}
		if op.Telegram.BotUsername != "" {
			telegram.BotUsername = api.NewOptString(op.Telegram.BotUsername)
		}
		if op.Telegram.ChannelID != 0 {
			telegram.ChannelId = api.NewOptInt64(op.Telegram.ChannelID)
		}
		if op.Telegram.ChannelName != "" {
			telegram.ChannelName = api.NewOptString(op.Telegram.ChannelName)
		}
		result.Telegram = api.NewOptActivityTelegram(telegram)
	}
	if op.CacheAction != "" {
		cache := api.ActivityCache{
			Cache:  api.ActivityCacheCache(op.CacheName),
			Action: api.ActivityCacheAction(op.CacheAction),
		}
		if op.CacheTier != "" {
			cache.Tier = api.NewOptActivityCacheTier(api.ActivityCacheTier(op.CacheTier))
		}
		result.Cache = api.NewOptActivityCache(cache)
	}
	if op.FfmpegProgress != nil {
		result.FfmpegProgress = api.NewOptFloat32(*op.FfmpegProgress)
	}
	if op.Error != "" {
		result.Error = api.NewOptString(op.Error)
	}
	if op.PartsDone > 0 || op.Kind == "upload-commit" {
		result.PartsDone = api.NewOptInt32(int32(op.PartsDone))
	}
	if op.IdleSeconds > 0 {
		result.IdleSeconds = api.NewOptInt32(int32(op.IdleSeconds))
	}
	if op.BytesPerSecond > 0 {
		result.BytesPerSecond = api.NewOptInt64(op.BytesPerSecond)
	}
	if op.Detail != "" {
		result.Detail = api.NewOptString(op.Detail)
	}
	if !op.FinishedAt.IsZero() {
		result.FinishedAt = api.NewOptDateTime(op.FinishedAt)
	}
	return result
}

// pendingUploads lists parts the server holds that no file uses yet.
func (a *apiService) pendingUploads(ctx context.Context, userID int64) []api.ActivityPendingUpload {
	result := []api.ActivityPendingUpload{}
	if a.db == nil {
		return result
	}
	var rows []struct {
		UploadID string
		Name     string
		Parts    int32
		Bytes    int64
		Idle     int32
	}
	err := a.db.WithContext(ctx).Raw(`
		SELECT upload_id, MIN(name) AS name, COUNT(DISTINCT part_no) AS parts, SUM(size) AS bytes,
		       GREATEST(EXTRACT(EPOCH FROM (timezone('utc', now()) - MAX(created_at))), 0)::int AS idle
		FROM (
			-- A sent part stays staged until the file is saved: count it once.
			SELECT DISTINCT ON (upload_id, part_no) upload_id, part_no, name, size, created_at FROM (
				SELECT upload_id, part_no, name, size, created_at FROM teldrive.upload_staging WHERE user_id = @user
				UNION ALL
				SELECT upload_id, part_no, name, size, created_at FROM teldrive.uploads
				WHERE user_id = @user AND upload_id NOT LIKE 'orphan:%' AND upload_id NOT LIKE 'transform:%'
			) every ORDER BY upload_id, part_no, created_at DESC
		) held
		GROUP BY upload_id ORDER BY idle LIMIT 20`, map[string]any{"user": userID}).Scan(&rows).Error
	if err != nil {
		logging.FromContext(ctx).Warn("activity.pending_failed", zap.Error(err))
		return result
	}
	for _, row := range rows {
		if a.commits.busy(sessionKey(userID, row.UploadID)) {
			continue
		}
		result = append(result, api.ActivityPendingUpload{
			UploadId: row.UploadID, FileName: row.Name, Parts: row.Parts, Bytes: row.Bytes, IdleSeconds: row.Idle,
		})
	}
	return result
}

func (a *apiService) activityConnections(ctx context.Context, userID int64) []api.ActivityConnection {
	result := []api.ActivityConnection{}
	for _, status := range a.clientPool.Status(userID) {
		connection := api.ActivityConnection{
			State: api.ActivityConnectionState(status.State),
			InUse: int32(max(status.InUse, 0)), IdleSeconds: int32(status.IdleSeconds),
		}
		if status.BotID != "" {
			connection.BotId = api.NewOptString(status.BotID)
			if name := a.botName(ctx, userID, status.BotID); name != "" {
				connection.BotUsername = api.NewOptString(name)
			}
		}
		if status.Error != "" {
			connection.Error = api.NewOptString(activity.SafeError(status.Error))
		}
		result = append(result, connection)
	}
	return result
}

func (a *apiService) botName(ctx context.Context, userID int64, botID string) string {
	id, err := strconv.ParseInt(botID, 10, 64)
	if err != nil || a.db == nil {
		return ""
	}
	if name, ok := a.botNames.Load(id); ok {
		return name.(string)
	}
	name := knownBotUsername(ctx, tgstorage.NewPeerStorage(a.db, cache.KeyPeer(userID)), id)
	if name != "" {
		a.botNames.Store(id, name)
	}
	return name
}

func cacheUsage(cache *filecache.Cache) api.ActivityCacheUsage {
	if cache == nil {
		return api.ActivityCacheUsage{}
	}
	stats := cache.Stats()
	return api.ActivityCacheUsage{
		Memory: toAPICacheTierStats(stats.Memory),
		Disk:   toAPICacheTierStats(stats.Disk),
	}
}

func toAPICacheTierStats(stats filecache.TierStats) api.ActivityCacheTierStats {
	return api.ActivityCacheTierStats{
		Bytes:         stats.Bytes,
		MaxBytes:      stats.MaxBytes,
		ReservedBytes: stats.ReservedBytes,
		Entries:       int32(stats.Entries),
		OverBudget:    stats.OverBudget,
	}
}

func classifyActivitySource(userAgent string, fileShare bool) api.ActivitySource {
	if fileShare {
		return api.ActivitySourceFileShare
	}
	ua := strings.ToLower(strings.TrimSpace(userAgent))
	switch {
	case ua == "":
		return api.ActivitySourceUnknown
	case strings.Contains(ua, "rclone"):
		return api.ActivitySourceRclone
	case strings.Contains(ua, "mozilla/"):
		return api.ActivitySourceWeb
	default:
		return api.ActivitySourceAPI
	}
}

type activityProgressReader struct {
	reader  io.Reader
	tracker *activity.Tracker
	id      string
}

func withActivityProgress(reader io.Reader, tracker *activity.Tracker, id string) io.Reader {
	if reader == nil || tracker == nil || id == "" {
		return reader
	}
	return &activityProgressReader{reader: reader, tracker: tracker, id: id}
}

func (r *activityProgressReader) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	if n > 0 {
		r.tracker.Update(r.id, func(op *activity.Operation) {
			op.BytesDone += int64(n)
		})
	}
	return n, err
}

type activityResponseWriter struct {
	http.ResponseWriter
	tracker *activity.Tracker
	id      string
}

func (w *activityResponseWriter) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	if n > 0 {
		w.tracker.Update(w.id, func(op *activity.Operation) {
			op.BytesDone += int64(n)
		})
	}
	return n, err
}

func (w *activityResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

type fileShareActivityContextKey struct{}

func withFileShareActivity(ctx context.Context) context.Context {
	return context.WithValue(ctx, fileShareActivityContextKey{}, true)
}

func isFileShareActivity(ctx context.Context) bool {
	shared, _ := ctx.Value(fileShareActivityContextKey{}).(bool)
	return shared
}

func (a *apiService) telegramActivity(ctx context.Context, userID int64, channelID *int64, botID, direction string) *activity.Telegram {
	info := &activity.Telegram{Direction: direction, BotID: botID}
	if a == nil || a.db == nil {
		return info
	}
	if parsed, err := strconv.ParseInt(botID, 10, 64); err == nil && parsed != 0 {
		info.BotUsername = knownBotUsername(ctx, tgstorage.NewPeerStorage(a.db, cache.KeyPeer(userID)), parsed)
	}
	if channelID != nil && *channelID != 0 {
		info.ChannelID = *channelID
		var channel models.Channel
		if err := a.db.WithContext(ctx).Where("channel_id = ? AND user_id = ?", *channelID, userID).First(&channel).Error; err == nil {
			info.ChannelName = channel.ChannelName
		}
	}
	return info
}

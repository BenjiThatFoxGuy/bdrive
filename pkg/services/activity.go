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
	"github.com/tgdrive/teldrive/internal/tgstorage"
	"github.com/tgdrive/teldrive/pkg/models"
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
	return &api.ActivitySnapshot{
		Operations: operations,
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
	return result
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

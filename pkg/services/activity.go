package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/tgdrive/teldrive/internal/activity"
	"github.com/tgdrive/teldrive/internal/api"
	"github.com/tgdrive/teldrive/internal/auth"
	"github.com/tgdrive/teldrive/internal/filecache"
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

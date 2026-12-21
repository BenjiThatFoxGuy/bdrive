package services

import (
	"context"
	"encoding/json"
	"io"
	"net/http"

	"github.com/tgdrive/teldrive/internal/activity"
	"github.com/tgdrive/teldrive/internal/auth"
	"github.com/tgdrive/teldrive/internal/logging"
	"github.com/tgdrive/teldrive/internal/reader"
	"github.com/tgdrive/teldrive/internal/tgc"
	"github.com/tgdrive/teldrive/pkg/models"
	"go.uber.org/zap"
)

type preloadRequest struct {
	FileIDs  []string `json:"fileIds"`
	FolderID string   `json:"folderId,omitempty"`
}

type preloadResponse struct {
	Queued int `json:"queued"`
}

func (a *apiService) HandlePreloadToCache(w http.ResponseWriter, r *http.Request) {
	ctx, err := auth.FromRequest(r.Context(), a.db, a.cache, a.cnf.JWT.Secret, r)
	if err != nil || auth.GetUser(ctx) == 0 {
		http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
		return
	}
	userId := auth.GetUser(ctx)

	if a.fileCache == nil || !a.fileCache.Enabled() {
		http.Error(w, `{"error":"file cache is not enabled"}`, http.StatusServiceUnavailable)
		return
	}

	var req preloadRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":"invalid request body"}`, http.StatusBadRequest)
		return
	}

	// If a folder ID is given, resolve its children.
	if req.FolderID != "" {
		var children []models.File
		if err := a.db.WithContext(ctx).
			Where("parent_id = ? AND user_id = ? AND type = ? AND status = 'active'", req.FolderID, userId, "file").
			Select("id").Find(&children).Error; err == nil {
			for _, child := range children {
				req.FileIDs = append(req.FileIDs, child.ID)
			}
		}
	}

	if len(req.FileIDs) == 0 {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(preloadResponse{Queued: 0})
		return
	}

	// Deduplicate and filter to files this user owns that aren't already cached.
	seen := make(map[string]bool, len(req.FileIDs))
	var toPreload []models.File
	for _, id := range req.FileIDs {
		if seen[id] {
			continue
		}
		seen[id] = true
		if a.fileCache.Has(id) {
			continue
		}
		var file models.File
		if err := a.db.WithContext(ctx).Where("id = ? AND user_id = ? AND status = 'active'", id, userId).First(&file).Error; err != nil {
			continue
		}
		if file.Type == "folder" || file.Size == nil || *file.Size <= 0 {
			continue
		}
		if err := file.ValidateStream(); err != nil {
			continue
		}
		toPreload = append(toPreload, file)
	}

	queued := len(toPreload)
	if queued == 0 {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(preloadResponse{Queued: 0})
		return
	}

	// Detach from the request context so the work continues after the response.
	bgCtx := context.Background()
	bgCtx = logging.WithContext(bgCtx, logging.Component("PRELOAD"))
	logger := logging.FromContext(bgCtx)

	go func() {
		for _, file := range toPreload {
			if a.fileCache.Has(file.ID) {
				continue
			}
			a.preloadOneFile(bgCtx, logger, userId, file)
		}
	}()

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(preloadResponse{Queued: queued})
}

func (a *apiService) preloadOneFile(ctx context.Context, logger *zap.Logger, userId int64, file models.File) {
	// Register with the activity tracker so the preload is visible.
	var activityID string
	if a.activity != nil {
		activityID = a.activity.Start(activity.Operation{
			UserID:      userId,
			Kind:        "preload",
			Phase:       "resolving-client",
			FileID:      file.ID,
			FileName:    file.Name,
			BytesTotal:  *file.Size,
			Source:      "web",
			CacheName:   "read",
			CacheAction: "write",
		})
		defer func() {
			if activityID != "" {
				a.activity.Finish(activityID)
			}
		}()
	}

	logger.Info("preload.start", zap.String("file_id", file.ID), zap.String("name", file.Name), zap.Int64("size", *file.Size))

	middlewares := tgc.NewMiddleware(&a.cnf.TG, tgc.WithRetry(2), tgc.WithRateLimit(), tgc.WithFloodWait())
	candidates, err := a.telegramClientCandidates(ctx, userId, tgc.BotOpStream, middlewares...)
	if err != nil {
		logger.Error("preload.client_failed", zap.String("file_id", file.ID), zap.Error(err))
		if a.activity != nil && activityID != "" {
			a.activity.Fail(activityID, err)
		}
		return
	}
	if len(candidates) == 0 {
		logger.Error("preload.no_candidates", zap.String("file_id", file.ID))
		return
	}

	candidate := candidates[0]
	if a.activity != nil && activityID != "" {
		a.activity.Update(activityID, func(op *activity.Operation) {
			op.Phase = "telegram-download"
		})
	}

	run := func(ctx context.Context) error {
		parts, err := getParts(ctx, candidate.client, a.cache, &file)
		if err != nil {
			return err
		}
		lr, err := reader.NewReader(ctx, candidate.client.API(), a.cache, &file, parts, 0, *file.Size-1, &a.cnf.TG, candidate.botID)
		if err != nil {
			return err
		}
		defer lr.Close()

		cacheWriter, err := a.fileCache.Store(file.ID, *file.Size)
		if err != nil {
			_, _ = io.Copy(io.Discard, lr)
			return nil
		}

		// Wrap the reader so activity BytesDone updates live.
		var src io.Reader = lr
		if a.activity != nil && activityID != "" {
			src = withActivityProgress(lr, a.activity, activityID)
		}

		if _, err := io.Copy(cacheWriter, src); err != nil {
			_ = cacheWriter.Close()
			return err
		}
		if err := cacheWriter.Close(); err != nil {
			return err
		}
		logger.Info("preload.done", zap.String("file_id", file.ID), zap.String("name", file.Name))
		if a.activity != nil && activityID != "" {
			a.activity.Update(activityID, func(op *activity.Operation) {
				op.Phase = "cached"
			})
		}
		return nil
	}

	if err := runWithCandidate(ctx, candidate, run); err != nil {
		logger.Error("preload.failed", zap.String("file_id", file.ID), zap.Error(err))
		if a.activity != nil && activityID != "" {
			a.activity.Fail(activityID, err)
		}
	}
}

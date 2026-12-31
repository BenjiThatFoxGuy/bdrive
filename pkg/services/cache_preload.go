package services

import (
	"context"
	"encoding/json"
	"fmt"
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

	// Detach from the request context so work survives the response, while keeping
	// one independently cancellable activity for every file in this batch.
	bgCtx := logging.WithContext(context.Background(), logging.Component("PRELOAD"))
	logger := logging.FromContext(bgCtx)
	type queuedPreload struct {
		file       models.File
		ctx        context.Context
		cancel     context.CancelFunc
		activityID string
	}
	queuedFiles := make([]queuedPreload, 0, len(toPreload))
	for _, file := range toPreload {
		fileCtx, cancel := context.WithCancel(bgCtx)
		var activityID string
		if a.activity != nil {
			activityID = a.activity.StartCancelable(activity.Operation{
				UserID: userId, Kind: "download", Phase: "preload-queued", FileID: file.ID,
				FileName: file.Name, BytesTotal: *file.Size, Source: "web",
				CacheName: "read", CacheAction: "write",
			}, cancel)
		}
		queuedFiles = append(queuedFiles, queuedPreload{file: file, ctx: fileCtx, cancel: cancel, activityID: activityID})
	}

	go func() {
		for _, queued := range queuedFiles {
			if queued.ctx.Err() == nil && !a.fileCache.Has(queued.file.ID) {
				a.preloadOneFile(queued.ctx, logger, userId, queued.file, queued.activityID)
			} else if queued.activityID != "" {
				a.activity.Finish(queued.activityID)
			}
			queued.cancel()
		}
	}()

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(preloadResponse{Queued: queued})
}

func (a *apiService) HandleCancelPreload(w http.ResponseWriter, r *http.Request, id string) {
	ctx, err := auth.FromRequest(r.Context(), a.db, a.cache, a.cnf.JWT.Secret, r)
	if err != nil || auth.GetUser(ctx) == 0 {
		http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
		return
	}
	if a.activity == nil || !a.activity.Cancel(id, auth.GetUser(ctx)) {
		http.Error(w, `{"error":"preload is not active or not owned by this user"}`, http.StatusNotFound)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *apiService) preloadOneFile(ctx context.Context, logger *zap.Logger, userId int64, file models.File, activityID string) {
	defer func() {
		if activityID != "" {
			if ctx.Err() != nil {
				a.activity.Update(activityID, func(op *activity.Operation) { op.Detail = "cancelled" })
			}
			a.activity.Finish(activityID)
		}
	}()

	logger.Info("preload.start", zap.String("file_id", file.ID), zap.String("name", file.Name), zap.Int64("size", *file.Size))

	candidates, err := a.telegramClientCandidates(ctx, userId, tgc.BotOpStream)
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
			op.Phase = "preload-telegram-download"
		})
	}

	run := func(ctx context.Context) error {
		parts, err := getParts(ctx, candidate.client, a.cache, &file)
		if err != nil {
			return err
		}
		cacheWriter, err := a.fileCache.Store(file.ID, *file.Size)
		if err != nil {
			return fmt.Errorf("file does not fit in the cache: %w", err)
		}
		lr, err := reader.NewReader(ctx, candidate.client.API(), a.cache, &file, parts, 0, *file.Size-1, &a.cnf.TG, candidate.botID)
		if err != nil {
			_ = cacheWriter.Close()
			return err
		}
		defer lr.Close()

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
				op.Phase = "preload-cached"
			})
		}
		return nil
	}

	if err := a.runWithCandidate(ctx, candidate, run); err != nil {
		logger.Error("preload.failed", zap.String("file_id", file.ID), zap.Error(err))
		if a.activity != nil && activityID != "" {
			a.activity.Fail(activityID, err)
		}
	}
}

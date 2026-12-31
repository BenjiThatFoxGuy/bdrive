package services

import (
	"context"
	"errors"

	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/tgdrive/teldrive/internal/api"
	"github.com/tgdrive/teldrive/internal/auth"
	"github.com/tgdrive/teldrive/internal/crypt"
	"github.com/tgdrive/teldrive/internal/logging"
	"github.com/tgdrive/teldrive/pkg/models"
	"go.uber.org/zap"
)

// UploadRecoveryRouter returns a chi router for the upload recovery API.
func (a *apiService) UploadRecoveryRouter() http.Handler {
	r := chi.NewRouter()
	r.Get("/stuck", a.handleStuckUploads)
	r.Get("/{uploadId}/download", a.handleDownloadStaged)
	r.Post("/{uploadId}/retry", a.handleRetryUpload)
	r.Post("/{uploadId}/abandon", a.handleAbandonUpload)
	return r
}

// --- GET /api/uploads/stuck ---

type stuckSession struct {
	UploadId      string     `json:"uploadId"`
	UserId        int64      `json:"userId"`
	FileId        string     `json:"fileId,omitempty"`
	Status        string     `json:"status"`
	Attempts      int        `json:"attempts"`
	LastError     string     `json:"lastError,omitempty"`
	PartsCount    int        `json:"partsCount"`
	TotalSize     int64      `json:"totalSize"`
	CreatedAt     time.Time  `json:"createdAt"`
	NextAttemptAt *time.Time `json:"nextAttemptAt,omitempty"`
}

type stagingSummary struct {
	TotalBytes    int64 `json:"totalBytes"`
	TotalSessions int   `json:"totalSessions"`
}

type stuckResponse struct {
	Sessions []stuckSession `json:"sessions"`
	Staging  stagingSummary `json:"staging"`
}

func (a *apiService) handleStuckUploads(w http.ResponseWriter, r *http.Request) {
	ctx, err := auth.FromRequest(r.Context(), a.db, a.cache, a.cnf.JWT.Secret, r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusUnauthorized)
		return
	}
	userId := auth.GetUser(ctx)

	sessions := []stuckSession{}

	// 1. Active finalizations (not completed, not abandoned).
	type finRow struct {
		UploadId      string
		FileId        string
		Status        string
		Attempts      int
		LastError     string
		NextAttemptAt time.Time
		CreatedAt     time.Time
		PartsCount    int64
		TotalSize     int64
	}
	var finRows []finRow
	a.db.WithContext(ctx).Raw(`
		SELECT f.upload_id, f.file_id, f.status, f.attempts, f.last_error,
		       f.next_attempt_at, f.created_at,
		       COUNT(s.part_no) AS parts_count,
		       COALESCE(SUM(s.size), 0) AS total_size
		FROM teldrive.upload_finalizations f
		LEFT JOIN teldrive.upload_staging s ON s.user_id = f.user_id AND s.upload_id = f.upload_id
		WHERE f.user_id = ? AND f.status NOT IN ('completed', 'abandoned')
		GROUP BY f.upload_id, f.file_id, f.status, f.attempts, f.last_error, f.next_attempt_at, f.created_at
	`, userId).Scan(&finRows)

	for _, row := range finRows {
		s := stuckSession{
			UploadId:   row.UploadId,
			UserId:     userId,
			FileId:     row.FileId,
			Status:     row.Status,
			Attempts:   row.Attempts,
			LastError:  row.LastError,
			PartsCount: int(row.PartsCount),
			TotalSize:  row.TotalSize,
			CreatedAt:  row.CreatedAt,
		}
		if !row.NextAttemptAt.IsZero() {
			t := row.NextAttemptAt
			s.NextAttemptAt = &t
		}
		sessions = append(sessions, s)
	}

	// 2. Orphan sessions: uploads with part_id=0 that have staging rows but NO finalization row.
	type orphanRow struct {
		UploadId   string
		PartsCount int64
		TotalSize  int64
		CreatedAt  time.Time
	}
	var orphanRows []orphanRow
	a.db.WithContext(ctx).Raw(`
		SELECT s.upload_id, COUNT(s.part_no) AS parts_count,
		       COALESCE(SUM(s.size), 0) AS total_size,
		       MIN(s.created_at) AS created_at
		FROM teldrive.upload_staging s
		WHERE s.user_id = ?
		  AND NOT EXISTS (
		      SELECT 1 FROM teldrive.upload_finalizations f
		      WHERE f.user_id = s.user_id AND f.upload_id = s.upload_id
		  )
		GROUP BY s.upload_id
		HAVING MAX(s.created_at) < ?
	`, userId, time.Now().UTC().Add(-uploadQuietPeriod)).Scan(&orphanRows)

	for _, row := range orphanRows {
		if a.commits.busy(sessionKey(userId, row.UploadId)) {
			continue
		}
		sessions = append(sessions, stuckSession{
			UploadId:   row.UploadId,
			UserId:     userId,
			Status:     "orphan",
			PartsCount: int(row.PartsCount),
			TotalSize:  row.TotalSize,
			CreatedAt:  row.CreatedAt,
		})
	}

	writeJSON(w, http.StatusOK, stuckResponse{Sessions: sessions, Staging: stagingSummary{
		TotalSessions: len(sessions),
		TotalBytes: func() int64 {
			var total int64
			for _, session := range sessions {
				total += session.TotalSize
			}
			return total
		}(),
	}})
}

// --- GET /api/uploads/{uploadId}/download ---

func (a *apiService) handleDownloadStaged(w http.ResponseWriter, r *http.Request) {
	ctx, err := auth.FromRequest(r.Context(), a.db, a.cache, a.cnf.JWT.Secret, r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusUnauthorized)
		return
	}
	userId := auth.GetUser(ctx)
	uploadId := chi.URLParam(r, "uploadId")

	// Check if already materialized.
	var fin models.UploadFinalization
	finErr := a.db.WithContext(ctx).Where("user_id = ? AND upload_id = ?", userId, uploadId).First(&fin).Error
	if finErr == nil && fin.Status == "completed" {
		http.Error(w, "upload already materialized", http.StatusConflict)
		return
	}

	// Load staging rows.
	var stages []models.UploadStage
	if err := a.db.WithContext(ctx).
		Where("user_id = ? AND upload_id = ?", userId, uploadId).
		Order("part_no").
		Find(&stages).Error; err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if len(stages) == 0 {
		http.Error(w, "no staged parts found", http.StatusNotFound)
		return
	}

	// Compute total size.
	var totalSize int64
	for _, s := range stages {
		totalSize += s.Size
	}

	// Determine original name.
	name := stages[0].Name
	if name == "" {
		name = uploadId
	}

	// Parse Range header.
	start := int64(0)
	end := totalSize - 1
	statusCode := http.StatusOK

	if rangeHeader := r.Header.Get("Range"); rangeHeader != "" {
		s, e, ok := parseRange(rangeHeader, totalSize)
		if !ok {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", totalSize))
			http.Error(w, "invalid range", http.StatusRequestedRangeNotSatisfiable)
			return
		}
		start = s
		end = e
		statusCode = http.StatusPartialContent
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, totalSize))
	}

	reader, err := openStagedUploadRange(a.uploadStagingCache, stages, start, end)
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	defer reader.Close()

	// If encrypted, wrap in decrypt stream.
	var body io.Reader = reader
	contentLength := end - start + 1

	encrypted := false
	for _, s := range stages {
		if s.Encrypted {
			encrypted = true
			break
		}
	}
	if encrypted && a.cnf.TG.Uploads.EncryptionKey != "" {
		// For encrypted parts, each part has its own salt.
		// We need to decrypt - use the first part's salt for a simple case.
		salt := stages[0].Salt
		if salt != "" {
			cipher, cErr := crypt.NewCipher(a.cnf.TG.Uploads.EncryptionKey, salt)
			if cErr == nil {
				decrypted, dErr := cipher.DecryptData(reader)
				if dErr == nil {
					body = decrypted
					if ds, dsErr := crypt.DecryptedSize(contentLength); dsErr == nil {
						contentLength = ds
					}
				}
			}
		}
	}

	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", name))
	w.Header().Set("Content-Length", strconv.FormatInt(contentLength, 10))
	w.Header().Set("Content-Type", "application/octet-stream")
	w.WriteHeader(statusCode)
	io.Copy(w, body)
}

// --- POST /api/uploads/{uploadId}/retry ---

type retryResponse struct {
	UploadId string `json:"uploadId"`
	Status   string `json:"status"` // completed, or pending while the commit runs
	FileId   string `json:"fileId,omitempty"`
}

// A session with a part this recent may still belong to a live client.
const uploadQuietPeriod = time.Hour

func (a *apiService) sessionInUse(ctx context.Context, userID int64, uploadID string) (bool, error) {
	if a.commits.busy(sessionKey(userID, uploadID)) {
		return true, nil
	}
	var recent int64
	err := a.db.WithContext(ctx).Raw(`
		SELECT (SELECT COUNT(*) FROM teldrive.upload_staging WHERE user_id = @user AND upload_id = @upload AND created_at > @since)
		     + (SELECT COUNT(*) FROM teldrive.uploads WHERE user_id = @user AND upload_id = @upload AND created_at > @since)`,
		map[string]any{"user": userID, "upload": uploadID, "since": time.Now().UTC().Add(-uploadQuietPeriod)}).Scan(&recent).Error
	return recent > 0, err
}

// commitRecovered turns an abandoned session into a file through the normal
// create path. It never adopts an existing file that merely has the same name.
func (a *apiService) commitRecovered(ctx context.Context, userID int64, uploadID string) (*api.File, error) {
	session, err := a.loadUploadSession(ctx, userID, uploadID)
	if err != nil {
		return nil, err
	}
	if len(session.rows) == 0 {
		return nil, &apiError{err: errors.New("no staged parts found for this upload"), code: http.StatusNotFound}
	}
	size, err := session.plainSize()
	if err != nil {
		return nil, &apiError{err: err, code: http.StatusConflict}
	}
	short := uploadID
	if len(short) > 8 {
		short = short[:8]
	}
	request := &api.FileCreate{
		Name: "recovered-" + short + "-" + session.rows[0].Name, Type: api.FileCreateTypeFile,
		UploadId: api.NewOptString(uploadID), Size: api.NewOptInt64(size),
		MimeType: api.NewOptString("application/octet-stream"), Path: api.NewOptString("/"),
		Encrypted: api.NewOptBool(session.rows[0].Encrypted),
	}

	// An accepted-but-unfinished upload already has its row, with the real
	// name and folder. Finish that one.
	var placeholder models.File
	err = a.db.WithContext(ctx).Raw(`
		SELECT f.* FROM teldrive.files f
		JOIN teldrive.upload_finalizations u ON u.file_id = f.id
		WHERE u.user_id = ? AND u.upload_id = ? AND f.user_id = ? AND f.parts IS NULL AND f.status = 'active'
		LIMIT 1`, userID, uploadID, userID).Scan(&placeholder).Error
	if err != nil {
		return nil, err
	}
	if placeholder.ID != "" && placeholder.ParentId != nil {
		request.Name = placeholder.Name
		request.Path = api.OptString{}
		request.ParentId = api.NewOptString(*placeholder.ParentId)
	}

	file, err := a.FilesCreate(ctx, request)
	if err != nil {
		return nil, err
	}
	if placeholder.ID != "" && placeholder.ID != file.ID.Value {
		if err := a.db.WithContext(ctx).Where("id = ? AND user_id = ? AND parts IS NULL", placeholder.ID, userID).
			Delete(&models.File{}).Error; err != nil {
			return nil, err
		}
	}
	return file, nil
}

func (a *apiService) handleRetryUpload(w http.ResponseWriter, r *http.Request) {
	ctx, err := auth.FromRequest(r.Context(), a.db, a.cache, a.cnf.JWT.Secret, r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusUnauthorized)
		return
	}
	userId := auth.GetUser(ctx)
	uploadId := chi.URLParam(r, "uploadId")

	inUse, err := a.sessionInUse(ctx, userId, uploadId)
	if err != nil {
		http.Error(w, "could not inspect this upload", http.StatusInternalServerError)
		return
	}
	if inUse {
		http.Error(w, "this upload is still in progress", http.StatusConflict)
		return
	}

	file, err := a.commitRecovered(ctx, userId, uploadId)
	switch {
	case errors.Is(err, errCommitRunning):
		writeJSON(w, http.StatusOK, retryResponse{UploadId: uploadId, Status: "pending"})
	case err != nil:
		logging.Component("RECOVERY").Error("upload.retry_failed", zap.String("upload_id", uploadId), zap.Error(err))
		var apiErr *apiError
		if errors.As(err, &apiErr) && apiErr.code != 0 {
			http.Error(w, apiErr.Error(), apiErr.code)
			return
		}
		http.Error(w, "retry failed; the staged data is untouched and can still be downloaded", http.StatusInternalServerError)
	default:
		writeJSON(w, http.StatusOK, retryResponse{UploadId: uploadId, Status: "completed", FileId: file.ID.Value})
	}
}

// --- POST /api/uploads/{uploadId}/abandon ---

type abandonResponse struct {
	BytesFreed   int64 `json:"bytesFreed"`
	PartsRemoved int   `json:"partsRemoved"`
}

func (a *apiService) handleAbandonUpload(w http.ResponseWriter, r *http.Request) {
	ctx, err := auth.FromRequest(r.Context(), a.db, a.cache, a.cnf.JWT.Secret, r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusUnauthorized)
		return
	}
	userId := auth.GetUser(ctx)
	uploadId := chi.URLParam(r, "uploadId")
	logger := logging.Component("RECOVERY")

	inUse, err := a.sessionInUse(ctx, userId, uploadId)
	if err != nil {
		http.Error(w, "could not inspect this upload", http.StatusInternalServerError)
		return
	}
	if inUse {
		http.Error(w, "this upload is still in progress", http.StatusConflict)
		return
	}

	// Load staging rows.
	var stages []models.UploadStage
	if err := a.db.WithContext(ctx).
		Where("user_id = ? AND upload_id = ?", userId, uploadId).
		Find(&stages).Error; err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	var bytesFreed int64
	partsRemoved := len(stages)

	// Delete pinned cache entries.
	for _, stage := range stages {
		bytesFreed += stage.Size
		a.uploadStagingCache.DeletePinned(stage.StageKey)
	}

	// Set finalization status to abandoned if it exists.
	a.db.WithContext(ctx).Model(&models.UploadFinalization{}).
		Where("user_id = ? AND upload_id = ?", userId, uploadId).
		Updates(map[string]any{
			"status":     "abandoned",
			"updated_at": time.Now().UTC(),
		})

	// Delete staging + upload rows.
	a.db.WithContext(ctx).Where("user_id = ? AND upload_id = ?", userId, uploadId).Delete(&models.UploadStage{})
	// Parts already on Telegram go to the delayed cleanup, which skips any
	// message a file still uses.
	a.db.WithContext(ctx).Model(&models.Upload{}).Where("user_id = ? AND upload_id = ?", userId, uploadId).
		Update("upload_id", "orphan:"+uploadId)

	// Delete placeholder file if Parts IS NULL and UploadState IN (accepted, failed).
	var fin models.UploadFinalization
	if err := a.db.WithContext(ctx).Where("user_id = ? AND upload_id = ?", userId, uploadId).First(&fin).Error; err == nil {
		var file models.File
		if err := a.db.WithContext(ctx).Where("id = ? AND user_id = ?", fin.FileId, userId).First(&file).Error; err == nil {
			if file.Parts == nil && file.UploadState != nil && (*file.UploadState == "accepted" || *file.UploadState == "failed") {
				a.db.WithContext(ctx).Where("id = ? AND user_id = ?", fin.FileId, userId).Delete(&models.File{})
			}
		}
	}

	logger.Info("upload.abandoned",
		zap.String("upload_id", uploadId),
		zap.Int64("user_id", userId),
		zap.Int("parts_removed", partsRemoved),
		zap.Int64("bytes_freed", bytesFreed))

	writeJSON(w, http.StatusOK, abandonResponse{BytesFreed: bytesFreed, PartsRemoved: partsRemoved})
}

// --- Helpers ---

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.Encode(v)
}

// parseRange parses a simple "bytes=START-END" range header.
func parseRange(header string, totalSize int64) (int64, int64, bool) {
	if !strings.HasPrefix(header, "bytes=") {
		return 0, 0, false
	}
	spec := strings.TrimPrefix(header, "bytes=")
	parts := strings.SplitN(spec, "-", 2)
	if len(parts) != 2 {
		return 0, 0, false
	}

	var start, end int64

	if parts[0] == "" {
		// Suffix range: bytes=-N
		n, err := strconv.ParseInt(parts[1], 10, 64)
		if err != nil || n <= 0 {
			return 0, 0, false
		}
		start = totalSize - n
		if start < 0 {
			start = 0
		}
		end = totalSize - 1
	} else {
		s, err := strconv.ParseInt(parts[0], 10, 64)
		if err != nil || s < 0 || s >= totalSize {
			return 0, 0, false
		}
		start = s
		if parts[1] == "" {
			end = totalSize - 1
		} else {
			e, err := strconv.ParseInt(parts[1], 10, 64)
			if err != nil || e < start || e >= totalSize {
				return 0, 0, false
			}
			end = e
		}
	}

	return start, end, true
}

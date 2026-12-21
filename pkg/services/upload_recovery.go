package services

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/tgdrive/teldrive/internal/auth"
	"github.com/tgdrive/teldrive/internal/crypt"
	"github.com/tgdrive/teldrive/internal/logging"
	"github.com/tgdrive/teldrive/pkg/models"
	"go.uber.org/zap"
	"gorm.io/gorm"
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

	var sessions []stuckSession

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
	`, userId).Scan(&orphanRows)

	for _, row := range orphanRows {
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

func (a *apiService) handleRetryUpload(w http.ResponseWriter, r *http.Request) {
	ctx, err := auth.FromRequest(r.Context(), a.db, a.cache, a.cnf.JWT.Secret, r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusUnauthorized)
		return
	}
	userId := auth.GetUser(ctx)
	uploadId := chi.URLParam(r, "uploadId")

	var fin models.UploadFinalization
	finErr := a.db.WithContext(ctx).Where("user_id = ? AND upload_id = ?", userId, uploadId).First(&fin).Error

	if finErr == nil {
		// Row exists: reset for retry.
		now := time.Now().UTC()
		if err := a.db.WithContext(ctx).Model(&fin).Updates(map[string]any{
			"status":          "pending",
			"next_attempt_at": now,
			"last_error":      "",
			"updated_at":      now,
		}).Error; err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		fin.Status = "pending"
		fin.NextAttemptAt = now
		fin.LastError = ""
	} else if finErr == gorm.ErrRecordNotFound {
		// No finalization row: create one. Also create placeholder file if needed.
		var stages []models.UploadStage
		if err := a.db.WithContext(ctx).Where("user_id = ? AND upload_id = ?", userId, uploadId).Find(&stages).Error; err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if len(stages) == 0 {
			http.Error(w, "no staged parts found for this upload", http.StatusNotFound)
			return
		}

		// Compute total size from stages.
		var totalSize int64
		for _, s := range stages {
			totalSize += s.Size
		}

		// Check for an existing file for this upload.
		var existingFile models.File
		fileErr := a.db.WithContext(ctx).Where("user_id = ? AND name = ? AND type = 'file'", userId, stages[0].Name).
			First(&existingFile).Error

		fileId := ""
		now := time.Now().UTC()
		if fileErr == gorm.ErrRecordNotFound {
			// Create placeholder file.
			accepted := "accepted"
			placeholder := models.File{
				Name:        stages[0].Name,
				Type:        "file",
				MimeType:    "application/octet-stream",
				Size:        &totalSize,
				UserId:      userId,
				Status:      "active",
				UploadState: &accepted,
				CreatedAt:   &now,
				UpdatedAt:   &now,
			}
			if err := a.db.WithContext(ctx).Create(&placeholder).Error; err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			fileId = placeholder.ID
		} else if fileErr == nil {
			fileId = existingFile.ID
		} else {
			http.Error(w, fileErr.Error(), http.StatusInternalServerError)
			return
		}

		fin = models.UploadFinalization{
			UserId:        userId,
			UploadId:      uploadId,
			FileId:        fileId,
			Status:        "pending",
			NextAttemptAt: now,
		}
		if err := a.db.WithContext(ctx).Create(&fin).Error; err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	} else {
		http.Error(w, finErr.Error(), http.StatusInternalServerError)
		return
	}

	writeJSON(w, http.StatusOK, fin)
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
	a.db.WithContext(ctx).Where("user_id = ? AND upload_id = ?", userId, uploadId).Delete(&models.Upload{})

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

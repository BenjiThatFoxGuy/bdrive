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

	"bytes"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/tgdrive/teldrive/internal/api"
	"github.com/tgdrive/teldrive/internal/auth"
	"github.com/tgdrive/teldrive/internal/crypt"
	"github.com/tgdrive/teldrive/internal/hash"
	"github.com/tgdrive/teldrive/internal/logging"
	"github.com/tgdrive/teldrive/pkg/models"
	"github.com/tgdrive/teldrive/pkg/types"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

// UploadRecoveryRouter returns a chi router for the upload recovery API.
func (a *apiService) UploadRecoveryRouter() http.Handler {
	r := chi.NewRouter()
	r.Get("/stuck", a.handleStuckUploads)
	r.Get("/diagnostics", a.handleUploadDiagnostics)
	r.Get("/catalogue", a.handleCatalogue)
	r.Post("/catalogue", a.handleCatalogue)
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

	// Parts that exist only on Telegram would be missing from the download.
	var elsewhere int64
	if err := a.db.WithContext(ctx).Raw(`
		SELECT COUNT(*) FROM teldrive.uploads u
		WHERE u.user_id = ? AND u.upload_id = ? AND NOT EXISTS (
			SELECT 1 FROM teldrive.upload_staging s
			WHERE s.user_id = u.user_id AND s.upload_id = u.upload_id AND s.part_no = u.part_no)`,
		userId, uploadId).Scan(&elsewhere).Error; err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if elsewhere > 0 {
		http.Error(w, "some parts are no longer staged here; use Retry to rebuild the file", http.StatusConflict)
		return
	}

	// Compute total size.
	var totalSize int64
	for i, s := range stages {
		if s.PartNo != i+1 {
			http.Error(w, "missing staged part", 409)
			return
		}
		totalSize += s.Size
	}
	if finErr != nil && !errors.Is(finErr, gorm.ErrRecordNotFound) {
		http.Error(w, "cannot check expected size", 500)
		return
	}
	if finErr == nil {
		var original models.File
		if err := a.db.WithContext(ctx).Where("id=? AND user_id=?", fin.FileId, userId).First(&original).Error; err != nil || original.Size == nil || *original.Size != totalSize {
			http.Error(w, "staged size does not match the original", 409)
			return
		}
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

// ResumeAcceptedUploads finishes uploads that an earlier version accepted for
// background finalization. That worker is gone, and the client was told these
// files were safe.
func (a *apiService) ResumeAcceptedUploads(ctx context.Context) {
	var jobs []models.UploadFinalization
	if err := a.db.WithContext(ctx).Where("status IN ?", []string{"pending", "retrying", "finalizing"}).Order("created_at").Find(&jobs).Error; err != nil {
		logging.Component("RECOVERY").Warn("upload.resume_list_failed", zap.Error(err))
		return
	}
	for _, job := range jobs {
		if ctx.Err() != nil {
			return
		}
		claims := &types.JWTClaims{}
		claims.Subject = strconv.FormatInt(job.UserId, 10)
		logger := logging.Component("RECOVERY").With(zap.String("upload_id", job.UploadId), zap.String("file_id", job.FileId))
		switch _, err := a.commitRecovered(auth.WithClaims(ctx, claims), job.UserId, job.UploadId); {
		case errors.Is(err, errCommitRunning):
			logger.Info("upload.resume_running")
		case err != nil:
			logger.Warn("upload.resume_failed", zap.Error(err))
		default:
			logger.Info("upload.resumed")
		}
	}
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

type recoveryTarget struct {
	id   string
	size int64
}
type recoveryKey struct{}

func validPlaceholder(db *gorm.DB, user int64, upload string) *gorm.DB {
	return db.Model(&models.File{}).Where(`user_id = ? AND type='file' AND status='active' AND parts IS NULL
 AND upload_state IN ('accepted','failed','finalizing') AND NOT EXISTS
 (SELECT 1 FROM teldrive.file_metadata m WHERE m.file_id=files.id AND m.key='inline_content')
 AND EXISTS (SELECT 1 FROM teldrive.upload_finalizations j WHERE j.file_id=files.id AND j.user_id=files.user_id
 AND j.upload_id=? AND j.status NOT IN ('completed','abandoned'))`, user, upload)
}

// commitRecovered turns an abandoned session into a file through the normal
// create path. It never adopts an existing file that merely has the same name.
func (a *apiService) commitRecovered(ctx context.Context, userID int64, uploadID string) (*api.File, error) {
	return a.commits.run(ctx, sessionKey(userID, uploadID), "recover", a.commitWait(), func(ctx context.Context) (*api.File, error) {
		return a.recoverLocked(ctx, userID, uploadID)
	})
}

func (a *apiService) recoverLocked(ctx context.Context, userID int64, uploadID string) (*api.File, error) {
	session, err := a.loadUploadSession(ctx, userID, uploadID)
	if err != nil {
		return nil, err
	}
	if len(session.rows) == 0 {
		return nil, &apiError{err: errors.New("no staged parts found for this upload"), code: http.StatusNotFound}
	}
	var staged int64
	if err := a.db.WithContext(ctx).Model(&models.UploadStage{}).
		Where("user_id = ? AND upload_id = ?", userID, uploadID).Count(&staged).Error; err != nil {
		return nil, err
	}
	if int(staged) > len(session.stages) {
		return nil, &apiError{err: errors.New("some staged parts cannot be read right now; nothing was changed"), code: http.StatusConflict}
	}
	size, err := session.plainSize()
	if err != nil {
		return nil, &apiError{err: err, code: http.StatusConflict}
	}
	// Never assume a prefix is a complete legacy file. Re-read the actual
	// staged bytes before allowing a retry to consume them.
	var digest []byte
	for _, st := range session.stages {
		entry, ok := a.uploadStagingCache.OpenPinned(st.StageKey)
		if !ok {
			return nil, models.ErrInvalidFile
		}
		h := hash.NewBlockHasher()
		n, err := io.Copy(h, entry)
		_ = entry.Close()
		if err != nil || n != st.Size || len(st.BlockHashes) == 0 || !bytes.Equal(h.Sum(), st.BlockHashes) {
			return nil, &apiError{err: errors.New("staged bytes could not be verified"), code: 409}
		}
		digest = append(digest, st.BlockHashes...)
	}
	var job models.UploadFinalization
	db := a.db.WithContext(ctx)
	err = db.Where("user_id=? AND upload_id=?", userID, uploadID).First(&job).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		// No destination was ever accepted. Keep it separate and identify it
		// as a possible partial recovery, not a completed original.
		name := "recovered-partial-" + uuid.NewString() + "-" + session.rows[0].Name
		req := &api.FileCreate{Name: name, Type: api.FileCreateTypeFile, UploadId: api.NewOptString(uploadID), Size: api.NewOptInt64(size), MimeType: api.NewOptString("application/octet-stream"), Path: api.NewOptString("/"), Encrypted: api.NewOptBool(session.rows[0].Encrypted)}
		return a.trackCommit(context.WithValue(ctx, recoveryKey{}, recoveryTarget{}), userID, name, uploadID, size, func(ctx context.Context) (*api.File, error) { return a.filesCreate(ctx, req) })
	}
	if err != nil {
		return nil, err
	}
	var placeholder models.File
	if err := validPlaceholder(db, userID, uploadID).Where("id=?", job.FileId).First(&placeholder).Error; err != nil {
		return nil, &apiError{err: errors.New("original upload destination cannot be verified"), code: 409}
	}
	if placeholder.Size == nil || *placeholder.Size != size || size <= 0 || len(session.stages) != len(session.rows) || placeholder.IsEncrypted() {
		return nil, &apiError{err: errors.New("incomplete or incompatible staged upload"), code: 409}
	}
	if placeholder.Hash != nil && *placeholder.Hash != "" && *placeholder.Hash != hash.SumToHex(hash.ComputeTreeHash(digest)) {
		return nil, &apiError{err: errors.New("staged hash differs from the accepted file"), code: 409}
	}
	target := recoveryTarget{id: placeholder.ID, size: size}
	return a.trackCommit(context.WithValue(ctx, recoveryKey{}, target), userID, placeholder.Name, uploadID, size, func(ctx context.Context) (*api.File, error) {
		return a.filesUpdate(ctx, &api.FileUpdate{UploadId: api.NewOptString(uploadID), Size: api.NewOptInt64(size)}, api.FilesUpdateParams{ID: placeholder.ID})
	})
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
	// force is the deliberate "give up on this file": it stops a running
	// commit and ignores how recently a part arrived.
	force := r.URL.Query().Get("force") == "1"
	if !force && a.commits.busy(sessionKey(userId, uploadId)) {
		http.Error(w, "this upload is still in progress", 409)
		return
	}
	if force {
		defer a.commits.discard(sessionKey(userId, uploadId))()
	}
	unlock := a.commits.locks.lock(sessionKey(userId, uploadId))
	defer unlock()

	inUse, err := a.sessionInUse(ctx, userId, uploadId)
	if err != nil {
		http.Error(w, "could not inspect this upload", http.StatusInternalServerError)
		return
	}
	if inUse && !force {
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

	// A failed database change must never leave a live row without its bytes.
	err = a.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := deleteStages(tx, userId, uploadId, stages); err != nil {
			return err
		}
		if err := tx.Model(&models.Upload{}).Where("user_id=? AND upload_id=?", userId, uploadId).Update("upload_id", "orphan:"+uploadId).Error; err != nil {
			return err
		}
		if err := validPlaceholder(tx, userId, uploadId).Delete(&models.File{}).Error; err != nil {
			return err
		}
		return tx.Model(&models.UploadFinalization{}).Where("user_id=? AND upload_id=? AND status <> 'completed'", userId, uploadId).Updates(map[string]any{"status": "abandoned", "updated_at": time.Now().UTC()}).Error
	})
	if err != nil {
		logger.Error("upload.abandon_failed", zap.Error(err))
		http.Error(w, "could not abandon this upload", 500)
		return
	}
	for _, stage := range stages {
		bytesFreed += stage.Size
		a.uploadStagingCache.DeletePinned(stage.StageKey)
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

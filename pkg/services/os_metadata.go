package services

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/tgdrive/teldrive/internal/api"
	"github.com/tgdrive/teldrive/internal/cache"
	"github.com/tgdrive/teldrive/internal/category"
	"github.com/tgdrive/teldrive/internal/database"
	"github.com/tgdrive/teldrive/internal/events"
	"github.com/tgdrive/teldrive/internal/http_range"
	"github.com/tgdrive/teldrive/internal/logging"
	"github.com/tgdrive/teldrive/internal/md5"
	"github.com/tgdrive/teldrive/internal/osmeta"
	"github.com/tgdrive/teldrive/internal/utils"
	"github.com/tgdrive/teldrive/pkg/mapper"
	"github.com/tgdrive/teldrive/pkg/models"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

// maxInlineContentSize is the largest file we'll store inline in file_metadata.
const maxInlineContentSize int64 = 1 << 20

func derefString(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// isOSMetadataFile returns true when name matches a known OS-level metadata
// file that should be stored inline in the database instead of Telegram.
func isOSMetadataFile(name string) bool {
	lower := strings.ToLower(name)

	switch lower {
	case ".ds_store",
		"desktop.ini",
		"thumbs.db",
		"icon\r",
		".spotlight-v100",
		".trashes",
		".fseventsd",
		".temporaryitems",
		"__macosx",
		".apdisk",
		".documentrevisions-v100",
		"$recycle.bin",
		"system volume information",
		"ehthumbs.db",
		"ehthumbs_vista.db",
		".com.apple.timemachine.donotpresent":
		return true
	}

	base := filepath.Base(name)
	if strings.HasPrefix(base, "._") && len(base) > 2 {
		return true
	}

	if strings.HasSuffix(lower, ":zone.identifier") {
		return true
	}

	return false
}

// isAppleDoubleFile returns true for ._* sidecar files.
func isAppleDoubleFile(name string) bool {
	base := filepath.Base(name)
	return strings.HasPrefix(base, "._") && len(base) > 2
}

// appleDoubleTargetName returns the target file name for a ._ sidecar.
// e.g. "._photo.jpg" -> "photo.jpg"
func appleDoubleTargetName(name string) string {
	base := filepath.Base(name)
	return base[2:]
}

// parseAndStoreMetadata parses raw OS metadata content and upserts canonical
// metadata into file_metadata on the appropriate target (folder or file).
// It also stores the parsed content under inline_content for serving.
func parseAndStoreMetadata(tx *gorm.DB, fileID string, parentID *string, fileName string, userId int64, content []byte) error {
	lower := strings.ToLower(filepath.Base(fileName))

	switch {
	case lower == ".ds_store":
		// .DS_Store -> parse and store records on the FOLDER (parentID)
		records, err := osmeta.ParseDSStore(content)
		if err != nil {
			// Parse failed - store raw content anyway so reads still work
			return upsertMetadata(tx, fileID, models.MetaKeyInlineContent, content, nil)
		}
		jsonData, err := osmeta.MarshalDSStoreRecords(records)
		if err != nil {
			return upsertMetadata(tx, fileID, models.MetaKeyInlineContent, content, nil)
		}
		// Store parsed records on the folder (the parent of this .DS_Store file)
		targetID := fileID // fall back to self if no parent
		if parentID != nil && *parentID != "" {
			targetID = *parentID
		}
		if err := upsertMetadata(tx, targetID, osmeta.MetaKeyDSStore, jsonData, nil); err != nil {
			return err
		}
		// Also store inline content on the .DS_Store file row for direct serving
		return upsertMetadata(tx, fileID, models.MetaKeyInlineContent, content, nil)

	case lower == "desktop.ini":
		ini, err := osmeta.ParseDesktopINI(content)
		if err != nil {
			return upsertMetadata(tx, fileID, models.MetaKeyInlineContent, content, nil)
		}
		jsonData, err := osmeta.MarshalDesktopINI(ini)
		if err != nil {
			return upsertMetadata(tx, fileID, models.MetaKeyInlineContent, content, nil)
		}
		targetID := fileID
		if parentID != nil && *parentID != "" {
			targetID = *parentID
		}
		if err := upsertMetadata(tx, targetID, osmeta.MetaKeyDesktopINI, jsonData, nil); err != nil {
			return err
		}
		return upsertMetadata(tx, fileID, models.MetaKeyInlineContent, content, nil)

	case isAppleDoubleFile(fileName):
		ad, err := osmeta.ParseAppleDouble(content)
		if err != nil {
			return upsertMetadata(tx, fileID, models.MetaKeyInlineContent, content, nil)
		}
		jsonData, err := osmeta.MarshalAppleDouble(ad)
		if err != nil {
			return upsertMetadata(tx, fileID, models.MetaKeyInlineContent, content, nil)
		}
		// Store parsed AppleDouble on the TARGET file (the file this ._ describes).
		// We need to find the target file by name in the same folder.
		targetName := appleDoubleTargetName(fileName)
		if parentID != nil && *parentID != "" {
			var targetFile models.File
			err := tx.Where("name = ? AND parent_id = ? AND user_id = ? AND status = 'active'",
				targetName, *parentID, userId).First(&targetFile).Error
			if err == nil {
				// Target exists - store metadata on it
				if err := upsertMetadata(tx, targetFile.ID, osmeta.MetaKeyAppleDouble, jsonData, nil); err != nil {
					return err
				}
			}
			// If target doesn't exist yet, that's OK - store on the ._ file itself
			// and it'll be migrated when the target appears.
		}
		// Always store inline content on the ._ file for direct serving
		return upsertMetadata(tx, fileID, models.MetaKeyInlineContent, content, nil)

	default:
		// Other OS metadata (Thumbs.db, etc.) - just store raw content
		return upsertMetadata(tx, fileID, models.MetaKeyInlineContent, content, nil)
	}
}

// upsertMetadata inserts or updates a file_metadata row.
func upsertMetadata(tx *gorm.DB, fileID, key string, blobValue []byte, textValue *string) error {
	if textValue != nil {
		return tx.Exec(`
			INSERT INTO teldrive.file_metadata (file_id, key, value, text_value)
			VALUES (?, ?, ?, ?)
			ON CONFLICT (file_id, key) DO UPDATE SET value = EXCLUDED.value, text_value = EXCLUDED.text_value
		`, fileID, key, blobValue, *textValue).Error
	}
	return tx.Exec(`
		INSERT INTO teldrive.file_metadata (file_id, key, value)
		VALUES (?, ?, ?)
		ON CONFLICT (file_id, key) DO UPDATE SET value = EXCLUDED.value
	`, fileID, key, blobValue).Error
}

// createInlineFile creates a file row in teldrive.files and stores parsed
// metadata in teldrive.file_metadata, bypassing Telegram entirely. Upload
// session rows and staging cache entries are cleaned up.
func (a *apiService) createInlineFile(ctx context.Context, fileIn *api.FileCreate, fileDB *models.File, userId int64) (*api.File, error) {
	logger := logging.FromContext(ctx)

	fileDB.MimeType = fileIn.MimeType.Value
	if fileDB.MimeType == "" {
		fileDB.MimeType = "application/octet-stream"
	}
	fileDB.Category = utils.Ptr(string(category.GetCategory(fileIn.Name)))
	fileDB.Size = utils.Ptr(fileIn.Size.Value)
	fileDB.ChannelId = nil
	fileDB.Parts = nil

	var content []byte
	var stages []models.UploadStage

	if fileIn.UploadId.Value != "" {
		uploadId := fileIn.UploadId.Value
		session, err := a.loadUploadSession(ctx, userId, uploadId)
		if err != nil {
			return nil, &apiError{err: err}
		}
		if len(session.rows) == 0 {
			// A retry after a lost response: the stored copy is the answer.
			// Inline files have no Telegram payload to check.
			var committed models.File
			err := a.db.WithContext(ctx).Joins("JOIN teldrive.upload_commits c ON c.file_id = files.id").
				Where("c.user_id = ? AND c.upload_id = ? AND files.status = 'active' AND files.name = ? AND files.size = ?",
					userId, uploadId, fileIn.Name, fileIn.Size.Value).First(&committed).Error
			if err == nil {
				logger.Info("inline_file.replay", zap.String("upload_id", uploadId), zap.String("file_id", committed.ID))
				return mapper.ToFileOut(committed), nil
			}
			if !errors.Is(err, gorm.ErrRecordNotFound) {
				return nil, &apiError{err: err}
			}
		}
		if len(session.rows) > 0 && len(session.stages) == 0 {
			logger.Warn("inline_file.parts_already_on_telegram",
				zap.String("name", fileIn.Name), zap.Int("parts", len(session.rows)))
			return nil, nil // fall through to normal path
		}
		total, err := session.plainSize()
		if err != nil || total != fileIn.Size.Value {
			return nil, &apiError{err: errors.New("upload session is incomplete for this file"), code: 409}
		}
		stages = session.stages
		var buf bytes.Buffer
		for _, stage := range stages {
			entry, ok := a.uploadStagingCache.OpenPinned(stage.StageKey)
			if !ok {
				return nil, &apiError{err: fmt.Errorf("staged part %d unavailable for inline file", stage.PartNo), code: 409}
			}
			_, err := io.Copy(&buf, entry)
			_ = entry.Close()
			if err != nil {
				return nil, &apiError{err: err}
			}
		}
		content = buf.Bytes()
		if int64(len(content)) != fileIn.Size.Value {
			return nil, &apiError{err: errors.New("upload session is incomplete for this file"), code: 409}
		}
	} else if fileIn.Size.Value == 0 {
		content = []byte{}
	} else if len(fileIn.Parts) > 0 {
		return nil, nil
	} else {
		return nil, &apiError{err: errors.New("no content was uploaded for this file"), code: 409}
	}

	var parentID *string
	err := a.db.Transaction(func(tx *gorm.DB) error {
		if err := database.RetryTransientLock(ctx, database.DefaultLockRetryAttempts, func() error {
			return tx.Raw(`
				INSERT INTO teldrive.files (
					name, parent_id, user_id, mime_type, category, parts,
					size, type, encrypted, updated_at, channel_id, status, hash, referenced_file_id
				)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
				ON CONFLICT (name, COALESCE(parent_id, '00000000-0000-0000-0000-000000000000'::uuid), user_id)
				WHERE status = 'active'
				DO UPDATE SET
					mime_type = EXCLUDED.mime_type,
					category = EXCLUDED.category,
					parts = EXCLUDED.parts,
					size = EXCLUDED.size,
					type = EXCLUDED.type,
					encrypted = EXCLUDED.encrypted,
					updated_at = EXCLUDED.updated_at,
					channel_id = EXCLUDED.channel_id,
					status = EXCLUDED.status,
					hash = EXCLUDED.hash,
					referenced_file_id = EXCLUDED.referenced_file_id
				RETURNING *
			`,
				fileDB.Name, fileDB.ParentId, fileDB.UserId, fileDB.MimeType,
				fileDB.Category, fileDB.Parts, fileDB.Size, fileDB.Type,
				fileDB.Encrypted, fileDB.UpdatedAt, fileDB.ChannelId, fileDB.Status,
				fileDB.Hash, fileDB.ReferencedFileId,
			).Scan(fileDB).Error
		}); err != nil {
			return err
		}

		// Parse the content and store canonical metadata on the right target.
		if err := parseAndStoreMetadata(tx, fileDB.ID, fileDB.ParentId, fileDB.Name, userId, content); err != nil {
			return err
		}

		// Clean up upload session.
		if fileIn.UploadId.Value != "" {
			uploadId := fileIn.UploadId.Value
			if err := recordUploadCommit(tx, userId, uploadId, fileDB.ID, fileIn.Size.Value, nil); err != nil {
				return err
			}
			if err := tx.Where("upload_id = ? AND user_id = ?", uploadId, userId).Delete(&models.Upload{}).Error; err != nil {
				return err
			}
			if err := tx.Where("upload_id = ? AND user_id = ?", uploadId, userId).Delete(&models.UploadStage{}).Error; err != nil {
				return err
			}
		}

		return nil
	})
	if err != nil {
		return nil, &apiError{err: err}
	}

	for _, stage := range stages {
		a.uploadStagingCache.DeletePinned(stage.StageKey)
	}

	// Populate file cache for fast VFS reads.
	if a.fileCache != nil && len(content) > 0 {
		if w, err := a.fileCache.Store(fileDB.ID, int64(len(content))); err == nil {
			_, _ = w.Write(content)
			_ = w.Close()
		}
	}

	a.cache.Delete(ctx, cache.KeyFile(fileDB.ID), cache.KeyFileMessages(fileDB.ID))
	a.cache.DeletePattern(ctx, cache.KeyFileLocationPattern(fileDB.ID))

	if fileDB.ParentId != nil {
		parentID = fileDB.ParentId
	}
	a.events.Record(events.OpCreate, userId, &models.Source{
		ID:       fileDB.ID,
		Type:     fileDB.Type,
		Name:     fileDB.Name,
		ParentID: derefString(parentID),
	})

	logger.Info("inline_file.created",
		zap.String("file_id", fileDB.ID),
		zap.String("name", fileDB.Name),
		zap.Int("content_bytes", len(content)))

	return mapper.ToFileOut(*fileDB), nil
}

// getInlineContent loads inline file content from file_metadata.
// For parseable formats (.DS_Store, ._*, desktop.ini), it reconstructs
// the file from canonical metadata. Falls back to raw inline_content.
func getInlineContent(ctx context.Context, db *gorm.DB, fileID string, fileName string) ([]byte, error) {
	if db == nil {
		return nil, nil
	}
	// First try direct inline content (always present for OS metadata files).
	var meta models.FileMetadata
	err := db.WithContext(ctx).
		Where("file_id = ? AND key = ?", fileID, models.MetaKeyInlineContent).
		First(&meta).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return meta.Value, nil
}

// serveInlineContent writes inline file content directly to the HTTP response,
// supporting Range requests for rclone compatibility. Also populates the file
// cache for fast subsequent VFS reads.
func (e *extendedService) serveInlineContent(w http.ResponseWriter, r *http.Request, file *models.File, content []byte) {
	// Populate file cache on read for fast VFS serves.
	if e.api.fileCache != nil && len(content) > 0 {
		if cw, err := e.api.fileCache.Store(file.ID, int64(len(content))); err == nil {
			_, _ = cw.Write(content)
			_ = cw.Close()
		}
	}

	contentType := contentTypeFor(file.Name, file.MimeType)
	size := int64(len(content))

	w.Header().Set("Accept-Ranges", "bytes")

	disposition := "inline"
	if r.URL.Query().Get("download") == "1" {
		disposition = "attachment"
	}
	w.Header().Set("Content-Disposition", mime.FormatMediaType(disposition, map[string]string{"filename": file.Name}))
	w.Header().Set("Content-Type", contentType)
	if file.UpdatedAt != nil {
		w.Header().Set("Last-Modified", file.UpdatedAt.UTC().Format(http.TimeFormat))
	}
	w.Header().Set("ETag", fmt.Sprintf("\"%s\"", md5.FromString(file.ID+strconv.FormatInt(size, 10))))

	rangeHeader := r.Header.Get("Range")
	if rangeHeader == "" {
		w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = io.Copy(w, bytes.NewReader(content))
		}
		return
	}

	ranges, err := http_range.Parse(rangeHeader, size)
	if err == http_range.ErrNoOverlap {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", size))
		http.Error(w, http_range.ErrNoOverlap.Error(), http.StatusRequestedRangeNotSatisfiable)
		return
	}
	if err != nil || len(ranges) > 1 {
		http.Error(w, "invalid range", http.StatusBadRequest)
		return
	}

	start := ranges[0].Start
	end := ranges[0].End
	contentLength := end - start + 1
	w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, size))
	w.Header().Set("Content-Length", strconv.FormatInt(contentLength, 10))
	w.WriteHeader(http.StatusPartialContent)
	if r.Method != http.MethodHead {
		_, _ = io.Copy(w, bytes.NewReader(content[start:end+1]))
	}
}

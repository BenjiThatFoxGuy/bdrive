package services

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/tgdrive/teldrive/internal/api"
	"github.com/tgdrive/teldrive/internal/auth"
	"github.com/tgdrive/teldrive/internal/cache"
	"github.com/tgdrive/teldrive/internal/events"
	"github.com/tgdrive/teldrive/internal/logging"
	"github.com/tgdrive/teldrive/internal/tgc"
	"github.com/tgdrive/teldrive/pkg/models"
	"go.uber.org/zap"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

type catalogueRow struct {
	models.File `gorm:"embedded"`
	Version     string
	Pending     bool
}
type catalogueIssue struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Version     string `json:"version"`
	Reason      string `json:"reason"`
	CanRepair   bool   `json:"canRepair"`
	Unavailable bool   `json:"unavailable,omitempty"`
}
type cataloguePage struct {
	Items   []catalogueIssue `json:"items"`
	Checked int              `json:"checked"`
	Next    string           `json:"next,omitempty"`
}

// No cross-user lookups, even for admins. A valid inline or empty file is
// supposed to have no Telegram parts. xmin detects concurrent overwrites even
// when a client deliberately preserved the original modification time.
func catalogueRows(db *gorm.DB, user int64) *gorm.DB {
	return db.Table("teldrive.files AS f").Select(`f.*, f.xmin::text AS version,
 EXISTS (SELECT 1 FROM teldrive.upload_finalizations j WHERE j.user_id=f.user_id AND j.file_id=f.id AND j.status NOT IN ('completed','abandoned')) AS pending`).
		Where(`f.user_id=? AND f.status='active' AND f.type='file' AND f.size IS DISTINCT FROM 0
 AND NOT EXISTS (SELECT 1 FROM teldrive.file_metadata m WHERE m.file_id=f.id AND m.key='inline_content')`, user)
}

func (a *apiService) catalogueIssue(ctx context.Context, r catalogueRow, deep bool) *catalogueIssue {
	issue := &catalogueIssue{ID: r.ID, Name: r.Name, Version: r.Version, CanRepair: r.Hash != nil && *r.Hash != "" && r.Size != nil && *r.Size > 0}
	if r.Pending {
		issue.Reason = "Unfinished upload. Use Retry in Upload Recovery."
		issue.CanRepair = false
		return issue
	}
	payload := r.File
	payload.UploadState = nil
	switch {
	case payload.ValidateStream() != nil || validateStoredParts(payload.Parts) != nil:
		issue.Reason = "Invalid channel, size or message IDs"
	case r.UploadState != nil && *r.UploadState != "completed":
		issue.Reason = "Stale upload state"
	case deep:
		err := a.checkFilePayload(ctx, &payload)
		if err == nil {
			return nil
		}
		if !errors.Is(err, models.ErrInvalidFile) {
			issue.Unavailable = true
			issue.Reason = "Telegram check unavailable. Try again later."
			issue.CanRepair = false
			return issue
		}
		issue.Reason = "Missing Telegram message or incorrect part size"
	default:
		return nil
	}
	if !issue.CanRepair {
		issue.Reason += ". No trusted hash or size; re-upload the original."
	}
	return issue
}

func (a *apiService) scanCatalogue(ctx context.Context, user int64, after string, deep bool) (cataloguePage, error) {
	page := cataloguePage{Items: []catalogueIssue{}}
	q := catalogueRows(a.db.WithContext(ctx), user)
	if after != "" {
		q = q.Where("f.id > ?", after)
	}
	limit := 250
	if deep {
		limit = 2
	} // bounded, uncached metadata calls; no whole-file reads
	var rows []catalogueRow
	if err := q.Order("f.id").Limit(limit + 1).Scan(&rows).Error; err != nil {
		return page, err
	}
	if len(rows) > limit {
		rows = rows[:limit]
		page.Next = rows[limit-1].ID
	}
	for _, r := range rows {
		if err := ctx.Err(); err != nil {
			return page, err
		}
		if issue := a.catalogueIssue(ctx, r, deep); issue != nil {
			page.Items = append(page.Items, *issue)
		}
		page.Checked++
	}
	return page, nil
}

var errRepairChanged = errors.New("file changed; scan again")
var errNoVerifiedCopy = errors.New("no verified copy found; the original is unchanged")

func (a *apiService) verifyRepair(ctx context.Context, candidate models.File, want string) error {
	candidate.UploadState = nil
	if candidate.ValidateStream() != nil || validateStoredParts(candidate.Parts) != nil {
		return models.ErrInvalidFile
	}
	if err := a.checkFilePayload(ctx, &candidate); err != nil {
		return err
	}
	var got string
	var err error
	if a.repairHash != nil {
		got, err = a.repairHash(ctx, &candidate)
	} else {
		err = a.withTelegram(ctx, candidate.UserId, tgc.BotOpStream, func(ctx context.Context, c telegramClientCandidate) error {
			var e error
			got, e = ComputeFileContentHash(ctx, c.client, cache.NewNoopCache(), &a.cnf.TG, c.botID, &candidate)
			return e
		})
	}
	if err != nil {
		return err
	}
	if got != want {
		return models.ErrInvalidFile
	}
	return nil
}

// A previous commit may describe an older version. It is only a candidate,
// never sufficient proof by itself, even if its name and byte count match.
func snapshotPayload(dst models.File, record models.UploadCommit) (models.File, bool) {
	if len(record.Parts) == 0 || dst.Size == nil || record.FileSize != *dst.Size {
		return dst, false
	}
	parts := make([]api.Part, 0, len(record.Parts))
	channel := record.Parts[0].ChannelId
	for i, p := range record.Parts {
		if p.PartNo != i+1 || p.ChannelId != channel || p.Encrypted != dst.IsEncrypted() {
			return dst, false
		}
		parts = append(parts, api.Part{ID: p.PartId, Salt: api.NewOptString(p.Salt)})
	}
	set := datatypes.NewJSONSlice(parts)
	dst.Parts = &set
	dst.ChannelId = &channel
	dst.UploadState = nil
	return dst, true
}

func (a *apiService) repairCatalogue(ctx context.Context, user int64, id, version string) (string, error) {
	db := a.db.WithContext(ctx)
	var dst catalogueRow
	if err := catalogueRows(db, user).Where("f.id=? AND f.xmin::text=?", id, version).Take(&dst).Error; err != nil {
		return "", errRepairChanged
	}
	issue := a.catalogueIssue(ctx, dst, true)
	if issue == nil || !issue.CanRepair {
		return "", errRepairChanged
	}
	var records []models.UploadCommit
	if err := db.Where("user_id=? AND file_id=? AND file_size=?", user, id, *dst.Size).Order("created_at DESC").Limit(16).Find(&records).Error; err != nil {
		return "", err
	}
	var copies []models.File
	if err := db.Where(`user_id=? AND id<>? AND hash=? AND size=? AND COALESCE(encrypted,false)=? AND status='active' AND type='file'
 AND (upload_state IS NULL OR upload_state='completed') AND parts IS NOT NULL`, user, id, *dst.Hash, *dst.Size, dst.IsEncrypted()).Order("id").Limit(16).Find(&copies).Error; err != nil {
		return "", err
	}
	type source struct {
		file  models.File
		label string
	}
	candidates := []source{}
	if dst.UploadState != nil {
		candidates = append(candidates, source{dst.File, "verified current messages"})
	}
	for _, r := range records {
		if candidate, ok := snapshotPayload(dst.File, r); ok {
			candidates = append(candidates, source{candidate, "verified upload record"})
		}
	}
	for _, c := range copies {
		candidates = append(candidates, source{c, "verified duplicate"})
	}
	for _, src := range candidates {
		c := src.file
		c.UploadState = nil
		if err := a.verifyRepair(ctx, c, *dst.Hash); err != nil {
			if errors.Is(err, models.ErrInvalidFile) {
				continue
			}
			return "", err
		}
		// Do not hold a transaction during the full download. Under the same
		// channel lock as cleanup, check that the verified messages still exist.
		err := db.Transaction(func(tx *gorm.DB) error {
			if err := tx.Exec("SELECT pg_advisory_xact_lock_shared(?)", *c.ChannelId).Error; err != nil {
				return err
			}
			if err := a.checkFilePayload(ctx, &c); err != nil {
				return err
			}
			// Store independent descriptors, never a reference chain or a cycle.
			res := tx.Table("teldrive.files").Where(`id=? AND user_id=? AND xmin::text=? AND status='active' AND hash=? AND size=?
          AND NOT EXISTS (SELECT 1 FROM teldrive.file_metadata m WHERE m.file_id=files.id AND m.key='inline_content')
          AND NOT EXISTS (SELECT 1 FROM teldrive.upload_finalizations j WHERE j.file_id=files.id AND j.user_id=files.user_id AND j.status NOT IN ('completed','abandoned'))`, id, user, version, *dst.Hash, *dst.Size).
				Updates(map[string]any{"parts": *c.Parts, "channel_id": *c.ChannelId, "upload_state": nil, "referenced_file_id": nil})
			if res.Error != nil {
				return res.Error
			}
			if res.RowsAffected != 1 {
				return errRepairChanged
			}
			return tx.Where("file_id=? AND user_id=?", id, user).Delete(&models.Thumbnail{}).Error
		})
		if err != nil {
			return "", err
		}
		a.cache.Delete(ctx, cache.KeyFile(id), cache.KeyFileMessages(id))
		a.cache.DeletePattern(ctx, cache.KeyFileLocationPattern(id))
		a.fileCache.Delete(id)
		parent := ""
		if dst.ParentId != nil {
			parent = *dst.ParentId
		}
		a.events.Record(events.OpUpdate, user, &models.Source{ID: id, Type: dst.Type, Name: dst.Name, ParentID: parent})
		logging.FromContext(ctx).Info("recovery.reconciled", zap.String("file_id", id), zap.String("source", src.label))
		return src.label, nil
	}
	return "", errNoVerifiedCopy
}

func (a *apiService) handleCatalogue(w http.ResponseWriter, r *http.Request) {
	ctx, err := auth.FromRequest(r.Context(), a.db, a.cache, a.cnf.JWT.Secret, r)
	if err != nil || auth.GetUser(ctx) == 0 {
		http.Error(w, "Sign in first", 401)
		return
	}
	user := auth.GetUser(ctx)
	admin, err := a.isAdmin(ctx, user)
	if err != nil || !admin {
		http.Error(w, "Only admins can reconcile files", 403)
		return
	}
	if r.Method == http.MethodGet {
		after := r.URL.Query().Get("after")
		if after != "" && uuid.Validate(after) != nil {
			http.Error(w, "Invalid cursor", 400)
			return
		}
		page, err := a.scanCatalogue(ctx, user, after, r.URL.Query().Get("deep") == "1")
		if err != nil {
			http.Error(w, "Could not scan the catalogue", 500)
			return
		}
		writeJSON(w, 200, page)
		return
	}
	var body struct {
		ID      string `json:"id"`
		Version string `json:"version"`
	}
	if r.Header.Get("Content-Type") != "application/json" || json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&body) != nil || uuid.Validate(body.ID) != nil || body.Version == "" {
		http.Error(w, "Scan the file first", 400)
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	source, err := a.repairCatalogue(ctx, user, body.ID, body.Version)
	switch {
	case errors.Is(err, errNoVerifiedCopy), errors.Is(err, errRepairChanged):
		http.Error(w, err.Error(), 409)
	case err != nil:
		logging.FromContext(ctx).Warn("recovery.verify_failed", zap.Error(err))
		http.Error(w, "Verification unavailable. Scan again before retrying.", 503)
	default:
		writeJSON(w, 200, map[string]string{"source": source})
	}
}

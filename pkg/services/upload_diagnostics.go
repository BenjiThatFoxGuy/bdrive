package services

import (
	"net/http"
	"path/filepath"
	"slices"
	"time"

	"github.com/tgdrive/teldrive/internal/auth"
	"github.com/tgdrive/teldrive/internal/logging"
	"github.com/tgdrive/teldrive/internal/version"
	"go.uber.org/zap"
)

// diagnosticSession is everything known about one upload the server holds.
type diagnosticSession struct {
	UploadID    string `json:"uploadId"`
	Name        string `json:"name"`
	Parts       int    `json:"parts"`
	Bytes       int64  `json:"bytes"`
	SentParts   int    `json:"sentParts"`
	PartNumbers []int  `json:"partNumbers"`
	// Gaps below the highest part held. The total is unknown until a create.
	MissingParts    []int         `json:"missingParts"`
	UnreadableParts []int         `json:"unreadableParts"`
	IdleSeconds     int64         `json:"idleSeconds"`
	Commit          *commitStatus `json:"commit,omitempty"`
}

type diagnosticServer struct {
	StagingPath       string `json:"stagingPath,omitempty"`
	DiskFreeBytes     uint64 `json:"diskFreeBytes,omitempty"`
	DiskTotalBytes    uint64 `json:"diskTotalBytes,omitempty"`
	StagedBytes       int64  `json:"stagedBytes"`
	CommitWaitSeconds int    `json:"commitWaitSeconds"`
	CommitParallel    int    `json:"commitParallel"`
	RetentionHours    int    `json:"retentionHours"`
}

type uploadDiagnostics struct {
	Time    time.Time `json:"time"`
	Version string    `json:"version"`
	Commit  string    `json:"commit"`
	// Server is only filled in for admins.
	Server   *diagnosticServer   `json:"server,omitempty"`
	Sessions []diagnosticSession `json:"sessions"`
}

// handleUploadDiagnostics reports the caller's held uploads. It changes nothing.
func (a *apiService) handleUploadDiagnostics(w http.ResponseWriter, r *http.Request) {
	ctx, err := auth.FromRequest(r.Context(), a.db, a.cache, a.cnf.JWT.Secret, r)
	if err != nil || auth.GetUser(ctx) == 0 {
		http.Error(w, "Sign in first", http.StatusUnauthorized)
		return
	}
	userID := auth.GetUser(ctx)

	var rows []struct {
		UploadID  string
		PartNo    int
		Name      string
		Size      int64
		StageKey  string
		Sent      bool
		CreatedAt time.Time
	}
	err = a.db.WithContext(ctx).Raw(`
		SELECT upload_id, part_no, name, size, stage_key, false AS sent, created_at
		FROM teldrive.upload_staging WHERE user_id = @user
		UNION ALL
		SELECT upload_id, part_no, name, size, '' AS stage_key, true AS sent, created_at
		FROM teldrive.uploads
		WHERE user_id = @user AND upload_id NOT LIKE 'orphan:%' AND upload_id NOT LIKE 'transform:%'
		ORDER BY upload_id, part_no`, map[string]any{"user": userID}).Scan(&rows).Error
	if err != nil {
		logging.FromContext(ctx).Warn("upload.diagnostics_failed", zap.Error(err))
		http.Error(w, "Could not read the upload state", http.StatusInternalServerError)
		return
	}

	info := version.GetVersionInfo()
	out := uploadDiagnostics{Time: time.Now().UTC(), Version: info.Version, Commit: info.CommitSHA, Sessions: []diagnosticSession{}}
	commits := a.commits.statuses(userID)
	index := map[string]int{}
	latest := map[string]time.Time{}
	for _, row := range rows {
		i, ok := index[row.UploadID]
		if !ok {
			i = len(out.Sessions)
			index[row.UploadID] = i
			out.Sessions = append(out.Sessions, diagnosticSession{
				UploadID: row.UploadID, Name: row.Name,
				PartNumbers: []int{}, MissingParts: []int{}, UnreadableParts: []int{},
			})
		}
		s := &out.Sessions[i]
		if row.CreatedAt.After(latest[row.UploadID]) {
			latest[row.UploadID] = row.CreatedAt
		}
		if row.Sent {
			s.SentParts++
		} else if a.uploadStagingCache != nil {
			if entry, ok := a.uploadStagingCache.OpenPinned(row.StageKey); ok {
				_ = entry.Close()
			} else {
				s.UnreadableParts = append(s.UnreadableParts, row.PartNo)
			}
		}
		// A sent part can still be staged: count each number once.
		if !slices.Contains(s.PartNumbers, row.PartNo) {
			s.PartNumbers = append(s.PartNumbers, row.PartNo)
			s.Parts++
			s.Bytes += row.Size
		}
	}
	// A commit that failed before any part was recorded is still worth seeing.
	for id, status := range commits {
		if _, ok := index[id]; !ok && status.State != "done" {
			index[id] = len(out.Sessions)
			out.Sessions = append(out.Sessions, diagnosticSession{
				UploadID: id, PartNumbers: []int{}, MissingParts: []int{}, UnreadableParts: []int{},
			})
		}
	}
	for i := range out.Sessions {
		s := &out.Sessions[i]
		if status, ok := commits[s.UploadID]; ok {
			s.Commit = &status
		}
		if at, ok := latest[s.UploadID]; ok {
			s.IdleSeconds = max(int64(time.Since(at).Seconds()), 0)
		}
		if n := len(s.PartNumbers); n > 0 {
			// Part numbers come from clients: bound the work.
			for part := 1; part < min(s.PartNumbers[n-1], 10000); part++ {
				if !slices.Contains(s.PartNumbers, part) {
					s.MissingParts = append(s.MissingParts, part)
				}
			}
		}
	}
	slices.SortStableFunc(out.Sessions, func(x, y diagnosticSession) int { return int(x.IdleSeconds - y.IdleSeconds) })

	if admin, err := a.isAdmin(ctx, userID); err == nil && admin {
		server := &diagnosticServer{
			CommitWaitSeconds: int(a.commitWait().Seconds()),
			CommitParallel:    a.cnf.TG.Uploads.CommitParallel,
			RetentionHours:    int(a.cnf.TG.Uploads.Retention.Hours()),
		}
		path := a.cnf.Files.Cache.DiskPath
		if path == "" {
			path = "/var/cache/teldrive"
		}
		server.StagingPath = filepath.Join(path, "upload-staging")
		server.DiskFreeBytes, server.DiskTotalBytes, _ = diskSpace(server.StagingPath)
		if a.uploadStagingCache != nil {
			server.StagedBytes = a.uploadStagingCache.Stats().Disk.Bytes
		}
		out.Server = server
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, out)
}

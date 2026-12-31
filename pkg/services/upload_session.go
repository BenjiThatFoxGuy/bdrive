package services

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sort"
	"time"

	"github.com/tgdrive/teldrive/internal/activity"
	"github.com/tgdrive/teldrive/internal/api"
	"github.com/tgdrive/teldrive/internal/auth"
	"github.com/tgdrive/teldrive/internal/crypt"
	"github.com/tgdrive/teldrive/internal/hash"
	"github.com/tgdrive/teldrive/internal/logging"
	"github.com/tgdrive/teldrive/internal/tgc"
	"github.com/tgdrive/teldrive/pkg/models"
	"go.uber.org/zap"
	"golang.org/x/sync/errgroup"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// A staged part has no Telegram message yet, but clients of the original
// protocol require a positive part id before they will create the file. They
// get a placeholder far above any real message id; the server never stores it
// and always derives the real ids from its own session rows.
const stagedPartIDBase = 2_000_000_000

func stagedPartID(partNo int) int { return stagedPartIDBase + partNo }

func isStagedPartID(id int) bool { return id > stagedPartIDBase }

const defaultCommitParallel = 4

func (a *apiService) commitWait() time.Duration {
	return a.cnf.TG.Uploads.CommitWait
}

// stageUploadPart accepts an unencrypted part into the staging cache. Telegram
// is not touched until the whole file is known and has been checked for a
// duplicate. Re-sent parts are recognised by content, never by size alone.
func (a *apiService) stageUploadPart(ctx context.Context, userID int64, req *api.UploadsUploadReqWithContentType, params api.UploadsUploadParams, activityID string) (*api.UploadPart, error) {
	if a.uploadStagingCache == nil {
		return nil, &apiError{err: errors.New("upload staging cache is unavailable; refusing an unprotected upload"), code: http.StatusServiceUnavailable}
	}
	nonce := make([]byte, 8)
	if _, err := rand.Read(nonce); err != nil {
		return nil, &apiError{err: err}
	}
	// A key per attempt: overlapping retries can never clobber each other.
	stageKey := uploadStageKey(userID, params.ID, params.PartNo) + "-" + hex.EncodeToString(nonce)

	writer, err := a.uploadStagingCache.StorePinned(stageKey, params.ContentLength)
	if err != nil {
		return nil, &apiError{err: fmt.Errorf("stage upload part: %w", err), code: http.StatusInsufficientStorage}
	}
	a.activity.Update(activityID, func(op *activity.Operation) {
		op.Phase = "staging-upload-part"
		op.CacheName, op.CacheAction, op.CacheTier = "upload-staging", "write", "disk"
	})
	blockHasher := hash.NewBlockHasher()
	written, copyErr := io.Copy(io.MultiWriter(writer, blockHasher), withActivityProgress(req.Content.Data, a.activity, activityID))
	closeErr := writer.Close()
	kept := false
	defer func() {
		if !kept {
			a.uploadStagingCache.DeletePinned(stageKey)
		}
	}()
	switch {
	case copyErr != nil:
		return nil, &apiError{err: copyErr}
	case closeErr != nil:
		return nil, &apiError{err: closeErr}
	case written != params.ContentLength:
		return nil, &apiError{err: fmt.Errorf("upload part size mismatch: received %d, expected %d", written, params.ContentLength), code: http.StatusBadRequest}
	}
	blockHashes := blockHasher.Sum()

	// Clients need a real channel id back.
	channelID := params.ChannelId.Value
	if channelID == 0 {
		if channelID, err = a.resolveUploadChannel(ctx, userID); err != nil {
			return nil, &apiError{err: fmt.Errorf("no upload channel: %w", err), code: http.StatusServiceUnavailable}
		}
	}

	unlock := a.commits.locks.lock(fmt.Sprintf("part|%s|%d", sessionKey(userID, params.ID), params.PartNo))
	defer unlock()

	where := func() *gorm.DB {
		return a.db.WithContext(ctx).Where("user_id = ? AND upload_id = ? AND part_no = ?", userID, params.ID, params.PartNo)
	}
	staged := func(row models.UploadStage) *api.UploadPart {
		channel := row.ChannelId
		if channel == 0 {
			channel = channelID
		}
		return &api.UploadPart{Name: row.Name, PartId: stagedPartID(row.PartNo), ChannelId: channel, PartNo: row.PartNo, Size: row.Size}
	}

	var existing []models.UploadStage
	if err := where().Find(&existing).Error; err != nil {
		return nil, &apiError{err: err}
	}
	if len(existing) == 1 && existing[0].Size == written && bytes.Equal(existing[0].BlockHashes, blockHashes) {
		if entry, ok := a.uploadStagingCache.OpenPinned(existing[0].StageKey); ok {
			_ = entry.Close()
			return staged(existing[0]), nil
		}
	}

	same := func(size int64, encrypted bool, hashes []byte) bool {
		return !encrypted && size == written && bytes.Equal(hashes, blockHashes)
	}

	var live []models.Upload
	if err := where().Find(&live).Error; err != nil {
		return nil, &apiError{err: err}
	}
	for _, row := range live {
		if !same(row.Size, row.Encrypted, row.BlockHashes) {
			continue
		}
		valid, err := a.checkedUploadParts(ctx, []models.Upload{row})
		if err != nil {
			return nil, &apiError{err: err}
		}
		if len(valid) == 1 {
			stage := models.UploadStage{UserId: userID, UploadId: params.ID, PartNo: params.PartNo, StageKey: stageKey, Name: params.PartName, ChannelId: row.ChannelId, Size: written, BlockHashes: blockHashes, CreatedAt: time.Now().UTC()}
			if err := a.db.WithContext(ctx).Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "user_id"}, {Name: "upload_id"}, {Name: "part_no"}}, DoUpdates: clause.AssignmentColumns([]string{"stage_key", "name", "channel_id", "size", "block_hashes", "created_at"})}).Create(&stage).Error; err != nil {
				return nil, &apiError{err: err}
			}
			kept = true
			for _, old := range existing {
				a.uploadStagingCache.DeletePinned(old.StageKey)
			}
			return replayUploadPart(row), nil
		}
	}

	// The same bytes were committed before (a lost response): point at the
	// existing message instead of sending them again.
	// Only while that file is still there: a deleted file's messages are on
	// their way out, so its bytes have to be kept and sent again.
	var commit models.UploadCommit
	committed, err := a.committedUploadFile(ctx, userID, params.ID)
	if err != nil {
		return nil, &apiError{err: err}
	}
	if committed != nil {
		err = a.db.WithContext(ctx).Where("user_id = ? AND upload_id = ?", userID, params.ID).First(&commit).Error
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, &apiError{err: err}
		}
	}
	var replay *models.Upload
	if committed != nil && err == nil {
		for _, part := range commit.Parts {
			if part.PartNo != params.PartNo || !same(part.Size, part.Encrypted, part.BlockHashes) ||
				committed.ChannelId == nil || *committed.ChannelId != part.ChannelId || committed.Parts == nil ||
				part.PartNo < 1 || part.PartNo > len(*committed.Parts) || (*committed.Parts)[part.PartNo-1].ID != part.PartId {
				continue
			}
			row := models.Upload{
				UploadId: params.ID, UserId: userID, Name: part.Name, PartNo: part.PartNo, PartId: part.PartId,
				ChannelId: part.ChannelId, Size: part.Size, BlockHashes: part.BlockHashes, CreatedAt: time.Now().UTC(),
			}
			valid, err := a.checkedUploadParts(ctx, []models.Upload{row})
			if err != nil {
				return nil, &apiError{err: err}
			}
			if len(valid) == 1 {
				replay = &row
			}
		}
	}

	// Keep the staged copy of every replay. The source file might be deleted
	// between this response and the file commit. A conflict in uploads must
	// never turn an accepted part into an empty session.
	stage := models.UploadStage{UserId: userID, UploadId: params.ID, PartNo: params.PartNo, StageKey: stageKey, Name: params.PartName, ChannelId: channelID, Size: written, BlockHashes: blockHashes, CreatedAt: time.Now().UTC()}
	out := staged(stage)
	err = a.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if replay != nil {
			if err := tx.Exec("SELECT pg_advisory_xact_lock_shared(?)", replay.ChannelId).Error; err != nil {
				return err
			}
			var current models.File
			err := tx.Clauses(clause.Locking{Strength: "SHARE"}).Where("user_id=? AND id=? AND status='active'", userID, committed.ID).First(&current).Error
			if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
				return err
			}
			if current.ChannelId == nil || *current.ChannelId != replay.ChannelId || current.Parts == nil || len(*current.Parts) < params.PartNo || (*current.Parts)[params.PartNo-1].ID != replay.PartId {
				replay = nil
			}
		}
		if err := tx.Model(&models.Upload{}).Where("user_id=? AND upload_id=? AND part_no=?", userID, params.ID, params.PartNo).Update("upload_id", "orphan:"+params.ID).Error; err != nil {
			return err
		}
		if replay != nil {
			saved := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(replay)
			if saved.Error != nil {
				return saved.Error
			}
			if saved.RowsAffected == 1 {
				out = replayUploadPart(*replay)
			}
		}
		return tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "user_id"}, {Name: "upload_id"}, {Name: "part_no"}}, DoUpdates: clause.AssignmentColumns([]string{"stage_key", "name", "channel_id", "size", "block_hashes", "created_at"})}).Create(&stage).Error
	})
	if err != nil {
		return nil, &apiError{err: err}
	}
	kept = true
	for _, old := range existing {
		a.uploadStagingCache.DeletePinned(old.StageKey)
	}
	return out, nil
}

// retirePart hands a superseded part's message to the delayed cleanup, which
// only deletes it if no file references it.
func (a *apiService) retirePart(ctx context.Context, userID int64, uploadID string, partNo int) error {
	return a.db.WithContext(ctx).Model(&models.Upload{}).
		Where("user_id = ? AND upload_id = ? AND part_no = ?", userID, uploadID, partNo).
		Update("upload_id", "orphan:"+uploadID).Error
}

func (a *apiService) resolveUploadChannel(ctx context.Context, userID int64) (int64, error) {
	channelID, err := a.channelManager.CurrentChannel(ctx, userID)
	if err != nil && !errors.Is(err, tgc.ErrNoDefaultChannel) {
		return 0, err
	}
	if errors.Is(err, tgc.ErrNoDefaultChannel) || (a.cnf.TG.AutoChannelCreate && a.channelManager.ChannelLimitReached(channelID)) {
		return a.channelManager.CreateNewChannel(ctx, "", userID, true)
	}
	return channelID, nil
}

// uploadSession is everything the server holds for one upload id. rows has one
// entry per part; a part already on Telegram wins over its staged copy.
type uploadSession struct {
	rows   []models.Upload
	stages []models.UploadStage
}

func (a *apiService) loadUploadSession(ctx context.Context, userID int64, uploadID string) (uploadSession, error) {
	var s uploadSession
	if err := a.db.WithContext(ctx).Where("upload_id = ? AND user_id = ?", uploadID, userID).
		Order("part_no").Find(&s.rows).Error; err != nil {
		return s, err
	}
	stages, err := a.cachedUploadStages(ctx, userID, uploadID)
	if err != nil {
		return s, err
	}
	s.stages = stages
	for _, stage := range stages {
		held := models.Upload{
			UploadId: stage.UploadId, UserId: stage.UserId, Name: stage.Name, PartNo: stage.PartNo,
			ChannelId: stage.ChannelId, Size: stage.Size, BlockHashes: stage.BlockHashes,
		}
		i := slices.IndexFunc(s.rows, func(row models.Upload) bool { return row.PartNo == stage.PartNo })
		switch {
		case i < 0:
			s.rows = append(s.rows, held)
		case s.rows[i].Encrypted || stage.Encrypted:
			return s, errors.New("cannot mix encrypted and staged parts")
		case supersedes(stage, s.rows[i]):
			s.rows[i] = held
		default:
			valid, err := a.checkedUploadParts(ctx, []models.Upload{s.rows[i]})
			if err != nil {
				return s, err
			}
			if len(valid) != 1 {
				s.rows[i] = held
			}
		}
	}
	sort.SliceStable(s.rows, func(i, j int) bool { return s.rows[i].PartNo < s.rows[j].PartNo })
	return s, nil
}

// supersedes reports that the staged copy of a part is not what was sent to
// Telegram under the same number.
func supersedes(stage models.UploadStage, row models.Upload) bool {
	return row.Encrypted || row.Size != stage.Size || len(row.BlockHashes) == 0 || !bytes.Equal(row.BlockHashes, stage.BlockHashes)
}

// plainSize checks that the parts are exactly 1..n and returns the size of the
// file they add up to.
func (s uploadSession) plainSize() (int64, error) {
	var total int64
	for i, row := range s.rows {
		if row.PartNo != i+1 {
			return 0, fmt.Errorf("upload session is incomplete: expected part %d, found %d", i+1, row.PartNo)
		}
		size := row.Size
		if row.Encrypted {
			var err error
			if size, err = crypt.DecryptedSize(row.Size); err != nil {
				return 0, fmt.Errorf("upload session has an invalid encrypted part %d", row.PartNo)
			}
		}
		total += size
	}
	return total, nil
}

// retireEncryptedSession clears a session whose sizes cannot add up. A client
// that resumes an encrypted upload by the listed (ciphertext) sizes skips
// plaintext, so the only safe retry is from the start.
func (a *apiService) retireMismatched(ctx context.Context, userID int64, uploadID string, s uploadSession) {
	if !slices.ContainsFunc(s.rows, func(row models.Upload) bool { return row.Encrypted }) {
		return
	}
	for _, row := range s.rows {
		if err := a.retirePart(ctx, userID, uploadID, row.PartNo); err != nil {
			logging.FromContext(ctx).Warn("upload.retire_failed", zap.Error(err))
		}
	}
}

type frozenStagesKey struct{}

// withStages pins a commit to the staged copies it loaded and hashed. A part
// re-sent meanwhile has another key and is left for the next commit.
func withStages(ctx context.Context, stages []models.UploadStage) context.Context {
	return context.WithValue(ctx, frozenStagesKey{}, stages)
}

// materializeStagedUploads sends the parts that are only staged to Telegram, a
// few at a time, all into one channel. Each part is recorded as soon as it is
// sent, so a restart or failure resumes where it stopped.
func (a *apiService) materializeStagedUploads(ctx context.Context, userID int64, uploadID, fileName string, uploads []models.Upload) ([]models.Upload, error) {
	stages, frozen := ctx.Value(frozenStagesKey{}).([]models.UploadStage)
	if !frozen {
		if err := a.db.WithContext(ctx).Where("user_id = ? AND upload_id = ?", userID, uploadID).Find(&stages).Error; err != nil {
			return nil, err
		}
	}
	stageKeys := make(map[int]string, len(stages))
	for _, stage := range stages {
		stageKeys[stage.PartNo] = stage.StageKey
	}

	var channelID int64
	for _, upload := range uploads {
		if upload.PartId == 0 {
			continue
		}
		if channelID != 0 && channelID != upload.ChannelId {
			return nil, errors.New("upload session spans two channels; upload the file again")
		}
		channelID = upload.ChannelId
	}
	for _, upload := range uploads {
		if channelID == 0 {
			channelID = upload.ChannelId
		}
	}
	if channelID == 0 {
		var err error
		if channelID, err = a.resolveUploadChannel(ctx, userID); err != nil {
			return nil, err
		}
	}

	parallel := a.cnf.TG.Uploads.CommitParallel
	if parallel <= 0 {
		parallel = defaultCommitParallel
	}
	var total, sent int64
	done := 0
	for _, upload := range uploads {
		total += upload.Size
		if upload.PartId != 0 {
			sent += upload.Size
			done++
		}
	}
	commit, commitID := activity.Current(ctx)
	commit.Update(commitID, func(op *activity.Operation) {
		op.Phase = "sending-to-telegram"
		op.TotalParts, op.PartsDone = len(uploads), done
		op.BytesDone, op.BytesTotal = sent, total
	})

	group, groupCtx := errgroup.WithContext(ctx)
	group.SetLimit(parallel)
	for i := range uploads {
		if uploads[i].PartId != 0 {
			continue
		}
		upload := &uploads[i]
		group.Go(func() error {
			if err := groupCtx.Err(); err != nil {
				return err
			}
			entry, ok := a.uploadStagingCache.OpenPinned(stageKeys[upload.PartNo])
			if !ok {
				return fmt.Errorf("staged upload part %d is missing; retry the part upload", upload.PartNo)
			}
			defer entry.Close()
			part, err := a.UploadsUpload(context.WithValue(ctx, uploadStageMaterializationKey{}, true),
				&api.UploadsUploadReqWithContentType{
					ContentType: "application/octet-stream",
					Content:     api.UploadsUploadReq{Data: withActivityProgress(entry, commit, commitID)},
				}, api.UploadsUploadParams{
					ID: uploadID, ContentLength: upload.Size,
					PartName: upload.Name, FileName: fileName, PartNo: upload.PartNo,
					ChannelId: api.NewOptInt64(channelID),
					Encrypted: api.NewOptBool(false), Hashing: api.NewOptBool(true),
				})
			if err != nil {
				return fmt.Errorf("send part %d to Telegram: %w", upload.PartNo, err)
			}
			upload.PartId, upload.ChannelId, upload.Size = part.PartId, part.ChannelId, part.Size
			// The staged copy stays until the file is saved, so a commit that
			// fails halfway loses nothing.
			commit.Update(commitID, func(op *activity.Operation) { op.PartsDone++ })
			return nil
		})
	}
	// Parts already in flight finish and are recorded even if a sibling fails.
	if err := group.Wait(); err != nil {
		return nil, err
	}
	return uploads, nil
}

// replayCommitted returns the file an identical, already finished create
// produced. It applies only when the server holds no new bytes for the session.
func (a *apiService) replayCommitted(ctx context.Context, userID int64, req *api.FileCreate, parentID *string) (*models.File, error) {
	for _, part := range req.Parts {
		if part.ID > 0 && !isStagedPartID(part.ID) {
			var commit models.UploadCommit
			if err := a.db.WithContext(ctx).Where("user_id = ? AND upload_id = ?", userID, req.UploadId.Value).First(&commit).Error; err != nil {
				if errors.Is(err, gorm.ErrRecordNotFound) {
					return nil, nil
				}
				return nil, err
			}
			if !slices.ContainsFunc(commit.Parts, func(c models.CommittedPart) bool { return c.PartId == part.ID }) {
				return nil, nil
			}
		}
	}
	committed, err := a.committedUploadFile(ctx, userID, req.UploadId.Value)
	if err != nil || committed == nil {
		return nil, err
	}
	if committed.Name != req.Name || (req.Size.Value != 0 && (committed.Size == nil || *committed.Size != req.Size.Value)) {
		return nil, nil
	}
	if parentID != nil && (committed.ParentId == nil || *committed.ParentId != *parentID) {
		return nil, nil
	}
	return committed, nil
}

// deleteStages drops exactly the staged parts a commit loaded. A part re-sent
// while it was running has a new key and stays for the next one.
func deleteStages(tx *gorm.DB, userID int64, uploadID string, stages []models.UploadStage) error {
	if len(stages) == 0 {
		return nil
	}
	keys := make([]string, len(stages))
	for i, stage := range stages {
		keys[i] = stage.StageKey
	}
	return tx.Where("user_id = ? AND upload_id = ? AND stage_key IN ?", userID, uploadID, keys).Delete(&models.UploadStage{}).Error
}

// trackCommit shows one activity row for the whole of a create or overwrite,
// from the duplicate check to the saved file.
func (a *apiService) trackCommit(ctx context.Context, userID int64, name, uploadID string, size int64, fn func(context.Context) (*api.File, error)) (file *api.File, err error) {
	if a.activity == nil || userID == 0 {
		return fn(ctx)
	}
	agent := auth.RequestUserAgent(ctx)
	id := a.activity.Start(activity.Operation{
		UserID: userID, Kind: "upload-commit", Source: string(classifyActivitySource(agent, false)),
		Phase: "checking-duplicate", FileName: name, UploadID: uploadID, BytesTotal: size, UserAgent: agent,
	})
	defer func() {
		if err != nil {
			a.activity.Fail(id, err)
		} else {
			a.activity.Update(id, func(op *activity.Operation) {
				op.BytesDone = op.BytesTotal
				if op.FileName == "" && file != nil {
					op.FileName = file.Name
				}
			})
			a.activity.Finish(id)
		}
	}()
	return fn(activity.WithOperation(ctx, a.activity, id))
}

func noteDeduplicated(ctx context.Context) {
	tracker, id := activity.Current(ctx)
	tracker.Update(id, func(op *activity.Operation) {
		op.Detail = "same content already stored, nothing sent to Telegram"
	})
}

// queueUnusedParts keeps the rows for messages the finished file does not use
// (it was deduplicated onto another payload) so the cleanup job removes them.
func queueUnusedParts(tx *gorm.DB, userID int64, uploadID, fileID string, channelID *int64, used []api.Part) error {
	query := tx.Model(&models.Upload{}).Where("user_id = ? AND upload_id = ? AND part_id > 0", userID, uploadID)
	if channelID != nil {
		ids := make([]int, 0, len(used))
		for _, part := range used {
			ids = append(ids, part.ID)
		}
		if len(ids) > 0 {
			query = query.Where("NOT (channel_id = ? AND part_id IN ?)", *channelID, ids)
		}
	}
	return query.Update("upload_id", "orphan:"+fileID).Error
}

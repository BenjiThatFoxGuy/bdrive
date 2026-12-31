package services

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tgdrive/teldrive/internal/api"
	"github.com/tgdrive/teldrive/internal/cache"
	"github.com/tgdrive/teldrive/internal/config"
	"github.com/tgdrive/teldrive/internal/filecache"
	"github.com/tgdrive/teldrive/internal/hash"
	"github.com/tgdrive/teldrive/pkg/models"
	"github.com/tgdrive/teldrive/pkg/types"
	"gorm.io/gorm"
)

const commitChannel = int64(77)

type commitFixture struct {
	a      *apiService
	db     *gorm.DB
	ctx    context.Context
	folder string
	sends  atomic.Int32
	slow   chan struct{} // closed to let a send finish
	nextID atomic.Int32
}

func newCommitFixture(t *testing.T) *commitFixture {
	db := openUploadReplayTestDB(t)
	staging, err := filecache.New(filecache.Config{
		DiskEnabled: true, DiskPath: filepath.Join(t.TempDir(), "staging"), DiskMaxBytes: 1 << 20, DiskTTL: time.Nanosecond,
	}, nil)
	require.NoError(t, err)
	folder := models.File{Name: "in", Type: "folder", MimeType: "drive/folder", UserId: uploadReplayTestUser, Status: "active"}
	require.NoError(t, db.Create(&folder).Error)

	f := &commitFixture{db: db, ctx: userContext(uploadReplayTestUser), folder: folder.ID, slow: make(chan struct{})}
	f.nextID.Store(1000)
	close(f.slow)
	cnf := &config.ServerCmdConfig{}
	f.a = &apiService{
		db: db, cnf: cnf, cache: cache.NewNoopCache(), events: uploadTestEvents{}, uploadStagingCache: staging,
		// Every file here is a single part.
		lookupFileParts: func(_ context.Context, file *models.File) ([]types.Part, error) {
			part := (*file.Parts)[0]
			return []types.Part{{ID: int64(part.ID), Size: *file.Size, DecryptedSize: *file.Size}}, nil
		},
		materializeParts: func(_ context.Context, _ int64, _, _ string, uploads []models.Upload) ([]models.Upload, error) {
			f.sends.Add(1)
			<-f.slow
			for i := range uploads {
				if uploads[i].PartId == 0 {
					uploads[i].PartId = int(f.nextID.Add(1))
					uploads[i].ChannelId = commitChannel
				}
			}
			return uploads, nil
		},
	}
	return f
}

func (f *commitFixture) sendPart(t *testing.T, uploadID, body string) *api.UploadPart {
	t.Helper()
	part, err := f.a.UploadsUpload(f.ctx, &api.UploadsUploadReqWithContentType{
		ContentType: "application/octet-stream", Content: api.UploadsUploadReq{Data: bytes.NewReader([]byte(body))},
	}, api.UploadsUploadParams{
		ID: uploadID, PartNo: 1, ContentLength: int64(len(body)), PartName: "a.bin", FileName: "a.bin",
		ChannelId: api.NewOptInt64(commitChannel),
	})
	require.NoError(t, err)
	return part
}

func (f *commitFixture) create(ctx context.Context, name, uploadID string, size int) (*api.File, error) {
	return f.a.FilesCreate(ctx, &api.FileCreate{
		Name: name, Type: api.FileCreateTypeFile, ParentId: api.NewOptString(f.folder),
		UploadId: api.NewOptString(uploadID), Size: api.NewOptInt64(int64(size)),
		MimeType: api.NewOptString("application/octet-stream"),
		// What a client of the original protocol sends back.
		Parts: []api.Part{{ID: stagedPartID(1)}},
	})
}

func (f *commitFixture) parts(t *testing.T, id string) []api.Part {
	t.Helper()
	var file models.File
	require.NoError(t, f.db.Where("id = ?", id).First(&file).Error)
	require.NotNil(t, file.Parts)
	require.NotNil(t, file.ChannelId)
	require.Equal(t, commitChannel, *file.ChannelId)
	return *file.Parts
}

func TestStagedPartLooksLikeAPartToOldClients(t *testing.T) {
	f := newCommitFixture(t)
	part := f.sendPart(t, "s1", "hello")
	require.Positive(t, part.PartId)
	require.Equal(t, commitChannel, part.ChannelId)
	require.Zero(t, f.sends.Load(), "nothing reaches Telegram before the duplicate check")

	file, err := f.create(f.ctx, "a.bin", "s1", 5)
	require.NoError(t, err)
	require.Equal(t, 1001, f.parts(t, file.ID.Value)[0].ID)
}

func TestDuplicateContentIsNeverSentToTelegram(t *testing.T) {
	f := newCommitFixture(t)
	f.sendPart(t, "s1", "same bytes")
	first, err := f.create(f.ctx, "a.bin", "s1", 10)
	require.NoError(t, err)

	f.sendPart(t, "s2", "same bytes")
	second, err := f.create(f.ctx, "b.bin", "s2", 10)
	require.NoError(t, err)
	require.EqualValues(t, 1, f.sends.Load())
	require.Equal(t, f.parts(t, first.ID.Value)[0].ID, f.parts(t, second.ID.Value)[0].ID)
}

func TestResentPartsAreMatchedByContent(t *testing.T) {
	f := newCommitFixture(t)
	f.sendPart(t, "s1", "version-1")
	file, err := f.create(f.ctx, "a.bin", "s1", 9)
	require.NoError(t, err)
	original := f.parts(t, file.ID.Value)[0].ID

	// Same bytes again (a lost response): answered with the existing message.
	require.Equal(t, original, f.sendPart(t, "s1", "version-1").PartId)

	// New bytes of the same size under the same upload id must win.
	require.True(t, isStagedPartID(f.sendPart(t, "s1", "version-2").PartId))
	file, err = f.create(f.ctx, "a.bin", "s1", 9)
	require.NoError(t, err)
	require.NotEqual(t, original, f.parts(t, file.ID.Value)[0].ID)

	var stored models.File
	require.NoError(t, f.db.Where("id = ?", file.ID.Value).First(&stored).Error)
	hasher := hash.NewBlockHasher()
	_, err = io.WriteString(hasher, "version-2")
	require.NoError(t, err)
	require.Equal(t, hash.SumToHex(hash.ComputeTreeHash(hasher.Sum())), *stored.Hash)
}

func TestCommitOutlivesTheRequestAndRetriesJoinIt(t *testing.T) {
	f := newCommitFixture(t)
	f.a.cnf.TG.Uploads.CommitWait = 30 * time.Millisecond
	f.slow = make(chan struct{})
	f.sendPart(t, "s1", "large file")

	// The first request gives up, as a proxy would.
	ctx, cancel := context.WithCancel(f.ctx)
	_, err := f.create(ctx, "a.bin", "s1", 10)
	cancel()
	var apiErr *apiError
	require.True(t, errors.As(err, &apiErr))
	require.Equal(t, http.StatusServiceUnavailable, apiErr.code, "rclone retries 503, not 409")

	// Deleting the session mid-commit must not pull the data away.
	require.NoError(t, f.a.UploadsDelete(f.ctx, api.UploadsDeleteParams{ID: "s1"}))

	// Retries while it runs must not start a second send.
	var wg sync.WaitGroup
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = f.create(f.ctx, "a.bin", "s1", 10)
		}()
	}
	wg.Wait()
	close(f.slow)

	require.Eventually(t, func() bool { return !f.a.commits.busy(sessionKey(uploadReplayTestUser, "s1")) }, 5*time.Second, 5*time.Millisecond)
	file, err := f.create(f.ctx, "a.bin", "s1", 10)
	require.NoError(t, err)
	require.EqualValues(t, 1, f.sends.Load())
	require.Len(t, f.parts(t, file.ID.Value), 1)
}

func TestConcurrentRetriesOfOnePartKeepItsBytes(t *testing.T) {
	f := newCommitFixture(t)
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			f.sendPart(t, "s1", "retried bytes")
		}()
	}
	wg.Wait()
	stages, err := f.a.cachedUploadStages(f.ctx, uploadReplayTestUser, "s1")
	require.NoError(t, err)
	require.Len(t, stages, 1, "one readable copy, despite an expired cache TTL")
}

// A deleted file's messages are on their way out, so re-sending its bytes under
// the same upload id must keep them rather than point at those messages.
func TestReplayNeverRevivesADeletedFile(t *testing.T) {
	f := newCommitFixture(t)
	f.sendPart(t, "s1", "bytes")
	file, err := f.create(f.ctx, "a.bin", "s1", 5)
	require.NoError(t, err)
	require.NoError(t, f.db.Model(&models.File{}).Where("id = ?", file.ID.Value).Update("status", "pending_deletion").Error)

	require.True(t, isStagedPartID(f.sendPart(t, "s1", "bytes").PartId))
	_, err = f.create(f.ctx, "a.bin", "s1", 5)
	require.NoError(t, err)
	require.EqualValues(t, 2, f.sends.Load())
}

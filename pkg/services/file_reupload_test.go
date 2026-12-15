package services

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tgdrive/teldrive/internal/api"
	"github.com/tgdrive/teldrive/internal/cache"
	"github.com/tgdrive/teldrive/internal/config"
	"github.com/tgdrive/teldrive/internal/crypt"
	"github.com/tgdrive/teldrive/internal/events"
	"github.com/tgdrive/teldrive/internal/hash"
	"github.com/tgdrive/teldrive/internal/utils"
	"github.com/tgdrive/teldrive/pkg/models"
	"github.com/tgdrive/teldrive/pkg/types"
)

type uploadTestEvents struct{ events.EventBroadcaster }

func (uploadTestEvents) Record(events.EventType, int64, *models.Source) {}

func TestReuploadReplacesBrokenPayloadAndClearsCaches(t *testing.T) {
	db := openUploadReplayTestDB(t)
	ctx := uploadIntegrityContext()
	for _, ddl := range []string{
		`CREATE UNIQUE INDEX files_active_name_test ON teldrive.files (name, COALESCE(parent_id, '00000000-0000-0000-0000-000000000000'::uuid), user_id) WHERE status = 'active'`,
		`DROP TABLE IF EXISTS teldrive.thumbnails`,
		`CREATE TABLE teldrive.thumbnails (file_id uuid PRIMARY KEY)`,
	} {
		require.NoError(t, db.Exec(ddl).Error)
	}
	now := time.Now().UTC()
	parent := "11111111-1111-1111-1111-111111111111"
	blocks := make([]byte, 32)
	tree := hash.SumToHex(hash.ComputeTreeHash(blocks))
	broken := testPayloadFile()
	broken.Encrypted, broken.Hash, broken.Status = utils.Ptr(false), &tree, "active"
	broken.ParentId, broken.CreatedAt, broken.UpdatedAt = &parent, &now, &now
	require.NoError(t, db.Create(broken).Error)
	require.NoError(t, db.Exec("INSERT INTO teldrive.thumbnails (file_id) VALUES (?)", broken.ID).Error)
	old := []models.Upload{{UploadId: "repair", UserId: uploadReplayTestUser, PartNo: 1, PartId: 777, ChannelId: 12345, Size: 100}}
	require.NoError(t, recordUploadCommit(db, uploadReplayTestUser, "repair", broken.ID, 100, old))
	fresh := []models.Upload{{UploadId: "repair", UserId: uploadReplayTestUser, Name: broken.Name, PartNo: 1, PartId: 888, ChannelId: 54321, Size: 100, BlockHashes: blocks}}
	require.NoError(t, db.Create(&fresh).Error)
	cacher := cache.NewMemoryCache(1024 * 1024)
	a := &apiService{db: db, cnf: &config.ServerCmdConfig{}, cache: cacher, events: uploadTestEvents{}, lookupFileParts: func(ctx context.Context, f *models.File) ([]types.Part, error) {
		if (*f.Parts)[0].ID == 777 {
			return nil, models.ErrInvalidFile
		}
		return testPayloadLookup(ctx, f)
	}}
	require.NoError(t, cacher.Set(ctx, cache.KeyFile(broken.ID), broken, time.Hour))
	require.NoError(t, cacher.Set(ctx, cache.KeyFileMessages(broken.ID), []types.Part{{ID: 777, Size: 100}}, time.Hour))
	location := cache.KeyFileLocation("test", "bot", broken.ID, 777)
	require.NoError(t, cacher.Set(ctx, location, "stale", time.Hour))
	req := &api.FileCreate{
		Name: broken.Name, Type: api.FileCreateTypeFile, ParentId: api.NewOptString(parent),
		Size: api.NewOptInt64(100), ChannelId: api.NewOptInt64(54321),
		UploadId: api.NewOptString("repair"), Encrypted: api.NewOptBool(false),
	}
	got, err := a.FilesCreate(ctx, req)
	require.NoError(t, err)
	require.Equal(t, broken.ID, got.ID.Value, "repair must preserve shares and links")
	var stored models.File
	require.NoError(t, db.First(&stored, "id = ?", broken.ID).Error)
	require.Nil(t, stored.ReferencedFileId, "an overwrite must never link back to itself")
	require.Equal(t, int64(54321), *stored.ChannelId)
	require.Equal(t, 888, (*stored.Parts)[0].ID)
	var cached models.File
	require.Error(t, cacher.Get(ctx, cache.KeyFile(broken.ID), &cached))
	var cachedParts []types.Part
	require.Error(t, cacher.Get(ctx, cache.KeyFileMessages(broken.ID), &cachedParts))
	var stale string
	require.Error(t, cacher.Get(ctx, location, &stale))
	var thumbnails int64
	require.NoError(t, db.Table("teldrive.thumbnails").Count(&thumbnails).Error)
	require.Zero(t, thumbnails)
	// Lost final response: the repaired commit still replays without reupload.
	got, err = a.FilesCreate(ctx, req)
	require.NoError(t, err)
	require.Equal(t, broken.ID, got.ID.Value)
}

func TestReuploadUpdateRequiresFreshPartsOrVerifiedCommit(t *testing.T) {
	db := openUploadReplayTestDB(t)
	require.NoError(t, db.Exec(`CREATE TABLE IF NOT EXISTS teldrive.thumbnails (file_id uuid PRIMARY KEY)`).Error)
	ctx := uploadIntegrityContext()
	now := time.Now().UTC()
	file := testPayloadFile()
	file.Status, file.Encrypted, file.UpdatedAt = "active", utils.Ptr(false), &now
	require.NoError(t, db.Create(file).Error)
	a := &apiService{db: db, cnf: &config.ServerCmdConfig{}, cache: cache.NewNoopCache(), events: uploadTestEvents{}, lookupFileParts: func(ctx context.Context, f *models.File) ([]types.Part, error) {
		if (*f.Parts)[0].ID == 777 {
			return nil, models.ErrInvalidFile
		}
		return testPayloadLookup(ctx, f)
	}}
	req := &api.FileUpdate{UploadId: api.NewOptString("patch-repair"), Size: api.NewOptInt64(100), ChannelId: api.NewOptInt64(54321), Encrypted: api.NewOptBool(false)}
	_, err := a.FilesUpdate(ctx, req, api.FilesUpdateParams{ID: file.ID})
	require.Error(t, err, "an empty repair session must not leave the broken payload and report success")

	// bclone overwrites existing files through PATCH, not POST /files.
	blocks := make([]byte, 32)
	tree := hash.SumToHex(hash.ComputeTreeHash(blocks))
	canonical := testPayloadFile()
	canonical.Name, canonical.Status, canonical.Hash, canonical.Encrypted = "broken-canonical", "active", &tree, utils.Ptr(false)
	require.NoError(t, db.Create(canonical).Error)
	require.NoError(t, db.Model(file).Update("referenced_file_id", canonical.ID).Error)
	fresh := []models.Upload{{UploadId: "patch-repair", UserId: uploadReplayTestUser, PartNo: 1, PartId: 888, ChannelId: 54321, Size: 100, BlockHashes: blocks}}
	require.NoError(t, db.Create(&fresh).Error)
	got, err := a.FilesUpdate(ctx, req, api.FilesUpdateParams{ID: file.ID})
	require.NoError(t, err)
	require.Equal(t, file.ID, got.ID.Value)
	var stored models.File
	require.NoError(t, db.First(&stored, "id = ?", file.ID).Error)
	require.Nil(t, stored.ReferencedFileId)
	require.Equal(t, 888, (*stored.Parts)[0].ID)
	require.Equal(t, int64(54321), *stored.ChannelId)
	// The repaired file's session must also reconcile a lost PATCH response.
	committed, err := a.committedUploadFile(ctx, uploadReplayTestUser, "patch-repair")
	require.NoError(t, err)
	require.NotNil(t, committed)
	require.Equal(t, file.ID, committed.ID)
	req.Parts = nil // new HTTP request, not the handler's mutated input
	got, err = a.FilesUpdate(ctx, req, api.FilesUpdateParams{ID: file.ID})
	require.NoError(t, err)
	require.Equal(t, file.ID, got.ID.Value)

	// Encrypting the same content must not borrow a plaintext duplicate.
	plain := testPayloadFile()
	plain.Name, plain.Status, plain.Hash, plain.Encrypted = "healthy-plaintext", "active", &tree, utils.Ptr(false)
	(*plain.Parts)[0].ID = 888
	require.NoError(t, db.Create(plain).Error)
	encrypted := []models.Upload{{UploadId: "encrypt-repair", UserId: uploadReplayTestUser, PartNo: 1, PartId: 889, ChannelId: 54321, Size: crypt.EncryptedSize(100), Encrypted: true, Salt: "salt", BlockHashes: blocks}}
	require.NoError(t, db.Create(&encrypted).Error)
	req = &api.FileUpdate{UploadId: api.NewOptString("encrypt-repair"), Size: api.NewOptInt64(100), ChannelId: api.NewOptInt64(54321), Encrypted: api.NewOptBool(true)}
	_, err = a.FilesUpdate(ctx, req, api.FilesUpdateParams{ID: file.ID})
	require.NoError(t, err)
	stored = models.File{}
	require.NoError(t, db.First(&stored, "id = ?", file.ID).Error)
	require.Nil(t, stored.ReferencedFileId)
	require.Equal(t, 889, (*stored.Parts)[0].ID)
	require.NoError(t, stored.ValidateStream())
}

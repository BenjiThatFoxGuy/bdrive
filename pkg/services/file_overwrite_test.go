package services

import (
	"context"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tgdrive/teldrive/internal/api"
	"github.com/tgdrive/teldrive/internal/auth"
	"github.com/tgdrive/teldrive/internal/cache"
	"github.com/tgdrive/teldrive/internal/config"
	"github.com/tgdrive/teldrive/internal/filecache"
	"github.com/tgdrive/teldrive/pkg/models"
	"github.com/tgdrive/teldrive/pkg/types"
	"gorm.io/datatypes"
)

func userContext(id int64) context.Context {
	claims := &types.JWTClaims{}
	claims.Subject = strconv.FormatInt(id, 10)
	return auth.WithClaims(context.Background(), claims)
}

func TestOverwriteWithStagedPartsStoresRealMessages(t *testing.T) {
	db := openUploadReplayTestDB(t)
	staging, err := filecache.New(filecache.Config{
		DiskEnabled: true, DiskPath: filepath.Join(t.TempDir(), "staging"), DiskMaxBytes: 1024, DiskTTL: time.Hour,
	}, nil)
	require.NoError(t, err)

	channel := int64(77)
	size := int64(3)
	file := models.File{
		Name: "notes.txt", Type: "file", MimeType: "text/plain", UserId: uploadReplayTestUser, Status: "active",
		ChannelId: &channel, Size: &size, Parts: ptrParts(11),
	}
	require.NoError(t, db.Create(&file).Error)

	writer, err := staging.StorePinned("k1", 5)
	require.NoError(t, err)
	_, err = writer.Write([]byte("fresh"))
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	require.NoError(t, db.Create(&models.UploadStage{
		UserId: uploadReplayTestUser, UploadId: "ow", PartNo: 1, StageKey: "k1",
		Name: "notes.txt", ChannelId: channel, Size: 5, BlockHashes: []byte{1, 2, 3},
	}).Error)

	sent := 0
	a := &apiService{
		db: db, cnf: &config.ServerCmdConfig{}, cache: cache.NewNoopCache(), events: uploadTestEvents{},
		uploadStagingCache: staging,
		materializeParts: func(_ context.Context, _ int64, _, _ string, uploads []models.Upload) ([]models.Upload, error) {
			sent++
			for i := range uploads {
				uploads[i].PartId = 501 + i
			}
			return uploads, nil
		},
	}
	request := &api.FileUpdate{UploadId: api.NewOptString("ow"), Size: api.NewOptInt64(5)}

	// Another user must not be able to overwrite the file, or send anything.
	_, err = a.FilesUpdate(userContext(uploadReplayTestUser+1), &api.FileUpdate{Size: api.NewOptInt64(5), Parts: []api.Part{{ID: 9}}}, api.FilesUpdateParams{ID: file.ID})
	require.Error(t, err)

	_, err = a.FilesUpdate(userContext(uploadReplayTestUser), request, api.FilesUpdateParams{ID: file.ID})
	require.NoError(t, err)
	require.Equal(t, 1, sent)

	var stored models.File
	require.NoError(t, db.Where("id = ?", file.ID).First(&stored).Error)
	require.Equal(t, 501, (*stored.Parts)[0].ID)

	// A client naming a part that is not on Telegram is refused.
	_, err = a.FilesUpdate(userContext(uploadReplayTestUser), &api.FileUpdate{Size: api.NewOptInt64(5), Parts: []api.Part{{ID: 0}}}, api.FilesUpdateParams{ID: file.ID})
	require.Error(t, err)
	require.NoError(t, db.Where("id = ?", file.ID).First(&stored).Error)
	require.Equal(t, 501, (*stored.Parts)[0].ID)
}

func ptrParts(ids ...int) *datatypes.JSONSlice[api.Part] {
	parts := make([]api.Part, len(ids))
	for i, id := range ids {
		parts[i] = api.Part{ID: id}
	}
	slice := datatypes.NewJSONSlice(parts)
	return &slice
}

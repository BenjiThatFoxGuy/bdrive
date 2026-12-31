package services

import (
	"context"
	"io"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tgdrive/teldrive/internal/api"
	"github.com/tgdrive/teldrive/internal/auth"
	"github.com/tgdrive/teldrive/internal/config"
	"github.com/tgdrive/teldrive/internal/filecache"
	"github.com/tgdrive/teldrive/pkg/models"
	"github.com/tgdrive/teldrive/pkg/types"
)

func TestUploadPartsByIDResumesStagedUploadAfterCacheRestart(t *testing.T) {
	db := openUploadReplayTestDB(t)
	userID := uploadReplayTestUser
	claims := &types.JWTClaims{}
	claims.Subject = strconv.FormatInt(userID, 10)
	ctx := auth.WithClaims(context.Background(), claims)

	cacheConfig := filecache.Config{
		MemoryEnabled: true, MemoryMaxBytes: 4, MemoryMaxFileByte: 4, MemoryTTL: time.Hour,
		DiskEnabled: true, DiskPath: filepath.Join(t.TempDir(), "staging"), DiskMaxBytes: 1024, DiskTTL: time.Hour,
	}
	staging, err := filecache.New(cacheConfig, nil)
	require.NoError(t, err)
	const uploadID = "server-retry-session"
	const body = "retry the staged bytes"
	stageKey := uploadStageKey(userID, uploadID, 1)
	writer, err := staging.StorePinned(stageKey, int64(len(body)))
	require.NoError(t, err)
	_, err = writer.Write([]byte(body))
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	require.NoError(t, db.Create(&models.UploadStage{
		UserId: userID, UploadId: uploadID, PartNo: 1, StageKey: stageKey,
		Name: "retry.bin", Size: int64(len(body)), BlockHashes: []byte{1, 2, 3},
	}).Error)

	// A newly constructed cache models a bdrive process restart. The endpoint
	// must expose the durable session record without contacting Telegram.
	restarted, err := filecache.New(cacheConfig, nil)
	require.NoError(t, err)
	a := &apiService{db: db, cnf: &config.ServerCmdConfig{}, uploadStagingCache: restarted}
	parts, err := a.UploadsPartsById(ctx, api.UploadsPartsByIdParams{ID: uploadID})
	require.NoError(t, err)
	require.Len(t, parts, 1)
	require.Equal(t, 1, parts[0].PartNo)
	require.Equal(t, stagedPartID(1), parts[0].PartId, "staged parts carry a positive placeholder id")
	require.Equal(t, int64(len(body)), parts[0].Size)

	entry, ok := restarted.OpenPinned(stageKey)
	require.True(t, ok, "retry data must still be available to bdrive")
	defer entry.Close()
	got, err := io.ReadAll(entry)
	require.NoError(t, err)
	require.Equal(t, body, string(got))
}

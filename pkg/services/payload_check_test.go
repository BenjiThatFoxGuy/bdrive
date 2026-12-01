package services

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tgdrive/teldrive/internal/api"
	"github.com/tgdrive/teldrive/internal/utils"
	"github.com/tgdrive/teldrive/pkg/models"
	"github.com/tgdrive/teldrive/pkg/types"
	"gorm.io/datatypes"
)

func testPayloadFile() *models.File {
	return &models.File{
		Name: "song.flac", Type: "file", UserId: uploadReplayTestUser,
		Size: utils.Ptr(int64(100)), ChannelId: utils.Ptr(int64(12345)),
		Parts: utils.Ptr(datatypes.NewJSONSlice([]api.Part{{ID: 777}})),
	}
}

func testPayloadLookup(_ context.Context, file *models.File) ([]types.Part, error) {
	parts := make([]types.Part, len(*file.Parts))
	for i, part := range *file.Parts {
		parts[i] = types.Part{ID: int64(part.ID), Size: 100, DecryptedSize: 100, Salt: part.Salt.Value}
	}
	return parts, nil
}

func TestPayloadCheckRejectsLossWithoutPanicking(t *testing.T) {
	for _, tc := range []struct {
		name  string
		file  *models.File
		parts []types.Part
	}{
		{"nil file", nil, nil},
		{"missing size", &models.File{}, nil},
		{"missing Telegram message", testPayloadFile(), nil},
		{"truncated part", testPayloadFile(), []types.Part{{ID: 777, Size: 99}}},
		{"wrong message", testPayloadFile(), []types.Part{{ID: 778, Size: 100}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &apiService{lookupFileParts: func(ctx context.Context, _ *models.File) ([]types.Part, error) {
				_, bounded := ctx.Deadline()
				require.True(t, bounded)
				return tc.parts, nil
			}}
			require.ErrorIs(t, a.checkFilePayload(context.Background(), tc.file), models.ErrInvalidFile)
		})
	}
	a := &apiService{lookupFileParts: testPayloadLookup}
	require.NoError(t, a.checkFilePayload(context.Background(), testPayloadFile()))
	// Zero-byte files are valid without parts or a Telegram client.
	require.NoError(t, (&apiService{}).checkFilePayload(context.Background(), &models.File{Type: "file", Size: utils.Ptr(int64(0))}))
}

func TestPayloadCheckUnavailableIsNotCorruption(t *testing.T) {
	unavailable := errors.New("network is down")
	a := &apiService{lookupFileParts: func(context.Context, *models.File) ([]types.Part, error) {
		return nil, unavailable
	}}
	err := a.checkFilePayload(context.Background(), testPayloadFile())
	require.ErrorIs(t, err, unavailable)
	require.NotErrorIs(t, err, models.ErrInvalidFile)
	a.lookupFileParts = func(context.Context, *models.File) ([]types.Part, error) { panic("failed transport") }
	require.NotPanics(t, func() {
		err := a.checkFilePayload(context.Background(), testPayloadFile())
		require.Error(t, err)
		require.NotErrorIs(t, err, models.ErrInvalidFile)
	})
}

package services

import (
	"io"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tgdrive/teldrive/internal/filecache"
	"github.com/tgdrive/teldrive/pkg/models"
)

func TestOpenStagedUploadRangeReadsAcrossParts(t *testing.T) {
	staging, err := filecache.New(filecache.Config{
		DiskEnabled: true, DiskPath: filepath.Join(t.TempDir(), "staging"),
		DiskMaxBytes: 1024, DiskMaxFileByte: 1024, DiskTTL: time.Hour,
	}, nil)
	require.NoError(t, err)

	stages := make([]models.UploadStage, 0, 2)
	for partNo, body := range []string{"hello", " world"} {
		partNo++
		key := uploadStageKey(123, "range-session", partNo)
		writer, err := staging.StorePinned(key, int64(len(body)))
		require.NoError(t, err)
		_, err = io.WriteString(writer, body)
		require.NoError(t, err)
		require.NoError(t, writer.Close())
		stages = append(stages, models.UploadStage{
			UserId: 123, UploadId: "range-session", PartNo: partNo,
			StageKey: key, Size: int64(len(body)),
		})
	}

	reader, err := openStagedUploadRange(staging, stages, 3, 8)
	require.NoError(t, err)
	defer reader.Close()
	got, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.Equal(t, "lo wor", string(got))
}

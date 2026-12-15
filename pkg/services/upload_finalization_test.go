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

func TestCanDeferUploadFinalizationRequiresDurablePlainStaging(t *testing.T) {
	uploads := []models.Upload{
		{PartNo: 1, PartId: 0, Size: 5},
		{PartNo: 2, PartId: 0, Size: 6},
	}
	stages := []models.UploadStage{
		{PartNo: 1, StageKey: "part-1", Size: 5},
		{PartNo: 2, StageKey: "part-2", Size: 6},
	}

	if !canDeferUploadFinalization(true, false, 11, false, true, uploads, stages) {
		t.Fatal("complete, durable, unencrypted staged upload should be deferred")
	}

	cases := []struct {
		name       string
		requested  bool
		encrypted  bool
		size       int64
		direct     bool
		durable    bool
		uploads    []models.Upload
		stages     []models.UploadStage
	}{
		{name: "not requested", requested: false, size: 11, durable: true, uploads: uploads, stages: stages},
		{name: "encrypted", requested: true, encrypted: true, size: 11, durable: true, uploads: uploads, stages: stages},
		{name: "zero size", requested: true, size: 0, durable: true, uploads: uploads, stages: stages},
		{name: "direct parts", requested: true, size: 11, direct: true, durable: true, uploads: uploads, stages: stages},
		{name: "not durable", requested: true, size: 11, durable: false, uploads: uploads, stages: stages},
		{name: "missing stage", requested: true, size: 11, durable: true, uploads: uploads, stages: stages[:1]},
		{name: "materialized telegram part", requested: true, size: 11, durable: true, uploads: []models.Upload{{PartNo: 1, PartId: 9, Size: 11}}, stages: stages[:1]},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if canDeferUploadFinalization(tc.requested, tc.encrypted, tc.size, tc.direct, tc.durable, tc.uploads, tc.stages) {
				t.Fatal("ineligible upload was deferred")
			}
		})
	}
}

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

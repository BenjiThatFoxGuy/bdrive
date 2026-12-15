package services

import (
	"errors"
	"fmt"
	"io"

	"github.com/tgdrive/teldrive/internal/filecache"
	"github.com/tgdrive/teldrive/pkg/models"
)

func canDeferUploadFinalization(requested, encrypted bool, declaredSize int64, directParts, durable bool, uploads []models.Upload, stages []models.UploadStage) bool {
	if !requested || encrypted || declaredSize <= 0 || directParts || !durable || len(uploads) == 0 || len(uploads) != len(stages) {
		return false
	}

	var total int64
	for i, upload := range uploads {
		stage := stages[i]
		if upload.PartNo != i+1 || stage.PartNo != i+1 || upload.PartId != 0 || stage.StageKey == "" ||
			upload.Encrypted || stage.Encrypted || upload.Size <= 0 || upload.Size != stage.Size {
			return false
		}
		total += upload.Size
	}
	return total == declaredSize
}

// openStagedUploadRange streams an inclusive byte range from the pinned staged
// parts without assembling the full upload in memory.
func openStagedUploadRange(cache *filecache.Cache, stages []models.UploadStage, start, end int64) (io.ReadCloser, error) {
	if cache == nil || start < 0 || end < start || len(stages) == 0 {
		return nil, errors.New("invalid staged upload range")
	}

	var total int64
	for i, stage := range stages {
		if stage.PartNo != i+1 || stage.Size <= 0 || stage.StageKey == "" {
			return nil, fmt.Errorf("invalid staged upload part %d", i+1)
		}
		total += stage.Size
	}
	if end >= total {
		return nil, fmt.Errorf("staged upload range %d-%d exceeds size %d", start, end, total)
	}

	var readers []io.Reader
	var closers []io.Closer
	var offset int64
	for _, stage := range stages {
		partStart := offset
		partEnd := offset + stage.Size - 1
		offset += stage.Size
		if partEnd < start || partStart > end {
			continue
		}

		entry, ok := cache.OpenPinned(stage.StageKey)
		if !ok {
			closeAll(closers)
			return nil, fmt.Errorf("staged upload part %d is unavailable", stage.PartNo)
		}
		if entry.Size != stage.Size {
			_ = entry.Close()
			closeAll(closers)
			return nil, fmt.Errorf("staged upload part %d size mismatch", stage.PartNo)
		}
		localStart := int64(0)
		if start > partStart {
			localStart = start - partStart
		}
		localEnd := stage.Size - 1
		if end < partEnd {
			localEnd = end - partStart
		}
		if _, err := entry.Seek(localStart, io.SeekStart); err != nil {
			_ = entry.Close()
			closeAll(closers)
			return nil, fmt.Errorf("seek staged upload part %d: %w", stage.PartNo, err)
		}
		readers = append(readers, io.LimitReader(entry, localEnd-localStart+1))
		closers = append(closers, entry)
	}

	return &stagedRangeReadCloser{reader: io.MultiReader(readers...), closers: closers}, nil
}

type stagedRangeReadCloser struct {
	reader  io.Reader
	closers []io.Closer
}

func (r *stagedRangeReadCloser) Read(p []byte) (int, error) { return r.reader.Read(p) }

func (r *stagedRangeReadCloser) Close() error { return closeAll(r.closers) }

func closeAll(closers []io.Closer) error {
	var first error
	for _, closer := range closers {
		if err := closer.Close(); err != nil && first == nil {
			first = err
		}
	}
	return first
}

package activity

import (
	"errors"
	"testing"
	"time"
)

func TestTrackerScopesProgressAndRemovesFinishedOperations(t *testing.T) {
	tracker := New()
	id := tracker.Start(Operation{
		UserID:     12,
		Kind:       "download",
		Source:     "rclone",
		Phase:      "telegram-download",
		BytesTotal: 1024,
	})
	tracker.Update(id, func(op *Operation) {
		op.BytesDone = 512
		op.PartNo = 2
	})

	got := tracker.Snapshot(12)
	if len(got) != 1 {
		t.Fatalf("Snapshot(12) returned %d operations, want 1", len(got))
	}
	if got[0].ID != id || got[0].BytesDone != 512 || got[0].PartNo != 2 {
		t.Fatalf("unexpected operation snapshot: %+v", got[0])
	}
	if other := tracker.Snapshot(13); len(other) != 0 {
		t.Fatalf("Snapshot(13) leaked %d operations", len(other))
	}

	tracker.Finish(id)
	if got := tracker.Snapshot(12); len(got) != 0 {
		t.Fatalf("finished operation remained visible: %+v", got)
	}
}

func TestCancelOnlyCancelsOwnedActivePreloads(t *testing.T) {
	tracker := New()
	cancelled := false
	id := tracker.StartCancelable(Operation{UserID: 41, Kind: "download", Phase: "preload-queued"}, func() { cancelled = true })
	if tracker.Cancel(id, 42) || tracker.Cancel("missing", 41) {
		t.Fatal("cancelled an unowned or unknown preload")
	}
	if !tracker.Cancel(id, 41) || !cancelled {
		t.Fatal("owner could not cancel preload")
	}
	if tracker.Cancel(id, 41) {
		t.Fatal("same preload was cancelled twice")
	}
}

func TestCancelRejectsNonPreloadOperations(t *testing.T) {
	tracker := New()
	cancelled := false
	id := tracker.StartCancelable(Operation{UserID: 41, Kind: "download"}, func() { cancelled = true })
	if tracker.Cancel(id, 41) || cancelled {
		t.Fatal("cancelled a non-preload operation")
	}
}

func TestTrackerKeepsErrorsOnlyForShortTTL(t *testing.T) {
	now := time.Date(2026, 12, 21, 13, 0, 0, 0, time.UTC)
	tracker := New()
	tracker.now = func() time.Time { return now }
	tracker.errorTTL = 5 * time.Second
	id := tracker.Start(Operation{UserID: 12, Kind: "upload-part", Phase: "telegram-upload"})
	tracker.Fail(id, errors.New("telegram rejected part"))

	got := tracker.Snapshot(12)
	if len(got) != 1 || got[0].Error != "telegram rejected part" {
		t.Fatalf("error should be visible briefly: %+v", got)
	}

	now = now.Add(6 * time.Second)
	if got := tracker.Snapshot(12); len(got) != 0 {
		t.Fatalf("expired error remained visible: %+v", got)
	}
}

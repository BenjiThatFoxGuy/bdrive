package activity

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestHistoryStallsAndNotes(t *testing.T) {
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	tracker := New()
	tracker.now = func() time.Time { return now }

	commit := tracker.Start(Operation{UserID: 1, Kind: "upload-commit", Phase: "sending-to-telegram", BytesTotal: 1000})
	part := tracker.Start(Operation{UserID: 1, Kind: "upload-part", Quiet: true})
	ctx := WithOperation(WithOperation(context.Background(), tracker, commit), tracker, part)

	now = now.Add(2 * time.Second)
	tracker.Update(commit, func(op *Operation) { op.BytesDone = 400 })
	require.EqualValues(t, 200, tracker.Snapshot(1)[0].BytesPerSecond)

	now = now.Add(40 * time.Second)
	Note(ctx, "Telegram asked us to wait 40s")
	for _, op := range tracker.Snapshot(1) {
		require.Equal(t, "Telegram asked us to wait 40s", op.Detail)
	}
	require.Equal(t, 40, tracker.Snapshot(1)[0].IdleSeconds, "a note is not progress")

	tracker.Update(commit, func(op *Operation) { op.BytesDone = 500 })
	require.Empty(t, tracker.Snapshot(1)[0].Detail, "progress clears the wait note")

	tracker.Finish(part)
	tracker.Finish(commit)
	failed := tracker.Start(Operation{UserID: 1, Kind: "stream"})
	tracker.Fail(failed, errors.New("boom"))
	tracker.Finish(failed)
	gone := tracker.Start(Operation{UserID: 1, Kind: "stream"})
	tracker.Fail(gone, context.Canceled)

	recent := tracker.Recent(1)
	require.Len(t, recent, 2, "quiet and cancelled work is not listed")
	require.Equal(t, "boom", recent[0].Error)
	require.Equal(t, "done", recent[1].Phase)
	require.Empty(t, tracker.Recent(2))

	now = now.Add(2 * time.Hour)
	require.Empty(t, tracker.Recent(1))
}

package services

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tgdrive/teldrive/internal/activity"
	"github.com/tgdrive/teldrive/internal/api"
)

func TestActivityFollowsAnUploadFromPendingToHistory(t *testing.T) {
	f := newCommitFixture(t)
	f.a.activity = activity.New()

	f.sendPart(t, "s1", "same bytes")
	snapshot, err := f.a.ActivitySnapshot(f.ctx)
	require.NoError(t, err)
	require.Len(t, snapshot.Pending, 1)
	require.Equal(t, "s1", snapshot.Pending[0].UploadId)
	require.EqualValues(t, 10, snapshot.Pending[0].Bytes)
	require.Empty(t, snapshot.Recent, "staged parts alone are not history")

	_, err = f.create(f.ctx, "a.bin", "s1", 10)
	require.NoError(t, err)
	f.sendPart(t, "s2", "same bytes")
	_, err = f.create(f.ctx, "b.bin", "s2", 10)
	require.NoError(t, err)

	snapshot, err = f.a.ActivitySnapshot(f.ctx)
	require.NoError(t, err)
	require.Empty(t, snapshot.Operations)
	require.Empty(t, snapshot.Pending)
	require.Len(t, snapshot.Recent, 2)
	newest := snapshot.Recent[0]
	require.Equal(t, api.ActivityKindUploadCommit, newest.Kind)
	require.Equal(t, "b.bin", newest.FileName.Value)
	require.Equal(t, "done", newest.Phase)
	require.Contains(t, newest.Detail.Value, "nothing sent to Telegram")
	require.EqualValues(t, 10, newest.BytesDone)

	// A failed create shows up with its reason.
	_, err = f.create(f.ctx, "c.bin", "missing", 10)
	require.Error(t, err)
	snapshot, err = f.a.ActivitySnapshot(f.ctx)
	require.NoError(t, err)
	require.Contains(t, snapshot.Recent[0].Error.Value, "no parts")
}

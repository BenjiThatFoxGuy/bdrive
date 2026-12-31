package services

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tgdrive/teldrive/internal/api"
)

func TestDiscardStopsTheCommitAndBlocksNewOnes(t *testing.T) {
	var jobs commitJobs
	stopped := make(chan struct{})
	slow := func(ctx context.Context) (*api.File, error) {
		<-ctx.Done()
		close(stopped)
		return nil, ctx.Err()
	}
	_, err := jobs.run(context.Background(), "7|s", "create", time.Millisecond, slow)
	require.ErrorIs(t, err, errCommitRunning)
	require.Equal(t, "running", jobs.statuses(7)["s"].State)
	require.Empty(t, jobs.statuses(8), "other users see nothing")

	release := jobs.discard("7|s")
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("the running commit was not cancelled")
	}
	require.Eventually(t, func() bool { return !jobs.busy("7|s") }, time.Second, time.Millisecond)
	_, err = jobs.run(context.Background(), "7|s", "create", time.Second, slow)
	require.ErrorIs(t, err, errDiscarding)
	release()

	// Nothing stale is left behind for the next upload with this id.
	require.Empty(t, jobs.statuses(7))
	boom := errors.New("boom")
	_, err = jobs.run(context.Background(), "7|s", "create", time.Second, func(context.Context) (*api.File, error) { return nil, boom })
	require.ErrorIs(t, err, boom)
	require.Equal(t, "failed", jobs.statuses(7)["s"].State)
	require.Equal(t, "boom", jobs.statuses(7)["s"].Error)
}

func TestDiagnosticsNeedCredentials(t *testing.T) {
	f := newCommitFixture(t)
	w := httptest.NewRecorder()
	f.a.UploadRecoveryRouter().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/diagnostics", nil))
	require.Equal(t, http.StatusUnauthorized, w.Code)
	require.False(t, json.Valid(w.Body.Bytes()))
}

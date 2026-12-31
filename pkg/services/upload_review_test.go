package services

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/gotd/td/tgerr"
	"github.com/stretchr/testify/require"
	"github.com/tgdrive/teldrive/internal/api"
	"github.com/tgdrive/teldrive/pkg/models"
)

func TestNoFallbackOnceInputWasRead(t *testing.T) {
	a := &apiService{}
	revoked := tgerr.New(401, "AUTH_KEY_UNREGISTERED")
	candidates := []telegramClientCandidate{{}, {}}

	runs := 0
	err := a.runTelegramWithAuthFallback(context.Background(), candidates, func(context.Context, telegramClientCandidate) error {
		runs++
		return revoked
	})
	require.ErrorIs(t, err, revoked)
	require.Equal(t, 2, runs)

	runs = 0
	err = a.runTelegramWithAuthFallback(context.Background(), candidates, func(context.Context, telegramClientCandidate) error {
		runs++
		return inputConsumed{revoked}
	})
	require.ErrorIs(t, err, revoked)
	require.Equal(t, 1, runs, "a half-read body must not be sent again")
}

func TestUnwatchedCommitFailureReachesTheNextRetry(t *testing.T) {
	var jobs commitJobs
	release := make(chan struct{})
	boom := errors.New("telegram said no")
	runs := 0
	fail := func(context.Context) (*api.File, error) {
		runs++
		<-release
		return nil, boom
	}

	_, err := jobs.run(context.Background(), "s", "create", time.Millisecond, fail)
	require.ErrorIs(t, err, errCommitRunning)
	close(release)
	require.Eventually(t, func() bool { return !jobs.busy("s") }, time.Second, time.Millisecond)

	_, err = jobs.run(context.Background(), "s", "create", time.Second, fail)
	require.ErrorIs(t, err, boom)
	require.Equal(t, 1, runs)

	// Collected once; the retry after that tries again.
	_, err = jobs.run(context.Background(), "s", "create", time.Second, fail)
	require.ErrorIs(t, err, boom)
	require.Equal(t, 2, runs)
}

func TestNewerStagedBytesBeatAnOlderSentPart(t *testing.T) {
	stage := models.UploadStage{Size: 3, BlockHashes: []byte("new")}
	require.True(t, supersedes(stage, models.Upload{Size: 3, BlockHashes: []byte("old")}))
	require.False(t, supersedes(stage, models.Upload{Size: 3, BlockHashes: []byte("new")}))
	require.True(t, supersedes(stage, models.Upload{Size: 3}), "missing hashes cannot prove equality")
}

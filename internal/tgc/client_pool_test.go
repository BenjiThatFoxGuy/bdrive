package tgc

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gotd/td/telegram"
	"github.com/gotd/td/tgerr"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func testPool(dial dialFunc) *ClientPool {
	return &ClientPool{
		entries: map[string]*pooledClient{}, logger: zap.NewNop(), dial: dial,
		connectTimeout: time.Second, idleTimeout: time.Minute, failureTTL: 50 * time.Millisecond,
		stop: make(chan struct{}),
	}
}

func healthyDial(dials *atomic.Int32) dialFunc {
	return func(context.Context, int64, string, string) (*telegram.Client, func(context.Context, func()) error, error) {
		dials.Add(1)
		return &telegram.Client{}, func(ctx context.Context, ready func()) error {
			ready()
			<-ctx.Done()
			return ctx.Err()
		}, nil
	}
}

func TestPoolSharesLeasesAndEvictsDeadCredentials(t *testing.T) {
	var dials atomic.Int32
	p := testPool(healthyDial(&dials))
	defer p.Close()

	ctx, cancel := context.WithCancel(context.Background())
	first, err := p.GetClient(ctx, 1, "7:secret")
	require.NoError(t, err)
	second, err := p.GetClient(ctx, 1, "7:secret")
	require.NoError(t, err)
	require.Same(t, first, second)
	require.EqualValues(t, 1, dials.Load())
	require.Equal(t, 2, p.Status(1)[0].InUse)

	// In use: never closed, however old.
	p.closeIdle(time.Now().Add(time.Hour))
	require.Len(t, p.Status(1), 1)

	p.ReportError(first, errors.New("network wobble"))
	require.Len(t, p.Status(1), 1)
	p.ReportError(first, tgerr.New(401, "AUTH_KEY_UNREGISTERED"))
	require.Empty(t, p.Status(1))

	third, err := p.GetClient(ctx, 1, "7:secret")
	require.NoError(t, err)
	require.NotSame(t, first, third)

	cancel()
	require.Eventually(t, func() bool { return p.Status(1)[0].InUse == 0 }, time.Second, time.Millisecond)
	p.closeIdle(time.Now().Add(time.Hour))
	require.Empty(t, p.Status(1))
}

func TestPoolWaiterHonoursItsOwnContext(t *testing.T) {
	p := testPool(func(context.Context, int64, string, string) (*telegram.Client, func(context.Context, func()) error, error) {
		return &telegram.Client{}, func(ctx context.Context, _ func()) error { <-ctx.Done(); return ctx.Err() }, nil
	})
	defer p.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, err := p.GetClient(ctx, 1, "7:secret")
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestPoolFailedConnectIsBrieflyCachedThenRetried(t *testing.T) {
	var dials atomic.Int32
	p := testPool(func(context.Context, int64, string, string) (*telegram.Client, func(context.Context, func()) error, error) {
		dials.Add(1)
		return nil, nil, errors.New("boom")
	})
	defer p.Close()
	for range 3 {
		_, err := p.GetClient(context.Background(), 1, "7:secret")
		require.ErrorContains(t, err, "boom")
	}
	require.EqualValues(t, 1, dials.Load())
	time.Sleep(60 * time.Millisecond)
	_, err := p.GetClient(context.Background(), 1, "7:secret")
	require.Error(t, err)
	require.EqualValues(t, 2, dials.Load())
}

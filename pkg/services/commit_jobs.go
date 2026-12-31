package services

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/tgdrive/teldrive/internal/api"
	"github.com/tgdrive/teldrive/internal/logging"
	"go.uber.org/zap"
)

// Committing a staged upload sends the whole file to Telegram, which can take
// far longer than any client or proxy will hold a request open. The work
// therefore belongs to the server: it is detached from the request, a retry
// joins the run already in progress, and it finishes even if nobody is waiting.

const defaultCommitWait = 80 * time.Second

var errCommitRunning = errors.New("upload is still being committed to Telegram; retry to get the result")

type commitJobs struct {
	mu       sync.Mutex
	running  map[string]*commitJob
	sessions map[string]int // running jobs per upload session
	locks    keyedMutex
}

type commitJob struct {
	done chan struct{}
	file *api.File
	err  error
}

// busy reports whether a commit for the session is in progress.
func (c *commitJobs) busy(session string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sessions[session] > 0
}

// run starts fn, or joins the identical run already going, and waits up to wait
// for it. Jobs for one session never overlap.
func (c *commitJobs) run(ctx context.Context, session, request string, wait time.Duration, fn func(context.Context) (*api.File, error)) (*api.File, error) {
	key := session + "|" + request
	c.mu.Lock()
	job := c.running[key]
	if job == nil {
		if c.running == nil {
			c.running = map[string]*commitJob{}
			c.sessions = map[string]int{}
		}
		job = &commitJob{done: make(chan struct{})}
		c.running[key] = job
		c.sessions[session]++
		go c.execute(context.WithoutCancel(ctx), session, key, job, fn)
	}
	c.mu.Unlock()

	if wait <= 0 {
		wait = defaultCommitWait
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-job.done:
		return job.file, job.err
	case <-timer.C:
		return nil, &apiError{err: errCommitRunning, code: http.StatusConflict}
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (c *commitJobs) execute(parent context.Context, session, key string, job *commitJob, fn func(context.Context) (*api.File, error)) {
	// Cancelling on the way out releases the Telegram client leases.
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	defer func() {
		if r := recover(); r != nil {
			job.err = &apiError{err: fmt.Errorf("commit failed: %v", r)}
		}
		if job.err != nil {
			logging.FromContext(ctx).Warn("upload.commit_failed", zap.String("session", session), zap.Error(job.err))
		}
		c.mu.Lock()
		delete(c.running, key)
		if c.sessions[session]--; c.sessions[session] == 0 {
			delete(c.sessions, session)
		}
		c.mu.Unlock()
		close(job.done)
	}()

	unlock := c.locks.lock(session)
	defer unlock()
	job.file, job.err = fn(ctx)
}

// keyedMutex hands out one mutex per key and forgets it once unused.
type keyedMutex struct {
	mu    sync.Mutex
	locks map[string]*keyedEntry
}

type keyedEntry struct {
	mu   sync.Mutex
	refs int
}

func (k *keyedMutex) lock(key string) func() {
	k.mu.Lock()
	if k.locks == nil {
		k.locks = map[string]*keyedEntry{}
	}
	entry := k.locks[key]
	if entry == nil {
		entry = &keyedEntry{}
		k.locks[key] = entry
	}
	entry.refs++
	k.mu.Unlock()
	entry.mu.Lock()
	return func() {
		entry.mu.Unlock()
		k.mu.Lock()
		if entry.refs--; entry.refs == 0 {
			delete(k.locks, key)
		}
		k.mu.Unlock()
	}
}

func sessionKey(userID int64, uploadID string) string {
	return fmt.Sprintf("%d|%s", userID, uploadID)
}

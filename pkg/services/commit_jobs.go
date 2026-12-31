package services

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/tgdrive/teldrive/internal/activity"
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
	failed   map[string]failedCommit
	ditching map[string]bool         // sessions being discarded
	status   map[string]commitStatus // latest attempt per session, in memory only
	locks    keyedMutex
}

// commitStatus is the latest attempt to commit a session, for diagnostics.
type commitStatus struct {
	State      string     `json:"state"` // running, failed or done
	StartedAt  time.Time  `json:"startedAt"`
	FinishedAt *time.Time `json:"finishedAt,omitempty"`
	Attempts   int        `json:"attempts"`
	Error      string     `json:"error,omitempty"`
}

const commitStatusTTL = 24 * time.Hour

var errDiscarding = errors.New("this upload is being discarded")

// How long a failure waits for a retry to collect it.
const failedCommitTTL = 10 * time.Minute

type failedCommit struct {
	err error
	at  time.Time
}

type commitJob struct {
	cancel  context.CancelFunc
	waiting int // requests blocked on done, guarded by commitJobs.mu
	done    chan struct{}
	file    *api.File
	err     error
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
	if c.ditching[session] {
		c.mu.Unlock()
		return nil, &apiError{err: errDiscarding, code: http.StatusConflict}
	}
	job := c.running[key]
	if last, ok := c.failed[key]; job == nil && ok {
		delete(c.failed, key)
		if time.Since(last.at) < failedCommitTTL {
			c.mu.Unlock()
			return nil, last.err
		}
	}
	if job == nil {
		if c.running == nil {
			c.running = map[string]*commitJob{}
			c.sessions = map[string]int{}
		}
		jobCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		job = &commitJob{done: make(chan struct{}), cancel: cancel}
		c.running[key] = job
		c.sessions[session]++
		c.started(session)
		go c.execute(jobCtx, session, key, job, fn)
	}
	job.waiting++
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		job.waiting--
		c.mu.Unlock()
	}()

	if wait <= 0 {
		wait = defaultCommitWait
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-job.done:
		return job.file, job.err
	case <-timer.C:
		return nil, &apiError{err: errCommitRunning, code: http.StatusServiceUnavailable}
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (c *commitJobs) execute(ctx context.Context, session, key string, job *commitJob, fn func(context.Context) (*api.File, error)) {
	// Cancelling on the way out releases the Telegram client leases.
	defer job.cancel()
	defer func() {
		if r := recover(); r != nil {
			job.err = &apiError{err: fmt.Errorf("commit failed: %v", r)}
		}
		if job.err != nil {
			logging.FromContext(ctx).Warn("upload.commit_failed", zap.String("session", session), zap.Error(job.err))
		}
		c.mu.Lock()
		c.finished(session, job.err)
		delete(c.running, key)
		// Otherwise a retry would start the whole send again, and a commit
		// that always fails after the wait would be retried for ever.
		if job.err != nil && job.waiting == 0 {
			if c.failed == nil {
				c.failed = map[string]failedCommit{}
			}
			for k, last := range c.failed {
				if time.Since(last.at) >= failedCommitTTL {
					delete(c.failed, k)
				}
			}
			c.failed[key] = failedCommit{err: job.err, at: time.Now()}
		}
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

// started and finished must be called with mu held.
func (c *commitJobs) started(session string) {
	if c.status == nil {
		c.status = map[string]commitStatus{}
	}
	for k, s := range c.status {
		if s.FinishedAt != nil && time.Since(*s.FinishedAt) > commitStatusTTL {
			delete(c.status, k)
		}
	}
	last := c.status[session]
	c.status[session] = commitStatus{State: "running", StartedAt: time.Now(), Attempts: last.Attempts + 1, Error: last.Error}
}

func (c *commitJobs) finished(session string, err error) {
	s, ok := c.status[session]
	if !ok {
		return
	}
	now := time.Now()
	s.State, s.FinishedAt, s.Error = "done", &now, ""
	if err != nil {
		s.State, s.Error = "failed", activity.SafeError(err.Error())
	}
	c.status[session] = s
}

// statuses returns the latest attempt for each of the user's sessions.
func (c *commitJobs) statuses(userID int64) map[string]commitStatus {
	prefix := fmt.Sprintf("%d|", userID)
	c.mu.Lock()
	defer c.mu.Unlock()
	out := map[string]commitStatus{}
	for k, s := range c.status {
		if id, ok := strings.CutPrefix(k, prefix); ok {
			out[id] = s
		}
	}
	return out
}

// discard stops any commit for the session and keeps new ones from starting
// until the returned function is called.
func (c *commitJobs) discard(session string) (release func()) {
	c.mu.Lock()
	if c.ditching == nil {
		c.ditching = map[string]bool{}
	}
	c.ditching[session] = true
	var stopping []chan struct{}
	for k, job := range c.running {
		if strings.HasPrefix(k, session+"|") {
			job.cancel()
			stopping = append(stopping, job.done)
		}
	}
	c.mu.Unlock()
	return func() {
		// A cancelled job records its outcome before done closes: forget it after.
		for _, done := range stopping {
			<-done
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		delete(c.ditching, session)
		delete(c.status, session)
		for k := range c.failed {
			if strings.HasPrefix(k, session+"|") {
				delete(c.failed, k)
			}
		}
	}
}

// keyedMutex hands out one mutex per key and forgets it once unused.
type keyedMutex struct {
	mu    sync.Mutex
	locks map[string]*keyedEntry
}

type keyedEntry struct {
	mu   sync.RWMutex
	refs int
}

func (k *keyedMutex) lock(key string) func() { return k.acquire(key, false) }

// External parts may run in parallel with each other but not with a commit.
func (k *keyedMutex) acquire(key string, part bool) func() {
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
	if part {
		entry.mu.RLock()
	} else {
		entry.mu.Lock()
	}
	return func() {
		if part {
			entry.mu.RUnlock()
		} else {
			entry.mu.Unlock()
		}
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

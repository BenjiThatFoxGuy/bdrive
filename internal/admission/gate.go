// Package admission bounds request-owned dependency setup with a bounded, cancellable queue.
package admission

import (
	"context"
	"errors"
	"sync"
	"time"
)

var ErrBusy = errors.New("dependency unavailable or busy")

type entry struct {
	active         int
	failures       uint
	until, touched time.Time
}

type Gate struct {
	mu                       sync.Mutex
	entries                  map[string]*entry
	capacity, perKey, active int
	queued, maxQueued        int
	maxWait                  time.Duration
	changed                  chan struct{}
	now                      func() time.Time
}

func New(capacity, perKey int, now func() time.Time) *Gate {
	return NewWithQueue(capacity, perKey, 256, time.Minute, now)
}

func NewWithQueue(capacity, perKey, maxQueued int, maxWait time.Duration, now func() time.Time) *Gate {
	return &Gate{
		entries: make(map[string]*entry), capacity: capacity, perKey: perKey,
		maxQueued: maxQueued, maxWait: maxWait, changed: make(chan struct{}), now: now,
	}
}

func (g *Gate) signalLocked() {
	close(g.changed)
	g.changed = make(chan struct{})
}

// Cooldown records a late read failure after setup admission was released.
// The same bounded table is used, so failed streams cannot grow a second map.
func (g *Gate) Cooldown(key string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now()
	e := g.entries[key]
	if e == nil {
		for k, v := range g.entries {
			if v.active == 0 && now.Sub(v.touched) > 5*time.Minute {
				delete(g.entries, k)
			}
		}
		if len(g.entries) >= g.capacity {
			return
		}
		e = &entry{}
		g.entries[key] = e
	}
	if e.failures < 5 {
		e.failures++
	}
	e.touched = now
	e.until = now.Add(min(2*time.Second*time.Duration(1<<(e.failures-1)), 30*time.Second))
}

// Begin waits for a bounded slot when setup is busy. The returned finish function
// must be called exactly once; finish(true) applies exponential cooldown.
func (g *Gate) Begin(ctx context.Context, key string) (func(bool), error) {
	var queued bool
	var timer *time.Timer
	var timeout <-chan time.Time
	if g.maxWait > 0 {
		timer = time.NewTimer(g.maxWait)
		timeout = timer.C
		defer timer.Stop()
	}
	leaveQueue := func() {
		if !queued {
			return
		}
		g.mu.Lock()
		g.queued--
		queued = false
		g.signalLocked()
		g.mu.Unlock()
	}
	for {
		if err := ctx.Err(); err != nil {
			leaveQueue()
			return nil, err
		}
		g.mu.Lock()
		now := g.now()
		e := g.entries[key]
		if e == nil {
			for k, v := range g.entries {
				if v.active == 0 && now.Sub(v.touched) > 5*time.Minute {
					delete(g.entries, k)
				}
			}
			if len(g.entries) >= g.capacity {
				if queued {
					g.queued--
					queued = false
					g.signalLocked()
				}
				g.mu.Unlock()
				return nil, ErrBusy
			}
			e = &entry{}
			g.entries[key] = e
		}
		if now.Before(e.until) {
			if queued {
				g.queued--
				queued = false
				g.signalLocked()
			}
			g.mu.Unlock()
			return nil, ErrBusy
		}
		if g.active < 16 && e.active < g.perKey && (queued || g.queued == 0) {
			if queued {
				g.queued--
				queued = false
			}
			e.active++
			g.active++
			e.touched = now
			generation := e.failures
			var once sync.Once
			g.mu.Unlock()
			return func(failed bool) {
				once.Do(func() {
					g.mu.Lock()
					defer g.mu.Unlock()
					e.active--
					g.active--
					e.touched = g.now()
					if failed {
						if e.failures < 5 {
							e.failures++
						}
						delay := min(2*time.Second*time.Duration(1<<(e.failures-1)), 30*time.Second)
						e.until = g.now().Add(delay)
					} else if e.failures == generation && !g.now().Before(e.until) {
						e.failures = 0
						if e.active == 0 {
							delete(g.entries, key)
						}
					}
					g.signalLocked()
				})
			}, nil
		}
		if !queued {
			if g.queued >= g.maxQueued {
				g.mu.Unlock()
				return nil, ErrBusy
			}
			g.queued++
			queued = true
		}
		changed := g.changed
		g.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			leaveQueue()
			return nil, ctx.Err()
		case <-timeout:
			leaveQueue()
			return nil, context.DeadlineExceeded
		}
	}
}

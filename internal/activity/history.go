package activity

import (
	"context"
	"errors"
	"time"
)

const (
	historyLimit = 40
	historyTTL   = time.Hour
)

type contextKey struct{}

type handle struct {
	tracker *Tracker
	id      string
}

// WithOperation makes id the current operation of ctx. Notes reach every
// operation in the chain, so a wait inside one part also shows on its commit.
func WithOperation(ctx context.Context, tracker *Tracker, id string) context.Context {
	if tracker == nil || id == "" {
		return ctx
	}
	parents, _ := ctx.Value(contextKey{}).([]handle)
	chain := append(append([]handle{}, parents...), handle{tracker, id})
	return context.WithValue(ctx, contextKey{}, chain)
}

// Current returns the innermost operation of ctx.
func Current(ctx context.Context) (*Tracker, string) {
	chain, _ := ctx.Value(contextKey{}).([]handle)
	if len(chain) == 0 {
		return nil, ""
	}
	last := chain[len(chain)-1]
	return last.tracker, last.id
}

// SafeError shortens an error for display and removes bot tokens.
func SafeError(message string) string { return safeError(message) }

// Note records what the current work is waiting on. It does not count as
// progress, so a stalled operation still reads as stalled.
func Note(ctx context.Context, text string) {
	chain, _ := ctx.Value(contextKey{}).([]handle)
	for _, h := range chain {
		h.tracker.note(h.id, text)
	}
}

func (t *Tracker) note(id, text string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if op, ok := t.ops[id]; ok && op.Error == "" {
		op.note = safeError(text)
		t.ops[id] = op
	}
}

// Recent returns the user's finished and failed work, newest first.
func (t *Tracker) Recent(userID int64) []Operation {
	if t == nil || userID == 0 {
		return []Operation{}
	}
	cutoff := t.now().Add(-historyTTL)
	t.mu.Lock()
	defer t.mu.Unlock()
	entries := t.history[userID]
	result := make([]Operation, 0, len(entries))
	for i := len(entries) - 1; i >= 0; i-- {
		if entries[i].FinishedAt.After(cutoff) {
			result = append(result, clone(entries[i]))
		}
	}
	return result
}

// remember must be called with the lock held. Streams, thumbnails and staged
// parts are too frequent to be worth listing unless they fail.
func (t *Tracker) remember(op Operation, cause error) {
	// A quiet operation's failure is reported by the one it belongs to.
	if op.Quiet || errors.Is(cause, context.Canceled) {
		return
	}
	if cause == nil {
		switch {
		case op.Kind == "upload-commit", op.Kind == "download", op.Kind == "zip-download":
		case op.Kind == "upload-part" && op.Telegram != nil:
		default:
			return
		}
		op.Phase = "done"
	}
	op.FinishedAt = t.now().UTC()
	op.note = ""
	if t.history == nil {
		t.history = map[int64][]Operation{}
	}
	entries := append(t.history[op.UserID], op)
	if len(entries) > historyLimit {
		entries = entries[len(entries)-historyLimit:]
	}
	t.history[op.UserID] = entries
}

// prune must be called with the lock held.
func (t *Tracker) prune(now time.Time) {
	for id, op := range t.ops {
		if op.Error != "" && !op.errorExpiresAt.After(now) {
			delete(t.ops, id)
		}
	}
}

// measure fills the fields that depend on the current time.
func measure(op *Operation, now time.Time) {
	if op.note != "" {
		op.Detail = op.note
	}
	if op.Error != "" {
		return
	}
	if idle := now.Sub(op.updatedAt); idle > 0 {
		op.IdleSeconds = int(idle.Seconds())
	}
	elapsed := now.Sub(op.phaseAt).Seconds()
	if moved := op.BytesDone - op.phaseBytes; elapsed >= 1 && moved > 0 {
		op.BytesPerSecond = int64(float64(moved) / elapsed)
	}
}

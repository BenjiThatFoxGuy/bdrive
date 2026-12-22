package activity

import (
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const defaultErrorTTL = 5 * time.Second

var telegramToken = regexp.MustCompile(`\b[0-9]{5,}:[A-Za-z0-9_-]{20,}\b`)

// Operation is process-local state for one in-flight transfer or backend task.
// It is never persisted and is only returned for the owning user.
type Operation struct {
	ID             string
	UserID         int64
	Kind           string
	Source         string
	Phase          string
	StartedAt      time.Time
	FileID         string
	FileName       string
	FileSize       int64
	UploadID       string
	PartNo         int
	ObservedParts  int
	TotalParts     int
	BytesDone      int64
	BytesTotal     int64
	UserAgent      string
	Telegram       *Telegram
	CacheName      string
	CacheAction    string
	CacheTier      string
	FfmpegProgress *float32
	Error          string
	errorExpiresAt time.Time
}

// Telegram describes a single Telegram API transfer without credentials.
type Telegram struct {
	Direction   string
	BotID       string
	BotUsername string
	ChannelID   int64
	ChannelName string
}

// Tracker owns the live, in-memory operation set. Completed operations are
// removed immediately; failures remain visible only for a short display window.
type Tracker struct {
	mu       sync.Mutex
	sequence atomic.Uint64
	ops      map[string]Operation
	cancels  map[string]func()
	now      func() time.Time
	errorTTL time.Duration
}

func New() *Tracker {
	return &Tracker{
		ops:      make(map[string]Operation),
		now:      time.Now,
		errorTTL: defaultErrorTTL,
	}
}

func (t *Tracker) Start(op Operation) string {
	return t.StartCancelable(op, nil)
}

// StartCancelable registers a user-owned operation with an optional cancel function.
func (t *Tracker) StartCancelable(op Operation, cancel func()) string {
	if t == nil {
		return ""
	}
	now := t.now()
	if op.StartedAt.IsZero() {
		op.StartedAt = now.UTC()
	}
	if len(op.UserAgent) > 512 {
		op.UserAgent = op.UserAgent[:512]
	}
	op.Error = ""
	op.errorExpiresAt = time.Time{}
	op.ID = "activity-" + strconv.FormatUint(t.sequence.Add(1), 10)
	t.mu.Lock()
	t.ops[op.ID] = op
	if cancel != nil {
		if t.cancels == nil {
			t.cancels = make(map[string]func())
		}
		t.cancels[op.ID] = cancel
	}
	t.mu.Unlock()
	return op.ID
}

// Cancel requests cancellation for an active preload owned by userID.
func (t *Tracker) Cancel(id string, userID int64) bool {
	if t == nil || id == "" {
		return false
	}
	t.mu.Lock()
	op, ok := t.ops[id]
	cancel := t.cancels[id]
	if !ok || op.UserID != userID || !strings.HasPrefix(op.Phase, "preload-") || op.Error != "" || cancel == nil {
		t.mu.Unlock()
		return false
	}
	delete(t.cancels, id)
	t.mu.Unlock()
	cancel()
	return true
}

func (t *Tracker) Update(id string, update func(*Operation)) {
	if t == nil || id == "" || update == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	op, ok := t.ops[id]
	if !ok || op.Error != "" {
		return
	}
	update(&op)
	t.ops[id] = op
}

func (t *Tracker) Finish(id string) {
	if t == nil || id == "" {
		return
	}
	t.mu.Lock()
	delete(t.ops, id)
	delete(t.cancels, id)
	t.mu.Unlock()
}

func (t *Tracker) Fail(id string, err error) {
	if t == nil || id == "" || err == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	op, ok := t.ops[id]
	if !ok {
		return
	}
	op.Phase = "error"
	op.Error = safeError(err.Error())
	op.errorExpiresAt = t.now().Add(t.errorTTL)
	t.ops[id] = op
}

func (t *Tracker) Snapshot(userID int64) []Operation {
	if t == nil || userID == 0 {
		return []Operation{}
	}
	now := t.now()
	t.mu.Lock()
	defer t.mu.Unlock()

	result := make([]Operation, 0, len(t.ops))
	for id, op := range t.ops {
		if op.Error != "" && !op.errorExpiresAt.After(now) {
			delete(t.ops, id)
			continue
		}
		if op.UserID == userID {
			result = append(result, clone(op))
		}
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].StartedAt.Equal(result[j].StartedAt) {
			return result[i].ID < result[j].ID
		}
		return result[i].StartedAt.Before(result[j].StartedAt)
	})
	return result
}

func clone(op Operation) Operation {
	if op.Telegram != nil {
		telegram := *op.Telegram
		op.Telegram = &telegram
	}
	if op.FfmpegProgress != nil {
		progress := *op.FfmpegProgress
		op.FfmpegProgress = &progress
	}
	return op
}

func safeError(message string) string {
	message = telegramToken.ReplaceAllString(message, "[redacted token]")
	message = strings.Join(strings.Fields(message), " ")
	if len(message) > 256 {
		message = message[:256]
	}
	if message == "" {
		return "operation failed"
	}
	return message
}

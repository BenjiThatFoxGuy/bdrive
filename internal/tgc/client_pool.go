package tgc

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/tgdrive/teldrive/internal/cache"
	"github.com/tgdrive/teldrive/internal/config"
	"github.com/tgdrive/teldrive/internal/logging"
	"github.com/tgdrive/teldrive/pkg/models"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

// ClientPool is the one place long-lived Telegram connections come from.
// Every caller leases a connected, authenticated client; the lease ends when
// the caller's context does. A connection is dropped when Telegram rejects its
// credentials, when its run loop exits, or after sitting idle.
type ClientPool struct {
	mu      sync.Mutex
	entries map[string]*pooledClient
	db      *gorm.DB
	cache   cache.Cacher
	cnf     *config.TGConfig
	logger  *zap.Logger
	dial    dialFunc

	connectTimeout time.Duration
	idleTimeout    time.Duration
	failureTTL     time.Duration

	stop     chan struct{}
	stopOnce sync.Once
}

type pooledClient struct {
	userID      int64
	botID       string // empty for the user's own session
	client      *telegram.Client
	cancel      context.CancelFunc
	ready       chan struct{}
	err         error // written before ready is closed
	connected   bool
	failedUntil time.Time
	refs        int
	lastUsed    time.Time
}

// dialFunc builds a client and returns the blocking loop that keeps it
// connected. The loop must call ready once the client can be used.
type dialFunc func(ctx context.Context, userID int64, token, session string) (*telegram.Client, func(context.Context, func()) error, error)

// ConnectionStatus describes one pooled connection for the activity view.
type ConnectionStatus struct {
	BotID       string // empty for the user's own session
	State       string // connecting, ready or failed
	InUse       int
	IdleSeconds int
	Error       string
}

const (
	defaultConnectTimeout = 30 * time.Second
	defaultIdleTimeout    = 30 * time.Minute
	defaultFailureTTL     = 3 * time.Second
)

func NewClientPool(db *gorm.DB, cacher cache.Cacher, cnf *config.TGConfig) *ClientPool {
	p := &ClientPool{
		entries:        make(map[string]*pooledClient),
		db:             db,
		cache:          cacher,
		cnf:            cnf,
		logger:         logging.Component("TG"),
		connectTimeout: defaultConnectTimeout,
		idleTimeout:    defaultIdleTimeout,
		failureTTL:     defaultFailureTTL,
		stop:           make(chan struct{}),
	}
	p.dial = p.dialTelegram
	go p.sweep()
	return p
}

func (p *ClientPool) dialTelegram(ctx context.Context, userID int64, token, session string) (*telegram.Client, func(context.Context, func()) error, error) {
	var client *telegram.Client
	// No shared rate limiter here: one limiter per long-lived connection caps
	// every stream and thumbnail using it at a few MB/s. Flood waits are
	// still honoured.
	middlewares := NewMiddleware(p.cnf,
		WithFloodWait(),
		WithRecovery(ctx),
		WithRetry(5),
	)
	middlewares = append(middlewares, telegram.MiddlewareFunc(func(next tg.Invoker) telegram.InvokeFunc {
		return func(callCtx context.Context, input bin.Encoder, output bin.Decoder) error {
			err := next.Invoke(callCtx, input, output)
			if err != nil {
				p.ReportError(client, err)
			}
			return err
		}
	}), ActivityNotes())

	var err error
	if token == "" {
		client, err = AuthClient(ctx, p.cnf, session, middlewares...)
	} else {
		client, err = BotClient(ctx, p.db, p.cache, p.cnf, token, middlewares...)
	}
	if err != nil {
		return nil, nil, err
	}
	return client, func(ctx context.Context, ready func()) error {
		return client.Run(ctx, func(ctx context.Context) error {
			if err := Auth(ctx, client, token); err != nil {
				return err
			}
			ready()
			<-ctx.Done()
			return nil
		})
	}, nil
}

// GetClient leases the connection for a bot token, or for the user's session
// when token is empty. session selects which of the user's sessions to use;
// empty means the newest one. The lease is released when ctx is done.
func (p *ClientPool) GetClient(ctx context.Context, userID int64, token string, session ...string) (*telegram.Client, error) {
	userSession := ""
	if token == "" {
		if len(session) > 0 {
			userSession = session[0]
		}
		if userSession == "" {
			var s models.Session
			if err := p.db.WithContext(ctx).Where("user_id = ?", userID).Order("created_at DESC").First(&s).Error; err != nil {
				return nil, fmt.Errorf("load telegram session: %w", err)
			}
			userSession = s.Session
		}
	}

	key, botID := poolKey(userID, token, userSession)
	entry := p.lease(key, botID, userID, token, userSession)

	select {
	case <-entry.ready:
	case <-ctx.Done():
		p.release(entry)
		return nil, ctx.Err()
	}
	if entry.err != nil {
		p.release(entry)
		return nil, entry.err
	}
	context.AfterFunc(ctx, func() { p.release(entry) })
	return entry.client, nil
}

func poolKey(userID int64, token, session string) (string, string) {
	if token == "" {
		sum := sha256.Sum256([]byte(session))
		return fmt.Sprintf("u:%d:%s", userID, hex.EncodeToString(sum[:8])), ""
	}
	botID, _, _ := strings.Cut(token, ":")
	sum := sha256.Sum256([]byte(token))
	return fmt.Sprintf("b:%d:%s:%s", userID, botID, hex.EncodeToString(sum[:8])), botID
}

func (p *ClientPool) lease(key, botID string, userID int64, token, session string) *pooledClient {
	p.mu.Lock()
	defer p.mu.Unlock()
	if entry, ok := p.entries[key]; ok {
		if entry.failedUntil.IsZero() || time.Now().Before(entry.failedUntil) {
			entry.refs++
			entry.lastUsed = time.Now()
			return entry
		}
	}
	runCtx, cancel := context.WithCancel(context.Background())
	runCtx = logging.WithContext(runCtx, p.logger)
	entry := &pooledClient{
		userID: userID, botID: botID, cancel: cancel,
		ready: make(chan struct{}), refs: 1, lastUsed: time.Now(),
	}
	p.entries[key] = entry
	go p.run(runCtx, key, entry, token, session)
	return entry
}

// run owns one connection for its whole life. No caller's context reaches it,
// so a cancelled request never aborts a connect that others are waiting on.
func (p *ClientPool) run(ctx context.Context, key string, entry *pooledClient, token, session string) {
	var once sync.Once
	settle := func(err error) {
		once.Do(func() {
			p.mu.Lock()
			entry.err = err
			if err == nil {
				entry.connected = true
			} else {
				entry.failedUntil = time.Now().Add(p.failureTTL)
			}
			p.mu.Unlock()
			close(entry.ready)
		})
	}

	timer := time.AfterFunc(p.connectTimeout, func() {
		settle(errors.New("timeout waiting for telegram auth"))
		entry.cancel()
	})

	p.logger.Info("client.create", zap.Int64("user_id", entry.userID), zap.String("bot_id", entry.botID))
	client, loop, err := p.dial(ctx, entry.userID, token, session)
	if err == nil {
		p.mu.Lock()
		entry.client = client
		p.mu.Unlock()
		err = loop(ctx, func() {
			timer.Stop()
			settle(nil)
			p.logger.Info("client.ready", zap.Int64("user_id", entry.userID), zap.String("bot_id", entry.botID))
		})
	}
	timer.Stop()
	if err == nil {
		err = errors.New("telegram connection closed")
	}
	settle(err)

	p.mu.Lock()
	// A failed connect stays for a moment so queued callers do not each start
	// their own doomed attempt. A dropped connection is replaced immediately.
	if entry.connected && p.entries[key] == entry {
		delete(p.entries, key)
	}
	p.mu.Unlock()
	cancelled := ctx.Err() != nil
	entry.cancel()
	if !cancelled {
		p.logger.Warn("client.closed", zap.String("bot_id", entry.botID), zap.Error(err))
	}
}

func (p *ClientPool) release(entry *pooledClient) {
	p.mu.Lock()
	entry.refs--
	entry.lastUsed = time.Now()
	p.mu.Unlock()
}

// IsAuthError reports whether Telegram rejected the credentials themselves, so
// the connection can never succeed again and another account should be tried.
func IsAuthError(err error) bool {
	return tgerr.Is(err,
		"AUTH_KEY_UNREGISTERED", "AUTH_KEY_INVALID", "AUTH_KEY_DUPLICATED",
		"SESSION_REVOKED", "SESSION_EXPIRED", "USER_DEACTIVATED", "USER_DEACTIVATED_BAN",
		"ACCESS_TOKEN_EXPIRED", "ACCESS_TOKEN_INVALID", "AUTH_TOKEN_EXPIRED",
	)
}

// ReportError drops the client's connection when err shows it is dead.
func (p *ClientPool) ReportError(client *telegram.Client, err error) {
	if p == nil || client == nil || !IsAuthError(err) {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for key, entry := range p.entries {
		// One still connecting reports its own failure, which is then
		// remembered for a while.
		if entry.client == client && entry.connected {
			delete(p.entries, key)
			entry.cancel()
			p.logger.Warn("client.evicted", zap.String("bot_id", entry.botID), zap.Error(err))
			return
		}
	}
}

// Status lists the pooled connections belonging to userID.
func (p *ClientPool) Status(userID int64) []ConnectionStatus {
	out := []ConnectionStatus{}
	if p == nil {
		return out
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, entry := range p.entries {
		if entry.userID != userID {
			continue
		}
		status := ConnectionStatus{BotID: entry.botID, State: "connecting", InUse: entry.refs}
		switch {
		case entry.connected:
			status.State = "ready"
		case !entry.failedUntil.IsZero():
			status.State = "failed"
			status.Error = entry.err.Error()
		}
		if entry.refs <= 0 {
			status.IdleSeconds = int(time.Since(entry.lastUsed).Seconds())
		}
		out = append(out, status)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].BotID < out[j].BotID })
	return out
}

func (p *ClientPool) sweep() {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-p.stop:
			return
		case <-ticker.C:
			p.closeIdle(time.Now())
		}
	}
}

func (p *ClientPool) closeIdle(now time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for key, entry := range p.entries {
		expiredFailure := !entry.failedUntil.IsZero() && now.After(entry.failedUntil)
		idle := entry.connected && entry.refs <= 0 && now.Sub(entry.lastUsed) > p.idleTimeout
		if expiredFailure || idle {
			delete(p.entries, key)
			entry.cancel()
		}
	}
}

func (p *ClientPool) Close() error {
	p.stopOnce.Do(func() { close(p.stop) })
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, entry := range p.entries {
		entry.cancel()
	}
	p.entries = make(map[string]*pooledClient)
	return nil
}

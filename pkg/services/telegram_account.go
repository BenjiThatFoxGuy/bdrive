package services

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gotd/td/telegram"
	"github.com/tgdrive/teldrive/internal/logging"
	"github.com/tgdrive/teldrive/internal/tgc"
	"github.com/tgdrive/teldrive/pkg/models"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

type telegramClientCandidate struct {
	client *telegram.Client
	token  string
	index  int
	botID  string
	pooled bool // true when the client came from the long-lived pool
}

// accountModeCache holds the parsed TelegramAccountConfig with a short TTL so
// every Telegram operation doesn't round-trip to the database.
type accountModeCache struct {
	mu       sync.RWMutex
	config   models.TelegramAccountConfig
	loaded   bool
	fetchedAt time.Time
}

const accountModeTTL = 30 * time.Second

// InvalidateAccountMode forces the next telegramAccountMode call to re-read.
// Called by the settings write endpoint after saving a new config.
func (a *apiService) InvalidateAccountMode() {
	a.accountMode.mu.Lock()
	a.accountMode.loaded = false
	a.accountMode.mu.Unlock()
}

func (a *apiService) telegramAccountMode(ctx context.Context, write bool) (models.TelegramAccountMode, error) {
	a.accountMode.mu.RLock()
	if a.accountMode.loaded && time.Since(a.accountMode.fetchedAt) < accountModeTTL {
		cfg := a.accountMode.config
		a.accountMode.mu.RUnlock()
		if write {
			return cfg.WriteMode, nil
		}
		return cfg.ReadMode, nil
	}
	a.accountMode.mu.RUnlock()

	// Cache miss or expired - fetch from DB.
	a.accountMode.mu.Lock()
	defer a.accountMode.mu.Unlock()

	// Double-check after acquiring write lock.
	if a.accountMode.loaded && time.Since(a.accountMode.fetchedAt) < accountModeTTL {
		cfg := a.accountMode.config
		if write {
			return cfg.WriteMode, nil
		}
		return cfg.ReadMode, nil
	}

	var setting models.InstanceSettings
	err := a.db.WithContext(ctx).Where("key = ?", "telegram-account").First(&setting).Error
	if err == gorm.ErrRecordNotFound {
		a.accountMode.config = models.TelegramAccountConfig{}
		a.accountMode.loaded = true
		a.accountMode.fetchedAt = time.Now()
		return models.TelegramAccountBotsOnly, nil
	}
	if err != nil {
		return "", err
	}
	var config models.TelegramAccountConfig
	if err := json.Unmarshal(setting.Value, &config); err != nil {
		return "", fmt.Errorf("decode Telegram account settings: %w", err)
	}
	config.Normalize()
	if !config.Valid() {
		a.accountMode.config = models.TelegramAccountConfig{}
		a.accountMode.loaded = true
		a.accountMode.fetchedAt = time.Now()
		return models.TelegramAccountBotsOnly, nil
	}
	a.accountMode.config = config
	a.accountMode.loaded = true
	a.accountMode.fetchedAt = time.Now()
	if write {
		return config.WriteMode, nil
	}
	return config.ReadMode, nil
}

func (a *apiService) telegramClientCandidates(ctx context.Context, userID int64, op tgc.BotOp, middlewares ...telegram.Middleware) ([]telegramClientCandidate, error) {
	logger := logging.FromContext(ctx)
	mode, err := a.telegramAccountMode(ctx, op == tgc.BotOpUpload)
	if err != nil {
		return nil, err
	}
	tokens, err := a.channelManager.BotTokens(ctx, userID)
	if err != nil {
		return nil, err
	}
	if op == tgc.BotOpStream && a.cnf.TG.Stream.BotsLimit > 0 && len(tokens) > a.cnf.TG.Stream.BotsLimit {
		tokens = tokens[:a.cnf.TG.Stream.BotsLimit]
	}

	useUserFirst := mode == models.TelegramAccountPreferUser || mode == models.TelegramAccountUserOnly
	useBots := mode != models.TelegramAccountUserOnly && len(tokens) > 0
	if mode == models.TelegramAccountBotsOnly && len(tokens) == 0 {
		// Preserve the existing bot-less behavior: use the logged-in user session.
		useUserFirst = true
	}

	candidates := make([]telegramClientCandidate, 0, 2)
	if useUserFirst {
		if a.clientPool != nil {
			client, clientErr := a.clientPool.GetClient(ctx, userID, "")
			if clientErr == nil {
				candidates = append(candidates, telegramClientCandidate{
					client: client, botID: strconv.FormatInt(userID, 10), pooled: true,
				})
			} else if mode == models.TelegramAccountUserOnly {
				return nil, clientErr
			} else {
				logger.Warn("telegram.user_session_failed", zap.Int64("user_id", userID),
					zap.String("op", string(op)), zap.Error(clientErr))
			}
		} else {
			// Fallback: ephemeral client when pool is unavailable
			var session models.Session
			if err := a.db.WithContext(ctx).Where("user_id = ?", userID).First(&session).Error; err == nil {
				client, clientErr := tgc.AuthClient(ctx, &a.cnf.TG, session.Session, middlewares...)
				if clientErr == nil {
					candidates = append(candidates, telegramClientCandidate{
						client: client, botID: strconv.FormatInt(userID, 10),
					})
				} else if mode == models.TelegramAccountUserOnly {
					return nil, clientErr
				} else {
					logger.Warn("telegram.user_session_failed", zap.Int64("user_id", userID),
						zap.String("op", string(op)), zap.Error(clientErr))
				}
			} else if mode == models.TelegramAccountUserOnly {
				return nil, err
			} else {
				logger.Warn("telegram.user_session_lookup_failed", zap.Int64("user_id", userID),
					zap.String("op", string(op)), zap.Error(err))
			}
		}
	}

	if useBots {
		token, index, selectErr := a.botSelector.Next(ctx, op, userID, tokens)
		if selectErr == nil {
			if a.clientPool != nil {
				client, clientErr := a.clientPool.GetClient(ctx, userID, token)
				if clientErr == nil {
					botID := strings.Split(token, ":")[0]
					candidates = append(candidates, telegramClientCandidate{
						client: client, token: token, index: index, botID: botID, pooled: true,
					})
				} else if len(candidates) == 0 {
					return nil, clientErr
				} else {
					logger.Warn("telegram.bot_client_failed", zap.String("bot_id", strings.Split(token, ":")[0]),
						zap.String("op", string(op)), zap.Error(clientErr))
				}
			} else {
				// Fallback: ephemeral client when pool is unavailable
				client, clientErr := tgc.BotClient(ctx, a.db, a.cache, &a.cnf.TG, token, middlewares...)
				if clientErr == nil {
					botID := strings.Split(token, ":")[0]
					candidates = append(candidates, telegramClientCandidate{
						client: client, token: token, index: index, botID: botID,
					})
				} else if len(candidates) == 0 {
					return nil, clientErr
				} else {
					logger.Warn("telegram.bot_client_failed", zap.String("bot_id", strings.Split(token, ":")[0]),
						zap.String("op", string(op)), zap.Error(clientErr))
				}
			}
		} else if len(candidates) == 0 {
			return nil, selectErr
		} else {
			logger.Warn("telegram.bot_select_failed", zap.String("op", string(op)), zap.Error(selectErr))
		}
	}
	if len(candidates) == 0 {
		return nil, fmt.Errorf("no usable Telegram account for %s", op)
	}
	return candidates, nil
}

// runWithCandidate runs the function on a candidate. For pooled clients (already
// connected and authenticated) it calls the function directly. For ephemeral clients
// it wraps in RunWithAuth to handle the connect/auth/teardown lifecycle.
func runWithCandidate(ctx context.Context, candidate telegramClientCandidate, f func(context.Context) error) error {
	if candidate.pooled {
		return f(ctx)
	}
	return tgc.RunWithAuth(ctx, candidate.client, candidate.token, f)
}

// runTelegramWithAuthFallback runs the operation on the first candidate that works.
// Pooled clients are already connected and authenticated, so the operation is called
// directly. Ephemeral clients still go through RunWithAuth. Falls back to the next
// candidate only when the error happens before the operation starts (auth failure).
func runTelegramWithAuthFallback(ctx context.Context, candidates []telegramClientCandidate, operation func(context.Context, telegramClientCandidate) error) error {
	var err error
	for _, candidate := range candidates {
		if candidate.pooled {
			err = operation(ctx, candidate)
			if err == nil {
				return nil
			}
			return err
		}
		callbackStarted := false
		err = tgc.RunWithAuth(ctx, candidate.client, candidate.token, func(ctx context.Context) error {
			callbackStarted = true
			return operation(ctx, candidate)
		})
		if err == nil || callbackStarted {
			return err
		}
	}
	return err
}

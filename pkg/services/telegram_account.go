package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gotd/td/telegram"
	"github.com/tgdrive/teldrive/internal/auth"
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
}

// accountModeCache holds the parsed TelegramAccountConfig with a short TTL so
// every Telegram operation doesn't round-trip to the database.
type accountModeCache struct {
	mu        sync.RWMutex
	config    models.TelegramAccountConfig
	loaded    bool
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

func (a *apiService) telegramClientCandidates(ctx context.Context, userID int64, op tgc.BotOp) ([]telegramClientCandidate, error) {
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
	var userErr error
	if useUserFirst {
		session := ""
		if jwt := auth.GetJWTUser(ctx); jwt != nil && auth.GetUser(ctx) == userID {
			session = jwt.TgSession
		}
		client, clientErr := a.clientPool.GetClient(ctx, userID, "", session)
		if clientErr == nil {
			candidates = append(candidates, telegramClientCandidate{
				client: client, botID: strconv.FormatInt(userID, 10),
			})
		} else {
			userErr = clientErr
			if mode == models.TelegramAccountUserOnly {
				return nil, clientErr
			}
			logger.Warn("telegram.user_session_failed", zap.Int64("user_id", userID),
				zap.String("op", string(op)), zap.Error(clientErr))
		}
	}

	if useBots {
		var botErr error
		// Try each bot in turn until one connects: a single broken bot must not
		// fail the request.
		for range len(tokens) {
			token, index, selectErr := a.botSelector.Next(ctx, op, userID, tokens)
			if selectErr != nil {
				botErr = selectErr
				break
			}
			client, clientErr := a.clientPool.GetClient(ctx, userID, token)
			if clientErr == nil {
				botID, _, _ := strings.Cut(token, ":")
				candidates = append(candidates, telegramClientCandidate{
					client: client, token: token, index: index, botID: botID,
				})
				botErr = nil
				break
			}
			botErr = clientErr
			logger.Warn("telegram.bot_client_failed", zap.String("bot_id", strings.Split(token, ":")[0]),
				zap.String("op", string(op)), zap.Error(clientErr))
			if ctx.Err() != nil || len(candidates) > 0 {
				break
			}
		}
		if botErr != nil && len(candidates) == 0 {
			return nil, botErr
		}
	}
	if len(candidates) == 0 {
		if userErr != nil {
			return nil, fmt.Errorf("no usable Telegram account for %s: %w", op, userErr)
		}
		return nil, fmt.Errorf("no usable Telegram account for %s", op)
	}
	return candidates, nil
}

// runWithCandidate runs the function on a pooled, already connected client and
// drops the connection if Telegram rejects its credentials.
func (a *apiService) runWithCandidate(ctx context.Context, candidate telegramClientCandidate, f func(context.Context) error) error {
	err := f(ctx)
	a.clientPool.ReportError(candidate.client, err)
	return err
}

// inputConsumed marks a failure after the operation read input that cannot be
// read again, so no other account may repeat it.
type inputConsumed struct{ error }

func (e inputConsumed) Unwrap() error { return e.error }

// runTelegramWithAuthFallback runs the operation on each candidate in turn,
// moving on only when Telegram rejected the account. An operation that reads a
// one-shot stream must return inputConsumed once it has read any of it.
func (a *apiService) runTelegramWithAuthFallback(ctx context.Context, candidates []telegramClientCandidate, operation func(context.Context, telegramClientCandidate) error) error {
	var err error
	for _, candidate := range candidates {
		err = a.runWithCandidate(ctx, candidate, func(ctx context.Context) error {
			return operation(ctx, candidate)
		})
		var spent inputConsumed
		if err == nil || !tgc.IsAuthError(err) || errors.As(err, &spent) {
			return err
		}
	}
	return err
}

// withTelegram runs a read operation on whichever account the instance is
// configured to use. It is the shared entry point for work that is not a
// stream or an upload.
func (a *apiService) withTelegram(ctx context.Context, userID int64, op tgc.BotOp, operation func(context.Context, telegramClientCandidate) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	candidates, err := a.telegramClientCandidates(ctx, userID, op)
	if err != nil {
		return err
	}
	return a.runTelegramWithAuthFallback(ctx, candidates, operation)
}

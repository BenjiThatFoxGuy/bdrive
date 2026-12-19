package services

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/gotd/td/telegram"
	"github.com/tgdrive/teldrive/internal/tgc"
	"github.com/tgdrive/teldrive/pkg/models"
	"gorm.io/gorm"
)

type telegramClientCandidate struct {
	client *telegram.Client
	token  string
	index  int
	botID  string
}

func (a *apiService) telegramAccountMode(ctx context.Context, write bool) (models.TelegramAccountMode, error) {
	var setting models.InstanceSettings
	err := a.db.WithContext(ctx).Where("key = ?", "telegram-account").First(&setting).Error
	if err == gorm.ErrRecordNotFound {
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
		return models.TelegramAccountBotsOnly, nil
	}
	if write {
		return config.WriteMode, nil
	}
	return config.ReadMode, nil
}

func (a *apiService) telegramClientCandidates(ctx context.Context, userID int64, op tgc.BotOp, middlewares ...telegram.Middleware) ([]telegramClientCandidate, error) {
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
		var session models.Session
		if err := a.db.WithContext(ctx).Where("user_id = ?", userID).First(&session).Error; err == nil {
			client, clientErr := tgc.AuthClient(ctx, &a.cnf.TG, session.Session, middlewares...)
			if clientErr == nil {
				candidates = append(candidates, telegramClientCandidate{
					client: client, botID: strconv.FormatInt(userID, 10),
				})
			} else if mode == models.TelegramAccountUserOnly {
				return nil, clientErr
			}
		} else if mode == models.TelegramAccountUserOnly {
			return nil, err
		}
	}

	if useBots {
		token, index, selectErr := a.botSelector.Next(ctx, op, userID, tokens)
		if selectErr == nil {
			client, clientErr := tgc.BotClient(ctx, a.db, a.cache, &a.cnf.TG, token, middlewares...)
			if clientErr == nil {
				botID := strings.Split(token, ":")[0]
				candidates = append(candidates, telegramClientCandidate{
					client: client, token: token, index: index, botID: botID,
				})
			} else if len(candidates) == 0 {
				return nil, clientErr
			}
		} else if len(candidates) == 0 {
			return nil, selectErr
		}
	}
	if len(candidates) == 0 {
		return nil, fmt.Errorf("no usable Telegram account for %s", op)
	}
	return candidates, nil
}

// runTelegramWithAuthFallback may fall back only when authentication fails before the
// operation callback starts. Retrying after a write began could duplicate a
// Telegram message if its response was lost.
func runTelegramWithAuthFallback(ctx context.Context, candidates []telegramClientCandidate, operation func(context.Context, telegramClientCandidate) error) error {
	var err error
	for _, candidate := range candidates {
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

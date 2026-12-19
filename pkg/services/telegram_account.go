package services

import (
	"context"
	"encoding/json"

	"github.com/gotd/td/telegram"
	"github.com/tgdrive/teldrive/internal/tgc"
	"github.com/tgdrive/teldrive/pkg/models"
)

func (a *apiService) useUserAccount(ctx context.Context, write bool) bool {
	var setting models.InstanceSettings
	if err := a.db.WithContext(ctx).Where("key = ?", "telegram-account").First(&setting).Error; err != nil {
		return false
	}
	var config models.TelegramAccountConfig
	if err := json.Unmarshal(setting.Value, &config); err != nil {
		return false
	}
	if write {
		return config.UserAccountWrites
	}
	return config.UserAccountReads
}

// telegramClient selects the instance-configured account for a single Telegram
// operation. An empty token means the user's authenticated account.
func (a *apiService) telegramClient(ctx context.Context, userID int64, op tgc.BotOp, middlewares ...telegram.Middleware) (*telegram.Client, string, int, error) {
	if a.useUserAccount(ctx, op == tgc.BotOpUpload) {
		var session models.Session
		if err := a.db.WithContext(ctx).Where("user_id = ?", userID).First(&session).Error; err != nil {
			return nil, "", 0, err
		}
		client, err := tgc.AuthClient(ctx, &a.cnf.TG, session.Session, middlewares...)
		return client, "", 0, err
	}

	tokens, err := a.channelManager.BotTokens(ctx, userID)
	if err != nil {
		return nil, "", 0, err
	}
	if len(tokens) == 0 {
		var session models.Session
		if err := a.db.WithContext(ctx).Where("user_id = ?", userID).First(&session).Error; err != nil {
			return nil, "", 0, err
		}
		client, err := tgc.AuthClient(ctx, &a.cnf.TG, session.Session, middlewares...)
		return client, "", 0, err
	}
	token, index, err := a.botSelector.Next(ctx, op, userID, tokens)
	if err != nil {
		return nil, "", 0, err
	}
	client, err := tgc.BotClient(ctx, a.db, a.cache, &a.cnf.TG, token, middlewares...)
	return client, token, index, err
}

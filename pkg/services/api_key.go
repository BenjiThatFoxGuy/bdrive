package services

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/tgdrive/teldrive/internal/api"
	"github.com/tgdrive/teldrive/internal/auth"
	"github.com/tgdrive/teldrive/pkg/models"
)

var apiKeyExpiry = time.Date(9999, 12, 31, 23, 59, 59, 0, time.UTC)

func (a *apiService) UsersListApiKeys(ctx context.Context) ([]api.UserAPIKey, error) {
	userID := auth.GetUser(ctx)
	var keys []models.APIKey
	if err := a.db.WithContext(ctx).Where("user_id = ?", userID).Order("created_at DESC").Find(&keys).Error; err != nil {
		return nil, &apiError{err: err}
	}

	result := make([]api.UserAPIKey, 0, len(keys))
	for _, key := range keys {
		result = append(result, apiKeyResponse(key))
	}
	return result, nil
}

func (a *apiService) UsersCreateApiKey(ctx context.Context, req *api.UserAPIKeyCreate) (*api.UserAPIKeyCreated, error) {
	if req == nil {
		return nil, &apiError{code: http.StatusBadRequest, err: errors.New("API key name is required")}
	}
	name := strings.TrimSpace(req.Name)
	if n := utf8.RuneCountInString(name); n < 1 || n > 64 {
		return nil, &apiError{code: http.StatusBadRequest, err: errors.New("API key name must be between 1 and 64 characters")}
	}

	claims := auth.GetJWTUser(ctx)
	userID := auth.GetUser(ctx)
	if claims == nil || userID <= 0 || claims.Hash == "" {
		return nil, &apiError{code: http.StatusUnauthorized, err: errors.New("authenticated Telegram session required")}
	}

	now := time.Now().UTC()
	key := models.APIKey{
		ID:          uuid.NewString(),
		UserId:      userID,
		Name:        name,
		SessionHash: claims.Hash,
		CreatedAt:   now,
	}

	keyClaims := *claims
	keyClaims.RegisteredClaims = jwt.RegisteredClaims{
		Subject:   claims.Subject,
		IssuedAt:  jwt.NewNumericDate(now),
		ExpiresAt: jwt.NewNumericDate(apiKeyExpiry),
		ID:        key.ID,
	}
	keyClaims.Hash = claims.Hash
	keyClaims.TgSession = ""

	token, err := auth.Encode(a.cnf.JWT.Secret, &keyClaims)
	if err != nil {
		return nil, &apiError{err: err}
	}
	key.TokenHash = auth.HashAPIToken(token)
	if err := a.db.WithContext(ctx).Create(&key).Error; err != nil {
		return nil, &apiError{err: err}
	}

	response := apiKeyResponse(key)
	return &api.UserAPIKeyCreated{
		ID:                response.ID,
		Name:              response.Name,
		CreatedAt:         response.CreatedAt,
		LastUsedAt:        response.LastUsedAt,
		LastUsedIp:        response.LastUsedIp,
		LastUsedUserAgent: response.LastUsedUserAgent,
		Token:             token,
	}, nil
}

func (a *apiService) UsersRevokeApiKey(ctx context.Context, params api.UsersRevokeApiKeyParams) error {
	result := a.db.WithContext(ctx).Where("id = ? AND user_id = ?", params.ID, auth.GetUser(ctx)).Delete(&models.APIKey{})
	if result.Error != nil {
		return &apiError{err: result.Error}
	}
	if result.RowsAffected == 0 {
		return &apiError{code: http.StatusNotFound, err: errors.New("API key not found")}
	}
	return nil
}

func apiKeyResponse(key models.APIKey) api.UserAPIKey {
	response := api.UserAPIKey{
		ID:        key.ID,
		Name:      key.Name,
		CreatedAt: key.CreatedAt.UTC(),
	}
	if key.LastUsedAt != nil {
		response.LastUsedAt = api.NewOptDateTime(key.LastUsedAt.UTC())
	}
	if key.LastUsedIP != nil {
		response.LastUsedIp = api.NewOptString(*key.LastUsedIP)
	}
	if key.LastUsedUserAgent != nil {
		response.LastUsedUserAgent = api.NewOptString(*key.LastUsedUserAgent)
	}
	return response
}

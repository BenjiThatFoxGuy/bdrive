package services

import (
	"context"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"
	"github.com/tgdrive/teldrive/internal/api"
	"github.com/tgdrive/teldrive/internal/auth"
	"github.com/tgdrive/teldrive/internal/cache"
	"github.com/tgdrive/teldrive/internal/config"
	"github.com/tgdrive/teldrive/pkg/models"
	"github.com/tgdrive/teldrive/pkg/types"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
	"gorm.io/gorm/schema"
)

func openAPIKeyTestDB(t *testing.T) (*gorm.DB, int64) {
	t.Helper()
	dsn := os.Getenv("TELDRIVE_DB_DATASOURCE")
	if dsn == "" {
		t.Skip("TELDRIVE_DB_DATASOURCE not set")
	}

	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{
		NamingStrategy: schema.NamingStrategy{TablePrefix: "teldrive."},
		Logger:         logger.Default.LogMode(logger.Silent),
	})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })

	for _, statement := range []string{
		`CREATE SCHEMA IF NOT EXISTS teldrive`,
		`CREATE TABLE IF NOT EXISTS teldrive.users (user_id bigint PRIMARY KEY, name text, user_name text NOT NULL, is_premium boolean NOT NULL DEFAULT false, created_at timestamptz NOT NULL DEFAULT now(), updated_at timestamptz NOT NULL DEFAULT now())`,
		`CREATE TABLE IF NOT EXISTS teldrive.sessions (session text NOT NULL, user_id bigint NOT NULL, hash text NOT NULL, session_date integer NOT NULL DEFAULT 0, created_at timestamp NOT NULL DEFAULT now(), PRIMARY KEY (session, hash))`,
	} {
		require.NoError(t, db.Exec(statement).Error)
	}

	migration, err := os.ReadFile("../../internal/database/migrations/20261219120000_add_api_keys.sql")
	require.NoError(t, err)
	up := strings.SplitN(string(migration), "-- +goose Down", 2)[0]
	for _, statement := range strings.Split(up, ";") {
		if strings.TrimSpace(statement) != "" {
			require.NoError(t, db.Exec(statement).Error)
		}
	}

	userID := time.Now().UnixNano()
	t.Cleanup(func() {
		_ = db.Exec("DELETE FROM teldrive.api_keys WHERE user_id = ?", userID).Error
		_ = db.Exec("DELETE FROM teldrive.sessions WHERE user_id = ?", userID).Error
		_ = db.Exec("DELETE FROM teldrive.users WHERE user_id = ?", userID).Error
	})
	return db, userID
}

func TestAPIKeyLifecycleAndAccessTokenCompatibility(t *testing.T) {
	db, userID := openAPIKeyTestDB(t)
	const secret = "test-api-key-secret"
	const sessionHash = "test-session-hash"
	session := models.Session{UserId: userID, Hash: sessionHash, Session: "telegram-session-data"}
	require.NoError(t, db.Create(&models.User{UserId: userID, Name: "Test User", UserName: "test", IsPremium: true}).Error)
	require.NoError(t, db.Create(&session).Error)

	ctx := auth.WithRequestMetadata(context.Background(), "198.51.100.42", "legacy-client/1.0")
	ctx = auth.WithClaims(ctx, &types.JWTClaims{
		Name: "Test User", UserName: "test", IsPremium: true, Hash: sessionHash, TgSession: session.Session,
		RegisteredClaims: jwt.RegisteredClaims{Subject: strconv.FormatInt(userID, 10), IssuedAt: jwt.NewNumericDate(time.Now().UTC())},
	})
	cfg := &config.ServerCmdConfig{}
	cfg.JWT.Secret = secret
	svc := &apiService{db: db, cnf: cfg, cache: cache.NewNoopCache()}

	created, err := svc.UsersCreateApiKey(ctx, &api.UserAPIKeyCreate{Name: "my script"})
	require.NoError(t, err)
	require.NotEmpty(t, created.Token)
	parts := strings.Split(created.Token, ".")
	require.Len(t, parts, 3)
	require.True(t, strings.HasPrefix(created.Token, "eyJ"), "credential should retain the compact JWT access-token shape")

	claims, err := auth.Decode(secret, created.Token)
	require.NoError(t, err)
	require.Equal(t, strconv.FormatInt(userID, 10), claims.Subject)
	require.Equal(t, sessionHash, claims.Hash)
	require.Equal(t, created.ID, claims.ID)
	require.Empty(t, claims.TgSession, "the Telegram session secret must not be embedded in the token")

	var stored models.APIKey
	require.NoError(t, db.Where("id = ?", created.ID).First(&stored).Error)
	require.Equal(t, auth.HashAPIToken(created.Token), stored.TokenHash)
	require.NotContains(t, stored.TokenHash, created.Token)

	verified, err := auth.VerifyUser(ctx, db, cache.NewNoopCache(), secret, created.Token)
	require.NoError(t, err)
	require.Equal(t, session.Session, verified.TgSession)

	listed, err := svc.UsersListApiKeys(ctx)
	require.NoError(t, err)
	require.Len(t, listed, 1)
	require.Equal(t, "my script", listed[0].Name)
	require.True(t, listed[0].LastUsedAt.IsSet())
	require.Equal(t, "198.51.100.42", listed[0].LastUsedIp.Value)
	require.Equal(t, "legacy-client/1.0", listed[0].LastUsedUserAgent.Value)

	require.NoError(t, svc.UsersRevokeApiKey(ctx, api.UsersRevokeApiKeyParams{ID: created.ID}))
	_, err = auth.VerifyUser(ctx, db, cache.NewNoopCache(), secret, created.Token)
	require.Error(t, err)
	listed, err = svc.UsersListApiKeys(ctx)
	require.NoError(t, err)
	require.Empty(t, listed)
}

func TestAPIKeyLogoutRevokesOnlyThatKey(t *testing.T) {
	db, userID := openAPIKeyTestDB(t)
	const secret = "test-api-key-secret"
	const sessionHash = "test-session-hash"
	session := models.Session{UserId: userID, Hash: sessionHash, Session: "telegram-session-data"}
	require.NoError(t, db.Create(&models.User{UserId: userID, Name: "Test User", UserName: "test", IsPremium: false}).Error)
	require.NoError(t, db.Create(&session).Error)

	cfg := &config.ServerCmdConfig{}
	cfg.JWT.Secret = secret
	svc := &apiService{db: db, cnf: cfg, cache: cache.NewNoopCache()}
	ctx := auth.WithClaims(context.Background(), &types.JWTClaims{
		Hash:             sessionHash,
		RegisteredClaims: jwt.RegisteredClaims{Subject: strconv.FormatInt(userID, 10), ID: "key-id"},
	})
	require.NoError(t, db.Create(&models.APIKey{ID: "key-id", UserId: userID, Name: "script", TokenHash: "digest", SessionHash: sessionHash}).Error)

	_, err := svc.AuthLogout(ctx)
	require.NoError(t, err)
	var keyCount int64
	require.NoError(t, db.Model(&models.APIKey{}).Where("user_id = ?", userID).Count(&keyCount).Error)
	require.Zero(t, keyCount)
	var sessionCount int64
	require.NoError(t, db.Model(&models.Session{}).Where("user_id = ?", userID).Count(&sessionCount).Error)
	require.EqualValues(t, 1, sessionCount)
}

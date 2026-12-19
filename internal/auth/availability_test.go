package auth

import (
	"context"
	"errors"
	"testing"

	"github.com/golang-jwt/jwt/v5"
	"github.com/tgdrive/teldrive/pkg/models"
	"github.com/tgdrive/teldrive/pkg/types"
	"gorm.io/gorm"
)

func TestVerifyUserRequiresRegisteredAPIKey(t *testing.T) {
	token, err := Encode("secret", &types.JWTClaims{
		RegisteredClaims: jwt.RegisteredClaims{Subject: "1", ID: "api-key-id"},
		Hash:             "session-hash",
	})
	if err != nil {
		t.Fatal(err)
	}

	_, err = verifyUser(context.Background(), "secret", token, func(context.Context, string) (*models.Session, error) {
		return &models.Session{UserId: 1, Session: "telegram-session"}, nil
	})
	if err == nil {
		t.Fatal("API-key-shaped token without an active key record was accepted")
	}
}

func TestVerifyUserAcceptsRegisteredAPIKeyAsBearerToken(t *testing.T) {
	token, err := Encode("secret", &types.JWTClaims{
		Name:             "Benji",
		RegisteredClaims: jwt.RegisteredClaims{Subject: "1", ID: "api-key-id"},
		Hash:             "session-hash",
	})
	if err != nil {
		t.Fatal(err)
	}

	claims, err := verifyUser(context.Background(), "secret", token,
		func(_ context.Context, hash string) (*models.Session, error) {
			if hash != "session-hash" {
				t.Fatalf("session hash = %q", hash)
			}
			return &models.Session{UserId: 1, Session: "telegram-session"}, nil
		},
		func(_ context.Context, receivedToken string, claims *types.JWTClaims) error {
			if receivedToken != token || claims.ID != "api-key-id" {
				t.Fatalf("unexpected key credential: token matches=%v id=%q", receivedToken == token, claims.ID)
			}
			return nil
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if claims.TgSession != "telegram-session" {
		t.Fatalf("Telegram session = %q", claims.TgSession)
	}
}

func TestVerifyUserRejectsRevokedAPIKeyBeforeSessionLookup(t *testing.T) {
	token, err := Encode("secret", &types.JWTClaims{
		RegisteredClaims: jwt.RegisteredClaims{Subject: "1", ID: "revoked-key"},
		Hash:             "session-hash",
	})
	if err != nil {
		t.Fatal(err)
	}
	sessionLookupCalled := false
	_, err = verifyUser(context.Background(), "secret", token,
		func(context.Context, string) (*models.Session, error) {
			sessionLookupCalled = true
			return &models.Session{UserId: 1}, nil
		},
		func(context.Context, string, *types.JWTClaims) error { return gorm.ErrRecordNotFound },
	)
	if err == nil || errors.Is(err, ErrUnavailable) || sessionLookupCalled {
		t.Fatalf("revoked key was not rejected before session lookup: err=%v lookup=%v", err, sessionLookupCalled)
	}
}

func TestVerifyUserDistinguishesUnavailableFromInvalid(t *testing.T) {
	token, err := Encode("secret", &types.JWTClaims{RegisteredClaims: jwt.RegisteredClaims{Subject: "1"}})
	if err != nil {
		t.Fatal(err)
	}
	unavailable := errors.New("database starting")
	for _, tt := range []struct {
		name            string
		lookupErr       error
		wantUnavailable bool
	}{
		{"startup unavailable", unavailable, true}, {"unknown session", gorm.ErrRecordNotFound, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := verifyUser(context.Background(), "secret", token, func(context.Context, string) (*models.Session, error) { return nil, tt.lookupErr })
			if err == nil || errors.Is(err, ErrUnavailable) != tt.wantUnavailable {
				t.Fatalf("wrong auth classification: %v", err)
			}
		})
	}
	called := false
	_, err = verifyUser(context.Background(), "secret", "invalid", func(context.Context, string) (*models.Session, error) { called = true; return nil, unavailable })
	if err == nil || called || errors.Is(err, ErrUnavailable) {
		t.Fatalf("invalid token touched dependency: %v %v", called, err)
	}
}

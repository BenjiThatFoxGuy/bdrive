package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/tgdrive/teldrive/internal/admission"

	"github.com/golang-jwt/jwt/v5"
	"github.com/ogen-go/ogen/ogenerrors"
	"github.com/tgdrive/teldrive/internal/api"
	"github.com/tgdrive/teldrive/internal/cache"
	"github.com/tgdrive/teldrive/internal/config"
	"github.com/tgdrive/teldrive/pkg/models"
	"github.com/tgdrive/teldrive/pkg/types"
	"gorm.io/gorm"
)

type authContextKey string

const authKey authContextKey = "authUser"

func Encode(secret string, claims *types.JWTClaims) (string, error) {

	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)

	return token.SignedString([]byte(secret))
}

func Decode(secret string, token string) (*types.JWTClaims, error) {
	claims := &types.JWTClaims{}

	tkn, err := jwt.ParseWithClaims(token, claims, func(token *jwt.Token) (any, error) {
		return []byte(secret), nil
	})
	if err != nil {
		return nil, err
	}
	if !tkn.Valid {
		return nil, fmt.Errorf("invalid token")
	}
	return claims, err
}

func GetUser(c context.Context) int64 {
	authUser, ok := c.Value(authKey).(*types.JWTClaims)
	if !ok || authUser == nil {
		return 0
	}
	userId, _ := strconv.ParseInt(authUser.Subject, 10, 64)
	return userId
}

func GetJWTUser(c context.Context) *types.JWTClaims {
	authUser, ok := c.Value(authKey).(*types.JWTClaims)
	if !ok {
		return nil
	}
	return authUser
}

var ErrUnavailable = errors.New("authentication dependency unavailable")

var sessionAdmission = admission.New(1, 2, time.Now)

func VerifyUser(ctx context.Context, db *gorm.DB, cacher cache.Cacher, secret, authCookie string) (*types.JWTClaims, error) {
	return verifyUser(ctx, secret, authCookie, func(ctx context.Context, hash string) (*models.Session, error) {
		return GetSessionByHash(ctx, db, cacher, hash)
	}, func(ctx context.Context, token string, claims *types.JWTClaims) error {
		return verifyAPIKeyRecord(ctx, db, token, claims)
	})
}

type apiKeyVerifier func(context.Context, string, *types.JWTClaims) error

func verifyUser(ctx context.Context, secret, authCookie string, lookup func(context.Context, string) (*models.Session, error), apiKeyVerifiers ...apiKeyVerifier) (*types.JWTClaims, error) {
	claims, err := Decode(secret, authCookie)
	if err != nil {
		return nil, err
	}
	id, err := strconv.ParseInt(claims.Subject, 10, 64)
	if err != nil || id <= 0 {
		return nil, errors.New("invalid token subject")
	}
	if claims.ID != "" {
		if len(apiKeyVerifiers) == 0 || apiKeyVerifiers[0] == nil {
			return nil, errors.New("invalid API key")
		}
		if err := apiKeyVerifiers[0](ctx, authCookie, claims); err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil, errors.New("invalid API key")
			}
			if errors.Is(err, context.Canceled) {
				return nil, err
			}
			return nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
		}
	}
	session, err := lookup(ctx, claims.Hash)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, errors.New("invalid session")
		}
		return nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	if session == nil || session.UserId != id {
		return nil, errors.New("invalid session")
	}
	claims.TgSession = session.Session
	return claims, nil
}

// Only a bounded number of requests can probe an unavailable session database.
// A restart does not launch one initialization attempt per reconnecting mount request.
func lookupSession(ctx context.Context, query func(context.Context) error) error {
	finish, err := sessionAdmission.Begin(ctx, "sessions")
	if err != nil {
		return fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	err = query(ctx)
	failed := err != nil && !errors.Is(err, gorm.ErrRecordNotFound) && !errors.Is(err, context.Canceled)
	finish(failed)
	if failed {
		return fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	return err
}

func GetSessionByHash(ctx context.Context, db *gorm.DB, cache cache.Cacher, hash string) (*models.Session, error) {
	var session models.Session
	key := fmt.Sprintf("sessions:%s", hash)

	err := cache.Get(ctx, key, &session)

	if err != nil {
		if err := lookupSession(ctx, func(ctx context.Context) error {
			return db.WithContext(ctx).Model(&models.Session{}).Where("hash = ?", hash).First(&session).Error
		}); err != nil {
			return nil, err
		}
		cache.Set(ctx, key, &session, 0)
	}

	return &session, nil

}

// GetSessionByUserId returns the newest Telegram session belonging to userId.
//
// Share viewers never present the owner's credentials, so anything acting on a
// share's behalf (streaming a file, building a zip) has no session of its own to
// fall back on when the owner has no bots configured. Looking the owner's
// session up by id is what makes those paths work on bot-less deployments.
// The cacher parameter is deliberately not named "cache": that would shadow the
// cache package and put its key helpers out of reach inside this function.
func GetSessionByUserId(ctx context.Context, db *gorm.DB, cacher cache.Cacher, userId int64) (*models.Session, error) {
	var session models.Session
	key := cache.KeySessionUser(userId)

	if err := cacher.Get(ctx, key, &session); err != nil {
		if err := lookupSession(ctx, func(ctx context.Context) error {
			return db.WithContext(ctx).Model(&models.Session{}).Where("user_id = ?", userId).
				Order("created_at desc").First(&session).Error
		}); err != nil {
			return nil, err
		}
		cacher.Set(ctx, key, &session, 0)
	}

	return &session, nil
}

type securityHandler struct {
	db    *gorm.DB
	cache cache.Cacher
	cfg   *config.JWTConfig
}

func (s *securityHandler) HandleApiKeyAuth(ctx context.Context, operationName api.OperationName, t api.ApiKeyAuth) (context.Context, error) {
	return s.handleAuth(ctx, t.APIKey)
}

func (s *securityHandler) HandleBearerAuth(ctx context.Context, operationName api.OperationName, t api.BearerAuth) (context.Context, error) {
	return s.handleAuth(ctx, t.Token)
}

// WithClaims returns a context carrying verified JWT claims.
func WithClaims(ctx context.Context, claims *types.JWTClaims) context.Context {
	return context.WithValue(ctx, authKey, claims)
}

// FromRequest verifies a request's credentials (access_token cookie, or a
// Bearer Authorization header) and returns a context carrying the claims.
//
// Routes registered directly on the chi mux sit outside the generated OAS
// server, so its security handler never runs for them; this is what lets them
// resolve the caller the same way.
func FromRequest(ctx context.Context, db *gorm.DB, cacher cache.Cacher, secret string, r *http.Request) (context.Context, error) {
	metadata := requestMetadataFrom(r)
	ctx = WithRequestMetadata(ctx, metadata.ip, metadata.userAgent)
	token := ""
	if c, err := r.Cookie("access_token"); err == nil {
		token = c.Value
	} else if header := r.Header.Get("Authorization"); strings.HasPrefix(header, "Bearer ") {
		token = strings.TrimSpace(strings.TrimPrefix(header, "Bearer "))
	}
	if token == "" {
		return nil, errors.New("missing token")
	}
	claims, err := VerifyUser(ctx, db, cacher, secret, token)
	if err != nil {
		return nil, err
	}
	return WithClaims(ctx, claims), nil
}

func (s *securityHandler) handleAuth(ctx context.Context, token string) (context.Context, error) {
	claims, err := VerifyUser(ctx, s.db, s.cache, s.cfg.Secret, token)
	if err != nil {
		return nil, &ogenerrors.SecurityError{Err: err}
	}
	return WithClaims(ctx, claims), nil
}

func NewSecurityHandler(db *gorm.DB, cache cache.Cacher, cfg *config.JWTConfig) api.SecurityHandler {
	return &securityHandler{db: db, cache: cache, cfg: cfg}
}

var _ api.SecurityHandler = (*securityHandler)(nil)

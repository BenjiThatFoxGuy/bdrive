package auth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/tgdrive/teldrive/pkg/models"
	"github.com/tgdrive/teldrive/pkg/types"
	"gorm.io/gorm"
)

type requestMetadata struct {
	ip        string
	userAgent string
}

type requestMetadataKey struct{}

func WithRequestMetadata(ctx context.Context, ip, userAgent string) context.Context {
	return context.WithValue(ctx, requestMetadataKey{}, requestMetadata{ip: ip, userAgent: userAgent})
}

func RequestUserAgent(ctx context.Context) string {
	metadata, _ := ctx.Value(requestMetadataKey{}).(requestMetadata)
	return metadata.userAgent
}

func RequestMetadataMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		metadata := requestMetadataFrom(r)
		ctx := WithRequestMetadata(r.Context(), metadata.ip, metadata.userAgent)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func requestMetadataFrom(r *http.Request) requestMetadata {
	ip := r.RemoteAddr
	if host, _, err := net.SplitHostPort(ip); err == nil {
		ip = host
	}
	if parsed := net.ParseIP(strings.TrimSpace(ip)); parsed != nil {
		ip = parsed.String()
	} else {
		ip = ""
	}

	ua := strings.ToValidUTF8(r.UserAgent(), "")
	if utf8.RuneCountInString(ua) > 512 {
		runes := []rune(ua)
		ua = string(runes[:512])
	}
	return requestMetadata{ip: ip, userAgent: ua}
}

func HashAPIToken(token string) string {
	hash := sha256.Sum256([]byte(token))
	return hex.EncodeToString(hash[:])
}

func verifyAPIKeyRecord(ctx context.Context, db *gorm.DB, token string, claims *types.JWTClaims) error {
	userID, err := strconv.ParseInt(claims.Subject, 10, 64)
	if err != nil || userID <= 0 || claims.ID == "" || claims.Hash == "" {
		return gorm.ErrRecordNotFound
	}

	metadata, _ := ctx.Value(requestMetadataKey{}).(requestMetadata)
	usedAt := time.Now().UTC()
	queryCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	result := db.WithContext(queryCtx).Model(&models.APIKey{}).
		Where("id = ? AND user_id = ? AND session_hash = ? AND token_hash = ?",
			claims.ID, userID, claims.Hash, HashAPIToken(token)).
		Updates(map[string]any{
			"last_used_at":         usedAt,
			"last_used_ip":         metadata.ip,
			"last_used_user_agent": metadata.userAgent,
		})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return gorm.ErrRecordNotFound
	}
	return nil
}

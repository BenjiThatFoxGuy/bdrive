package services

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// shareTokenTTL bounds how long a password-derived capability can reach share
// media. It is long enough for a browser tab to stay open through a long
// download, but short enough that a copied URL does not grant durable access.
const shareTokenTTL = 24 * time.Hour

// issueShareToken returns a signed, share-scoped capability. The UI appends it
// as the shareToken query parameter to file, thumbnail and zip URLs: unlike a
// Basic Authorization header, a query parameter survives plain <img>/<video>
// loads, form navigation and server-side resizers such as imgproxy.
func issueShareToken(secret, shareID string, now time.Time) string {
	payload := fmt.Sprintf("%s|%d", shareID, now.Add(shareTokenTTL).Unix())
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(payload))
	raw := append([]byte(payload), mac.Sum(nil)...)
	return base64.RawURLEncoding.EncodeToString(raw)
}

// verifyShareToken checks the signature, the expiry and the share binding. The
// binding matters: without it a token issued for one share would unlock every
// other protected share of the same user.
func verifyShareToken(secret, token, shareID string, now time.Time) bool {
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil || len(raw) <= sha256.Size {
		return false
	}
	payload, signature := raw[:len(raw)-sha256.Size], raw[len(raw)-sha256.Size:]
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(payload)
	if !hmac.Equal(signature, mac.Sum(nil)) {
		return false
	}
	parts := strings.Split(string(payload), "|")
	if len(parts) != 2 || parts[0] != shareID {
		return false
	}
	expiresAt, err := strconv.ParseInt(parts[1], 10, 64)
	return err == nil && now.Unix() < expiresAt
}

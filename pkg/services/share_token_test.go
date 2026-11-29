package services

import (
	"testing"
	"time"
)

func TestShareTokenRoundTrip(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	token := issueShareToken("secret", "share-1", now)
	if !verifyShareToken("secret", token, "share-1", now.Add(time.Hour)) {
		t.Fatal("valid token rejected")
	}
}

func TestShareTokenRejectsTamperingAndWrongShare(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	token := issueShareToken("secret", "share-1", now)

	if verifyShareToken("other-secret", token, "share-1", now) {
		t.Fatal("wrong secret accepted")
	}
	if verifyShareToken("secret", token, "share-2", now) {
		t.Fatal("token accepted for a different share")
	}
	if verifyShareToken("secret", token+"x", "share-1", now) {
		t.Fatal("tampered token accepted")
	}
	if verifyShareToken("secret", "not-a-token", "share-1", now) {
		t.Fatal("malformed token accepted")
	}
}

func TestShareTokenExpires(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	token := issueShareToken("secret", "share-1", now)
	if verifyShareToken("secret", token, "share-1", now.Add(shareTokenTTL+time.Second)) {
		t.Fatal("expired token accepted")
	}
}

package auth

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestRequestMetadataMiddlewareCapturesPeerIPAndUserAgent(t *testing.T) {
	var got requestMetadata
	handler := RequestMetadataMiddleware(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		got, _ = r.Context().Value(requestMetadataKey{}).(requestMetadata)
	}))
	req := httptest.NewRequest(http.MethodGet, "/api/users/api-keys", nil)
	req.RemoteAddr = "198.51.100.42:43122"
	req.Header.Set("User-Agent", "legacy-script/2.0")
	handler.ServeHTTP(httptest.NewRecorder(), req)

	if got.ip != "198.51.100.42" {
		t.Fatalf("peer IP = %q", got.ip)
	}
	if got.userAgent != "legacy-script/2.0" {
		t.Fatalf("user agent = %q", got.userAgent)
	}
}

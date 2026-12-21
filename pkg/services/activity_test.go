package services

import (
	"bufio"
	"context"
	"io"
	"strings"
	"testing"

	"github.com/tgdrive/teldrive/internal/activity"
	"github.com/tgdrive/teldrive/internal/api"
	"github.com/tgdrive/teldrive/internal/auth"
	"github.com/tgdrive/teldrive/pkg/types"
)

func TestClassifyActivitySource(t *testing.T) {
	cases := []struct {
		name      string
		userAgent string
		fileShare bool
		want      api.ActivitySource
	}{
		{name: "rclone", userAgent: "rclone/v1.69.0", want: api.ActivitySourceRclone},
		{name: "browser", userAgent: "Mozilla/5.0 Chrome/130", want: api.ActivitySourceWeb},
		{name: "script", userAgent: "curl/8.0", want: api.ActivitySourceAPI},
		{name: "missing", want: api.ActivitySourceUnknown},
		{name: "file share overrides browser", userAgent: "Mozilla/5.0", fileShare: true, want: api.ActivitySourceFileShare},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := classifyActivitySource(tc.userAgent, tc.fileShare); got != tc.want {
				t.Fatalf("classifyActivitySource() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestActivitySnapshotIsScopedToAuthenticatedUser(t *testing.T) {
	tracker := activity.New()
	tracker.Start(activity.Operation{UserID: 41, Kind: "download", Source: "rclone", Phase: "streaming", FileID: "file-1", BytesDone: 24})
	tracker.Start(activity.Operation{UserID: 42, Kind: "download", Source: "web", Phase: "streaming", FileID: "private-file"})
	a := &apiService{activity: tracker}

	claims := &types.JWTClaims{}
	claims.Subject = "41"
	ctx := auth.WithClaims(context.Background(), claims)
	snapshot, err := a.ActivitySnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Operations) != 1 || snapshot.Operations[0].FileId.Value != "file-1" {
		t.Fatalf("unexpected user-scoped operations: %+v", snapshot.Operations)
	}
	if snapshot.Operations[0].BytesDone != 24 {
		t.Fatalf("bytesDone = %d, want 24", snapshot.Operations[0].BytesDone)
	}
}

func TestActivityStreamSendsSnapshotAsSSE(t *testing.T) {
	claims := &types.JWTClaims{}
	claims.Subject = "41"
	ctx, cancel := context.WithCancel(auth.WithClaims(context.Background(), claims))
	stream, err := (&apiService{}).ActivityStream(ctx)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	if stream.CacheControl != api.ActivityStreamOKCacheControlNoCache {
		t.Fatalf("Cache-Control = %q", stream.CacheControl)
	}
	defer cancel()
	reader := bufio.NewReader(stream.Response.Data)
	line, err := reader.ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(line, "data: {") {
		t.Fatalf("first SSE line = %q", line)
	}
	blank, err := reader.ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	if blank != "\n" {
		t.Fatalf("SSE event terminator = %q", blank)
	}
	if closer, ok := stream.Response.Data.(io.Closer); ok {
		_ = closer.Close()
	}
}

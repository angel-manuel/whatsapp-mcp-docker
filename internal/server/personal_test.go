package server

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/angel-manuel/whatsapp-mcp-docker/internal/config"
)

// Personal mode is the 0.7 contract: AUTH_TOKEN as the only credential, and
// the session at the root of the data dir.
func TestRun_PersonalMode(t *testing.T) {
	dataDir := t.TempDir()
	start := func(token string, lockWait time.Duration) (base string, stop func()) {
		port := pickPort(t)
		srv := New(&config.Config{
			Transport:   config.TransportHTTP,
			BindAddr:    "127.0.0.1",
			Port:        port,
			DataDir:     dataDir,
			MaxSessions: 1,
			AuthToken:   token,
			LockWait:    lockWait,

			StdioSession:        "default",
			MediaMaxUploadBytes: 1 << 20,
		}, slog.New(slog.NewTextHandler(io.Discard, nil)))
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- srv.Run(ctx) }()
		base = fmt.Sprintf("http://127.0.0.1:%d", port)
		waitHealthz(t, base+"/healthz", func(b map[string]any) bool { return b["state"] == nil })
		return base, func() {
			cancel()
			if err := <-done; err != nil {
				t.Errorf("Run: %v", err)
			}
		}
	}
	status := func(method, url, bearer, body string) int {
		t.Helper()
		req, err := http.NewRequest(method, url, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}

	base, stop := start("short", 0) // 0.7 took a token of any length
	for _, bearer := range []string{"", "wrong", "shortx", newToken(t)} {
		for _, path := range []string{"/mcp", "/media", "/sessions", "/nope"} {
			if got := status(http.MethodPost, base+path, bearer, mcpInit); got != http.StatusUnauthorized {
				t.Errorf("POST %s bearer=%q: %d, want 401", path, bearer, got)
			}
		}
	}
	if got := status(http.MethodPost, base+"/mcp", "short", mcpInit); got != http.StatusOK {
		t.Errorf("POST /mcp: %d, want 200", got)
	}
	if got := status(http.MethodPost, base+"/media", "short", "bytes"); got != http.StatusCreated {
		t.Errorf("POST /media: %d, want 201", got)
	}
	if got := status(http.MethodGet, base+"/sessions", "short", ""); got != http.StatusNotFound {
		t.Errorf("GET /sessions: %d, want 404", got)
	}
	stop()

	for _, name := range []string{"session.db", "cache.db", "media"} {
		if _, err := os.Stat(filepath.Join(dataDir, name)); err != nil {
			t.Errorf("not in the 0.7 place: %v", err)
		}
	}
	if _, err := os.Stat(filepath.Join(dataDir, "sessions")); !os.IsNotExist(err) {
		t.Errorf("sessions/ was created: %v", err)
	}

	// Same volume, new token, with LOCK_WAIT's early listener.
	base, stop = start("rotated", 5*time.Second)
	defer stop()
	if got := status(http.MethodPost, base+"/mcp", "short", mcpInit); got != http.StatusUnauthorized {
		t.Errorf("old token after rotation: %d, want 401", got)
	}
	if got := status(http.MethodPost, base+"/mcp", "rotated", mcpInit); got != http.StatusOK {
		t.Errorf("rotated token: %d, want 200", got)
	}
}

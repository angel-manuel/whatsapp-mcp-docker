package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/angel-manuel/whatsapp-mcp-docker/internal/config"
	"github.com/angel-manuel/whatsapp-mcp-docker/internal/pgdb"
	"github.com/angel-manuel/whatsapp-mcp-docker/internal/pgdb/pgtest"
	"github.com/angel-manuel/whatsapp-mcp-docker/internal/wa"
)

// fakeLocker is held for its first `held` attempts, then free.
type fakeLocker struct {
	held     int
	heldErr  error
	attempts int
}

func (f *fakeLocker) try() error {
	f.attempts++
	if f.attempts <= f.held {
		return fmt.Errorf("%w: fake", f.heldErr)
	}
	return nil
}

func TestWaitForLock_RetriesUntilFree(t *testing.T) {
	t.Parallel()
	for _, heldErr := range []error{wa.ErrLockHeld, pgdb.ErrLockHeld} {
		f := &fakeLocker{held: 3, heldErr: heldErr}
		var notified int
		err := waitForLock(context.Background(), time.Now().Add(5*time.Second), time.Millisecond,
			f.try, func(error) { notified++ })
		if err != nil {
			t.Fatalf("%v: waitForLock = %v, want nil", heldErr, err)
		}
		if f.attempts != 4 {
			t.Errorf("%v: attempts = %d, want 4", heldErr, f.attempts)
		}
		if notified != 1 {
			t.Errorf("%v: onHeld called %d times, want once", heldErr, notified)
		}
	}
}

// Without LOCK_WAIT (zero deadline) a held lock fails on the first try.
func TestWaitForLock_ZeroDeadlineTriesOnce(t *testing.T) {
	t.Parallel()
	f := &fakeLocker{held: 1, heldErr: wa.ErrLockHeld}
	err := waitForLock(context.Background(), time.Time{}, time.Millisecond, f.try, nil)
	if !errors.Is(err, wa.ErrLockHeld) || f.attempts != 1 {
		t.Fatalf("err = %v after %d attempts, want ErrLockHeld after 1", err, f.attempts)
	}
}

func TestWaitForLock_GivesUpAtDeadline(t *testing.T) {
	t.Parallel()
	f := &fakeLocker{held: 1 << 30, heldErr: pgdb.ErrLockHeld}
	start := time.Now()
	err := waitForLock(context.Background(), start.Add(50*time.Millisecond), 5*time.Millisecond, f.try, nil)
	if !errors.Is(err, pgdb.ErrLockHeld) {
		t.Fatalf("err = %v, want ErrLockHeld", err)
	}
	if elapsed := time.Since(start); elapsed < 50*time.Millisecond || elapsed > 2*time.Second {
		t.Errorf("gave up after %s, want about 50ms", elapsed)
	}
	if f.attempts < 2 {
		t.Errorf("attempts = %d, want retries", f.attempts)
	}
}

// Anything but a held lock (a bad path, an unreachable database) is not
// worth waiting out.
func TestWaitForLock_OtherErrorsAreNotRetried(t *testing.T) {
	t.Parallel()
	boom := errors.New("boom")
	attempts := 0
	err := waitForLock(context.Background(), time.Now().Add(time.Minute), time.Millisecond,
		func() error { attempts++; return boom }, nil)
	if !errors.Is(err, boom) || attempts != 1 {
		t.Fatalf("err = %v after %d attempts, want boom after 1", err, attempts)
	}
}

func TestWaitForLock_StopsOnCancel(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	f := &fakeLocker{held: 1 << 30, heldErr: wa.ErrLockHeld}
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()
	err := waitForLock(ctx, time.Now().Add(time.Minute), time.Millisecond, f.try, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

func getJSON(t *testing.T, method, url, gatewayKey string) (*http.Response, map[string]any) {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(mcpInit))
	if err != nil {
		t.Fatal(err)
	}
	if gatewayKey != "" {
		req.Header.Set(GatewayKeyHeader, gatewayKey)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var body map[string]any
	_ = json.Unmarshal(raw, &body)
	return resp, body
}

// While waiting for the lock, /healthz passes (so a startup probe
// succeeds) and every other route answers 503 instance_lock_wait — but
// only after the gateway key check, as always.
func TestStartupGate_HealthzUpOtherRoutes503(t *testing.T) {
	t.Parallel()
	gate := newStartupGate(gatewayKeyGuard(testGatewayKey), testOperatorKey)
	ts := httptest.NewServer(gate)
	defer ts.Close()

	resp, body := getJSON(t, http.MethodGet, ts.URL+"/healthz", "")
	if resp.StatusCode != http.StatusOK || body["state"] != stateWaitingForLock || body["status"] != "ok" {
		t.Fatalf("/healthz = %d %v, want 200 waiting_for_lock", resp.StatusCode, body)
	}

	for _, rt := range []struct{ method, path string }{
		{http.MethodPost, "/mcp"},
		{http.MethodGet, "/media/" + strings.Repeat("ab", 32)},
		{http.MethodPost, "/sessions"},
	} {
		resp, body := getJSON(t, rt.method, ts.URL+rt.path, "wrong")
		if resp.StatusCode != http.StatusUnauthorized || body["code"] != "gateway_key" {
			t.Errorf("%s %s wrong key: %d %v, want 401 gateway_key", rt.method, rt.path, resp.StatusCode, body)
		}
		resp, body = getJSON(t, rt.method, ts.URL+rt.path, testGatewayKey)
		if resp.StatusCode != http.StatusServiceUnavailable || body["code"] != "instance_lock_wait" {
			t.Errorf("%s %s: %d %v, want 503 instance_lock_wait", rt.method, rt.path, resp.StatusCode, body)
		}
		if resp.Header.Get("Retry-After") == "" {
			t.Errorf("%s %s: no Retry-After", rt.method, rt.path)
		}
	}

	// The operator key alone opens the operator routes here too.
	for bearer, want := range map[string]int{
		testOperatorKey: http.StatusServiceUnavailable,
		"wrong":         http.StatusUnauthorized,
	} {
		req, _ := http.NewRequest(http.MethodGet, ts.URL+"/sessions", nil)
		req.Header.Set("Authorization", "Bearer "+bearer)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("GET /sessions bearer=%q: %d, want %d", bearer, resp.StatusCode, want)
		}
	}

	gate.setState(stateStarting)
	resp, body = getJSON(t, http.MethodPost, ts.URL+"/mcp", testGatewayKey)
	if resp.StatusCode != http.StatusServiceUnavailable || body["code"] != "starting" {
		t.Errorf("starting: %d %v, want 503 starting", resp.StatusCode, body)
	}

	gate.ready(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTeapot)
	}))
	for _, path := range []string{"/healthz", "/mcp"} {
		if resp, _ := getJSON(t, http.MethodGet, ts.URL+path, testGatewayKey); resp.StatusCode != http.StatusTeapot {
			t.Errorf("after ready, %s = %d, want the real handler", path, resp.StatusCode)
		}
	}
}

func waitHealthz(t *testing.T, url string, want func(map[string]any) bool) map[string]any {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		resp, err := http.Get(url)
		if err == nil {
			var body map[string]any
			_ = json.NewDecoder(resp.Body).Decode(&body)
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK && want(body) {
				return body
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s never reached the wanted state (last err %v)", url, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A rolling deploy on one data dir: the second process comes up healthy
// but refuses traffic while the first holds the lock, and takes over once
// the first stops.
func TestRun_LockWaitTakesOverWhenFirstStops(t *testing.T) {
	orig := lockRetryInterval
	lockRetryInterval = 10 * time.Millisecond
	t.Cleanup(func() { lockRetryInterval = orig })

	dataDir := t.TempDir()
	mk := func(port int, wait time.Duration) *Server {
		return New(&config.Config{
			Transport:   config.TransportHTTP,
			BindAddr:    "127.0.0.1",
			Port:        port,
			DataDir:     dataDir,
			MaxSessions: 1,
			GatewayKey:  testGatewayKey,
			LockWait:    wait,
		}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	}

	port1 := pickPort(t)
	ctx1, cancel1 := context.WithCancel(context.Background())
	done1 := make(chan error, 1)
	go func() { done1 <- mk(port1, 0).Run(ctx1) }()
	stopped1 := false
	defer func() {
		if !stopped1 {
			cancel1()
			if err := <-done1; err != nil {
				t.Errorf("first Run: %v", err)
			}
		}
	}()
	waitHealthz(t, fmt.Sprintf("http://127.0.0.1:%d/healthz", port1),
		func(b map[string]any) bool { return b["state"] == nil })

	port2 := pickPort(t)
	base2 := fmt.Sprintf("http://127.0.0.1:%d", port2)
	ctx2, cancel2 := context.WithCancel(context.Background())
	done2 := make(chan error, 1)
	go func() { done2 <- mk(port2, 30*time.Second).Run(ctx2) }()
	defer func() {
		cancel2()
		if err := <-done2; err != nil {
			t.Errorf("second Run: %v", err)
		}
	}()

	waitHealthz(t, base2+"/healthz", func(b map[string]any) bool { return b["state"] == stateWaitingForLock })
	if resp, body := getJSON(t, http.MethodGet, base2+"/mcp", testGatewayKey); resp.StatusCode != http.StatusServiceUnavailable || body["code"] != "instance_lock_wait" {
		t.Fatalf("GET /mcp while waiting: %d %v, want 503 instance_lock_wait", resp.StatusCode, body)
	}

	cancel1()
	stopped1 = true
	if err := <-done1; err != nil {
		t.Fatalf("first Run: %v", err)
	}

	waitHealthz(t, base2+"/healthz", func(b map[string]any) bool { return b["state"] == nil })
	if resp, body := getJSON(t, http.MethodGet, base2+"/mcp", testGatewayKey); body["code"] != "unauthorized" {
		t.Fatalf("GET /mcp after takeover: %d %v, want the real handler's 401 unauthorized", resp.StatusCode, body)
	}
}

// With LOCK_WAIT, a lock that is never released still ends in a non-zero
// exit once the wait runs out, and the early listener is closed.
func TestRun_LockWaitTimesOut(t *testing.T) {
	orig := lockRetryInterval
	lockRetryInterval = 10 * time.Millisecond
	t.Cleanup(func() { lockRetryInterval = orig })

	dataDir := t.TempDir()
	held, err := wa.AcquireLock(dataDir + "/.lock")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Release() }()

	port := pickPort(t)
	err = New(&config.Config{
		Transport:   config.TransportHTTP,
		BindAddr:    "127.0.0.1",
		Port:        port,
		DataDir:     dataDir,
		MaxSessions: 1,
		GatewayKey:  testGatewayKey,
		LockWait:    100 * time.Millisecond,
	}, slog.New(slog.NewTextHandler(io.Discard, nil))).Run(context.Background())
	if err == nil || !strings.Contains(err.Error(), "LOCK_WAIT=100ms") {
		t.Fatalf("Run = %v, want a lock error naming LOCK_WAIT", err)
	}
	if resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/healthz", port)); err == nil {
		_ = resp.Body.Close()
		t.Fatal("listener still up after giving up on the lock")
	}
}

// On Postgres the advisory lock is waited for the same way: held by
// another connection, lockDatabase retries and takes it once released, and
// without a deadline it fails at once.
func TestLockDatabase_WaitsForAdvisoryLock(t *testing.T) {
	pgtest.SkipUnlessEnabled(t)
	orig := lockRetryInterval
	lockRetryInterval = 10 * time.Millisecond
	t.Cleanup(func() { lockRetryInterval = orig })

	ctx := context.Background()
	other, err := pgdb.Open(ctx, pgtest.URL(), "", 1)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = other.Close() }()
	held, err := pgdb.TryLock(ctx, other, "whatsapp-mcp/root")
	if err != nil {
		t.Fatalf("TryLock: %v", err)
	}

	srv := New(&config.Config{DatabaseURL: pgtest.URL(), LockWait: 10 * time.Second},
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	if _, err := srv.lockDatabase(ctx, time.Time{}); !errors.Is(err, pgdb.ErrLockHeld) {
		t.Fatalf("fail-fast lockDatabase = %v, want ErrLockHeld", err)
	}

	time.AfterFunc(100*time.Millisecond, func() { _ = held.Release() })
	release, err := srv.lockDatabase(ctx, time.Now().Add(10*time.Second))
	if err != nil {
		t.Fatalf("lockDatabase = %v, want the lock once released", err)
	}
	release()
}

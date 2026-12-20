package server

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sync/atomic"
	"time"

	applog "github.com/angel-manuel/whatsapp-mcp-docker/internal/log"
	"github.com/angel-manuel/whatsapp-mcp-docker/internal/pgdb"
	"github.com/angel-manuel/whatsapp-mcp-docker/internal/wa"
)

// lockRetryInterval is how often a held instance lock is retried under
// LOCK_WAIT. A variable so tests can shorten it.
var lockRetryInterval = time.Second

// lockWaitRetryAfter is the Retry-After, in seconds, sent with
// instance_lock_wait. A rolling deploy's old instance usually lets go
// within its shutdown grace period, so a short retry is right.
const lockWaitRetryAfter = "5"

// isLockHeld reports whether err means another process holds an instance
// lock, as opposed to the lock being impossible to take at all.
func isLockHeld(err error) bool {
	return errors.Is(err, wa.ErrLockHeld) || errors.Is(err, pgdb.ErrLockHeld)
}

// waitForLock calls try until it succeeds or fails with anything but a held
// lock, retrying every interval until deadline. A zero deadline tries
// exactly once, the fail-fast behaviour without LOCK_WAIT. onHeld, if set,
// is called once, on the first held attempt. Cancelling ctx stops the wait
// with ctx's error.
func waitForLock(ctx context.Context, deadline time.Time, interval time.Duration,
	try func() error, onHeld func(error)) error {
	for first := true; ; first = false {
		err := try()
		if err == nil || !isLockHeld(err) {
			return err
		}
		if deadline.IsZero() || !time.Now().Before(deadline) {
			return err
		}
		if first && onHeld != nil {
			onHeld(err)
		}
		wait := min(interval, time.Until(deadline))
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
	}
}

// Startup states reported by /healthz while the gate is up.
const (
	stateWaitingForLock = "waiting_for_lock"
	stateStarting       = "starting"
)

// startupGate is the HTTP handler while the server waits for its instance
// locks under LOCK_WAIT and then opens its sessions. /healthz answers 200
// so a platform's startup probe passes — on Cloud Run that is what shifts
// traffic and stops the old instance, releasing the lock. Every other route
// still requires its usual key, then answers 503 with Retry-After. Once
// ready is called, every request goes to the real handler.
type startupGate struct {
	next    atomic.Pointer[http.Handler]
	state   atomic.Pointer[string]
	waiting http.Handler
}

func newStartupGate(guard func(http.Handler) http.Handler, operatorKey string) *startupGate {
	g := &startupGate{}
	g.setState(stateWaitingForLock)
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", g.healthz)
	mux.Handle("/", guard(http.HandlerFunc(g.unavailable)))
	if op := newSecret(operatorKey); op.set {
		operatorRoutes(mux, op, g.unavailable, g.unavailable)
	}
	g.waiting = mux
	return g
}

func (g *startupGate) setState(s string) { g.state.Store(&s) }

// ready routes every later request to h.
func (g *startupGate) ready(h http.Handler) { g.next.Store(&h) }

func (g *startupGate) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if h := g.next.Load(); h != nil {
		(*h).ServeHTTP(w, r)
		return
	}
	g.waiting.ServeHTTP(w, r)
}

func (g *startupGate) healthz(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "state": *g.state.Load()})
}

func (g *startupGate) unavailable(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Retry-After", lockWaitRetryAfter)
	if *g.state.Load() == stateWaitingForLock {
		writeError(w, http.StatusServiceUnavailable, "instance_lock_wait",
			"this instance is waiting for another whatsapp-mcp process to release the instance lock; retry shortly")
		return
	}
	writeError(w, http.StatusServiceUnavailable, "starting",
		"this instance is opening its sessions; retry shortly")
}

// logLockWait returns an onHeld callback for waitForLock that says what is
// being waited for and for how long at most.
func (s *Server) logLockWait(what string) func(error) {
	return func(err error) {
		applog.WithEvent(s.log, "server.lock_wait").Info("instance lock held by another process; waiting",
			slog.String("lock", what),
			slog.Duration("lock_wait", s.cfg.LockWait),
			slog.String("err", err.Error()))
	}
}

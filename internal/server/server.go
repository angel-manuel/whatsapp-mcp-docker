// Package server wires the loaded configuration and logger into a runnable
// application. Over HTTP it hosts many WhatsApp sessions behind one
// gateway key, each selected (and on first use created) by its own bearer
// token; over stdio it serves exactly one session.
package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/angel-manuel/whatsapp-mcp-docker/internal/config"
	applog "github.com/angel-manuel/whatsapp-mcp-docker/internal/log"
	"github.com/angel-manuel/whatsapp-mcp-docker/internal/mcp"
	"github.com/angel-manuel/whatsapp-mcp-docker/internal/pgdb"
	"github.com/angel-manuel/whatsapp-mcp-docker/internal/sessions"
	"github.com/angel-manuel/whatsapp-mcp-docker/internal/wa"
)

// shutdownTimeout bounds how long we wait for the transport to exit after
// context cancellation so we don't block indefinitely on a slow consumer.
const shutdownTimeout = 10 * time.Second

// Version is baked into the MCP server identity. main overrides this via
// ldflags at build time.
var Version = "0.0.0-dev"

// Server is the top-level application container.
type Server struct {
	cfg *config.Config
	log *slog.Logger
}

// New constructs a Server from an already-loaded config and logger.
func New(cfg *config.Config, log *slog.Logger) *Server {
	return &Server{cfg: cfg, log: log}
}

// sessionOptions is the configuration every session shares.
func (s *Server) sessionOptions() sessions.Options {
	return sessions.Options{
		Name:                "whatsapp-mcp",
		Version:             Version,
		Transport:           mcp.TransportMode(s.cfg.Transport),
		PairDeviceName:      s.cfg.PairDeviceName,
		FFmpegPath:          s.cfg.FFmpegPath,
		MediaMaxBytes:       s.cfg.MediaMaxBytes,
		MediaTTL:            s.cfg.MediaTTL,
		MediaSweepInterval:  s.cfg.MediaSweepInterval,
		MediaMaxUploadBytes: s.cfg.MediaMaxUploadBytes,
		DatabaseURL:         s.cfg.DatabaseURL,
		Logger:              s.log,
	}
}

// Run blocks until ctx is cancelled or a subsystem errors fatally. It
// orchestrates startup and graceful shutdown of all owned subsystems.
func (s *Server) Run(ctx context.Context) error {
	log := applog.WithEvent(s.log, "server.start")
	log.Info("server starting",
		slog.String("transport", string(s.cfg.Transport)),
		slog.String("bind_addr", s.cfg.BindAddr),
		slog.Int("port", s.cfg.Port),
		slog.String("data_dir", s.cfg.DataDir),
		slog.String("database", s.databaseKind()),
	)

	if err := os.MkdirAll(s.cfg.DataDir, 0o700); err != nil {
		return fmt.Errorf("create data dir: %w", err)
	}

	var runErr error
	if s.cfg.Transport == config.TransportStdio {
		runErr = s.lockAndRun(ctx, s.runStdio)
	} else {
		runErr = s.runHTTP(ctx)
	}
	applog.WithEvent(s.log, "server.stop").Info("server stopping")
	return runErr
}

// lockAndRun takes the instance locks, then runs fn while holding them.
// Stopped while still waiting for a lock (LOCK_WAIT), it returns nil: that
// is a normal shutdown, not a failure.
func (s *Server) lockAndRun(ctx context.Context, fn func(context.Context) error) error {
	release, err := s.acquireLocks(ctx)
	if err != nil {
		if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
			return nil
		}
		return err
	}
	defer release()
	s.warnLegacyLayout()
	return fn(ctx)
}

// acquireLocks takes the data-dir flock and, with DATABASE_URL, the
// database advisory lock. Without LOCK_WAIT a held lock fails at once;
// with it, both are retried until LOCK_WAIT runs out (one deadline for the
// pair).
func (s *Server) acquireLocks(ctx context.Context) (func(), error) {
	var deadline time.Time
	if s.cfg.LockWait > 0 {
		deadline = time.Now().Add(s.cfg.LockWait)
	}

	// One process per volume. Each session also locks its own directory,
	// but the registry and the sessions/ tree are shared state.
	var rootLock *wa.Lock
	err := waitForLock(ctx, deadline, lockRetryInterval, func() error {
		var err error
		rootLock, err = wa.AcquireLock(filepath.Join(s.cfg.DataDir, ".lock"))
		return err
	}, s.logLockWait("data_dir"))
	if err != nil {
		return nil, fmt.Errorf("lock data dir%s: %w", s.waitedFor(err), err)
	}

	// With Postgres, the flock above only guards this volume. Two hosts with
	// different volumes pointed at one database would still drive the same
	// sessions, so the database gets a lock of its own.
	if s.cfg.DatabaseURL == "" {
		return func() { _ = rootLock.Release() }, nil
	}
	releaseDB, err := s.lockDatabase(ctx, deadline)
	if err != nil {
		_ = rootLock.Release()
		return nil, err
	}
	return func() {
		releaseDB()
		_ = rootLock.Release()
	}, nil
}

// waitedFor annotates a lock error with LOCK_WAIT when it ran out.
func (s *Server) waitedFor(err error) string {
	if s.cfg.LockWait > 0 && isLockHeld(err) {
		return fmt.Sprintf(" (still held after LOCK_WAIT=%s)", s.cfg.LockWait)
	}
	return ""
}

// databaseKind names the storage backend for the startup log. The URL itself
// is never logged: it usually carries a password.
func (s *Server) databaseKind() string {
	if s.cfg.DatabaseURL != "" {
		return "postgres"
	}
	return "sqlite"
}

// lockDatabase takes the process-wide advisory lock on the configured
// Postgres database. It fails fast when another process holds it, or with
// a non-zero deadline retries until then.
func (s *Server) lockDatabase(ctx context.Context, deadline time.Time) (func(), error) {
	db, err := pgdb.Open(ctx, s.cfg.DatabaseURL, "", 1)
	if err != nil {
		return nil, err
	}
	var lock *pgdb.Lock
	err = waitForLock(ctx, deadline, lockRetryInterval, func() error {
		var err error
		lock, err = pgdb.TryLock(ctx, db, "whatsapp-mcp/root")
		return err
	}, s.logLockWait("database"))
	if err != nil {
		_ = db.Close()
		if errors.Is(err, pgdb.ErrLockHeld) {
			return nil, fmt.Errorf("lock database: another whatsapp-mcp process is using this DATABASE_URL%s: %w",
				s.waitedFor(err), err)
		}
		return nil, fmt.Errorf("lock database: %w", err)
	}
	return func() {
		_ = lock.Release()
		_ = db.Close()
	}, nil
}

// openRegistry opens the session registry on the configured backend and
// returns the storage that matches it.
func (s *Server) openRegistry(ctx context.Context) (*sessions.Registry, sessions.Storage, error) {
	if s.cfg.DatabaseURL == "" {
		reg, err := sessions.OpenRegistry(ctx, s.cfg.RegistryPath())
		return reg, sessions.FSStorage{}, err
	}
	reg, err := sessions.OpenPostgresRegistry(ctx, s.cfg.DatabaseURL)
	if err != nil {
		return nil, nil, err
	}
	return reg, sessions.PostgresStorage{DB: reg.DB()}, nil
}

// warnLegacyLayout spots a 0.7 volume — session.db directly under DATA_DIR —
// and says exactly how to move it into a session. Files are never moved
// automatically: a wrong guess here would unlink someone's phone.
func (s *Server) warnLegacyLayout() {
	if s.cfg.Personal() {
		return // served in place
	}
	if _, err := os.Stat(filepath.Join(s.cfg.DataDir, "session.db")); err != nil {
		return
	}
	legacy := filepath.Join(s.cfg.DataDir, "session.db")
	if s.cfg.Transport == config.TransportStdio {
		target := filepath.Join(s.cfg.SessionsDir(), s.cfg.StdioSession)
		applog.WithEvent(s.log, "server.legacy_layout").Warn(
			"found a pre-multi-session layout: "+legacy+" is not served. Stop the container, move session.db*, "+
				"cache.db* and media/ into "+target+"/ (owned by uid 1000) and start it again. "+
				"See \"Upgrading from 0.7\" in README.md",
			slog.String("target", target))
		return
	}
	target := filepath.Join(s.cfg.SessionsDir(), "<session id>")
	applog.WithEvent(s.log, "server.legacy_layout").Warn(
		"found a pre-multi-session layout: "+legacy+" is not served. To keep it as your one personal session, set AUTH_TOKEN instead of "+
			"GATEWAY_KEY. To host it next to others, pick the bearer token the session will use "+
			"and derive its session id, stop the container, move session.db*, cache.db* and media/ into "+
			target+"/ (owned by uid 1000) and start it again: the first request with that token adopts the files. "+
			"See \"Upgrading from 0.7\" in README.md",
		slog.String("target", target))
}

// runStdio serves the single STDIO_SESSION session over stdin/stdout. There
// is no admin API in stdio mode, so the session is created on first start
// and needs no registry entry or token.
func (s *Server) runStdio(ctx context.Context) error {
	id := s.cfg.StdioSession
	sess, err := sessions.Open(id, filepath.Join(s.cfg.SessionsDir(), id), s.sessionOptions())
	if err != nil {
		return fmt.Errorf("open session %s: %w", id, err)
	}
	defer func() {
		if err := sess.Close(); err != nil {
			applog.WithEvent(s.log, "server.stop").Warn("session close",
				slog.String("err", err.Error()))
		}
	}()

	mcpCtx, mcpCancel := context.WithCancel(ctx)
	defer mcpCancel()
	errCh := make(chan error, 1)
	go func() {
		if err := sess.MCP().Run(mcpCtx); err != nil {
			errCh <- fmt.Errorf("mcp: %w", err)
			return
		}
		errCh <- nil
	}()

	// The stdio transport ending (client disconnected, stdin at EOF) is a
	// normal shutdown signal, so take its result directly rather than
	// draining again after cancel — errCh carries exactly one value.
	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
	}
	mcpCancel()
	select {
	case err := <-errCh:
		return err
	case <-time.After(shutdownTimeout):
		applog.WithEvent(s.log, "server.stop").Warn("mcp goroutine drain timed out")
		return nil
	}
}

// runHTTP hosts every registered session behind one listener.
//
// Without LOCK_WAIT the listener opens only once the locks are held and
// the sessions are open, so nothing answers on the port of a process that
// is about to exit. With it, the listener opens first behind a
// startupGate: /healthz passes while the process waits for the lock, which
// is what lets a rolling deploy shift traffic and stop the old instance.
func (s *Server) runHTTP(ctx context.Context) error {
	serve := s.serveSessions
	if s.cfg.Personal() {
		serve = s.servePersonal
	}
	if s.cfg.LockWait <= 0 {
		return s.lockAndRun(ctx, func(ctx context.Context) error {
			return serve(ctx, nil)
		})
	}
	guard := gatewayKeyGuard(s.cfg.GatewayKey)
	if s.cfg.Personal() {
		guard = authTokenGuard(s.cfg.AuthToken)
	}
	gate := newStartupGate(guard, s.cfg.OperatorKey)
	hs, err := s.startHTTP(gate)
	if err != nil {
		return err
	}
	applog.WithEvent(s.log, "mcp.start").Info("http server starting; waiting for the instance lock",
		slog.String("addr", hs.addr),
		slog.Duration("lock_wait", s.cfg.LockWait),
	)
	err = s.lockAndRun(ctx, func(ctx context.Context) error {
		gate.setState(stateStarting)
		return serve(ctx, &gatedHTTP{gate: gate, hs: hs})
	})
	// serve shuts the listener down itself before its sessions close; this
	// covers giving up on the lock. shutdown is idempotent.
	if serr := hs.shutdown(); err == nil && serr != nil {
		err = fmt.Errorf("http: %w", serr)
	}
	return err
}

// gatedHTTP is a listener already serving a startupGate.
type gatedHTTP struct {
	gate *startupGate
	hs   *httpServer
}

// serveSessions opens the registry and every session, then serves them
// until ctx is cancelled. With early set, the listener is already up behind
// a startupGate and is switched over to the real handler; otherwise it is
// opened here.
func (s *Server) serveSessions(ctx context.Context, early *gatedHTTP) error {
	reg, storage, err := s.openRegistry(context.Background())
	if err != nil {
		return err
	}
	defer func() { _ = reg.Close() }()

	opts := s.sessionOptions()
	var mgr *sessions.Manager
	// session_close deletes the calling session through the Manager, the
	// same path DELETE /sessions/{id} and the idle sweeper take.
	opts.CloseSession = func(ctx context.Context, id string) (sessions.Deleted, error) {
		return mgr.Delete(ctx, id)
	}
	mgr = sessions.NewManager(reg, s.cfg.SessionsDir(), s.cfg.MaxSessions,
		func(id, dir string) (sessions.Instance, error) { return sessions.Open(id, dir, opts) },
		s.log).WithStorage(storage)
	if err := mgr.Start(ctx); err != nil {
		return err
	}
	defer func() {
		if err := mgr.Close(); err != nil {
			applog.WithEvent(s.log, "server.stop").Warn("sessions close",
				slog.String("err", err.Error()))
		}
	}()

	// The idle sweeper runs only here, in the process that holds the
	// data-dir flock and (on Postgres) the database advisory lock, so two
	// containers can never sweep the same sessions. It is stopped before
	// the Manager closes.
	sweepCtx, stopSweep := context.WithCancel(ctx)
	sweepDone := make(chan struct{})
	go func() {
		defer close(sweepDone)
		mgr.RunSweeper(sweepCtx, s.cfg.SessionIdleTTL)
	}()
	defer func() {
		stopSweep()
		<-sweepDone
	}()

	return s.serveHTTP(ctx, NewHandler(mgr, s.cfg.GatewayKey, s.cfg.OperatorKey, s.log), early,
		slog.Int("sessions", mgr.Count()),
		slog.Int("max_sessions", s.cfg.MaxSessions),
		slog.Duration("session_idle_ttl", s.cfg.SessionIdleTTL),
	)
}

// servePersonal serves the one AUTH_TOKEN session until ctx is cancelled.
//
// The session lives at the root of DATA_DIR, where 0.7 and earlier kept
// theirs, so an old volume works unchanged. It is not keyed by the token,
// which can therefore be rotated without pairing again.
func (s *Server) servePersonal(ctx context.Context, early *gatedHTTP) error {
	if len(s.cfg.AuthToken) < config.MinGatewayKeyLen {
		applog.WithEvent(s.log, "server.weak_auth_token").Warn(
			"AUTH_TOKEN is short and is all that protects this WhatsApp account; prefer `openssl rand -hex 32`",
			slog.Int("recommended_length", config.MinGatewayKeyLen))
	}
	opts := s.sessionOptions()
	opts.DirLocked = true // lockAndRun holds DATA_DIR/.lock
	id := s.cfg.StdioSession
	sess, err := sessions.Open(id, s.cfg.DataDir, opts)
	if err != nil {
		return fmt.Errorf("open session %s: %w", id, err)
	}
	defer func() {
		if err := sess.Close(); err != nil {
			applog.WithEvent(s.log, "server.stop").Warn("session close",
				slog.String("err", err.Error()))
		}
	}()
	return s.serveHTTP(ctx, NewPersonalHandler(sess.Handler(), s.cfg.AuthToken), early,
		slog.String("mode", "personal"))
}

// serveHTTP serves handler until ctx is cancelled or the listener fails,
// switching an early listener over to it or opening one.
func (s *Server) serveHTTP(ctx context.Context, handler http.Handler, early *gatedHTTP, attrs ...any) error {
	var hs *httpServer
	if early != nil {
		hs = early.hs
		early.gate.ready(handler)
	} else {
		var err error
		if hs, err = s.startHTTP(handler); err != nil {
			return err
		}
	}
	applog.WithEvent(s.log, "mcp.start").Info("http server starting",
		append([]any{slog.String("addr", hs.addr)}, attrs...)...)

	select {
	case <-hs.done:
	case <-ctx.Done():
	}
	// The listener stops before the caller's deferred session and registry
	// closes, and those before Run releases the instance locks.
	err := hs.shutdown()
	applog.WithEvent(s.log, "mcp.stop").Info("http server stopped")
	if err != nil {
		return fmt.Errorf("http: %w", err)
	}
	return nil
}

// httpServer is a running listener.
type httpServer struct {
	srv  *http.Server
	addr string
	done chan struct{} // closed when Serve returns
	err  error         // Serve's error; nil after a Shutdown
	once sync.Once
}

func (s *Server) startHTTP(h http.Handler) (*httpServer, error) {
	addr := net.JoinHostPort(s.cfg.BindAddr, strconv.Itoa(s.cfg.Port))
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("listen %s: %w", addr, err)
	}
	hs := &httpServer{
		srv: &http.Server{
			Handler:           h,
			ReadHeaderTimeout: 10 * time.Second,
		},
		addr: ln.Addr().String(),
		done: make(chan struct{}),
	}
	go func() {
		defer close(hs.done)
		if err := hs.srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			hs.err = err
		}
	}()
	return hs, nil
}

// shutdown stops the listener, waiting up to shutdownTimeout for in-flight
// requests, and returns any error Serve failed with. Safe to call twice.
func (hs *httpServer) shutdown() error {
	hs.once.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		_ = hs.srv.Shutdown(ctx)
		<-hs.done
	})
	return hs.err
}

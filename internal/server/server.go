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
	// One process per volume. Each session also locks its own directory,
	// but the registry and the sessions/ tree are shared state.
	rootLock, err := wa.AcquireLock(filepath.Join(s.cfg.DataDir, ".lock"))
	if err != nil {
		return fmt.Errorf("lock data dir: %w", err)
	}
	defer func() { _ = rootLock.Release() }()

	// With Postgres, the flock above only guards this volume. Two hosts with
	// different volumes pointed at one database would still drive the same
	// sessions, so the database gets a lock of its own.
	if s.cfg.DatabaseURL != "" {
		release, err := s.lockDatabase(ctx)
		if err != nil {
			return err
		}
		defer release()
	}

	s.warnLegacyLayout()

	var runErr error
	if s.cfg.Transport == config.TransportStdio {
		runErr = s.runStdio(ctx)
	} else {
		runErr = s.runHTTP(ctx)
	}
	applog.WithEvent(s.log, "server.stop").Info("server stopping")
	return runErr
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
// Postgres database, failing fast when another process holds it.
func (s *Server) lockDatabase(ctx context.Context) (func(), error) {
	db, err := pgdb.Open(ctx, s.cfg.DatabaseURL, "", 1)
	if err != nil {
		return nil, err
	}
	lock, err := pgdb.TryLock(ctx, db, "whatsapp-mcp/root")
	if err != nil {
		_ = db.Close()
		if errors.Is(err, pgdb.ErrLockHeld) {
			return nil, fmt.Errorf("lock database: another whatsapp-mcp process is using this DATABASE_URL: %w", err)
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
		"found a pre-multi-session layout: "+legacy+" is not served. Pick the bearer token the session will use "+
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
func (s *Server) runHTTP(ctx context.Context) error {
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

	if s.cfg.OperatorKey == "" {
		applog.WithEvent(s.log, "server.operator_key").Warn(
			"OPERATOR_KEY is not set: GET /sessions and DELETE /sessions/{id} are protected only by " +
				"GATEWAY_KEY, which every tenant request carries, so any client holding it can list and delete " +
				"every session. Set OPERATOR_KEY to require a separate operator credential")
	}

	addr := net.JoinHostPort(s.cfg.BindAddr, strconv.Itoa(s.cfg.Port))
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", addr, err)
	}
	httpSrv := &http.Server{
		Handler:           NewHandler(mgr, s.cfg.GatewayKey, s.cfg.OperatorKey, s.log),
		ReadHeaderTimeout: 10 * time.Second,
	}
	applog.WithEvent(s.log, "mcp.start").Info("http server starting",
		slog.String("addr", ln.Addr().String()),
		slog.Int("sessions", mgr.Count()),
		slog.Int("max_sessions", s.cfg.MaxSessions),
		slog.Duration("session_idle_ttl", s.cfg.SessionIdleTTL),
	)

	errCh := make(chan error, 1)
	go func() {
		if err := httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
			return
		}
		errCh <- nil
	}()

	select {
	case err := <-errCh:
		return fmt.Errorf("http: %w", err)
	case <-ctx.Done():
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	_ = httpSrv.Shutdown(shutdownCtx)
	applog.WithEvent(s.log, "mcp.stop").Info("http server stopped")
	// Serve reports ErrServerClosed (sent as nil) after Shutdown; anything
	// else is a real failure that raced the cancellation.
	return <-errCh
}

package sessions

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/angel-manuel/whatsapp-mcp-docker/internal/config"
)

// Instance is what the Manager needs from an open session. *Session
// implements it; tests substitute fakes.
type Instance interface {
	Handler() http.Handler
	Status() Status
	Logout(ctx context.Context) error
	Close() error
}

// Opener opens the session with the given id rooted at dir.
type Opener func(id, dir string) (Instance, error)

// Manager errors, mapped to HTTP status codes by internal/server.
var (
	ErrInvalidID = errors.New("sessions: invalid session id")
	ErrLimit     = errors.New("sessions: session limit reached")
	ErrNotFound  = errors.New("sessions: no such session")
	// ErrInvalidToken: the bearer token is too short, too long, uses a
	// character outside the URL-safe set, or is obviously not random.
	ErrInvalidToken = errors.New("sessions: malformed or weak token")
	// ErrUnknownToken: a well-formed token with no session, on a route
	// that does not create one.
	ErrUnknownToken = errors.New("sessions: unknown token")
	// ErrUnavailable: the session is registered but failed to open at
	// startup; it stays unusable until a restart opens it.
	ErrUnavailable = errors.New("sessions: session failed to open")
	// ErrIDConflict: the id a new token derives is held by a different
	// token. With 128-bit ids this means a hand-made registry row, not
	// chance; the request is refused rather than sharing the session.
	ErrIDConflict = errors.New("sessions: derived session id belongs to another token")
)

// logoutTimeout bounds the best-effort remote unlink during Delete.
const logoutTimeout = 10 * time.Second

// activityPersistInterval throttles last-activity writes to the registry:
// at most one per session per interval, however busy the session is.
const activityPersistInterval = time.Minute

// touchTimeout bounds one last-activity write.
const touchTimeout = 5 * time.Second

// pairingGrace keeps the idle sweeper off an unpaired session that saw a
// request this recently, so a pairing in progress is never wiped mid-scan.
// Pairing polls pairing_complete continuously, so a live flow always
// counts as recent.
const pairingGrace = 10 * time.Minute

// Info describes one session for GET /sessions. It never carries the token
// or its hash.
type Info struct {
	ID         string    `json:"id"`
	Status     Status    `json:"status"`
	CreatedAt  time.Time `json:"created_at"`
	LastActive time.Time `json:"last_active_at"`
}

// Deleted is the result of Delete.
type Deleted struct {
	ID string `json:"id"`
	// RemoteLogout reports whether the device was unlinked from the phone.
	// False when the session was offline or unpaired: local data is wiped
	// regardless, but the phone may still list the device until the user
	// removes it under Linked devices.
	RemoteLogout bool `json:"remote_logout"`
}

type entry struct {
	id        string
	hash      TokenHash
	createdAt time.Time
	// ready is closed once the session has finished opening (or failed
	// to). Entries loaded at Start are ready from the outset; an entry
	// being created lazily sits in the maps unready, so a concurrent
	// request with the same token waits for it instead of creating a
	// second session.
	ready chan struct{}
	// inst is nil when the session failed to open. Read only after ready.
	inst Instance
	// createErr is set when a lazy creation failed; the entry has then
	// already been removed from the maps. Read only after ready.
	createErr error

	// lastActive is the last routed request, unix seconds, in memory.
	// persisted is the value last written to the registry.
	lastActive atomic.Int64
	persisted  atomic.Int64
}

func newEntry(id string, hash TokenHash, createdAt, lastActive time.Time, ready bool) *entry {
	e := &entry{id: id, hash: hash, createdAt: createdAt, ready: make(chan struct{})}
	e.lastActive.Store(lastActive.Unix())
	e.persisted.Store(lastActive.Unix())
	if ready {
		close(e.ready)
	}
	return e
}

func (e *entry) isReady() bool {
	select {
	case <-e.ready:
		return true
	default:
		return false
	}
}

// Manager owns every hosted session: the registry, the open instances and
// the token-hash index requests are routed by.
type Manager struct {
	reg     *Registry
	root    string
	max     int
	open    Opener
	log     *slog.Logger
	storage Storage
	now     func() time.Time

	mu     sync.Mutex
	byID   map[string]*entry
	byHash map[TokenHash]*entry
	// closing holds ids mid-Delete. Ids are derived from tokens, so the
	// same token can come back while its old session is still being
	// wiped; it waits here rather than racing the wipe for the directory.
	closing map[string]chan struct{}
}

// NewManager builds a Manager hosting at most maxSessions sessions under root.
func NewManager(reg *Registry, root string, maxSessions int, open Opener, log *slog.Logger) *Manager {
	if log == nil {
		log = slog.Default()
	}
	return &Manager{
		reg:     reg,
		root:    root,
		max:     maxSessions,
		open:    open,
		log:     log,
		storage: FSStorage{},
		now:     time.Now,
		byID:    map[string]*entry{},
		byHash:  map[TokenHash]*entry{},
		closing: map[string]chan struct{}{},
	}
}

// WithStorage sets where session state lives (FSStorage by default) and
// returns m. Call it before Start.
func (m *Manager) WithStorage(s Storage) *Manager {
	m.storage = s
	return m
}

// WithClock replaces the clock used for creation times, activity and the
// idle sweep, and returns m. For tests; call it before Start.
func (m *Manager) WithClock(now func() time.Time) *Manager {
	m.now = now
	return m
}

// Start opens every registered session. A session that fails to open is
// logged and kept with StatusError rather than taking every other session
// down with it; its token is refused with 503 until a restart.
func (m *Manager) Start(ctx context.Context) error {
	if err := os.MkdirAll(m.root, 0o700); err != nil {
		return fmt.Errorf("sessions: create %s: %w", m.root, err)
	}
	recs, err := m.reg.All(ctx)
	if err != nil {
		return err
	}
	registered := make(map[string]struct{}, len(recs))
	for _, rec := range recs {
		registered[rec.ID] = struct{}{}
		e := newEntry(rec.ID, rec.Hash, rec.CreatedAt, rec.LastActive, true)
		dir, derr := m.dirFor(rec.ID)
		if derr == nil {
			e.inst, derr = m.open(rec.ID, dir)
		}
		if derr != nil {
			m.log.Error("session failed to open; its token will get 503 until restart",
				slog.String("event_type", "sessions.open_failed"),
				slog.String("session", rec.ID),
				slog.String("err", derr.Error()))
		}
		m.mu.Lock()
		m.byID[rec.ID] = e
		m.byHash[rec.Hash] = e
		m.mu.Unlock()
	}
	m.warnOrphans(ctx, registered)
	m.log.Info("sessions started",
		slog.String("event_type", "sessions.start"),
		slog.Int("sessions", len(recs)))
	return nil
}

// warnOrphans logs stored session state with no registry entry: debris
// from an interrupted Delete, or a 0.7 directory moved into place by hand.
// It is adopted the next time a token deriving that id is used.
func (m *Manager) warnOrphans(ctx context.Context, registered map[string]struct{}) {
	orphans, err := m.storage.Orphans(ctx, m.root, registered)
	if err != nil {
		return
	}
	for _, name := range orphans {
		m.log.Warn("session state has no registry entry; the token that derives this id adopts it on first use, otherwise remove it by hand",
			slog.String("event_type", "sessions.orphan_dir"),
			slog.String("session", name))
	}
}

// dirFor maps an id to its directory, refusing anything that would escape
// root. ValidSessionID already admits no separators or dots; this is the
// belt to that brace.
func (m *Manager) dirFor(id string) (string, error) {
	if !config.ValidSessionID(id) {
		return "", ErrInvalidID
	}
	dir := filepath.Join(m.root, id)
	rel, err := filepath.Rel(m.root, dir)
	if err != nil || rel != id || strings.HasPrefix(rel, "..") {
		return "", ErrInvalidID
	}
	return dir, nil
}

// Resolve returns the session a bearer token selects, recording activity
// on it. When the token is well-formed but unknown, create decides between
// ErrUnknownToken and creating a fresh, unpaired session for it (the
// implicit-session path).
//
// Concurrent first requests with one new token create exactly one
// session: the first registers an unready entry under the token's hash,
// and the others wait for it to finish opening.
func (m *Manager) Resolve(ctx context.Context, token string, create bool) (string, Instance, error) {
	if !ValidTokenShape(token) {
		return "", nil, ErrInvalidToken
	}
	h := HashToken(token)
	for {
		m.mu.Lock()
		if e, ok := m.byHash[h]; ok {
			m.mu.Unlock()
			select {
			case <-e.ready:
			case <-ctx.Done():
				return "", nil, ctx.Err()
			}
			switch {
			case e.inst != nil:
				m.touch(e)
				return e.id, e.inst, nil
			case e.createErr != nil:
				return "", nil, e.createErr
			default:
				return e.id, nil, ErrUnavailable
			}
		}
		if !create {
			m.mu.Unlock()
			return "", nil, ErrUnknownToken
		}
		id := SessionIDForToken(token)
		if done, ok := m.closing[id]; ok {
			// The same token's previous session is still being wiped.
			m.mu.Unlock()
			select {
			case <-done:
				continue
			case <-ctx.Done():
				return "", nil, ctx.Err()
			}
		}
		if _, ok := m.byID[id]; ok {
			m.mu.Unlock()
			return "", nil, ErrIDConflict
		}
		if len(m.byID) >= m.max {
			m.mu.Unlock()
			return "", nil, ErrLimit
		}
		now := m.now().UTC().Truncate(time.Second)
		e := newEntry(id, h, now, now, false)
		m.byID[id] = e
		m.byHash[h] = e
		m.mu.Unlock()

		// Creation outlives the request that triggered it: other requests
		// may be waiting on this entry, and a half-created session is
		// worse than a slow one.
		if err := m.create(context.WithoutCancel(ctx), e); err != nil {
			m.mu.Lock()
			delete(m.byID, id)
			delete(m.byHash, h)
			m.mu.Unlock()
			e.createErr = err
			close(e.ready)
			return "", nil, err
		}
		close(e.ready)
		return e.id, e.inst, nil
	}
}

// create opens and registers the session for e. If the session's storage
// already exists — debris of an interrupted Delete, or a 0.7 directory
// moved into place by hand — its contents are adopted: the id derives from
// the token, so only the holder of that token can ever reach it.
func (m *Manager) create(ctx context.Context, e *entry) error {
	dir, err := m.dirFor(e.id)
	if err != nil {
		return err
	}
	adopted, err := m.storage.Exists(ctx, e.id, dir)
	if err != nil {
		return fmt.Errorf("sessions: check %s: %w", e.id, err)
	}
	// Only ever remove state this call created: adopted state holds
	// someone's pairing and history.
	cleanup := func() {
		if !adopted {
			_ = m.storage.Wipe(ctx, e.id, dir)
		}
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("sessions: create %s: %w", dir, err)
	}
	inst, err := m.open(e.id, dir)
	if err != nil {
		cleanup()
		return fmt.Errorf("sessions: open %s: %w", e.id, err)
	}
	rec := Record{ID: e.id, Hash: e.hash, CreatedAt: e.createdAt, LastActive: e.createdAt}
	if err := m.reg.Insert(ctx, rec); err != nil {
		_ = inst.Close()
		cleanup()
		return err
	}
	e.inst = inst
	m.log.Info("session created",
		slog.String("event_type", "sessions.create"),
		slog.String("session", e.id),
		slog.Bool("adopted", adopted))
	return nil
}

// touch records activity on e: always in memory, and in the registry at
// most once per activityPersistInterval.
func (m *Manager) touch(e *entry) {
	now := m.now().Unix()
	e.lastActive.Store(now)
	last := e.persisted.Load()
	if now-last < int64(activityPersistInterval/time.Second) {
		return
	}
	if !e.persisted.CompareAndSwap(last, now) {
		return // another request is writing this window's update
	}
	ctx, cancel := context.WithTimeout(context.Background(), touchTimeout)
	defer cancel()
	if err := m.reg.Touch(ctx, e.id, time.Unix(now, 0)); err != nil {
		m.log.Warn("could not persist session activity",
			slog.String("event_type", "sessions.touch_failed"),
			slog.String("session", e.id),
			slog.String("err", err.Error()))
	}
}

// Delete unlinks the session's device (best-effort), closes it and wipes
// its storage. Its token stops resolving before any of that starts; a
// request that reuses the token afterwards waits for the wipe to finish
// and then gets a fresh, unpaired session.
func (m *Manager) Delete(ctx context.Context, id string) (Deleted, error) {
	res, _, err := m.remove(ctx, id, nil)
	return res, err
}

// remove is Delete with an optional last-moment check: keep, evaluated
// under the lock right before the session is unhooked, can veto the
// removal (removed is then false). The idle sweeper uses it so a request
// that lands between its scan and the delete saves the session.
func (m *Manager) remove(ctx context.Context, id string, keep func(*entry) bool) (_ Deleted, removed bool, _ error) {
	if !config.ValidSessionID(id) {
		return Deleted{}, false, ErrNotFound
	}
	var e *entry
	for {
		m.mu.Lock()
		var ok bool
		e, ok = m.byID[id]
		if !ok {
			m.mu.Unlock()
			return Deleted{}, false, ErrNotFound
		}
		if e.isReady() {
			break // still holding the lock
		}
		m.mu.Unlock()
		select {
		case <-e.ready:
		case <-ctx.Done():
			return Deleted{}, false, ctx.Err()
		}
	}
	if keep != nil && keep(e) {
		m.mu.Unlock()
		return Deleted{}, false, nil
	}
	done := make(chan struct{})
	m.closing[id] = done
	delete(m.byID, id)
	delete(m.byHash, e.hash)
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		delete(m.closing, id)
		m.mu.Unlock()
		close(done)
	}()

	// The teardown must not stop halfway because the caller went away:
	// for session_close the caller is a request to the very session being
	// torn down.
	ctx = context.WithoutCancel(ctx)

	// Unregister first: a crash after this leaves orphan storage (logged
	// at the next start), never a registered session whose data has
	// already been wiped.
	if err := m.reg.Delete(ctx, id); err != nil {
		m.mu.Lock()
		m.byID[id] = e
		m.byHash[e.hash] = e
		m.mu.Unlock()
		return Deleted{}, false, err
	}

	res := Deleted{ID: id}
	if e.inst != nil {
		// Only a connected session can unlink itself from the phone. An
		// unpaired or logged-out one has nothing to unlink; a disconnected
		// one stays listed on the phone, which is worth a warning.
		switch e.inst.Status() {
		case StatusConnected:
			lctx, cancel := context.WithTimeout(ctx, logoutTimeout)
			if err := e.inst.Logout(lctx); err == nil {
				res.RemoteLogout = true
			} else {
				m.log.Warn("remote logout failed; wiping local data anyway",
					slog.String("event_type", "sessions.logout_failed"),
					slog.String("session", id),
					slog.String("err", err.Error()))
			}
			cancel()
		case StatusDisconnected:
			m.log.Warn("session is offline, so the phone still lists this device until removed under Linked devices",
				slog.String("event_type", "sessions.logout_skipped"),
				slog.String("session", id))
		}
		if err := e.inst.Close(); err != nil {
			m.log.Warn("session close",
				slog.String("session", id),
				slog.String("err", err.Error()))
		}
	}

	dir, err := m.dirFor(id)
	if err != nil {
		return res, true, err
	}
	if err := m.storage.Wipe(ctx, id, dir); err != nil {
		return res, true, err
	}
	m.log.Info("session deleted",
		slog.String("event_type", "sessions.delete"),
		slog.String("session", id),
		slog.Bool("remote_logout", res.RemoteLogout))
	return res, true, nil
}

// idleSince reports when e's idle clock started, and false when e is never
// swept. A session with no linked device (unpaired) is idle since it was
// created: requests alone do not keep an empty session alive. Any other
// session is idle since its last routed request. A session that failed to
// open is left for the operator: its state may hold a pairing that a
// restart would bring back.
func idleSince(e *entry) (time.Time, bool) {
	if e.inst == nil {
		return time.Time{}, false
	}
	if e.inst.Status() == StatusUnpaired {
		return e.createdAt, true
	}
	return time.Unix(e.lastActive.Load(), 0), true
}

// isIdle reports whether e has been idle for at least ttl at now.
func isIdle(e *entry, now time.Time, ttl time.Duration) bool {
	since, ok := idleSince(e)
	if !ok || now.Sub(since) < ttl {
		return false
	}
	if e.inst.Status() == StatusUnpaired &&
		now.Sub(time.Unix(e.lastActive.Load(), 0)) < pairingGrace {
		return false // a pairing may be in progress
	}
	return true
}

// Sweep deletes, exactly as Delete does, every session idle for at least
// ttl, and returns what it deleted. ttl <= 0 sweeps nothing.
//
// Only the process holding the data-dir flock (and, on Postgres, the
// database advisory lock) hosts a Manager at all, so there is never a
// second sweeper racing this one.
func (m *Manager) Sweep(ctx context.Context, ttl time.Duration) []Deleted {
	if ttl <= 0 {
		return nil
	}
	now := m.now()
	m.mu.Lock()
	var candidates []string
	for id, e := range m.byID {
		if e.isReady() && isIdle(e, now, ttl) {
			candidates = append(candidates, id)
		}
	}
	m.mu.Unlock()
	sort.Strings(candidates)

	var out []Deleted
	for _, id := range candidates {
		if ctx.Err() != nil {
			break
		}
		// Re-checked under the lock: a request may have arrived since.
		res, removed, err := m.remove(ctx, id, func(e *entry) bool { return !isIdle(e, m.now(), ttl) })
		if err != nil {
			if !errors.Is(err, ErrNotFound) {
				m.log.Error("idle session cleanup failed",
					slog.String("event_type", "sessions.sweep_failed"),
					slog.String("session", id),
					slog.String("err", err.Error()))
			}
			continue
		}
		if removed {
			m.log.Info("idle session removed",
				slog.String("event_type", "sessions.sweep"),
				slog.String("session", id),
				slog.Duration("ttl", ttl),
				slog.Bool("remote_logout", res.RemoteLogout))
			out = append(out, res)
		}
	}
	return out
}

// SweepInterval is how often RunSweeper checks for idle sessions: a
// quarter of the TTL, between one minute and one hour.
func SweepInterval(ttl time.Duration) time.Duration {
	return min(max(ttl/4, time.Minute), time.Hour)
}

// RunSweeper sweeps idle sessions once now and then every
// SweepInterval(ttl) until ctx is cancelled. ttl <= 0 returns at once.
func (m *Manager) RunSweeper(ctx context.Context, ttl time.Duration) {
	if ttl <= 0 {
		return
	}
	m.Sweep(ctx, ttl)
	t := time.NewTicker(SweepInterval(ttl))
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			m.Sweep(ctx, ttl)
		}
	}
}

// List describes every session, ordered by id. Sessions still being
// created are left out.
func (m *Manager) List() []Info {
	m.mu.Lock()
	entries := make([]*entry, 0, len(m.byID))
	for _, e := range m.byID {
		if e.isReady() {
			entries = append(entries, e)
		}
	}
	m.mu.Unlock()

	out := make([]Info, 0, len(entries))
	for _, e := range entries {
		st := StatusError
		if e.inst != nil {
			st = e.inst.Status()
		}
		out = append(out, Info{
			ID:         e.id,
			Status:     st,
			CreatedAt:  e.createdAt,
			LastActive: time.Unix(e.lastActive.Load(), 0).UTC(),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// Count returns the number of hosted sessions, including any being created.
func (m *Manager) Count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.byID)
}

// Close closes every open session. The registry is left to its owner.
func (m *Manager) Close() error {
	m.mu.Lock()
	entries := make([]*entry, 0, len(m.byID))
	for _, e := range m.byID {
		if e.isReady() {
			entries = append(entries, e)
		}
	}
	m.byID = map[string]*entry{}
	m.byHash = map[TokenHash]*entry{}
	m.mu.Unlock()

	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		errs []error
	)
	for _, e := range entries {
		if e.inst == nil {
			continue
		}
		wg.Add(1)
		go func(e *entry) {
			defer wg.Done()
			if err := e.inst.Close(); err != nil {
				mu.Lock()
				errs = append(errs, fmt.Errorf("close %s: %w", e.id, err))
				mu.Unlock()
			}
		}(e)
	}
	wg.Wait()
	return errors.Join(errs...)
}

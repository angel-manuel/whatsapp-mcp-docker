package sessions

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeInstance is an Instance with no WhatsApp behind it.
type fakeInstance struct {
	id        string
	status    Status
	logoutErr error

	mu       sync.Mutex
	closed   bool
	loggedOn bool
}

func (f *fakeInstance) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, f.id)
	})
}
func (f *fakeInstance) Status() Status { return f.status }
func (f *fakeInstance) Logout(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.loggedOn = true
	return f.logoutErr
}
func (f *fakeInstance) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	return nil
}

type fakeOpener struct {
	mu      sync.Mutex
	opened  map[string]*fakeInstance
	failIDs map[string]bool
	opens   int
	// delay widens the window in which concurrent first requests race.
	delay time.Duration
}

func newFakeOpener() *fakeOpener {
	return &fakeOpener{opened: map[string]*fakeInstance{}, failIDs: map[string]bool{}}
}

func (o *fakeOpener) open(id, dir string) (Instance, error) {
	o.mu.Lock()
	delay := o.delay
	o.mu.Unlock()
	time.Sleep(delay)
	o.mu.Lock()
	defer o.mu.Unlock()
	o.opens++
	if o.failIDs[id] {
		return nil, errors.New("boom")
	}
	// Mimic a real session writing into its directory.
	if err := os.WriteFile(filepath.Join(dir, "session.db"), []byte("x"), 0o600); err != nil {
		return nil, err
	}
	inst := &fakeInstance{id: id, status: StatusUnpaired}
	o.opened[id] = inst
	return inst, nil
}

func (o *fakeOpener) get(id string) *fakeInstance {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.opened[id]
}

func quietLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// fakeClock is a settable clock for activity and the idle sweep.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

type harness struct {
	t       *testing.T
	root    string
	regPath string
	reg     *Registry
	opener  *fakeOpener
	clock   *fakeClock
	mgr     *Manager
}

func newHarness(t *testing.T, maxSessions int) *harness {
	t.Helper()
	dataDir := t.TempDir()
	h := &harness{
		t:       t,
		root:    filepath.Join(dataDir, "sessions"),
		regPath: filepath.Join(dataDir, "sessions.db"),
		opener:  newFakeOpener(),
		clock:   newFakeClock(),
	}
	var err error
	h.reg, err = OpenRegistry(context.Background(), h.regPath)
	if err != nil {
		t.Fatalf("OpenRegistry: %v", err)
	}
	t.Cleanup(func() { _ = h.reg.Close() })
	h.mgr = NewManager(h.reg, h.root, maxSessions, h.opener.open, quietLogger()).WithClock(h.clock.Now)
	if err := h.mgr.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	return h
}

// token returns a fresh, valid session token.
func token(t *testing.T) string {
	t.Helper()
	tok, err := NewToken()
	if err != nil {
		t.Fatalf("NewToken: %v", err)
	}
	return tok
}

// create resolves tok with creation allowed and returns the session id.
func (h *harness) create(tok string) string {
	h.t.Helper()
	id, inst, err := h.mgr.Resolve(context.Background(), tok, true)
	if err != nil || inst == nil {
		h.t.Fatalf("Resolve(create): (%q, %v, %v)", id, inst, err)
	}
	return id
}

func TestToken_ShapeAndUniqueness(t *testing.T) {
	t.Parallel()
	seen := map[string]bool{}
	for range 50 {
		tok := token(t)
		if !ValidTokenShape(tok) {
			t.Fatalf("token %q fails its own shape check", tok)
		}
		if seen[tok] {
			t.Fatalf("duplicate token %q", tok)
		}
		seen[tok] = true
	}
	good := []string{
		"0123456789abcdef0123456789abcdef",                                 // 32 hex
		"9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08", // 64 hex
		"Ab3~De5.Gh7_Jk9-Mn1~Pq3.St5_Vw7-Yz",
		strings.Repeat("abcdefgh", MaxTokenLen/8),
	}
	for _, tok := range good {
		if !ValidTokenShape(tok) {
			t.Errorf("ValidTokenShape(%q) = false, want true", tok)
		}
	}
	bad := []string{
		"", "short",
		"0123456789abcdef0123456789abcde",               // 31 characters
		strings.Repeat("abcdefgh", MaxTokenLen/8) + "x", // too long
		strings.Repeat("a", 43),                         // not random
		strings.Repeat("ab", 20),                        // not random
		strings.Repeat("+", 43),                         // outside the URL-safe set
		"0123456789abcdef0123456789abcdef/",             // '/'
		"0123456789abcdef 0123456789abcdef",             // space
		"0123456789abcdef0123456789abcdéf",              // non-ASCII
	}
	for _, tok := range bad {
		if ValidTokenShape(tok) {
			t.Errorf("ValidTokenShape(%q) = true", tok)
		}
	}
}

func TestSessionIDForToken(t *testing.T) {
	t.Parallel()
	a, b := token(t), token(t)
	idA := SessionIDForToken(a)
	if idA != SessionIDForToken(a) {
		t.Fatal("id derivation is not deterministic")
	}
	if idA == SessionIDForToken(b) {
		t.Fatal("two tokens derive the same id")
	}
	if len(idA) != 33 || !strings.HasPrefix(idA, "t") {
		t.Errorf("id %q: want t + 32 hex characters", idA)
	}
	// The id must not be a prefix of the stored hash: ids show up in logs.
	h := HashToken(a)
	if strings.Contains(idA, fmt.Sprintf("%x", h[:8])) {
		t.Error("id leaks the stored token hash")
	}
	if dir, err := (&Manager{root: "/r"}).dirFor(idA); err != nil || dir != "/r/"+idA {
		t.Errorf("derived id is not a valid session id: %q %v", dir, err)
	}
}

func TestManager_ResolveCreatesLazily(t *testing.T) {
	t.Parallel()
	h := newHarness(t, 5)
	ctx := context.Background()
	tok := token(t)

	if _, _, err := h.mgr.Resolve(ctx, tok, false); !errors.Is(err, ErrUnknownToken) {
		t.Fatalf("Resolve without create: err = %v, want ErrUnknownToken", err)
	}
	if h.mgr.Count() != 0 {
		t.Fatal("a non-creating Resolve created a session")
	}

	id := h.create(tok)
	if id != SessionIDForToken(tok) {
		t.Errorf("id = %q, want %q", id, SessionIDForToken(tok))
	}
	// Known now, with or without create; no second session.
	for _, create := range []bool{false, true} {
		got, inst, err := h.mgr.Resolve(ctx, tok, create)
		if err != nil || got != id || inst != h.opener.get(id) {
			t.Errorf("Resolve(create=%v) = (%q, %v, %v)", create, got, inst, err)
		}
	}
	if h.opener.opens != 1 {
		t.Errorf("opened %d times, want 1", h.opener.opens)
	}
	list := h.mgr.List()
	if len(list) != 1 || list[0].ID != id || list[0].Status != StatusUnpaired {
		t.Fatalf("List = %+v", list)
	}
	if !list[0].CreatedAt.Equal(h.clock.Now()) || !list[0].LastActive.Equal(h.clock.Now()) {
		t.Errorf("times = %+v, want both %s", list[0], h.clock.Now())
	}

	other := token(t)
	if h.create(other) == id {
		t.Fatal("two tokens share a session")
	}
	// Change the first character; a fixed "x" would leave the token
	// unchanged whenever it already started with one (1 run in 64).
	first := "x"
	if tok[0] == 'x' {
		first = "y"
	}
	if _, _, err := h.mgr.Resolve(ctx, first+tok[1:], false); !errors.Is(err, ErrUnknownToken) {
		t.Errorf("a mutated token: err = %v, want ErrUnknownToken", err)
	}
}

func TestManager_ResolveRejectsWeakTokens(t *testing.T) {
	t.Parallel()
	h := newHarness(t, 5)
	for _, tok := range []string{"", "short", strings.Repeat("a", 64), "0123456789abcdef0123456789abcde", "not a token at all, with spaces!"} {
		if _, _, err := h.mgr.Resolve(context.Background(), tok, true); !errors.Is(err, ErrInvalidToken) {
			t.Errorf("Resolve(%q): err = %v, want ErrInvalidToken", tok, err)
		}
	}
	ents, _ := os.ReadDir(h.root)
	if len(ents) != 0 || h.mgr.Count() != 0 {
		t.Errorf("weak tokens created sessions: %v", ents)
	}
}

func TestManager_EnforcesLimit(t *testing.T) {
	t.Parallel()
	h := newHarness(t, 2)
	ctx := context.Background()
	first := h.create(token(t))
	h.create(token(t))
	third := token(t)
	if _, _, err := h.mgr.Resolve(ctx, third, true); !errors.Is(err, ErrLimit) {
		t.Fatalf("third session: err = %v, want ErrLimit", err)
	}
	if _, err := h.mgr.Delete(ctx, first); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	h.create(third)
}

// Many simultaneous first requests with one new token must open exactly
// one session and all get it.
func TestManager_ConcurrentFirstUseCreatesOnce(t *testing.T) {
	t.Parallel()
	h := newHarness(t, 5)
	h.opener.delay = 50 * time.Millisecond
	tok := token(t)

	const n = 20
	var wg sync.WaitGroup
	insts := make([]Instance, n)
	errs := make([]error, n)
	for i := range n {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, insts[i], errs[i] = h.mgr.Resolve(context.Background(), tok, true)
		}(i)
	}
	wg.Wait()
	for i := range n {
		if errs[i] != nil || insts[i] == nil || insts[i] != insts[0] {
			t.Fatalf("request %d: (%v, %v), want the shared instance", i, insts[i], errs[i])
		}
	}
	if h.opener.opens != 1 || h.mgr.Count() != 1 {
		t.Fatalf("opens = %d, Count = %d; want exactly one session", h.opener.opens, h.mgr.Count())
	}
	recs, _ := h.reg.All(context.Background())
	if len(recs) != 1 {
		t.Fatalf("registry rows = %d, want 1", len(recs))
	}
}

func TestManager_ConcurrentCreatesRespectLimit(t *testing.T) {
	t.Parallel()
	h := newHarness(t, 3)
	var (
		wg sync.WaitGroup
		mu sync.Mutex
		ok int
	)
	for range 10 {
		tok := token(t)
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, _, err := h.mgr.Resolve(context.Background(), tok, true); err == nil {
				mu.Lock()
				ok++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if ok != 3 || h.mgr.Count() != 3 {
		t.Fatalf("created %d (Count %d), want exactly 3", ok, h.mgr.Count())
	}
}

func TestManager_DeleteInvalidatesTokenAndWipesDir(t *testing.T) {
	t.Parallel()
	h := newHarness(t, 5)
	ctx := context.Background()
	tok := token(t)
	id := h.create(tok)
	inst := h.opener.get(id)
	inst.status = StatusConnected

	res, err := h.mgr.Delete(ctx, id)
	if err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if !res.RemoteLogout || !inst.loggedOn || !inst.closed {
		t.Errorf("Delete did not log out and close: res=%+v inst=%+v", res, inst)
	}
	if _, _, err := h.mgr.Resolve(ctx, tok, false); !errors.Is(err, ErrUnknownToken) {
		t.Errorf("token still resolves after Delete: %v", err)
	}
	if _, err := os.Stat(filepath.Join(h.root, id)); !os.IsNotExist(err) {
		t.Errorf("session dir survived Delete: %v", err)
	}
	recs, _ := h.reg.All(ctx)
	if len(recs) != 0 {
		t.Errorf("registry still has %v", recs)
	}
	if _, err := h.mgr.Delete(ctx, id); !errors.Is(err, ErrNotFound) {
		t.Errorf("second Delete: err = %v, want ErrNotFound", err)
	}

	// The same token comes back as a brand-new, unpaired session.
	if again := h.create(tok); again != id {
		t.Fatalf("re-created id = %q, want %q", again, id)
	}
	if fresh := h.opener.get(id); fresh == inst || fresh.status != StatusUnpaired {
		t.Errorf("re-created session is not fresh: %+v", fresh)
	}
}

// gatedStorage blocks Wipe until released, to hold a Delete mid-teardown.
type gatedStorage struct {
	FSStorage
	entered chan struct{}
	release chan struct{}
}

func (g gatedStorage) Wipe(ctx context.Context, id, dir string) error {
	close(g.entered)
	<-g.release
	return g.FSStorage.Wipe(ctx, id, dir)
}

// A token reused while its old session is still being wiped must wait for
// the wipe: otherwise the new session's directory would be wiped under it.
func TestManager_ReuseWaitsForWipe(t *testing.T) {
	t.Parallel()
	h := newHarness(t, 5)
	ctx := context.Background()
	tok := token(t)
	id := h.create(tok)

	gs := gatedStorage{entered: make(chan struct{}), release: make(chan struct{})}
	h.mgr.storage = gs
	delDone := make(chan error, 1)
	go func() {
		_, err := h.mgr.Delete(ctx, id)
		delDone <- err
	}()
	<-gs.entered

	resolved := make(chan error, 1)
	go func() {
		_, _, err := h.mgr.Resolve(ctx, tok, true)
		resolved <- err
	}()
	select {
	case err := <-resolved:
		t.Fatalf("Resolve finished (%v) while the old session was still being wiped", err)
	case <-time.After(100 * time.Millisecond):
	}
	h.mgr.storage = FSStorage{}
	close(gs.release)
	if err := <-delDone; err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if err := <-resolved; err != nil {
		t.Fatalf("Resolve after wipe: %v", err)
	}
	if _, err := os.Stat(filepath.Join(h.root, id, "session.db")); err != nil {
		t.Errorf("new session's files are missing: %v", err)
	}
}

// An offline session cannot be unlinked remotely; its data must be wiped
// anyway, and the response must say the phone may still list the device.
func TestManager_DeleteWipesEvenWhenLogoutFails(t *testing.T) {
	t.Parallel()
	h := newHarness(t, 5)
	id := h.create(token(t))
	inst := h.opener.get(id)
	inst.status = StatusConnected
	inst.logoutErr = errors.New("socket dropped mid-logout")

	res, err := h.mgr.Delete(context.Background(), id)
	if err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if res.RemoteLogout {
		t.Error("RemoteLogout = true despite logout failing")
	}
	if _, err := os.Stat(filepath.Join(h.root, id)); !os.IsNotExist(err) {
		t.Errorf("session dir survived Delete: %v", err)
	}
}

// The registry must never hold a token, only its hash: a copy of the
// volume must not be enough to impersonate a session.
func TestRegistry_StoresOnlyTokenHashes(t *testing.T) {
	t.Parallel()
	h := newHarness(t, 5)
	tok := token(t)
	h.create(tok)
	if err := h.reg.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	dir := filepath.Dir(h.regPath)
	files, _ := filepath.Glob(filepath.Join(dir, "sessions.db*"))
	if len(files) == 0 {
		t.Fatal("no registry files found")
	}
	hash := HashToken(tok)
	var sawHash bool
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("read %s: %v", f, err)
		}
		if bytes.Contains(raw, []byte(tok)) {
			t.Fatalf("%s contains the raw token", f)
		}
		if bytes.Contains(raw, hash[:]) {
			sawHash = true
		}
	}
	if !sawHash {
		t.Error("token hash not found in registry files; is the test looking at the right database?")
	}
}

func TestRegistry_InsertIsAtomicOnDuplicates(t *testing.T) {
	t.Parallel()
	h := newHarness(t, 5)
	ctx := context.Background()
	rec := Record{ID: "a", Hash: HashToken("x"), CreatedAt: time.Unix(1, 0)}
	if err := h.reg.Insert(ctx, rec); err != nil {
		t.Fatalf("Insert: %v", err)
	}
	for _, dup := range []Record{
		{ID: "a", Hash: HashToken("y"), CreatedAt: time.Unix(1, 0)},
		{ID: "b", Hash: HashToken("x"), CreatedAt: time.Unix(1, 0)},
	} {
		if err := h.reg.Insert(ctx, dup); !errors.Is(err, ErrDuplicate) {
			t.Errorf("Insert(%+v): err = %v, want ErrDuplicate", dup, err)
		}
	}
}

// A 0.8 registry has no last_active column: opening it adds the column and
// starts every session's idle clock at its creation.
func TestRegistry_MigratesFrom08(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "sessions.db")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	hash := HashToken("legacy")
	if _, err := db.Exec(`CREATE TABLE sessions (
		id TEXT PRIMARY KEY, token_hash BLOB NOT NULL UNIQUE, created_at INTEGER NOT NULL) STRICT`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO sessions VALUES ('me', ?, 1700000000)`, hash[:]); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	for range 2 { // and the migration is idempotent
		reg, err := OpenRegistry(ctx, path)
		if err != nil {
			t.Fatalf("OpenRegistry: %v", err)
		}
		recs, err := reg.All(ctx)
		_ = reg.Close()
		if err != nil || len(recs) != 1 {
			t.Fatalf("All = %+v, %v", recs, err)
		}
		if want := time.Unix(1700000000, 0).UTC(); !recs[0].LastActive.Equal(want) {
			t.Errorf("LastActive = %s, want created_at %s", recs[0].LastActive, want)
		}
	}
}

// Sessions survive a restart: a new Manager over the same registry and
// root reopens them and the original tokens still resolve — including a
// 0.8 session with a hand-picked id.
func TestManager_StartReopensRegisteredSessions(t *testing.T) {
	t.Parallel()
	h := newHarness(t, 5)
	ctx := context.Background()
	tok := token(t)
	id := h.create(tok)
	if err := h.mgr.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	legacy := token(t)
	if err := h.reg.Insert(ctx, Record{ID: "me", Hash: HashToken(legacy), CreatedAt: time.Unix(1, 0)}); err != nil {
		t.Fatalf("Insert: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(h.root, "me"), 0o700); err != nil {
		t.Fatal(err)
	}
	opener := newFakeOpener()
	opener.failIDs["broken"] = true
	broken := token(t)
	if err := h.reg.Insert(ctx, Record{ID: "broken", Hash: HashToken(broken)}); err != nil {
		t.Fatalf("Insert: %v", err)
	}
	mgr := NewManager(h.reg, h.root, 5, opener.open, quietLogger())
	if err := mgr.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if got, inst, err := mgr.Resolve(ctx, tok, false); err != nil || got != id || inst == nil {
		t.Fatalf("Resolve after restart = (%q, %v, %v)", got, inst, err)
	}
	if got, _, err := mgr.Resolve(ctx, legacy, false); err != nil || got != "me" {
		t.Fatalf("0.8 token after restart = (%q, %v)", got, err)
	}
	// One session failing to open must not take the others down.
	if _, _, err := mgr.Resolve(ctx, broken, true); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("broken session: err = %v, want ErrUnavailable", err)
	}
	var sawBroken bool
	for _, info := range mgr.List() {
		sawBroken = sawBroken || (info.ID == "broken" && info.Status == StatusError)
	}
	if !sawBroken {
		t.Fatalf("List = %+v, want broken session in error state", mgr.List())
	}
}

// Storage that already exists for a token's id — a 0.7 directory moved
// into place, or debris of an interrupted Delete — is adopted, and a
// failed open must never delete it.
func TestManager_AdoptsExistingDirectory(t *testing.T) {
	t.Parallel()
	h := newHarness(t, 5)
	tok := token(t)
	id := SessionIDForToken(tok)
	dir := filepath.Join(h.root, id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	keep := filepath.Join(dir, "cache.db")
	if err := os.WriteFile(keep, []byte("history"), 0o600); err != nil {
		t.Fatal(err)
	}

	h.opener.failIDs[id] = true
	if _, _, err := h.mgr.Resolve(context.Background(), tok, true); err == nil {
		t.Fatal("Resolve with failing opener succeeded")
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatalf("failed create deleted adopted data: %v", err)
	}

	h.opener.failIDs[id] = false
	h.create(tok)
	if _, err := os.Stat(keep); err != nil {
		t.Fatalf("adopted data missing: %v", err)
	}
}

// Unpaired sessions have nothing to unlink: Delete must not even try.
func TestManager_DeleteSkipsLogoutWhenNotConnected(t *testing.T) {
	t.Parallel()
	h := newHarness(t, 5)
	ctx := context.Background()
	for _, st := range []Status{StatusUnpaired, StatusDisconnected, StatusLoggedOut} {
		id := h.create(token(t))
		inst := h.opener.get(id)
		inst.status = st
		res, err := h.mgr.Delete(ctx, id)
		if err != nil {
			t.Fatalf("Delete: %v", err)
		}
		if inst.loggedOn || res.RemoteLogout {
			t.Errorf("%s: Logout attempted (res=%+v)", st, res)
		}
		if !inst.closed {
			t.Errorf("%s: not closed", st)
		}
	}
}

func TestManager_FailedCreateCleansUpFreshDirectory(t *testing.T) {
	t.Parallel()
	h := newHarness(t, 5)
	tok := token(t)
	id := SessionIDForToken(tok)
	h.opener.failIDs[id] = true
	if _, _, err := h.mgr.Resolve(context.Background(), tok, true); err == nil {
		t.Fatal("Resolve with failing opener succeeded")
	}
	if _, err := os.Stat(filepath.Join(h.root, id)); !os.IsNotExist(err) {
		t.Errorf("failed create left its directory: %v", err)
	}
	if h.mgr.Count() != 0 {
		t.Errorf("Count = %d after failed create", h.mgr.Count())
	}
	// And the token is not poisoned: the next attempt can succeed.
	h.opener.failIDs[id] = false
	h.create(tok)
}

// Activity is tracked in memory on every request but written to the
// registry at most once a minute.
func TestManager_ActivityPersistenceIsThrottled(t *testing.T) {
	t.Parallel()
	h := newHarness(t, 5)
	ctx := context.Background()
	tok := token(t)
	h.create(tok)
	created := h.clock.Now()

	persisted := func() time.Time {
		recs, err := h.reg.All(ctx)
		if err != nil || len(recs) != 1 {
			t.Fatalf("All = %+v, %v", recs, err)
		}
		return recs[0].LastActive
	}

	h.clock.Advance(30 * time.Second)
	if _, _, err := h.mgr.Resolve(ctx, tok, false); err != nil {
		t.Fatal(err)
	}
	if got := persisted(); !got.Equal(created) {
		t.Errorf("persisted after 30s = %s, want unchanged %s", got, created)
	}
	if got := h.mgr.List()[0].LastActive; !got.Equal(h.clock.Now()) {
		t.Errorf("in-memory LastActive = %s, want %s", got, h.clock.Now())
	}

	h.clock.Advance(31 * time.Second)
	if _, _, err := h.mgr.Resolve(ctx, tok, false); err != nil {
		t.Fatal(err)
	}
	if got := persisted(); !got.Equal(h.clock.Now()) {
		t.Errorf("persisted after 61s = %s, want %s", got, h.clock.Now())
	}
}

func TestManager_SweepIdleSessions(t *testing.T) {
	t.Parallel()
	const ttl = 24 * time.Hour
	h := newHarness(t, 10)
	ctx := context.Background()

	// Paired and used: idle since its last request.
	usedTok := token(t)
	used := h.create(usedTok)
	h.opener.get(used).status = StatusConnected
	// Paired and abandoned: swept with a remote logout.
	abandoned := h.create(token(t))
	h.opener.get(abandoned).status = StatusConnected
	// Never paired, but polled: requests do not keep it alive.
	pollTok := token(t)
	polled := h.create(pollTok)
	// Logged out by the phone: idle since its last request, like any
	// session that was once linked.
	loggedOut := h.create(token(t))
	h.opener.get(loggedOut).status = StatusLoggedOut

	h.clock.Advance(20 * time.Hour)
	for _, tok := range []string{usedTok, pollTok} {
		if _, _, err := h.mgr.Resolve(ctx, tok, false); err != nil {
			t.Fatal(err)
		}
	}
	if got := h.mgr.Sweep(ctx, ttl); len(got) != 0 {
		t.Fatalf("swept %+v before anything reached the TTL", got)
	}

	h.clock.Advance(5 * time.Hour) // 25h since creation, 5h since use
	got := h.mgr.Sweep(ctx, ttl)
	ids := map[string]Deleted{}
	for _, d := range got {
		ids[d.ID] = d
	}
	if len(ids) != 3 {
		t.Fatalf("swept %+v, want abandoned, polled and logged-out", got)
	}
	if d, ok := ids[abandoned]; !ok || !d.RemoteLogout || !h.opener.get(abandoned).loggedOn {
		t.Errorf("abandoned: %+v, want a remote logout", d)
	}
	if _, ok := ids[polled]; !ok {
		t.Error("an unpaired session survived the sweep because it was polled")
	}
	if _, ok := ids[loggedOut]; !ok {
		t.Error("logged-out session not swept")
	}
	if _, err := os.Stat(filepath.Join(h.root, abandoned)); !os.IsNotExist(err) {
		t.Errorf("swept session's storage survived: %v", err)
	}
	if list := h.mgr.List(); len(list) != 1 || list[0].ID != used {
		t.Fatalf("List = %+v, want only the used session", list)
	}

	h.clock.Advance(20 * time.Hour) // 25h since its last use
	if got := h.mgr.Sweep(ctx, ttl); len(got) != 1 || got[0].ID != used {
		t.Fatalf("swept %+v, want the used session once it went idle", got)
	}
}

// An unpaired session past the TTL is still spared while it is being
// used, so a pairing in progress is never wiped mid-scan.
func TestManager_SweepSparesPairingInProgress(t *testing.T) {
	t.Parallel()
	h := newHarness(t, 5)
	ctx := context.Background()
	tok := token(t)
	h.create(tok)
	h.clock.Advance(48 * time.Hour)
	if _, _, err := h.mgr.Resolve(ctx, tok, false); err != nil {
		t.Fatal(err)
	}
	h.clock.Advance(pairingGrace / 2)
	if got := h.mgr.Sweep(ctx, 24*time.Hour); len(got) != 0 {
		t.Fatalf("swept %+v mid-pairing", got)
	}
	h.clock.Advance(pairingGrace)
	if got := h.mgr.Sweep(ctx, 24*time.Hour); len(got) != 1 {
		t.Fatalf("swept %+v, want the abandoned pairing", got)
	}
}

func TestManager_SweepDisabledAndSkipsBrokenSessions(t *testing.T) {
	t.Parallel()
	h := newHarness(t, 5)
	ctx := context.Background()
	h.create(token(t))
	h.clock.Advance(1000 * time.Hour)
	if got := h.mgr.Sweep(ctx, 0); len(got) != 0 {
		t.Fatalf("TTL 0 swept %+v", got)
	}

	// A session that failed to open is left for the operator.
	if err := h.reg.Insert(ctx, Record{ID: "broken", Hash: HashToken(token(t)), CreatedAt: time.Unix(1, 0)}); err != nil {
		t.Fatal(err)
	}
	opener := newFakeOpener()
	opener.failIDs["broken"] = true
	mgr := NewManager(h.reg, h.root, 5, opener.open, quietLogger()).WithClock(h.clock.Now)
	if err := mgr.Start(ctx); err != nil {
		t.Fatal(err)
	}
	got := mgr.Sweep(ctx, time.Hour)
	if len(got) != 1 || got[0].ID == "broken" {
		t.Fatalf("swept %+v, want only the healthy session", got)
	}
}

func TestSweepInterval(t *testing.T) {
	t.Parallel()
	for ttl, want := range map[time.Duration]time.Duration{
		time.Hour:       15 * time.Minute,
		720 * time.Hour: time.Hour,
		time.Minute:     time.Minute,
	} {
		if got := SweepInterval(ttl); got != want {
			t.Errorf("SweepInterval(%s) = %s, want %s", ttl, got, want)
		}
	}
}

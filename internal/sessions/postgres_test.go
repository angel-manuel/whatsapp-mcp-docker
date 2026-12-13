package sessions

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/angel-manuel/whatsapp-mcp-docker/internal/mcp"
	"github.com/angel-manuel/whatsapp-mcp-docker/internal/pgdb"
	"github.com/angel-manuel/whatsapp-mcp-docker/internal/pgdb/pgtest"
	"github.com/angel-manuel/whatsapp-mcp-docker/internal/wa"
)

// pgOptions configures real sessions against the test database.
func pgOptions() Options {
	return Options{
		Name:               "whatsapp-mcp-test",
		Version:            "test",
		Transport:          mcp.TransportHTTP,
		MediaSweepInterval: time.Hour,
		DatabaseURL:        pgtest.URL(),
		Logger:             quietLogger(),
	}
}

// pgID returns a session id unique to this test run, and drops its schema
// when the test ends: session schemas live at the database root, outside
// any per-test schema.
func pgID(t *testing.T, prefix string) string {
	t.Helper()
	id := pgtest.RandomName(t, prefix)
	t.Cleanup(func() {
		db, err := pgdb.Open(context.Background(), pgtest.URL(), "", 1)
		if err != nil {
			return
		}
		defer db.Close()
		_ = pgdb.DropSchema(context.Background(), db, pgdb.SessionSchema(id))
	})
	return id
}

// tablesIn returns which of the named tables exist in schema.
func tablesIn(t *testing.T, schema string, names ...string) map[string]bool {
	t.Helper()
	db, err := pgdb.Open(context.Background(), pgtest.URL(), "", 1)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()
	out := map[string]bool{}
	for _, n := range names {
		var ok bool
		if err := db.QueryRowContext(context.Background(),
			`SELECT EXISTS (SELECT 1 FROM pg_tables WHERE schemaname = $1 AND tablename = $2)`,
			schema, n).Scan(&ok); err != nil {
			t.Fatalf("look up %s.%s: %v", schema, n, err)
		}
		out[n] = ok
	}
	return out
}

// Two sessions in one database must each get a complete schema. dbutil
// checks for its version tables through information_schema, which spans
// every schema; without pre-creating them per schema the second session
// would see the first one's tables and skip its own migrations.
func TestPostgres_TwoSessionsShareADatabase(t *testing.T) {
	pgtest.SkipUnlessEnabled(t)
	root := t.TempDir()
	for _, prefix := range []string{"a", "b"} {
		id := pgID(t, prefix)
		sess, err := Open(id, filepath.Join(root, id), pgOptions())
		if err != nil {
			t.Fatalf("Open %s: %v", id, err)
		}
		t.Cleanup(func() { _ = sess.Close() })
		if st := sess.Status(); st != StatusUnpaired {
			t.Errorf("%s status = %s, want unpaired", id, st)
		}
		got := tablesIn(t, pgdb.SessionSchema(id),
			"whatsmeow_version", "whatsmeow_device", "cache_version", "chats", "messages")
		for table, ok := range got {
			if !ok {
				t.Errorf("%s: table %s missing from its schema", id, table)
			}
		}
	}
}

func TestPostgres_SessionIsExclusive(t *testing.T) {
	pgtest.SkipUnlessEnabled(t)
	id := pgID(t, "x")
	dir := filepath.Join(t.TempDir(), id)

	first, err := Open(id, dir, pgOptions())
	if err != nil {
		t.Fatalf("first Open: %v", err)
	}
	if _, err := Open(id, dir+"-elsewhere", pgOptions()); !errors.Is(err, wa.ErrLockHeld) {
		t.Fatalf("second Open = %v, want wa.ErrLockHeld", err)
	}
	if err := first.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// Closing releases the lock: the session reopens.
	again, err := Open(id, dir, pgOptions())
	if err != nil {
		t.Fatalf("reopen after Close: %v", err)
	}
	_ = again.Close()
}

func TestPostgres_ManagerCreateAdoptDelete(t *testing.T) {
	pgtest.SkipUnlessEnabled(t)
	ctx := context.Background()

	regSchema := pgtest.RandomName(t, "test_registry_")
	reg, err := openPostgresRegistry(ctx, pgtest.URL(), regSchema)
	if err != nil {
		t.Fatalf("open registry: %v", err)
	}
	t.Cleanup(func() {
		_ = pgdb.DropSchema(context.Background(), reg.DB(), regSchema)
		_ = reg.Close()
	})

	root := t.TempDir()
	opts := pgOptions()
	mgr := NewManager(reg, root, 5,
		func(id, dir string) (Instance, error) { return Open(id, dir, opts) },
		quietLogger()).WithStorage(PostgresStorage{DB: reg.DB()})
	if err := mgr.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close() })

	// Lazy creation: the id derives from the token, so the test schema is
	// cleaned up under that id.
	tok, err := NewToken()
	if err != nil {
		t.Fatal(err)
	}
	id := SessionIDForToken(tok)
	t.Cleanup(func() { _ = pgdb.DropSchema(context.Background(), reg.DB(), pgdb.SessionSchema(id)) })
	schema := pgdb.SessionSchema(id)
	if _, _, err := mgr.Resolve(ctx, tok, true); err != nil {
		t.Fatalf("Resolve(create): %v", err)
	}
	if ok, _ := pgdb.SchemaExists(ctx, reg.DB(), schema); !ok {
		t.Fatalf("schema %s not created", schema)
	}
	if got, inst, err := mgr.Resolve(ctx, tok, false); err != nil || got != id || inst == nil {
		t.Fatalf("token does not resolve to the session: (%q, %v, %v)", got, inst, err)
	}
	recs, err := reg.All(ctx)
	if err != nil || len(recs) != 1 || recs[0].ID != id {
		t.Fatalf("registry = %+v, %v; want one row for %s", recs, err, id)
	}

	if _, err := mgr.Delete(ctx, id); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if ok, _ := pgdb.SchemaExists(ctx, reg.DB(), schema); ok {
		t.Fatal("Delete left the schema behind")
	}
	if _, err := os.Stat(filepath.Join(root, id)); !os.IsNotExist(err) {
		t.Fatalf("Delete left the media directory behind: %v", err)
	}

	// Pre-existing state is adopted, not overwritten; until then it is an
	// orphan.
	pre, err := Open(id, filepath.Join(root, id), opts)
	if err != nil {
		t.Fatalf("pre-create session state: %v", err)
	}
	_ = pre.Close()
	orphans, err := (PostgresStorage{DB: reg.DB()}).Orphans(ctx, root, map[string]struct{}{})
	if err != nil {
		t.Fatalf("Orphans: %v", err)
	}
	foundOrphan := false
	for _, o := range orphans {
		foundOrphan = foundOrphan || o == schema
	}
	if !foundOrphan {
		t.Errorf("Orphans = %v, want it to list %s", orphans, schema)
	}
	if _, _, err := mgr.Resolve(ctx, tok, true); err != nil {
		t.Fatalf("Resolve over existing schema: %v", err)
	}
}

// Concurrent first use against Postgres: one session, one registry row,
// one schema — and the registry's unique constraints back that up.
func TestPostgres_ConcurrentFirstUseCreatesOnce(t *testing.T) {
	pgtest.SkipUnlessEnabled(t)
	ctx := context.Background()
	regSchema := pgtest.RandomName(t, "test_registry_")
	reg, err := openPostgresRegistry(ctx, pgtest.URL(), regSchema)
	if err != nil {
		t.Fatalf("open registry: %v", err)
	}
	t.Cleanup(func() {
		_ = pgdb.DropSchema(context.Background(), reg.DB(), regSchema)
		_ = reg.Close()
	})
	opts := pgOptions()
	mgr := NewManager(reg, t.TempDir(), 5,
		func(id, dir string) (Instance, error) { return Open(id, dir, opts) },
		quietLogger()).WithStorage(PostgresStorage{DB: reg.DB()})
	if err := mgr.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close() })

	tok, err := NewToken()
	if err != nil {
		t.Fatal(err)
	}
	id := SessionIDForToken(tok)
	t.Cleanup(func() { _ = pgdb.DropSchema(context.Background(), reg.DB(), pgdb.SessionSchema(id)) })

	const n = 8
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := range n {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, _, errs[i] = mgr.Resolve(ctx, tok, true)
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
	}
	recs, err := reg.All(ctx)
	if err != nil || len(recs) != 1 {
		t.Fatalf("registry = %+v, %v; want exactly one row", recs, err)
	}
	if err := reg.Insert(ctx, Record{ID: id, Hash: HashToken(tok), CreatedAt: time.Now()}); !errors.Is(err, ErrDuplicate) {
		t.Errorf("duplicate Insert: err = %v, want ErrDuplicate", err)
	}
	if err := reg.Touch(ctx, id, time.Now().Add(time.Hour)); err != nil {
		t.Errorf("Touch: %v", err)
	}
}

// A 0.8 registry on Postgres gains last_active, backfilled from created_at.
func TestPostgres_RegistryMigratesFrom08(t *testing.T) {
	pgtest.SkipUnlessEnabled(t)
	ctx := context.Background()
	schema := pgtest.RandomName(t, "test_registry_")
	db, err := pgdb.Open(ctx, pgtest.URL(), schema, 1)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() {
		_ = pgdb.DropSchema(context.Background(), db, schema)
		_ = db.Close()
	})
	hash := HashToken("legacy")
	if _, err := db.ExecContext(ctx, `CREATE TABLE sessions (
		id TEXT PRIMARY KEY, token_hash BYTEA NOT NULL UNIQUE, created_at BIGINT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO sessions VALUES ('me', $1, 1700000000)`, hash[:]); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		reg, err := openPostgresRegistry(ctx, pgtest.URL(), schema)
		if err != nil {
			t.Fatalf("open registry: %v", err)
		}
		recs, err := reg.All(ctx)
		_ = reg.Close()
		if err != nil || len(recs) != 1 {
			t.Fatalf("All = %+v, %v", recs, err)
		}
		if want := time.Unix(1700000000, 0).UTC(); !recs[0].LastActive.Equal(want) {
			t.Errorf("LastActive = %s, want %s", recs[0].LastActive, want)
		}
	}
}

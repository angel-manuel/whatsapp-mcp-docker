package cache

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// seedLegacy writes a cache.db with the first n pre-0.8 migrations, the real
// ones kept under testdata/legacy, and a few rows.
func seedLegacy(t *testing.T, dir string, n int) {
	t.Helper()
	db, err := openRaw(filepath.Join(dir, "cache.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	exec := func(q string) {
		t.Helper()
		if _, err := db.ExecContext(context.Background(), q); err != nil {
			t.Fatalf("seed %.60q: %v", q, err)
		}
	}
	exec(`CREATE TABLE _schema_version (version INTEGER PRIMARY KEY, applied_at INTEGER NOT NULL DEFAULT 0)`)
	files, err := filepath.Glob("testdata/legacy/*.sql")
	if err != nil || len(files) != 7 {
		t.Fatalf("legacy migrations: %v, %v", files, err)
	}
	for i, f := range files[:n] {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		exec(string(raw))
		exec(fmt.Sprintf(`INSERT INTO _schema_version (version) VALUES (%d)`, i+1))
	}
	exec(`INSERT INTO chats (jid, name, is_group) VALUES ('g@g.us', 'Family', 1), ('a@s.whatsapp.net', '', 0)`)
	exec(`INSERT INTO messages (chat_jid, id, ts, body, media_key) VALUES ('g@g.us', 'm1', 5, 'birthday dinner', x'01ff')`)
	exec(`INSERT INTO contacts (jid, push_name) VALUES ('a@s.whatsapp.net', 'Ana')`)
	exec(`INSERT INTO nicknames (jid, nickname) VALUES ('a@s.whatsapp.net', 'Annie')`)
	if n >= 2 {
		exec(`UPDATE chats SET chat_type = 'group' WHERE is_group = 1`)
	}
	if n >= 6 {
		exec(`INSERT INTO reactions VALUES ('g@g.us', 'm1', 'a@s.whatsapp.net', '❤', 6, 0)`)
		exec(`INSERT INTO poll_votes VALUES ('g@g.us', 'p1', 'a@s.whatsapp.net', '["ab"]', 7)`)
	}
}

func checkLegacyRows(t *testing.T, s *Store) {
	t.Helper()
	ctx := context.Background()
	for q, want := range map[string]string{
		`SELECT chat_type FROM chats WHERE jid = 'g@g.us'`:                                                 "group",
		`SELECT chat_type FROM chats WHERE jid = 'a@s.whatsapp.net'`:                                       "direct",
		`SELECT hex(media_key) FROM messages WHERE id = 'm1'`:                                              "01FF",
		`SELECT push_name FROM contacts WHERE jid LIKE 'a@%'`:                                              "Ana",
		`SELECT nickname FROM nicknames WHERE jid LIKE 'a@%'`:                                              "Annie",
		`SELECT m.id FROM messages_fts f JOIN messages m ON m.rowid = f.rowid WHERE f.body MATCH 'dinner'`: "m1",
		`SELECT COUNT(*) FROM sqlite_master WHERE name LIKE 'legacy_%' OR name = '_schema_version'`:        "0",
	} {
		var got string
		if err := s.DB().QueryRowContext(ctx, q).Scan(&got); err != nil || got != want {
			t.Errorf("%s = %q, %v; want %q", q, got, err, want)
		}
	}
}

// Message history arrives once, at pairing, so upgrading from 0.7 or
// earlier must not lose it.
func TestMigrate_KeepsLegacyRows(t *testing.T) {
	for _, n := range []int{1, 2, 7} {
		t.Run(fmt.Sprintf("v%d", n), func(t *testing.T) {
			ctx := context.Background()
			dir := t.TempDir()
			seedLegacy(t, dir, n)
			for range 2 { // the second open must find nothing left to do
				s, err := Open(ctx, dir)
				if err != nil {
					t.Fatalf("Open: %v", err)
				}
				checkLegacyRows(t, s)
				if n == 7 {
					var emoji, hashes string
					if err := s.DB().QueryRowContext(ctx, `SELECT r.emoji, v.selected_hashes FROM reactions r, poll_votes v`).Scan(&emoji, &hashes); err != nil || emoji != "❤" || hashes != `["ab"]` {
						t.Errorf("reaction %q, vote %q, %v", emoji, hashes, err)
					}
				}
				if err := s.Close(); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

// A crash between setting the old tables aside and importing them leaves
// legacy_* tables behind; the next start finishes the job.
func TestMigrate_ResumesInterruptedLegacyImport(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	seedLegacy(t, dir, 7)
	path := filepath.Join(dir, "cache.db")
	db, err := openRaw(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := (&Store{db: &DB{raw: db}}).setLegacyAside(ctx); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	s, err := Open(ctx, dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = s.Close() }()
	checkLegacyRows(t, s)
}

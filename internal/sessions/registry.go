package sessions

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"time"

	"go.mau.fi/util/dbutil"
	_ "modernc.org/sqlite" // sqlite driver

	"github.com/angel-manuel/whatsapp-mcp-docker/internal/pgdb"
)

// Record is one registered session as persisted: never the token itself.
type Record struct {
	ID        string
	Hash      TokenHash
	CreatedAt time.Time
	// LastActive is the last authenticated request routed to the session,
	// persisted at most once per activityPersistInterval. Rows from before
	// 0.9 start out at CreatedAt.
	LastActive time.Time
}

// Registry persists the session id → token-hash mapping: in a small SQLite
// database at the data root, or in the whatsapp_mcp schema on Postgres.
// Per-session state lives in each session's own directory or schema, not
// here.
type Registry struct {
	db *dbutil.Database
}

const registrySchemaSQLite = `
CREATE TABLE IF NOT EXISTS sessions (
	id          TEXT    PRIMARY KEY,
	token_hash  BLOB    NOT NULL UNIQUE,
	created_at  INTEGER NOT NULL,
	last_active INTEGER NOT NULL DEFAULT 0
) STRICT;
`

const registrySchemaPostgres = `
CREATE TABLE IF NOT EXISTS sessions (
	id          TEXT   PRIMARY KEY,
	token_hash  BYTEA  NOT NULL UNIQUE,
	created_at  BIGINT NOT NULL,
	last_active BIGINT NOT NULL DEFAULT 0
);
`

// lastActiveColumn upgrades a 0.8 registry, which has no last_active.
// SQLite has no ADD COLUMN IF NOT EXISTS, so migrateLastActive probes for
// the column before running this.
var lastActiveColumn = map[dbutil.Dialect]string{
	dbutil.SQLite:   `ALTER TABLE sessions ADD COLUMN last_active INTEGER NOT NULL DEFAULT 0`,
	dbutil.Postgres: `ALTER TABLE sessions ADD COLUMN IF NOT EXISTS last_active BIGINT NOT NULL DEFAULT 0`,
}

// OpenRegistry opens (creating if needed) the registry database at path.
func OpenRegistry(ctx context.Context, path string) (*Registry, error) {
	v := url.Values{}
	v.Set("_pragma", "journal_mode(WAL)")
	v.Add("_pragma", "busy_timeout(5000)")
	db, err := sql.Open("sqlite", "file:"+path+"?"+v.Encode())
	if err != nil {
		return nil, fmt.Errorf("sessions: open registry %s: %w", path, err)
	}
	return newRegistry(ctx, db, dbutil.SQLite, registrySchemaSQLite)
}

// OpenPostgresRegistry opens (creating if needed) the registry in the
// whatsapp_mcp schema of the database at url.
func OpenPostgresRegistry(ctx context.Context, url string) (*Registry, error) {
	return openPostgresRegistry(ctx, url, pgdb.RegistrySchema)
}

func openPostgresRegistry(ctx context.Context, url, schema string) (*Registry, error) {
	db, err := pgdb.Open(ctx, url, schema, 2)
	if err != nil {
		return nil, fmt.Errorf("sessions: open registry: %w", err)
	}
	return newRegistry(ctx, db, dbutil.Postgres, registrySchemaPostgres)
}

func newRegistry(ctx context.Context, db *sql.DB, dialect dbutil.Dialect, ddl string) (*Registry, error) {
	wrapped, err := dbutil.NewWithDB(db, dialect.String())
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("sessions: wrap registry db: %w", err)
	}
	if _, err := wrapped.Exec(ctx, ddl); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("sessions: migrate registry: %w", err)
	}
	if err := migrateLastActive(ctx, wrapped, dialect); err != nil {
		_ = db.Close()
		return nil, err
	}
	return &Registry{db: wrapped}, nil
}

// migrateLastActive adds the last_active column to a registry created by
// 0.8 and backfills it from created_at, so an upgraded session's idle clock
// starts at its creation rather than at the epoch.
func migrateLastActive(ctx context.Context, db *dbutil.Database, dialect dbutil.Dialect) error {
	rows, err := db.Query(ctx, `SELECT last_active FROM sessions LIMIT 0`)
	if err == nil {
		_ = rows.Close()
	} else {
		if _, err := db.Exec(ctx, lastActiveColumn[dialect]); err != nil {
			return fmt.Errorf("sessions: add last_active: %w", err)
		}
	}
	if _, err := db.Exec(ctx,
		`UPDATE sessions SET last_active = created_at WHERE last_active = 0`); err != nil {
		return fmt.Errorf("sessions: backfill last_active: %w", err)
	}
	return nil
}

// DB returns the registry's pool. On Postgres the session storage uses it
// for schema administration; its search_path is the registry schema.
func (r *Registry) DB() *sql.DB { return r.db.RawDB }

// ErrDuplicate is returned by Insert when the id (or, astronomically
// unlikely, the token hash) is already registered.
var ErrDuplicate = errors.New("sessions: already registered")

// Insert registers a session. The uniqueness of id and token_hash is
// enforced by the database itself, so two concurrent inserts of the same
// session cannot both succeed: the loser gets ErrDuplicate.
func (r *Registry) Insert(ctx context.Context, rec Record) error {
	lastActive := rec.LastActive
	if lastActive.IsZero() {
		lastActive = rec.CreatedAt
	}
	res, err := r.db.Exec(ctx,
		`INSERT INTO sessions (id, token_hash, created_at, last_active) VALUES ($1, $2, $3, $4)
		 ON CONFLICT DO NOTHING`,
		rec.ID, rec.Hash[:], rec.CreatedAt.Unix(), lastActive.Unix())
	if err != nil {
		return fmt.Errorf("sessions: registry insert: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("sessions: registry insert: %w", err)
	}
	if n == 0 {
		return ErrDuplicate
	}
	return nil
}

// Touch records activity on a session. Touching an unknown id is not an
// error: the session may have been deleted since the request was routed.
func (r *Registry) Touch(ctx context.Context, id string, at time.Time) error {
	if _, err := r.db.Exec(ctx,
		`UPDATE sessions SET last_active = $2 WHERE id = $1 AND last_active < $2`,
		id, at.Unix()); err != nil {
		return fmt.Errorf("sessions: registry touch: %w", err)
	}
	return nil
}

// Delete unregisters a session. Deleting an unknown id is not an error.
func (r *Registry) Delete(ctx context.Context, id string) error {
	if _, err := r.db.Exec(ctx, `DELETE FROM sessions WHERE id = $1`, id); err != nil {
		return fmt.Errorf("sessions: registry delete: %w", err)
	}
	return nil
}

// All returns every registered session, ordered by id.
func (r *Registry) All(ctx context.Context) ([]Record, error) {
	rows, err := r.db.Query(ctx,
		`SELECT id, token_hash, created_at, last_active FROM sessions ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("sessions: registry list: %w", err)
	}
	defer rows.Close()
	var out []Record
	for rows.Next() {
		var (
			rec    Record
			hash   []byte
			ts, la int64
		)
		if err := rows.Scan(&rec.ID, &hash, &ts, &la); err != nil {
			return nil, fmt.Errorf("sessions: registry scan: %w", err)
		}
		if len(hash) != len(rec.Hash) {
			return nil, fmt.Errorf("sessions: registry row %q has a %d-byte hash", rec.ID, len(hash))
		}
		copy(rec.Hash[:], hash)
		rec.CreatedAt = time.Unix(ts, 0).UTC()
		rec.LastActive = time.Unix(la, 0).UTC()
		if la == 0 {
			rec.LastActive = rec.CreatedAt
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

// Close closes the database.
func (r *Registry) Close() error { return r.db.Close() }

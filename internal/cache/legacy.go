package cache

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// Caches written before 0.8 used another migration system, marked by a
// _schema_version table. Their rows are worth keeping: WhatsApp sends
// message history once, when a device is paired, so a dropped message never
// comes back. The columns are a subset of today's and every newer column has
// a default, so rows are copied by column name.
//
// It happens in two transactions around the normal schema upgrade: the old
// tables are renamed out of the way, then copied into the new ones and
// dropped. A crash at any point leaves the rows in one or the other, and the
// next start carries on.

const legacyPrefix = "legacy_"

// legacyTables are the pre-0.8 tables that hold data.
var legacyTables = []string{
	"chats", "messages", "contacts", "nicknames", "jid_aliases",
	"reactions", "polls", "poll_options", "poll_votes",
}

// legacyDrops removes what would collide with the new schema: renaming a
// table keeps its indexes and triggers under their old names.
var legacyDrops = []string{
	"DROP TRIGGER IF EXISTS messages_ai",
	"DROP TRIGGER IF EXISTS messages_ad",
	"DROP TRIGGER IF EXISTS messages_au",
	"DROP TABLE IF EXISTS messages_fts",
	"DROP INDEX IF EXISTS idx_chats_chat_type",
	"DROP INDEX IF EXISTS idx_messages_chat_ts",
	"DROP INDEX IF EXISTS idx_messages_sender_ts",
	"DROP INDEX IF EXISTS idx_jid_aliases_pn",
	"DROP INDEX IF EXISTS idx_poll_options_hash",
	"DROP INDEX IF EXISTS idx_poll_votes_poll",
}

// setLegacyAside renames a pre-0.8 cache's tables to legacy_*. It does
// nothing on any other database.
func (s *Store) setLegacyAside(ctx context.Context) error {
	return s.rawTx(ctx, func(tx *sql.Tx) error {
		cols, err := columns(ctx, tx, "_schema_version")
		if err != nil || len(cols) == 0 {
			return err
		}
		stmts := append([]string{}, legacyDrops...)
		for _, t := range legacyTables {
			cols, err := columns(ctx, tx, t)
			if err != nil {
				return err
			}
			if len(cols) > 0 {
				stmts = append(stmts, "ALTER TABLE "+t+" RENAME TO "+legacyPrefix+t)
			}
		}
		stmts = append(stmts, "DROP TABLE _schema_version")
		return execAll(ctx, tx, stmts)
	})
}

// importLegacy copies any legacy_* tables into the current ones and drops
// them. The messages triggers rebuild the full-text index on the way.
func (s *Store) importLegacy(ctx context.Context) error {
	return s.rawTx(ctx, func(tx *sql.Tx) error {
		for _, t := range legacyTables {
			old, err := columns(ctx, tx, legacyPrefix+t)
			if err != nil {
				return err
			}
			if len(old) == 0 {
				continue
			}
			list := strings.Join(old, ", ")
			stmts := []string{fmt.Sprintf("INSERT OR IGNORE INTO %s (%s) SELECT %s FROM %s",
				t, list, list, legacyPrefix+t)}
			if t == "chats" && !strings.Contains(list, "chat_type") {
				// Written before the column existed; same backfill as 0.3's.
				stmts = append(stmts, `UPDATE chats SET chat_type = CASE
					WHEN is_group = 1            THEN 'group'
					WHEN jid LIKE '%@newsletter' THEN 'newsletter'
					ELSE                              'direct' END`)
			}
			stmts = append(stmts, "DROP TABLE "+legacyPrefix+t)
			if err := execAll(ctx, tx, stmts); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Store) rawTx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := s.db.raw.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func execAll(ctx context.Context, tx *sql.Tx, stmts []string) error {
	for _, q := range stmts {
		if _, err := tx.ExecContext(ctx, q); err != nil {
			return fmt.Errorf("%s: %w", q, err)
		}
	}
	return nil
}

// columns lists a SQLite table's columns; none means there is no such table.
func columns(ctx context.Context, tx *sql.Tx, table string) (_ []string, err error) {
	rows, err := tx.QueryContext(ctx, "SELECT name FROM pragma_table_info(?)", table)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out = append(out, name)
	}
	return out, rows.Err()
}

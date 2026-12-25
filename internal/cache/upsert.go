package cache

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// UpsertChat inserts or updates a chat row by JID.
//
// Name is only overwritten when the incoming value is non-empty (so a bare
// message event doesn't clobber a previously-learned group name). The
// last_message_ts column advances monotonically — an older timestamp from a
// back-fill never regresses the freshest message we have seen.
func (s *Store) UpsertChat(ctx context.Context, c Chat) error {
	if c.JID == "" {
		return errors.New("cache: UpsertChat: JID required")
	}
	// intentType is the type the caller asked for (empty = "I don't know,
	// preserve existing or derive for fresh rows"). effectiveType is what
	// gets written to a fresh row when no existing row to preserve from.
	intentType := string(c.Type)
	effectiveType := intentType
	if effectiveType == "" {
		effectiveType = string(deriveChatType(c.JID, c.IsGroup))
	}
	now := time.Now().Unix()
	_, err := s.db.ExecContext(ctx, `
INSERT INTO chats (jid, name, is_group, chat_type, last_message_ts, unread_count, archived, pinned, muted_until, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(jid) DO UPDATE SET
    name            = CASE WHEN excluded.name != '' THEN excluded.name ELSE chats.name END,
    is_group        = excluded.is_group,
    chat_type       = CASE WHEN ? != '' THEN excluded.chat_type ELSE chats.chat_type END,
    last_message_ts = CASE WHEN excluded.last_message_ts > chats.last_message_ts THEN excluded.last_message_ts ELSE chats.last_message_ts END,
    unread_count    = excluded.unread_count,
    archived        = excluded.archived,
    pinned          = excluded.pinned,
    muted_until     = excluded.muted_until,
    updated_at      = excluded.updated_at
`,
		c.JID, c.Name, boolToInt(c.IsGroup), effectiveType, unixSeconds(c.LastMessageTS), c.UnreadCount,
		boolToInt(c.Archived), boolToInt(c.Pinned), unixSeconds(c.MutedUntil), now,
		intentType,
	)
	if err != nil {
		return fmt.Errorf("cache: upsert chat %s: %w", c.JID, err)
	}
	return nil
}

// SetChatPinned ensures a chat row exists and updates only its pinned flag.
// Used by appstate-driven handlers (events.Pin) that should not clobber the
// chat's other fields (name, unread, archived, etc.).
func (s *Store) SetChatPinned(ctx context.Context, jid string, isGroup, pinned bool) error {
	if jid == "" {
		return errors.New("cache: SetChatPinned: JID required")
	}
	now := time.Now().Unix()
	_, err := s.db.ExecContext(ctx, `
INSERT INTO chats (jid, name, is_group, chat_type, last_message_ts, unread_count, archived, pinned, muted_until, updated_at)
VALUES (?, '', ?, ?, 0, 0, 0, ?, 0, ?)
ON CONFLICT(jid) DO UPDATE SET pinned = excluded.pinned, updated_at = excluded.updated_at`,
		jid, boolToInt(isGroup), string(deriveChatType(jid, isGroup)), boolToInt(pinned), now)
	if err != nil {
		return fmt.Errorf("cache: set pinned on %s: %w", jid, err)
	}
	return nil
}

// SetChatArchived ensures a chat row exists and updates only its archived flag.
func (s *Store) SetChatArchived(ctx context.Context, jid string, isGroup, archived bool) error {
	if jid == "" {
		return errors.New("cache: SetChatArchived: JID required")
	}
	now := time.Now().Unix()
	_, err := s.db.ExecContext(ctx, `
INSERT INTO chats (jid, name, is_group, chat_type, last_message_ts, unread_count, archived, pinned, muted_until, updated_at)
VALUES (?, '', ?, ?, 0, 0, ?, 0, 0, ?)
ON CONFLICT(jid) DO UPDATE SET archived = excluded.archived, updated_at = excluded.updated_at`,
		jid, boolToInt(isGroup), string(deriveChatType(jid, isGroup)), boolToInt(archived), now)
	if err != nil {
		return fmt.Errorf("cache: set archived on %s: %w", jid, err)
	}
	return nil
}

// SetChatUnread ensures a chat row exists and updates its unread_count to
// 0 (read) or 1 (unread). MarkChatAsRead does not carry an exact count.
func (s *Store) SetChatUnread(ctx context.Context, jid string, isGroup, unread bool) error {
	if jid == "" {
		return errors.New("cache: SetChatUnread: JID required")
	}
	count := 0
	if unread {
		count = 1
	}
	now := time.Now().Unix()
	_, err := s.db.ExecContext(ctx, `
INSERT INTO chats (jid, name, is_group, chat_type, last_message_ts, unread_count, archived, pinned, muted_until, updated_at)
VALUES (?, '', ?, ?, 0, ?, 0, 0, 0, ?)
ON CONFLICT(jid) DO UPDATE SET unread_count = excluded.unread_count, updated_at = excluded.updated_at`,
		jid, boolToInt(isGroup), string(deriveChatType(jid, isGroup)), count, now)
	if err != nil {
		return fmt.Errorf("cache: set unread on %s: %w", jid, err)
	}
	return nil
}

// UpsertContact inserts or updates a contact row by JID. Empty incoming
// string fields do NOT overwrite existing non-empty values — contact facts
// arrive piecemeal (PushName from a message, FullName from a contact-action
// sync) and each channel should only set what it knows.
func (s *Store) UpsertContact(ctx context.Context, c Contact) error {
	return upsertContact(ctx, s.db, c)
}

// execer is the write surface shared by *DB and *Tx, so a statement can
// run on its own or inside a batch transaction.
type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func upsertContact(ctx context.Context, db execer, c Contact) error {
	if c.JID == "" {
		return errors.New("cache: UpsertContact: JID required")
	}
	now := time.Now().Unix()
	_, err := db.ExecContext(ctx, `
INSERT INTO contacts (jid, push_name, business_name, first_name, full_name, updated_at)
VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT(jid) DO UPDATE SET
    push_name     = CASE WHEN excluded.push_name     != '' THEN excluded.push_name     ELSE contacts.push_name     END,
    business_name = CASE WHEN excluded.business_name != '' THEN excluded.business_name ELSE contacts.business_name END,
    first_name    = CASE WHEN excluded.first_name    != '' THEN excluded.first_name    ELSE contacts.first_name    END,
    full_name     = CASE WHEN excluded.full_name     != '' THEN excluded.full_name     ELSE contacts.full_name     END,
    updated_at    = excluded.updated_at
`,
		c.JID, c.PushName, c.BusinessName, c.FirstName, c.FullName, now,
	)
	if err != nil {
		return fmt.Errorf("cache: upsert contact %s: %w", c.JID, err)
	}
	return nil
}

// UpsertContacts upserts every contact in one transaction, with the same
// empty-does-not-overwrite rule as UpsertContact. Rows without a JID are
// skipped. It returns how many rows were written.
func (s *Store) UpsertContacts(ctx context.Context, contacts []Contact) (int, error) {
	n := 0
	err := s.inTx(ctx, func(tx *Tx) error {
		for _, c := range contacts {
			if c.JID == "" {
				continue
			}
			if err := upsertContact(ctx, tx, c); err != nil {
				return err
			}
			n++
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return n, nil
}

// CountContacts returns the number of cached contact rows.
func (s *Store) CountContacts(ctx context.Context) (int, error) {
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM contacts`).Scan(&n); err != nil {
		return 0, fmt.Errorf("cache: count contacts: %w", err)
	}
	return n, nil
}

// UpsertJIDAlias records that a phone-number JID (…@s.whatsapp.net) and a
// privacy LID (…@lid) belong to the same contact, so the read side can merge
// the two threads (see get_conversation). It is a no-op when either side is
// empty. Re-recording the same pair only bumps updated_at — the link itself
// is immutable.
func (s *Store) UpsertJIDAlias(ctx context.Context, lidJID, pnJID string) error {
	if lidJID == "" || pnJID == "" {
		return nil
	}
	now := time.Now().Unix()
	_, err := s.db.ExecContext(ctx, `
INSERT INTO jid_aliases (lid_jid, pn_jid, updated_at)
VALUES (?, ?, ?)
ON CONFLICT(lid_jid, pn_jid) DO UPDATE SET updated_at = excluded.updated_at
`, lidJID, pnJID, now)
	if err != nil {
		return fmt.Errorf("cache: upsert jid alias %s<->%s: %w", lidJID, pnJID, err)
	}
	return nil
}

// UpsertNickname inserts or updates a local nickname by JID.
func (s *Store) UpsertNickname(ctx context.Context, n Nickname) error {
	if n.JID == "" {
		return errors.New("cache: UpsertNickname: JID required")
	}
	now := time.Now().Unix()
	_, err := s.db.ExecContext(ctx, `
INSERT INTO nicknames (jid, nickname, note, updated_at)
VALUES (?, ?, ?, ?)
ON CONFLICT(jid) DO UPDATE SET
    nickname   = excluded.nickname,
    note       = excluded.note,
    updated_at = excluded.updated_at
`, n.JID, n.Nickname, n.Note, now)
	if err != nil {
		return fmt.Errorf("cache: upsert nickname %s: %w", n.JID, err)
	}
	return nil
}

// DeleteNickname removes a nickname row. Returns nil if the row didn't exist.
func (s *Store) DeleteNickname(ctx context.Context, jid string) error {
	if jid == "" {
		return errors.New("cache: DeleteNickname: jid required")
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM nicknames WHERE jid = ?`, jid)
	if err != nil {
		return fmt.Errorf("cache: delete nickname %s: %w", jid, err)
	}
	return nil
}

// InsertMessage persists an incoming message. Conflicts on (chat_jid, id) are
// ignored so replays (e.g. the same message arriving via both live event and
// history sync) don't overwrite an already-stored row — in particular they
// won't clobber a row that has since been marked edited/deleted.
func (s *Store) InsertMessage(ctx context.Context, m Message) error {
	if m.ChatJID == "" || m.ID == "" {
		return errors.New("cache: InsertMessage: ChatJID and ID required")
	}
	kind := m.Kind
	if kind == "" {
		kind = KindText
	}
	var media Media
	if m.Media != nil {
		media = *m.Media
	}
	_, err := s.db.ExecContext(ctx, `
INSERT INTO messages (
    chat_jid, id, sender_jid, sender_push_name, ts, kind, body, reply_to_id,
    is_from_me,
    media_mime, media_filename, media_url, media_direct_path, media_key, media_sha256,
    media_enc_sha256, media_length
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(chat_jid, id) DO NOTHING
`,
		m.ChatJID, m.ID, m.SenderJID, m.SenderPushName, unixSeconds(m.Timestamp),
		string(kind), m.Body, m.ReplyToID,
		boolToInt(m.IsFromMe),
		media.Mime, media.Filename, media.URL, media.DirectPath, media.Key, media.SHA256,
		media.EncSHA256, media.Length,
	)
	if err != nil {
		return fmt.Errorf("cache: insert message %s/%s: %w", m.ChatJID, m.ID, err)
	}
	return nil
}

// MarkMessageEdited flips the edited flag and replaces body with the new
// content. The row is preserved (not deleted) so reply threads and
// get_message_context still resolve. Returns sql.ErrNoRows if the original
// message was never stored.
func (s *Store) MarkMessageEdited(ctx context.Context, chatJID, id, newBody string, editedAt time.Time) error {
	res, err := s.db.ExecContext(ctx, `
UPDATE messages
   SET body = ?, edited = 1, edited_at = ?
 WHERE chat_jid = ? AND id = ?
`, newBody, unixSeconds(editedAt), chatJID, id)
	if err != nil {
		return fmt.Errorf("cache: mark edited %s/%s: %w", chatJID, id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("cache: mark edited rows %s/%s: %w", chatJID, id, err)
	}
	if n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// MarkMessageDeleted flips the deleted flag and clears the searchable body,
// but keeps the row so replies / thread context still resolve. Returns
// sql.ErrNoRows if the target was never stored.
func (s *Store) MarkMessageDeleted(ctx context.Context, chatJID, id string, deletedAt time.Time) error {
	res, err := s.db.ExecContext(ctx, `
UPDATE messages
   SET body = '', deleted = 1, deleted_at = ?
 WHERE chat_jid = ? AND id = ?
`, unixSeconds(deletedAt), chatJID, id)
	if err != nil {
		return fmt.Errorf("cache: mark deleted %s/%s: %w", chatJID, id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("cache: mark deleted rows %s/%s: %w", chatJID, id, err)
	}
	if n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// UpsertReaction records a reaction, replacing any previous reaction the same
// sender left on the same message. The ts guard makes out-of-order delivery a
// no-op rather than a regression: a stale reaction arriving after a newer one
// leaves the newer row alone.
//
// Our own reactions are stored under the canonical empty sender (see
// ReactionSenderKey), so the three paths that can report them — live event,
// history sync, and the send_reaction mirror — collapse to one row.
//
// Callers must not use this for removals — an empty emoji is not a stored
// state; use DeleteReaction instead.
func (s *Store) UpsertReaction(ctx context.Context, r Reaction) error {
	if r.ChatJID == "" || r.TargetID == "" {
		return errors.New("cache: UpsertReaction: ChatJID and TargetID required")
	}
	if r.Emoji == "" {
		return errors.New("cache: UpsertReaction: Emoji required (use DeleteReaction to remove)")
	}
	_, err := s.db.ExecContext(ctx, `
INSERT INTO reactions (chat_jid, target_id, sender_jid, emoji, ts, is_from_me)
VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT(chat_jid, target_id, sender_jid) DO UPDATE SET
    emoji      = excluded.emoji,
    ts         = excluded.ts,
    is_from_me = excluded.is_from_me
 WHERE excluded.ts >= reactions.ts
`, r.ChatJID, r.TargetID, ReactionSenderKey(r.SenderJID, r.IsFromMe), r.Emoji,
		unixSeconds(r.Timestamp), boolToInt(r.IsFromMe))
	if err != nil {
		return fmt.Errorf("cache: upsert reaction %s/%s by %s: %w", r.ChatJID, r.TargetID, r.SenderJID, err)
	}
	return nil
}

// ReactionSenderKey normalises the reactions.sender_jid value. Our own
// reactions are always keyed by the empty string rather than by our JID.
//
// Unlike messages — whose primary key is (chat_jid, id) — a reaction's key
// includes the sender, so any disagreement about how to spell "me" produces a
// duplicate row. History sync in particular cannot name our JID at all (it
// falls back to the chat JID, as the message path already does), so a single
// canonical empty slot is the only spelling all ingest paths can agree on.
// is_from_me carries the meaning.
func ReactionSenderKey(senderJID string, isFromMe bool) string {
	if isFromMe {
		return ""
	}
	return senderJID
}

// DeleteReaction removes a sender's reaction from a message. Pass the
// normalised sender (see ReactionSenderKey) — the empty string removes our own
// reaction. Removing a reaction that was never stored is not an error:
// WhatsApp re-delivers removals, and the desired end state (no row) holds.
func (s *Store) DeleteReaction(ctx context.Context, chatJID, targetID, senderJID string) error {
	if chatJID == "" || targetID == "" {
		return errors.New("cache: DeleteReaction: chatJID and targetID required")
	}
	_, err := s.db.ExecContext(ctx, `
DELETE FROM reactions
 WHERE chat_jid = ? AND target_id = ? AND sender_jid = ?
`, chatJID, targetID, senderJID)
	if err != nil {
		return fmt.Errorf("cache: delete reaction %s/%s by %s: %w", chatJID, targetID, senderJID, err)
	}
	return nil
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func unixSeconds(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.Unix()
}

// UpsertPresence records an observed presence update for jid, creating a
// bare contact row when none exists yet (presence can arrive for a JID the
// address book has never named). It is the persistence half of
// subscribe_presence: the tool opens the subscription, the ingestor's
// *events.Presence handler lands here.
//
// A zero lastSeen means "the contact hides their last-seen time"; it does not
// clobber a previously observed value. presence_updated_at is always bumped,
// so callers can tell a genuinely-offline contact from one never observed.
func (s *Store) UpsertPresence(ctx context.Context, jid string, online bool, lastSeen time.Time) error {
	if jid == "" {
		return errors.New("cache: UpsertPresence: JID required")
	}
	var lastSeenTS int64
	if !lastSeen.IsZero() {
		lastSeenTS = lastSeen.Unix()
	}
	now := time.Now().Unix()
	_, err := s.db.ExecContext(ctx, `
INSERT INTO contacts (jid, push_name, business_name, first_name, full_name, updated_at,
                      presence_online, presence_last_seen_ts, presence_updated_at)
VALUES (?, '', '', '', '', ?, ?, ?, ?)
ON CONFLICT(jid) DO UPDATE SET
    presence_online       = excluded.presence_online,
    presence_last_seen_ts = CASE WHEN excluded.presence_last_seen_ts != 0
                                THEN excluded.presence_last_seen_ts
                                ELSE contacts.presence_last_seen_ts END,
    presence_updated_at   = excluded.presence_updated_at
`,
		jid, now, boolToInt(online), lastSeenTS, now,
	)
	if err != nil {
		return fmt.Errorf("cache: upsert presence %s: %w", jid, err)
	}
	return nil
}

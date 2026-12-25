package mcptools

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/angel-manuel/whatsapp-mcp-docker/internal/cache"
	"github.com/angel-manuel/whatsapp-mcp-docker/internal/mcp"
)

const listChatsDefaultLimit = 20

var listChatsInputSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "query":                {"type": ["string","null"], "description": "The search argument (named 'query', NOT 'search'). Case-insensitive substring match on the chat's stored title (or JID). 1:1 chats usually have no title, so searching a person's name here WILL MISS their direct chat — use search_contacts then get_contact_chats instead. query is for named groups."},
    "limit":                {"type": "integer", "minimum": 1, "maximum": 200, "default": 20},
    "page":                 {"type": "integer", "minimum": 0, "default": 0, "description": "0-based page index."},
    "include_last_message": {"type": "boolean", "default": true},
    "sort_by":              {"type": "string", "enum": ["last_active","name"], "default": "last_active", "description": "Result ordering. Default 'last_active' => most-recently-active-first (newest cached message first); 'name' => A-Z by title (untitled chats last)."},
    "chat_type":            {"type": ["string","null"], "enum": ["direct","group","newsletter","community",null], "description": "Filter to a single chat type."}
  },
  "additionalProperties": false
}`)

var listChatsOutputSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "chats": {
      "type": "array",
      "items": ` + chatSchemaFragment + `
    }
  },
  "required": ["chats"]
}`)

type listChatsInput struct {
	Query              *string `json:"query"`
	Limit              int     `json:"limit"`
	Page               int     `json:"page"`
	IncludeLastMessage *bool   `json:"include_last_message"`
	SortBy             string  `json:"sort_by"`
	ChatType           *string `json:"chat_type"`
}

type listChatsOutput struct {
	Chats []ChatDTO `json:"chats"`
}

// Argument contract (normalized across the list_* family):
//   - Search arg is `query` (case-insensitive substring over chat title/JID).
//     There is NO `search` arg.
//   - Pagination is `limit` (1–200, default 20) + `page` (0-based).
//   - Sorting is `sort_by` ∈ {`last_active`,`name`}, default `last_active`.
//     `last_active` ⇒ most-recently-active-first; `name` ⇒ A→Z (untitled last).
//     This is the only list_* tool with a sort knob.
//   - `chat_type` filters to one type; `include_last_message` toggles the
//     last-message preview (default true).
//
// Intended tool description:
//
//	List WhatsApp chats cached locally. Supports substring search, pagination,
//	and optional inclusion of each chat's last message preview. NOTE: query
//	matches the chat's stored title only. 1:1 chats usually have no title, so
//	searching a person's name here WILL MISS their direct chat — use
//	search_contacts → get_contact_chats instead. query is for named groups.
//	Ordered most-recently-active-first unless sort_by=name.
//
// Intended tool description addendum (freshness contract, verbatim):
// "Served from local cache, which may lag live WhatsApp. An empty result can mean 'not yet synced,' not 'no message.' For a guaranteed-fresh read: cache_sync → poll cache_sync_status until finished → read."
func registerListChats(reg *mcp.Registry, store *cache.Store) error {
	return reg.Register(mcp.Tool{
		Name: "list_chats",
		Description: "List WhatsApp chats cached locally. Supports substring search, " +
			"pagination, and optional inclusion of each chat's last message preview. " +
			"NOTE: query matches the chat's stored title only. 1:1 chats usually have " +
			"no title, so searching a person's name here WILL MISS their direct chat — " +
			"use search_contacts → get_contact_chats instead. query is for named groups. " +
			"The search arg is `query` (not `search`). Ordered most-recently-active-first " +
			"unless sort_by=name (A→Z by title). " +
			"Served from local cache, which may lag live WhatsApp. An empty result can mean " +
			"'not yet synced,' not 'no message.' For a guaranteed-fresh read: cache_sync → " +
			"poll cache_sync_status until finished → read.",
		InputSchema:  listChatsInputSchema,
		OutputSchema: listChatsOutputSchema,
		Handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			var in listChatsInput
			if len(args) > 0 {
				if err := json.Unmarshal(args, &in); err != nil {
					return mcp.InvalidArgumentError(fmt.Sprintf("decode arguments: %v", err)), nil
				}
			}
			return handleListChats(ctx, store, in)
		},
	})
}

func handleListChats(ctx context.Context, store *cache.Store, in listChatsInput) (any, error) {
	limit, offset, perr := validatePagination(in.Limit, in.Page, listChatsDefaultLimit)
	if perr != nil {
		return mcp.InvalidArgumentError(perr.Message), nil
	}

	include := true
	if in.IncludeLastMessage != nil {
		include = *in.IncludeLastMessage
	}
	sortBy := strings.TrimSpace(in.SortBy)
	if sortBy == "" {
		sortBy = "last_active"
	}
	if sortBy != "last_active" && sortBy != "name" {
		return mcp.InvalidArgumentError(fmt.Sprintf("sort_by must be 'last_active' or 'name', got %q", sortBy)), nil
	}

	var (
		params   []any
		where    string
		whereKey = "WHERE"
	)
	addWhere := func(clause string, args ...any) {
		if whereKey == "WHERE" {
			where += whereKey + " " + clause
			whereKey = "AND"
		} else {
			where += " " + whereKey + " " + clause
		}
		params = append(params, args...)
	}
	if in.Query != nil && *in.Query != "" {
		like := "%" + *in.Query + "%"
		addWhere("(LOWER(c.name) LIKE LOWER(?) OR c.jid LIKE ?)", like, like)
	}
	if in.ChatType != nil && *in.ChatType != "" {
		switch *in.ChatType {
		case "direct", "group", "newsletter", "community":
			addWhere("c.chat_type = ?", *in.ChatType)
		default:
			return mcp.InvalidArgumentError(fmt.Sprintf("chat_type must be direct|group|newsletter|community, got %q", *in.ChatType)), nil
		}
	}

	orderBy := chatActivityTS + " DESC, c.jid ASC"
	if sortBy == "name" {
		orderBy = "CASE WHEN c.name = '' THEN 1 ELSE 0 END, c.name ASC, c.jid ASC"
	}

	query := fmt.Sprintf(`
SELECT c.jid, c.name, c.is_group, c.chat_type, `+lastMessageColumns+`
FROM chats c`+lastMessageJoin+`
%s
ORDER BY %s
LIMIT ? OFFSET ?`, where, orderBy)
	params = append(params, limit, offset)

	rows, err := store.DB().QueryContext(ctx, query, params...)
	if err != nil {
		return mcp.InternalError(fmt.Sprintf("list_chats: %v", err)), nil
	}
	defer rows.Close()

	out := listChatsOutput{Chats: []ChatDTO{}}
	for rows.Next() {
		var (
			jid, name, chatType, body, id, sender string
			isGroup                               int
			ts                                    int64
			isFromMe, hasMessage                  int
		)
		if err := rows.Scan(&jid, &name, &isGroup, &chatType, &ts, &body, &id, &sender, &isFromMe, &hasMessage); err != nil {
			return mcp.InternalError(fmt.Sprintf("list_chats scan: %v", err)), nil
		}
		out.Chats = append(out.Chats, buildChatDTO(jid, name, isGroup != 0, chatType, ts, include && hasMessage == 1, body, id, sender, isFromMe != 0))
	}
	if err := rows.Err(); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return mcp.InternalError(fmt.Sprintf("list_chats rows: %v", err)), nil
	}
	return out, nil
}

// lastMessageJoin attaches each chat's newest stored message as `m`: the
// highest ts, with the largest id breaking a same-second tie so the choice is
// stable. It deliberately does not match on chats.last_message_ts — that
// column can be ahead of every stored row (an event we don't surface as a
// message, a group's creation time), and an exact-ts join then finds nothing.
// The subquery is one probe of idx_messages_chat_ts per chat.
const lastMessageJoin = `
LEFT JOIN messages m
       ON m.chat_jid = c.jid
      AND m.id = (SELECT lm.id FROM messages lm
                  WHERE lm.chat_jid = c.jid
                  ORDER BY lm.ts DESC, lm.id DESC
                  LIMIT 1)`

// chatActivityTS is the time a chat was last active: its newest stored
// message, or chats.last_message_ts for a chat with no stored messages (a
// group joined but never synced, say). Every chat reader orders and reports
// last_message_time by it, so the time shown always matches the preview.
const chatActivityTS = `COALESCE(m.ts, c.last_message_ts)`

// lastMessageColumns is the column list that pairs with lastMessageJoin:
// activity time, preview body/id/sender/is_from_me, and whether a stored
// message was found. Scan order matches buildChatDTO's arguments.
const lastMessageColumns = chatActivityTS + `,
       COALESCE(m.body, ''), COALESCE(m.id, ''), COALESCE(m.sender_jid, ''),
       COALESCE(m.is_from_me, 0), CASE WHEN m.id IS NULL THEN 0 ELSE 1 END`

// buildChatDTO converts DB columns into the JSON envelope used by every
// chat-returning tool. includeLast controls whether the `last_*` fields
// are populated or surfaced as nulls.
func buildChatDTO(jid, name string, isGroup bool, chatType string, ts int64, includeLast bool, body, id, sender string, isFromMe bool) ChatDTO {
	dto := ChatDTO{
		JID:             jid,
		Name:            stringOrNil(name),
		IsGroup:         isGroup,
		ChatType:        chatType,
		LastMessageTime: tsISOOrNil(ts),
	}
	if includeLast {
		dto.LastMessage = stringOrNil(body)
		dto.LastMessageID = stringOrNil(id)
		dto.LastSender = stringOrNil(sender)
		dto.LastIsFromMe = isFromMe
	} else {
		dto.LastMessage = nil
		dto.LastMessageID = nil
		dto.LastSender = nil
		dto.LastIsFromMe = nil
	}
	return dto
}

// chatContactJoins joins the contacts + nicknames tables on the chat JID so a
// chat SELECT can resolve a direct (1:1) chat's contact display name in a
// single query (no N+1 lookups). It mirrors messageContactJoins but keys on the
// chat row (`c.jid`) instead of the message sender. For a direct chat the chat
// JID is the contact's identity; for groups the join simply misses.
const chatContactJoins = `
LEFT JOIN contacts ct  ON ct.jid = c.jid
LEFT JOIN nicknames nk ON nk.jid = c.jid`

// chatContactNameColumns is the trailing column list a chat SELECT appends so a
// scanned row can be turned into a cache.ContactRow and resolved via
// resolveSenderName. COALESCE'd to empty for chats with no contact/nickname row.
const chatContactNameColumns = `COALESCE(ct.push_name,''), COALESCE(ct.business_name,''),
       COALESCE(ct.first_name,''), COALESCE(ct.full_name,''), COALESCE(nk.nickname,'')`

// effectiveChatName decides the name surfaced for a chat. Groups, newsletters
// and any chat that already carries a stored title keep that title unchanged.
// Only an untitled direct (1:1) chat falls back to the contact's display name —
// WhatsApp never assigns 1:1 chats a title, but the sender's contact info is
// cached. resolveSenderName returns "" when no real contact field is known, so
// the result stays "" (→ JSON null) rather than echoing a bare phone number.
func effectiveChatName(storedName, chatType string, c cache.ContactRow) string {
	if storedName != "" || chatType != "direct" {
		return storedName
	}
	return resolveSenderName(c)
}

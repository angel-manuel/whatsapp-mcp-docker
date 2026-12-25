package mcptools_test

import (
	"context"
	"testing"
	"time"

	"github.com/angel-manuel/whatsapp-mcp-docker/internal/cache"
)

// Fixtures for the last-message preview. Each chat's last_message_ts is set
// the way a pre-fix cache could have left it: ahead of (or unrelated to) the
// newest stored message. The preview and ordering must follow the messages.
const (
	jidDave    = "444@s.whatsapp.net" // voice note is newest; column too recent
	jidErin    = "555@s.whatsapp.net" // column far ahead of an old message
	jidFrank   = "666@s.whatsapp.net" // two messages in the same second
	jidGina    = "888@g.us"           // no stored messages at all
	jidHankPN  = "3331@s.whatsapp.net"
	jidHankLID = "3331@lid" // linked to jidHankPN; no messages, column too recent
)

func at(h, m int) time.Time { return time.Date(2024, 6, 1, h, m, 0, 0, time.UTC) }

func seedStalePreviews(t *testing.T, store *cache.Store) {
	t.Helper()
	ctx := context.Background()

	for _, c := range []cache.Chat{
		{JID: jidDave, LastMessageTS: at(18, 0)},
		{JID: jidErin, LastMessageTS: at(20, 0)},
		{JID: jidFrank, LastMessageTS: at(14, 0)},
		{JID: jidGina, Name: "Gina's group", IsGroup: true, LastMessageTS: at(7, 0)},
		{JID: jidHankPN, LastMessageTS: at(15, 0)},
		{JID: jidHankLID, LastMessageTS: at(19, 0)},
	} {
		if err := store.UpsertChat(ctx, c); err != nil {
			t.Fatalf("seed chat %s: %v", c.JID, err)
		}
	}
	if err := store.UpsertJIDAlias(ctx, jidHankLID, jidHankPN); err != nil {
		t.Fatalf("seed hank alias: %v", err)
	}
	for _, m := range []cache.Message{
		{ID: "d-text", ChatJID: jidDave, SenderJID: jidDave, Timestamp: at(13, 0), Kind: cache.KindText, Body: "call me"},
		{ID: "d-voice", ChatJID: jidDave, SenderJID: jidDave, Timestamp: at(13, 30), Kind: cache.KindAudio,
			Media: &cache.Media{Mime: "audio/ogg; codecs=opus", Length: 4096}},
		{ID: "e-old", ChatJID: jidErin, SenderJID: jidErin, Timestamp: at(8, 0), Kind: cache.KindText, Body: "early bird"},
		{ID: "f-a", ChatJID: jidFrank, SenderJID: jidFrank, Timestamp: at(14, 0), Kind: cache.KindText, Body: "first"},
		{ID: "f-b", ChatJID: jidFrank, SenderJID: jidSelf, Timestamp: at(14, 0), Kind: cache.KindText, Body: "second", IsFromMe: true},
		{ID: "h-pn", ChatJID: jidHankPN, SenderJID: jidHankPN, Timestamp: at(15, 0), Kind: cache.KindText, Body: "hank phone"},
	} {
		if err := store.InsertMessage(ctx, m); err != nil {
			t.Fatalf("seed message %s: %v", m.ID, err)
		}
	}
}

func iso(ts time.Time) string { return ts.UTC().Format(time.RFC3339) }

func chatsByJID(t *testing.T, raw any) map[string]map[string]any {
	t.Helper()
	list, ok := raw.([]any)
	if !ok {
		t.Fatalf("chats not an array: %T", raw)
	}
	out := map[string]map[string]any{}
	for _, c := range list {
		cm := c.(map[string]any)
		jid := cm["jid"].(string)
		if _, dup := out[jid]; dup {
			t.Fatalf("chat %s appears twice", jid)
		}
		out[jid] = cm
	}
	return out
}

// wantPreview checks the last_* fields of one chat DTO. A nil body means the
// message has no text (last_message null) while the id is still set.
func wantPreview(t *testing.T, label string, chat map[string]any, id string, body any, sender string, ts time.Time) {
	t.Helper()
	if chat["last_message_id"] != id {
		t.Errorf("%s last_message_id = %v, want %s", label, chat["last_message_id"], id)
	}
	if chat["last_message"] != body {
		t.Errorf("%s last_message = %v, want %v", label, chat["last_message"], body)
	}
	if chat["last_sender"] != sender {
		t.Errorf("%s last_sender = %v, want %s", label, chat["last_sender"], sender)
	}
	if chat["last_message_time"] != iso(ts) {
		t.Errorf("%s last_message_time = %v, want %s", label, chat["last_message_time"], iso(ts))
	}
}

func TestListChats_PreviewFromNewestStoredMessage(t *testing.T) {
	t.Parallel()
	c := newServerAndClientWithExtras(t, func(s *cache.Store) { seedStalePreviews(t, s) })

	out := callTool(t, c, "list_chats", map[string]any{"limit": 50})
	byJID := chatsByJID(t, out["chats"])

	wantPreview(t, "dave", byJID[jidDave], "d-voice", nil, jidDave, at(13, 30))
	wantPreview(t, "erin", byJID[jidErin], "e-old", "early bird", jidErin, at(8, 0))
	// Same second: the larger id wins, every time.
	wantPreview(t, "frank", byJID[jidFrank], "f-b", "second", jidSelf, at(14, 0))
	wantPreview(t, "alice", byJID[jidAlice], "m-alice-2", "hey alice, any news on the refactor?", jidSelf, tsAlice2)

	gina, ok := byJID[jidGina]
	if !ok {
		t.Fatalf("chat with no stored messages is missing from list_chats")
	}
	if gina["last_message_id"] != nil || gina["last_message"] != nil {
		t.Errorf("gina preview = %v / %v, want null", gina["last_message_id"], gina["last_message"])
	}
	if gina["last_message_time"] != iso(at(7, 0)) {
		t.Errorf("gina last_message_time = %v, want the chat's own %s", gina["last_message_time"], iso(at(7, 0)))
	}

	// Ordering follows the newest stored message; only message-less chats
	// fall back to last_message_ts.
	want := []string{jidHankLID, jidHankPN, jidFrank, jidDave, jidAlice, jidGroup, jidBob, jidErin, jidGina}
	list := out["chats"].([]any)
	if len(list) != len(want) {
		t.Fatalf("len(chats) = %d, want %d", len(list), len(want))
	}
	for i, jid := range want {
		if got := list[i].(map[string]any)["jid"]; got != jid {
			t.Errorf("chats[%d] = %v, want %s", i, got, jid)
		}
	}
}

func TestListChats_IncludeLastMessageFalseKeepsActivityTime(t *testing.T) {
	t.Parallel()
	c := newServerAndClientWithExtras(t, func(s *cache.Store) { seedStalePreviews(t, s) })

	out := callTool(t, c, "list_chats", map[string]any{"limit": 50, "include_last_message": false})
	dave := chatsByJID(t, out["chats"])[jidDave]
	if dave["last_message_id"] != nil {
		t.Errorf("last_message_id = %v, want null with include_last_message=false", dave["last_message_id"])
	}
	if dave["last_message_time"] != iso(at(13, 30)) {
		t.Errorf("last_message_time = %v, want %s", dave["last_message_time"], iso(at(13, 30)))
	}
}

func TestListConversations_MergedPreviewIgnoresMessagelessIdentity(t *testing.T) {
	t.Parallel()
	c := newServerAndClientWithExtras(t, func(s *cache.Store) { seedStalePreviews(t, s) })

	out := callTool(t, c, "list_conversations", map[string]any{"limit": 50})
	byJID := conversationsByJID(t, out)

	// Hank's LID row has a newer last_message_ts but no stored message; the
	// merged conversation must still show the phone thread's message.
	hank, ok := byJID[jidHankPN]
	if !ok {
		t.Fatalf("Hank missing under %s; got %v", jidHankPN, out["conversations"])
	}
	if _, dup := byJID[jidHankLID]; dup {
		t.Fatalf("Hank's LID leaked as its own conversation")
	}
	wantPreview(t, "hank", hank, "h-pn", "hank phone", jidHankPN, at(15, 0))
	wantPreview(t, "dave", byJID[jidDave], "d-voice", nil, jidDave, at(13, 30))
	wantPreview(t, "frank", byJID[jidFrank], "f-b", "second", jidSelf, at(14, 0))
	if _, ok := byJID[jidGina]; !ok {
		t.Errorf("conversation with no stored messages is missing")
	}

	want := []string{jidHankPN, jidFrank, jidDave, jidAlice, jidGroup, jidBob, jidErin, jidGina}
	list := out["conversations"].([]any)
	if len(list) != len(want) {
		t.Fatalf("len(conversations) = %d, want %d", len(list), len(want))
	}
	for i, jid := range want {
		if got := list[i].(map[string]any)["jid"]; got != jid {
			t.Errorf("conversations[%d] = %v, want %s", i, got, jid)
		}
	}
}

func TestListConversations_MergedPreviewNewestAcrossBothIdentities(t *testing.T) {
	t.Parallel()
	c := newServerAndClientWithExtras(t, func(s *cache.Store) {
		seedCrossJIDContact(t, s)
		// Push the phone row's column past every stored message: the LID
		// thread still holds the newest message and must win.
		if err := s.UpsertChat(context.Background(), cache.Chat{JID: jidCarolPN, LastMessageTS: tsCarolLID2.Add(time.Hour)}); err != nil {
			t.Fatalf("bump carol: %v", err)
		}
	})

	out := callTool(t, c, "list_conversations", map[string]any{})
	carol := conversationsByJID(t, out)[jidCarolPN]
	wantPreview(t, "carol", carol, "c-lid-2", "got it (lid)", jidSelf, tsCarolLID2)
}

func TestSingleChatTools_PreviewFromNewestStoredMessage(t *testing.T) {
	t.Parallel()
	c := newServerAndClientWithExtras(t, func(s *cache.Store) { seedStalePreviews(t, s) })

	got := callTool(t, c, "get_chat", map[string]any{"chat_jid": jidDave})
	wantPreview(t, "get_chat", got, "d-voice", nil, jidDave, at(13, 30))

	got = callTool(t, c, "get_direct_chat_by_contact", map[string]any{"contact_jid": jidErin})
	wantPreview(t, "get_direct_chat_by_contact", got, "e-old", "early bird", jidErin, at(8, 0))

	got = callTool(t, c, "get_direct_chat_by_contact", map[string]any{"contact_jid": "555"})
	wantPreview(t, "get_direct_chat_by_contact (substring)", got, "e-old", "early bird", jidErin, at(8, 0))

	got = callTool(t, c, "get_contact_chats", map[string]any{"contact_jid": jidFrank})
	chats := chatsByJID(t, got["chats"])
	if len(chats) != 1 {
		t.Fatalf("get_contact_chats returned %d chats, want 1", len(chats))
	}
	wantPreview(t, "get_contact_chats", chats[jidFrank], "f-b", "second", jidSelf, at(14, 0))
}

func TestListConversations_MergedKeepsNameOfMessagelessMember(t *testing.T) {
	t.Parallel()
	const (
		pn  = "4441@s.whatsapp.net"
		lid = "4441@lid"
	)
	for _, tc := range []struct {
		name  string
		lidTS time.Time
	}{
		{"same second", at(16, 0)},
		{"named member newer", at(17, 0)},
		{"named member older", at(15, 0)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := newServerAndClientWithExtras(t, func(s *cache.Store) {
				ctx := context.Background()
				// Only the LID side carries a title, and it has no messages;
				// no contact row exists to fill the name in either.
				for _, ch := range []cache.Chat{
					{JID: pn, LastMessageTS: at(16, 0)},
					{JID: lid, Name: "Ivy", LastMessageTS: tc.lidTS},
				} {
					if err := s.UpsertChat(ctx, ch); err != nil {
						t.Fatalf("seed chat: %v", err)
					}
				}
				if err := s.UpsertJIDAlias(ctx, lid, pn); err != nil {
					t.Fatalf("seed alias: %v", err)
				}
				if err := s.InsertMessage(ctx, cache.Message{ID: "i-1", ChatJID: pn, SenderJID: pn,
					Timestamp: at(16, 0), Kind: cache.KindText, Body: "hi"}); err != nil {
					t.Fatalf("seed message: %v", err)
				}
			})
			ivy := conversationsByJID(t, callTool(t, c, "list_conversations", map[string]any{"limit": 50}))[pn]
			if ivy["name"] != "Ivy" {
				t.Errorf("name = %v, want Ivy", ivy["name"])
			}
			wantPreview(t, "ivy", ivy, "i-1", "hi", pn, at(16, 0))
		})
	}
}

func TestListMessages_SameSecondOrderMatchesPreview(t *testing.T) {
	t.Parallel()
	c := newServerAndClientWithExtras(t, func(s *cache.Store) { seedStalePreviews(t, s) })

	out := callTool(t, c, "list_messages", map[string]any{"chat_jid": jidFrank})
	msgs, ok := out["messages"].([]any)
	if !ok || len(msgs) != 2 {
		t.Fatalf("messages = %v, want 2", out["messages"])
	}
	preview := callTool(t, c, "get_chat", map[string]any{"chat_jid": jidFrank})
	if first := msgs[0].(map[string]any)["id"]; first != preview["last_message_id"] {
		t.Errorf("list_messages first id = %v, preview id = %v", first, preview["last_message_id"])
	}
}

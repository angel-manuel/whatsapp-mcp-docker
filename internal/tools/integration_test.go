package tools_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/angel-manuel/whatsapp-mcp-docker/internal/cache/cachetest"

	mcpclient "github.com/mark3labs/mcp-go/client"
	mcpclienttransport "github.com/mark3labs/mcp-go/client/transport"
	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/appstate"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"

	"github.com/angel-manuel/whatsapp-mcp-docker/internal/cache"
	"github.com/angel-manuel/whatsapp-mcp-docker/internal/mcp"
	"github.com/angel-manuel/whatsapp-mcp-docker/internal/media"
	"github.com/angel-manuel/whatsapp-mcp-docker/internal/tools"
	"github.com/angel-manuel/whatsapp-mcp-docker/internal/wa"
)

// mockWA is a lightweight stand-in for *wa.Client. Tests wire up only
// the behaviours they care about; the rest falls through to defaults.
type mockWA struct {
	groupInfo     map[string]*types.GroupInfo
	groupInfoErr  map[string]error
	userInfo      map[types.JID]types.UserInfo
	userInfoErr   error
	isOnWhatsApp  []types.IsOnWhatsAppResponse
	isOnErr       error
	profileURL    string
	profileErr    error
	groupInfoCall int
	userInfoCall  int
	picCall       int

	ownJID     types.JID
	sendResp   whatsmeow.SendResponse
	sendErr    error
	sendCalls  int
	lastSendTo types.JID
	lastSendMs *waE2E.Message

	// Poll surface. buildPollVoteErr lets a test drive the "this device never
	// held the poll's secret" path without a real crypto store; secrets
	// records what StoreMessageSecret was asked to persist.
	buildPollErr     error
	buildPollVoteErr error
	lastPollInfo     *types.MessageInfo
	lastPollOptions  []string
	secrets          []storedSecret
	storeSecretErr   error
	// Reaction surface. buildReactionNil simulates the pre-pair case where
	// whatsmeow has no client yet; the lastReaction* fields capture the
	// arguments so tests can assert the target's author was resolved.
	buildReactionNil   bool
	buildReactionCalls int
	lastReactionChat   types.JID
	lastReactionSender types.JID
	lastReactionTarget types.MessageID
	lastReactionEmoji  string

	// Sync surface used by cache_sync; defaults to logged-in + empty
	// authoritative results so existing tests keep compiling.
	loggedIn              bool
	joinedGroups          []*types.GroupInfo
	joinedGroupsErr       error
	subscribedNewsletters []*types.NewsletterMetadata
	subscribedNLErr       error
	fetchAppStateErr      error
	appStateCalls         int
	appStateHook          func(name appstate.WAPatchName) // optional, fires per call
	storedContacts        map[types.JID]types.ContactInfo // whatsmeow's contact store

	// Account-mutation surface (set_status_message, the presence tools, the
	// disappearing timers, mark_read). Each call records what was forwarded
	// so tests can assert the translation from tool arguments to whatsmeow
	// types, and each has an err field for the failure paths.
	statusMsg      string
	statusMsgCalls int
	statusMsgErr   error

	presence      types.Presence
	presenceCalls int
	presenceErr   error

	chatPresenceJID   types.JID
	chatPresenceState types.ChatPresence
	chatPresenceMedia types.ChatPresenceMedia
	chatPresenceCalls int
	chatPresenceErr   error

	subscribedJID  types.JID
	subscribeCalls int
	subscribeErr   error

	timerChat  types.JID
	timer      time.Duration
	timerCalls int
	timerErr   error

	defaultTimer      time.Duration
	defaultTimerCalls int
	defaultTimerErr   error

	markReadIDs    []types.MessageID
	markReadChat   types.JID
	markReadSender types.JID
	markReadTS     time.Time
	markReadCalls  int
	markReadErr    error
}

func (m *mockWA) GroupInfo(_ context.Context, jid types.JID) (*types.GroupInfo, error) {
	m.groupInfoCall++
	if m.groupInfoErr != nil {
		if err, ok := m.groupInfoErr[jid.String()]; ok {
			return nil, err
		}
	}
	if info, ok := m.groupInfo[jid.String()]; ok {
		return info, nil
	}
	return nil, whatsmeow.ErrGroupNotFound
}

func (m *mockWA) UserInfo(_ context.Context, jids []types.JID) (map[types.JID]types.UserInfo, error) {
	m.userInfoCall++
	if m.userInfoErr != nil {
		return nil, m.userInfoErr
	}
	out := map[types.JID]types.UserInfo{}
	for _, j := range jids {
		if v, ok := m.userInfo[j]; ok {
			out[j] = v
		}
	}
	return out, nil
}

func (m *mockWA) IsOnWhatsApp(_ context.Context, _ []string) ([]types.IsOnWhatsAppResponse, error) {
	if m.isOnErr != nil {
		return nil, m.isOnErr
	}
	return m.isOnWhatsApp, nil
}

func (m *mockWA) ProfilePictureURL(_ context.Context, _ types.JID) (string, error) {
	m.picCall++
	if m.profileErr != nil {
		return "", m.profileErr
	}
	return m.profileURL, nil
}

func (m *mockWA) SendMessage(_ context.Context, to types.JID, msg *waE2E.Message) (whatsmeow.SendResponse, error) {
	m.sendCalls++
	m.lastSendTo = to
	m.lastSendMs = msg
	if m.sendErr != nil {
		return whatsmeow.SendResponse{}, m.sendErr
	}
	return m.sendResp, nil
}

// BuildReaction mirrors whatsmeow's own BuildReaction/BuildMessageKey
// semantics closely enough to assert on: an empty (or own) sender means
// FromMe, and a group chat additionally carries the participant.
func (m *mockWA) BuildReaction(chat, sender types.JID, id types.MessageID, emoji string) *waE2E.Message {
	m.buildReactionCalls++
	m.lastReactionChat = chat
	m.lastReactionSender = sender
	m.lastReactionTarget = id
	m.lastReactionEmoji = emoji
	if m.buildReactionNil {
		return nil
	}
	key := &waCommon.MessageKey{
		FromMe:    proto.Bool(true),
		ID:        proto.String(string(id)),
		RemoteJID: proto.String(chat.String()),
	}
	if !sender.IsEmpty() && sender.User != m.ownJID.User {
		key.FromMe = proto.Bool(false)
		if chat.Server == types.GroupServer {
			key.Participant = proto.String(sender.ToNonAD().String())
		}
	}
	return &waE2E.Message{ReactionMessage: &waE2E.ReactionMessage{
		Key:  key,
		Text: proto.String(emoji),
	}}
}

func (m *mockWA) OwnJID() types.JID { return m.ownJID }

// storedSecret is one StoreMessageSecret call, kept so tests can assert that
// send_poll persisted the secret its own votes will later be decrypted with.
type storedSecret struct {
	chat   types.JID
	sender types.JID
	id     types.MessageID
	secret []byte
}

// BuildPollCreation mirrors whatsmeow's own builder closely enough for the
// tool to be exercised end to end: the generated message secret matters,
// because send_poll must hand it to StoreMessageSecret.
func (m *mockWA) BuildPollCreation(name string, options []string, selectableCount int) (*waE2E.Message, error) {
	if m.buildPollErr != nil {
		return nil, m.buildPollErr
	}
	opts := make([]*waE2E.PollCreationMessage_Option, len(options))
	for i, o := range options {
		opts[i] = &waE2E.PollCreationMessage_Option{OptionName: proto.String(o)}
	}
	return &waE2E.Message{
		PollCreationMessage: &waE2E.PollCreationMessage{
			Name:                   proto.String(name),
			Options:                opts,
			SelectableOptionsCount: proto.Uint32(uint32(selectableCount)), //nolint:gosec // bounded by the tool's schema
		},
		MessageContextInfo: &waE2E.MessageContextInfo{MessageSecret: []byte("test-poll-secret")},
	}, nil
}

func (m *mockWA) BuildPollVote(_ context.Context, pollInfo *types.MessageInfo, optionNames []string) (*waE2E.Message, error) {
	m.lastPollInfo = pollInfo
	m.lastPollOptions = optionNames
	if m.buildPollVoteErr != nil {
		return nil, m.buildPollVoteErr
	}
	return &waE2E.Message{PollUpdateMessage: &waE2E.PollUpdateMessage{
		PollCreationMessageKey: &waCommon.MessageKey{ID: proto.String(pollInfo.ID)},
	}}, nil
}

func (m *mockWA) StoreMessageSecret(_ context.Context, chat, sender types.JID, id types.MessageID, secret []byte) error {
	if m.storeSecretErr != nil {
		return m.storeSecretErr
	}
	m.secrets = append(m.secrets, storedSecret{chat: chat, sender: sender, id: id, secret: secret})
	return nil
}

func (m *mockWA) SetStatusMessage(_ context.Context, msg string) error {
	m.statusMsgCalls++
	m.statusMsg = msg
	return m.statusMsgErr
}

func (m *mockWA) SendPresence(_ context.Context, state types.Presence) error {
	m.presenceCalls++
	m.presence = state
	return m.presenceErr
}

func (m *mockWA) SendChatPresence(_ context.Context, jid types.JID, state types.ChatPresence, media types.ChatPresenceMedia) error {
	m.chatPresenceCalls++
	m.chatPresenceJID = jid
	m.chatPresenceState = state
	m.chatPresenceMedia = media
	return m.chatPresenceErr
}

func (m *mockWA) SubscribePresence(_ context.Context, jid types.JID) error {
	m.subscribeCalls++
	m.subscribedJID = jid
	return m.subscribeErr
}

func (m *mockWA) SetDisappearingTimer(_ context.Context, chat types.JID, timer time.Duration) error {
	m.timerCalls++
	m.timerChat = chat
	m.timer = timer
	return m.timerErr
}

func (m *mockWA) SetDefaultDisappearingTimer(_ context.Context, timer time.Duration) error {
	m.defaultTimerCalls++
	m.defaultTimer = timer
	return m.defaultTimerErr
}

func (m *mockWA) MarkRead(_ context.Context, ids []types.MessageID, ts time.Time, chat, sender types.JID) error {
	m.markReadCalls++
	m.markReadIDs = ids
	m.markReadTS = ts
	m.markReadChat = chat
	m.markReadSender = sender
	return m.markReadErr
}

// Whatsmeow returns nil: no test in this file downloads media, and
// download_media resolves its downloader through Deps.Downloader instead.
func (m *mockWA) Whatsmeow() *whatsmeow.Client { return nil }

// Pairing surface — these tests focus on cache/messaging tools and never
// drive pairing; the methods return inert defaults so the mock still
// satisfies tools.WAClient. The pairing-specific tests live in
// pairing_test.go and use a dedicated fake.
func (m *mockWA) StartPairing(context.Context, string) (<-chan wa.PairEvent, error) {
	return nil, wa.ErrAlreadyPaired
}
func (m *mockWA) PairPhone(context.Context, string) (string, error) {
	return "", wa.ErrNotPairing
}
func (m *mockWA) PairLatest() (wa.PairEvent, bool) { return wa.PairEvent{}, false }
func (m *mockWA) PairWaitNext(context.Context) (wa.PairEvent, bool, error) {
	return wa.PairEvent{}, false, nil
}
func (m *mockWA) Status() wa.Status { return wa.Status{} }

// Sync surface — default behaviour is "logged in, no groups, no newsletters,
// FetchAppState succeeds without firing events". Tests opt in by setting
// the mockWA fields above. Loggedin defaults to true unless the test
// explicitly sets false (zero value would make every cache_sync test fail
// the IsLoggedIn pre-flight).
func (m *mockWA) IsLoggedIn() bool { return m.loggedIn }

func (m *mockWA) GetJoinedGroups(context.Context) ([]*types.GroupInfo, error) {
	if m.joinedGroupsErr != nil {
		return nil, m.joinedGroupsErr
	}
	return m.joinedGroups, nil
}

func (m *mockWA) GetSubscribedNewsletters(context.Context) ([]*types.NewsletterMetadata, error) {
	if m.subscribedNLErr != nil {
		return nil, m.subscribedNLErr
	}
	return m.subscribedNewsletters, nil
}

func (m *mockWA) FetchAppState(_ context.Context, name appstate.WAPatchName, _, _ bool) error {
	m.appStateCalls++
	if m.appStateHook != nil {
		m.appStateHook(name)
	}
	return m.fetchAppStateErr
}

func (m *mockWA) GetAllContacts(context.Context) (map[types.JID]types.ContactInfo, error) {
	return m.storedContacts, nil
}

// Confirm the mock satisfies the tools.WAClient interface at compile time.
var _ tools.WAClient = (*mockWA)(nil)

// testHarness bundles the wired stdio client + its shutdown hook.
type testHarness struct {
	client   *mcpclient.Client
	cancel   func()
	mock     *mockWA
	store    *cache.Store
	ingestor *cache.Ingestor
	sync     *cache.SyncOrchestrator
	media    *media.Store
}

// newHarness constructs an mcp.Server with the tools package registered,
// a fresh in-memory cache store, and a mock wa client. It wires a stdio
// client at the other end so tests can drive the real MCP protocol.
func newHarness(t *testing.T, paired bool, seed func(*cache.Store), mock *mockWA) *testHarness {
	t.Helper()
	return newHarnessWithDeps(t, paired, seed, mock, nil)
}

// newHarnessWithDeps is newHarness plus a hook to adjust the tools.Deps
// before registration — used by the download_media tests to inject a fake
// MediaDownloader in place of a live whatsmeow media connection.
func newHarnessWithDeps(t *testing.T, paired bool, seed func(*cache.Store), mock *mockWA, tweak func(*tools.Deps)) *testHarness {
	t.Helper()

	ctx, cancel := context.WithCancel(context.Background())

	// Each harness opens its own cache DB in a per-test temp dir. The
	// in-memory DSN uses cache=shared which would collide across parallel
	// tests.
	store := cachetest.Open(t)
	if seed != nil {
		seed(store)
	}

	pairing := mcp.AlwaysPaired
	if !paired {
		pairing = mcp.NeverPaired
	}
	srv, err := mcp.New(mcp.Config{
		Transport: mcp.TransportStdio,
		Name:      "whatsapp-mcp-tools-test",
		Version:   "test",
	}, slog.New(slog.NewTextHandler(io.Discard, nil)), nil, pairing)
	if err != nil {
		cancel()
		t.Fatalf("mcp.New: %v", err)
	}
	if mock == nil {
		mock = &mockWA{}
	}
	// Default the live-session flag from the paired arg so tests that
	// build a paired harness see IsLoggedIn() == true without each test
	// having to remember to flip it. Tests can override via the mock arg.
	if !mock.loggedIn {
		mock.loggedIn = paired
	}
	ingestor := cache.NewIngestor(store, nil)
	syncOrch := cache.NewSyncOrchestrator(store, ingestor, nil)
	mediaStore, err := media.Open(filepath.Join(t.TempDir(), "media"), media.Options{
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		cancel()
		t.Fatalf("media.Open: %v", err)
	}
	deps := tools.Deps{Cache: store, WA: mock, Ingestor: ingestor, Sync: syncOrch, Media: mediaStore}
	if tweak != nil {
		tweak(&deps)
	}
	if err := tools.Register(srv.Registry(), deps); err != nil {
		cancel()
		t.Fatalf("tools.Register: %v", err)
	}

	cliToSrvR, cliToSrvW := io.Pipe()
	srvToCliR, srvToCliW := io.Pipe()

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_ = srv.ListenStdio(ctx, cliToSrvR, srvToCliW)
	}()

	tr := mcpclienttransport.NewIO(srvToCliR, writeCloser{cliToSrvW}, readCloser{io.NopCloser(strings.NewReader(""))})
	client := mcpclient.NewClient(tr)

	startCtx, startCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer startCancel()
	if err := client.Start(startCtx); err != nil {
		cancel()
		t.Fatalf("client.Start: %v", err)
	}

	initReq := mcpgo.InitializeRequest{}
	initReq.Params.ProtocolVersion = mcpgo.LATEST_PROTOCOL_VERSION
	initReq.Params.ClientInfo = mcpgo.Implementation{Name: "test-client", Version: "0"}
	if _, err := client.Initialize(startCtx, initReq); err != nil {
		cancel()
		t.Fatalf("client.Initialize: %v", err)
	}

	t.Cleanup(func() {
		_ = client.Close()
		cancel()
		_ = cliToSrvR.Close()
		_ = cliToSrvW.Close()
		_ = srvToCliR.Close()
		_ = srvToCliW.Close()
		wg.Wait()
		_ = store.Close()
	})

	return &testHarness{client: client, cancel: cancel, mock: mock, store: store, ingestor: ingestor, sync: syncOrch, media: mediaStore}
}

func callTool(t *testing.T, h *testHarness, name string, args map[string]any) *mcpgo.CallToolResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req := mcpgo.CallToolRequest{}
	req.Params.Name = name
	req.Params.Arguments = args
	res, err := h.client.CallTool(ctx, req)
	if err != nil {
		t.Fatalf("CallTool %s: %v", name, err)
	}
	return res
}

func structured(t *testing.T, res *mcpgo.CallToolResult) map[string]any {
	t.Helper()
	payload, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatalf("marshal structured: %v", err)
	}
	out := map[string]any{}
	if err := json.Unmarshal(payload, &out); err != nil {
		t.Fatalf("unmarshal structured: %v", err)
	}
	return out
}

func expectError(t *testing.T, res *mcpgo.CallToolResult, wantCode mcp.ErrorCode) map[string]any {
	t.Helper()
	if !res.IsError {
		t.Fatalf("expected IsError=true, got result=%+v", res)
	}
	s := structured(t, res)
	if got, _ := s["code"].(string); got != string(wantCode) {
		t.Errorf("code=%q, want %q (message=%q)", got, wantCode, s["message"])
	}
	return s
}

// seedContacts mirrors the cache-package reader test fixture so the
// integration tests have realistic data to exercise.
func seedContacts(s *cache.Store) {
	ctx := context.Background()
	_ = s.UpsertContact(ctx, cache.Contact{
		JID: "111@s.whatsapp.net", PushName: "Alice Lastname",
		FullName: "Alice Anderson", FirstName: "Alice",
	})
	_ = s.UpsertContact(ctx, cache.Contact{
		JID: "222@s.whatsapp.net", FullName: "Bob Builder",
		BusinessName: "Bob's Hardware",
	})
	_ = s.UpsertContact(ctx, cache.Contact{
		JID: "333@s.whatsapp.net", PushName: "Carol", FirstName: "Carol",
	})
	_ = s.UpsertNickname(ctx, cache.Nickname{JID: "111@s.whatsapp.net", Nickname: "Ali"})
}

func TestSearchContacts_ReturnsContactsFromCache(t *testing.T) {
	t.Parallel()
	h := newHarness(t, true, seedContacts, nil)

	res := callTool(t, h, "search_contacts", map[string]any{"query": "alice"})
	if res.IsError {
		t.Fatalf("tool error: %+v", res)
	}
	s := structured(t, res)
	list, _ := s["contacts"].([]any)
	if len(list) != 1 {
		t.Fatalf("contacts count = %d, want 1 (got=%+v)", len(list), list)
	}
	first, _ := list[0].(map[string]any)
	if got := first["jid"]; got != "111@s.whatsapp.net" {
		t.Errorf("jid=%v, want 111@s.whatsapp.net", got)
	}
	if got := first["nickname"]; got != "Ali" {
		t.Errorf("nickname=%v, want Ali", got)
	}
	if got := first["name"]; got != "Ali" {
		t.Errorf("name=%v, want Ali (nickname should shadow the cascade)", got)
	}
	if got := first["phone_number"]; got != "111" {
		t.Errorf("phone_number=%v, want 111", got)
	}
}

func TestSearchContacts_RejectsEmptyQuery(t *testing.T) {
	t.Parallel()
	h := newHarness(t, true, seedContacts, nil)

	res := callTool(t, h, "search_contacts", map[string]any{"query": "   "})
	expectError(t, res, mcp.ErrInvalidArgument)
}

func TestListAllContacts_ReturnsAllNonGroups(t *testing.T) {
	t.Parallel()
	h := newHarness(t, true, seedContacts, nil)

	res := callTool(t, h, "list_all_contacts", nil)
	if res.IsError {
		t.Fatalf("tool error: %+v", res)
	}
	s := structured(t, res)
	contacts, _ := s["contacts"].([]any)
	if len(contacts) != 3 {
		t.Fatalf("len=%d, want 3 (got=%+v)", len(contacts), contacts)
	}
}

func TestGetContactDetails_MergesCacheAndUSync(t *testing.T) {
	t.Parallel()
	targetJID := types.NewJID("111", types.DefaultUserServer)
	mock := &mockWA{
		userInfo: map[types.JID]types.UserInfo{
			targetJID: {Status: "Available"},
		},
		profileURL: "https://cdn/example.jpg",
	}
	h := newHarness(t, true, seedContacts, mock)

	res := callTool(t, h, "get_contact_details", map[string]any{"jid": "111@s.whatsapp.net"})
	if res.IsError {
		t.Fatalf("tool error: %+v", res)
	}
	s := structured(t, res)
	if got := s["jid"]; got != "111@s.whatsapp.net" {
		t.Errorf("jid=%v", got)
	}
	if got := s["full_name"]; got != "Alice Anderson" {
		t.Errorf("full_name=%v, want Alice Anderson", got)
	}
	if got := s["nickname"]; got != "Ali" {
		t.Errorf("nickname=%v, want Ali", got)
	}
	if got := s["phone"]; got != "111" {
		t.Errorf("phone=%v, want 111", got)
	}
	if got := s["status"]; got != "Available" {
		t.Errorf("status=%v, want Available", got)
	}
	if got := s["profile_picture_url"]; got != "https://cdn/example.jpg" {
		t.Errorf("profile_picture_url=%v", got)
	}
	if got, _ := s["is_on_whatsapp"].(bool); !got {
		t.Errorf("is_on_whatsapp=%v, want true", got)
	}
}

func TestGetContactDetails_USyncFallbackForUnknownJID(t *testing.T) {
	t.Parallel()
	target := types.NewJID("555", types.DefaultUserServer)
	mock := &mockWA{
		userInfo: map[types.JID]types.UserInfo{
			target: {Status: "hello"},
		},
	}
	h := newHarness(t, true, nil, mock)

	res := callTool(t, h, "get_contact_details", map[string]any{"jid": target.String()})
	if res.IsError {
		t.Fatalf("tool error: %+v", res)
	}
	s := structured(t, res)
	if s["status"] != "hello" {
		t.Errorf("status=%v, want hello", s["status"])
	}
	if got, _ := s["is_on_whatsapp"].(bool); !got {
		t.Errorf("is_on_whatsapp=%v, want true", got)
	}
}

func TestGetContactDetails_NotFoundWhenMissingEverywhere(t *testing.T) {
	t.Parallel()
	// UserInfo returns empty map → USync had no row. Also no IsOnWhatsApp hit.
	h := newHarness(t, true, nil, &mockWA{})

	res := callTool(t, h, "get_contact_details", map[string]any{"jid": "nosuch@s.whatsapp.net"})
	expectError(t, res, mcp.ErrNotFound)
}

func TestGetContactDetails_RejectsInvalidJID(t *testing.T) {
	t.Parallel()
	h := newHarness(t, true, seedContacts, nil)

	res := callTool(t, h, "get_contact_details", map[string]any{"jid": ""})
	expectError(t, res, mcp.ErrInvalidArgument)

	// JID with no user part is also invalid.
	res = callTool(t, h, "get_contact_details", map[string]any{"jid": "@s.whatsapp.net"})
	expectError(t, res, mcp.ErrInvalidArgument)
}

func TestGetGroupInfo_ReturnsWhatsmeowShape(t *testing.T) {
	t.Parallel()
	groupJID := types.NewJID("chatid", types.GroupServer)
	ownerJID := types.NewJID("111", types.DefaultUserServer)
	created := time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)
	info := &types.GroupInfo{
		JID:           groupJID,
		OwnerJID:      ownerJID,
		GroupName:     types.GroupName{Name: "Weekend Plans"},
		GroupTopic:    types.GroupTopic{Topic: "planning"},
		GroupLocked:   types.GroupLocked{IsLocked: true},
		GroupCreated:  created,
		GroupAnnounce: types.GroupAnnounce{IsAnnounce: true},
		Participants: []types.GroupParticipant{
			{JID: ownerJID, IsAdmin: true, IsSuperAdmin: true},
			{JID: types.NewJID("222", types.DefaultUserServer)},
		},
	}
	mock := &mockWA{
		groupInfo: map[string]*types.GroupInfo{groupJID.String(): info},
	}
	h := newHarness(t, true, nil, mock)

	res := callTool(t, h, "get_group_info", map[string]any{"group_jid": groupJID.String()})
	if res.IsError {
		t.Fatalf("tool error: %+v", res)
	}
	s := structured(t, res)

	if s["jid"] != groupJID.String() {
		t.Errorf("jid=%v, want %s", s["jid"], groupJID.String())
	}
	if s["name"] != "Weekend Plans" {
		t.Errorf("name=%v", s["name"])
	}
	if s["topic"] != "planning" {
		t.Errorf("topic=%v", s["topic"])
	}
	if got, _ := s["created_ts"].(float64); int64(got) != created.Unix() {
		t.Errorf("created_ts=%v, want %d", got, created.Unix())
	}
	if s["owner_jid"] != ownerJID.String() {
		t.Errorf("owner_jid=%v", s["owner_jid"])
	}
	if got, _ := s["is_announcement"].(bool); !got {
		t.Errorf("is_announcement=%v, want true", got)
	}
	if got, _ := s["is_locked"].(bool); !got {
		t.Errorf("is_locked=%v, want true", got)
	}
	parts, _ := s["participants"].([]any)
	if len(parts) != 2 {
		t.Fatalf("participants len=%d, want 2", len(parts))
	}
	p0, _ := parts[0].(map[string]any)
	if p0["jid"] != ownerJID.String() {
		t.Errorf("participants[0].jid=%v", p0["jid"])
	}
	if got, _ := p0["is_admin"].(bool); !got {
		t.Errorf("participants[0].is_admin=%v, want true", got)
	}
	if got, _ := p0["is_super_admin"].(bool); !got {
		t.Errorf("participants[0].is_super_admin=%v, want true", got)
	}
	p1, _ := parts[1].(map[string]any)
	if got, _ := p1["is_admin"].(bool); got {
		t.Errorf("participants[1].is_admin=%v, want false", got)
	}
}

func TestGetGroupInfo_NotFound(t *testing.T) {
	t.Parallel()
	mock := &mockWA{} // empty map → GroupInfo returns ErrGroupNotFound
	h := newHarness(t, true, nil, mock)

	res := callTool(t, h, "get_group_info", map[string]any{"group_jid": "nobody@g.us"})
	expectError(t, res, mcp.ErrNotFound)
}

func TestGetGroupInfo_IQNotFoundMapsToNotFound(t *testing.T) {
	t.Parallel()
	groupJID := types.NewJID("chatid", types.GroupServer)
	mock := &mockWA{
		groupInfoErr: map[string]error{
			groupJID.String(): whatsmeow.ErrIQNotFound,
		},
	}
	h := newHarness(t, true, nil, mock)

	res := callTool(t, h, "get_group_info", map[string]any{"group_jid": groupJID.String()})
	expectError(t, res, mcp.ErrNotFound)
}

func TestGetGroupInfo_RejectsNonGroupJID(t *testing.T) {
	t.Parallel()
	h := newHarness(t, true, nil, nil)

	res := callTool(t, h, "get_group_info", map[string]any{"group_jid": "111@s.whatsapp.net"})
	expectError(t, res, mcp.ErrInvalidArgument)
}

func TestGetGroupInfo_NotLoggedInShortCircuitsToNotConnected(t *testing.T) {
	t.Parallel()
	groupJID := types.NewJID("chatid", types.GroupServer)
	mock := &mockWA{
		groupInfoErr: map[string]error{
			groupJID.String(): wa.ErrNotLoggedIn,
		},
	}
	h := newHarness(t, true, nil, mock)

	res := callTool(t, h, "get_group_info", map[string]any{"group_jid": groupJID.String()})
	expectError(t, res, mcp.ErrNotConnected)
}

func TestTools_NotPairedShortCircuits(t *testing.T) {
	t.Parallel()
	h := newHarness(t, false, seedContacts, &mockWA{})

	for _, name := range []string{"search_contacts", "list_all_contacts", "get_contact_details", "resolve_jid", "get_group_info", "send_message", "send_reaction", "cache_sync"} {
		t.Run(name, func(t *testing.T) {
			var args map[string]any
			switch name {
			case "search_contacts":
				args = map[string]any{"query": "x"}
			case "get_contact_details", "resolve_jid":
				args = map[string]any{"jid": "111@s.whatsapp.net"}
			case "get_group_info":
				args = map[string]any{"group_jid": "xxx@g.us"}
			case "send_message":
				args = map[string]any{"recipient": "447700123456", "text": "hi"}
			case "send_reaction":
				args = map[string]any{"chat_jid": "447700123456", "message_id": "m1", "emoji": "👍"}
			}
			res := callTool(t, h, name, args)
			if !res.IsError {
				t.Fatalf("expected not_paired short-circuit, got %+v", res)
			}
			s := structured(t, res)
			if s["code"] != string(mcp.ErrNotPaired) {
				t.Errorf("code=%v, want %q", s["code"], mcp.ErrNotPaired)
			}
		})
	}
}

// --- send_message integration tests ---

func TestSendMessage_Success_PersistsOutgoingRow(t *testing.T) {
	t.Parallel()
	own := types.NewJID("15551234567", types.DefaultUserServer)
	sentAt := time.Unix(1_700_100_000, 0).UTC()
	mock := &mockWA{
		ownJID:   own,
		sendResp: whatsmeow.SendResponse{ID: "3EB01ABCDEF", Timestamp: sentAt},
	}
	h := newHarness(t, true, nil, mock)

	res := callTool(t, h, "send_message", map[string]any{
		"recipient": "447700123456",
		"text":      "hello",
	})
	if res.IsError {
		t.Fatalf("tool error: %+v", res)
	}
	s := structured(t, res)
	wantChat := "447700123456@s.whatsapp.net"
	if s["message_id"] != "3EB01ABCDEF" {
		t.Errorf("message_id=%v, want 3EB01ABCDEF", s["message_id"])
	}
	if s["chat_jid"] != wantChat {
		t.Errorf("chat_jid=%v, want %s", s["chat_jid"], wantChat)
	}
	if got, _ := s["sent_ts"].(float64); int64(got) != sentAt.Unix() {
		t.Errorf("sent_ts=%v, want %d", got, sentAt.Unix())
	}

	if mock.sendCalls != 1 {
		t.Fatalf("SendMessage called %d times, want 1", mock.sendCalls)
	}
	if mock.lastSendTo.String() != wantChat {
		t.Errorf("sent to=%s, want %s", mock.lastSendTo.String(), wantChat)
	}
	if got := mock.lastSendMs.GetConversation(); got != "hello" {
		t.Errorf("Conversation=%q, want %q", got, "hello")
	}
	if ext := mock.lastSendMs.GetExtendedTextMessage(); ext != nil {
		t.Errorf("expected bare Conversation (no reply), got ExtendedTextMessage")
	}

	// Cache mirror must carry the outbound row so list_messages sees it.
	ctx := context.Background()
	var (
		body      string
		replyTo   string
		isFromMe  int
		senderJID string
		ts        int64
		kind      string
	)
	if err := h.store.DB().QueryRowContext(ctx,
		`SELECT body, reply_to_id, is_from_me, sender_jid, ts, kind FROM messages WHERE chat_jid = ? AND id = ?`,
		wantChat, "3EB01ABCDEF").
		Scan(&body, &replyTo, &isFromMe, &senderJID, &ts, &kind); err != nil {
		t.Fatalf("scan cached message: %v", err)
	}
	if body != "hello" || replyTo != "" || isFromMe != 1 || senderJID != own.ToNonAD().String() ||
		ts != sentAt.Unix() || kind != string(cache.KindText) {
		t.Errorf("cached row mismatch: body=%q reply=%q is_from_me=%d sender=%q ts=%d kind=%q",
			body, replyTo, isFromMe, senderJID, ts, kind)
	}

	var (
		isGroup int
		lastTS  int64
	)
	if err := h.store.DB().QueryRowContext(ctx,
		`SELECT is_group, last_message_ts FROM chats WHERE jid = ?`, wantChat).
		Scan(&isGroup, &lastTS); err != nil {
		t.Fatalf("scan cached chat: %v", err)
	}
	if isGroup != 0 || lastTS != sentAt.Unix() {
		t.Errorf("cached chat mismatch: is_group=%d last_ts=%d", isGroup, lastTS)
	}
}

func TestSendMessage_ReplyWrapsInExtendedText(t *testing.T) {
	t.Parallel()
	own := types.NewJID("15551234567", types.DefaultUserServer)
	mock := &mockWA{
		ownJID:   own,
		sendResp: whatsmeow.SendResponse{ID: "3EB02ABCDEF", Timestamp: time.Unix(1_700_200_000, 0).UTC()},
	}
	h := newHarness(t, true, nil, mock)

	res := callTool(t, h, "send_message", map[string]any{
		"recipient":   "friend@s.whatsapp.net",
		"text":        "sure",
		"reply_to_id": "wamid.ORIG",
	})
	if res.IsError {
		t.Fatalf("tool error: %+v", res)
	}

	ext := mock.lastSendMs.GetExtendedTextMessage()
	if ext == nil {
		t.Fatalf("expected ExtendedTextMessage for reply")
	}
	if got := ext.GetText(); got != "sure" {
		t.Errorf("Text=%q, want sure", got)
	}
	ci := ext.GetContextInfo()
	if ci == nil {
		t.Fatalf("expected ContextInfo")
	}
	if ci.GetStanzaID() != "wamid.ORIG" {
		t.Errorf("StanzaID=%q", ci.GetStanzaID())
	}
	if ci.GetParticipant() != own.ToNonAD().String() {
		t.Errorf("Participant=%q, want %q", ci.GetParticipant(), own.ToNonAD().String())
	}

	var replyTo string
	if err := h.store.DB().QueryRowContext(context.Background(),
		`SELECT reply_to_id FROM messages WHERE id = ?`, "3EB02ABCDEF").Scan(&replyTo); err != nil {
		t.Fatalf("scan: %v", err)
	}
	if replyTo != "wamid.ORIG" {
		t.Errorf("cached reply_to_id=%q", replyTo)
	}
}

func TestSendMessage_GroupRecipientMarksIsGroup(t *testing.T) {
	t.Parallel()
	mock := &mockWA{
		ownJID:   types.NewJID("15551234567", types.DefaultUserServer),
		sendResp: whatsmeow.SendResponse{ID: "3EB03", Timestamp: time.Unix(1_700_300_000, 0).UTC()},
	}
	h := newHarness(t, true, nil, mock)

	res := callTool(t, h, "send_message", map[string]any{
		"recipient": "120363000000000000@g.us",
		"text":      "gm",
	})
	if res.IsError {
		t.Fatalf("tool error: %+v", res)
	}

	var isGroup int
	if err := h.store.DB().QueryRowContext(context.Background(),
		`SELECT is_group FROM chats WHERE jid = ?`, "120363000000000000@g.us").Scan(&isGroup); err != nil {
		t.Fatalf("scan: %v", err)
	}
	if isGroup != 1 {
		t.Errorf("is_group=%d, want 1 for g.us JID", isGroup)
	}
}

func TestSendMessage_SendErrorPropagates_NoCacheRow(t *testing.T) {
	t.Parallel()
	mock := &mockWA{
		ownJID:  types.NewJID("15551234567", types.DefaultUserServer),
		sendErr: errors.New("boom"),
	}
	h := newHarness(t, true, nil, mock)

	res := callTool(t, h, "send_message", map[string]any{
		"recipient": "447700123456",
		"text":      "hello",
	})
	expectError(t, res, mcp.ErrInternal)

	var n int
	if err := h.store.DB().QueryRowContext(context.Background(),
		`SELECT COUNT(*) FROM messages`).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 0 {
		t.Errorf("expected no cached rows after failed send, got %d", n)
	}
}

func TestSendMessage_NotLoggedInMapsToNotConnected(t *testing.T) {
	t.Parallel()
	mock := &mockWA{
		ownJID:  types.NewJID("15551234567", types.DefaultUserServer),
		sendErr: wa.ErrNotLoggedIn,
	}
	h := newHarness(t, true, nil, mock)

	res := callTool(t, h, "send_message", map[string]any{
		"recipient": "447700123456",
		"text":      "hi",
	})
	expectError(t, res, mcp.ErrNotConnected)
}

func TestSendMessage_ValidationErrors(t *testing.T) {
	t.Parallel()
	mock := &mockWA{ownJID: types.NewJID("15551234567", types.DefaultUserServer)}
	h := newHarness(t, true, nil, mock)

	cases := []struct {
		name string
		args map[string]any
	}{
		{"blank recipient", map[string]any{"recipient": "   ", "text": "hi"}},
		{"non-digit recipient", map[string]any{"recipient": "notaphone", "text": "hi"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := callTool(t, h, "send_message", tc.args)
			expectError(t, res, mcp.ErrInvalidArgument)
			if mock.sendCalls != 0 {
				t.Fatalf("SendMessage should not be called on validation error; got %d", mock.sendCalls)
			}
		})
	}
}

// TestPairing_ToolsExemptFromNotPairedGate exercises the production
// pairing_start and pairing_complete handlers through the full MCP
// transport with NeverPaired in effect. The not_paired middleware
// would short-circuit non-exempt tools; here we assert the tool's own
// handler runs (its output may be a different structured error like
// already_paired or not_pairing depending on the mock state, but
// crucially NOT not_paired). Pins the exempt-set policy end-to-end
// against the real tool registrations.
func TestPairing_ToolsExemptFromNotPairedGate(t *testing.T) {
	t.Parallel()
	h := newHarness(t, false, nil, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	for _, name := range []string{"pairing_start", "pairing_complete"} {
		req := mcpgo.CallToolRequest{}
		req.Params.Name = name
		res, err := h.client.CallTool(ctx, req)
		if err != nil {
			t.Fatalf("CallTool %s: %v", name, err)
		}
		// The handler may legitimately return a structured error
		// (already_paired / not_pairing) — what matters is that the
		// not_paired middleware did NOT short-circuit us.
		if res.IsError {
			payload, _ := res.StructuredContent.(map[string]any)
			if code, _ := payload["code"].(string); code == string(mcp.ErrNotPaired) {
				t.Errorf("%s: middleware short-circuited with not_paired (exemption not in effect)", name)
			}
		}
	}
}

func TestTools_ListRegisteredToolsAdvertisesSchemas(t *testing.T) {
	t.Parallel()
	h := newHarness(t, true, nil, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	req := mcpgo.ListToolsRequest{}
	resp, err := h.client.ListTools(ctx, req)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}

	want := map[string]bool{
		"search_contacts":     false,
		"list_all_contacts":   false,
		"get_contact_details": false,
		"resolve_jid":         false,
		"get_group_info":      false,
		"send_message":        false,
		"send_reaction":       false,
		"pairing_start":       false,
		"pairing_complete":    false,
	}
	for _, tool := range resp.Tools {
		if _, ok := want[tool.Name]; ok {
			want[tool.Name] = true
			if tool.InputSchema.Type == "" && len(tool.RawInputSchema) == 0 {
				t.Errorf("tool %s: missing input schema", tool.Name)
			}
		}
	}
	for name, seen := range want {
		if !seen {
			t.Errorf("missing tool %s from list_tools output", name)
		}
	}
}

func TestCacheSyncStatus_ReportsCountsAndHeartbeat(t *testing.T) {
	t.Parallel()
	h := newHarness(t, true, nil, nil)

	// Empty cache: counts are zero and last_event_at is null because no
	// event has flowed through the ingestor yet.
	res := callTool(t, h, "cache_sync_status", nil)
	out := structured(t, res)
	if out["chat_count"].(float64) != 0 || out["message_count"].(float64) != 0 {
		t.Errorf("empty cache: got %#v", out)
	}
	if out["last_event_at"] != nil {
		t.Errorf("last_event_at = %v, want nil", out["last_event_at"])
	}

	// Drive a Message event through the ingestor: chat + message rows
	// land in the cache, the heartbeat advances.
	chatJID, err := types.ParseJID("123@s.whatsapp.net")
	if err != nil {
		t.Fatalf("ParseJID: %v", err)
	}
	h.ingestor.HandleEvent(&events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{Chat: chatJID, Sender: chatJID, IsFromMe: false},
			ID:            "wamid.smoke",
			PushName:      "Smoke",
			Timestamp:     time.Now(),
		},
		Message: &waE2E.Message{Conversation: stringPtr("smoke test")},
	})

	res = callTool(t, h, "cache_sync_status", nil)
	out = structured(t, res)
	if out["chat_count"].(float64) != 1 {
		t.Errorf("chat_count = %v, want 1", out["chat_count"])
	}
	if out["message_count"].(float64) != 1 {
		t.Errorf("message_count = %v, want 1", out["message_count"])
	}
	if out["last_event_at"] == nil {
		t.Errorf("last_event_at is nil after Message event")
	}
	if ago, ok := out["last_event_ago_seconds"].(float64); !ok || ago > 5 {
		t.Errorf("last_event_ago_seconds = %v, want < 5", out["last_event_ago_seconds"])
	}
}

func stringPtr(s string) *string { return &s }

func TestCacheSync_KicksOffAndStatusReports(t *testing.T) {
	t.Parallel()

	groupJID, _ := types.ParseJID("120363100000000777@g.us")
	nlJID, _ := types.ParseJID("120363999000000888@newsletter")
	mock := &mockWA{
		joinedGroups: []*types.GroupInfo{
			{JID: groupJID, GroupName: types.GroupName{Name: "Sync Test"}},
		},
		subscribedNewsletters: []*types.NewsletterMetadata{
			{ID: nlJID, ThreadMeta: types.NewsletterThreadMetadata{Name: types.NewsletterText{Text: "Briefs"}}},
		},
		storedContacts: map[types.JID]types.ContactInfo{
			types.NewJID("34600111222", types.DefaultUserServer): {Found: true, FullName: "Zelda Address", PushName: "zpush"},
			types.NewJID("34600333444", types.DefaultUserServer): {Found: true, PushName: "Only Push"},
		},
	}
	h := newHarness(t, true, nil, mock)

	res := callTool(t, h, "cache_sync", nil)
	if res.IsError {
		t.Fatalf("cache_sync error: %+v", structured(t, res))
	}
	out := structured(t, res)
	syncID, _ := out["sync_id"].(string)
	if syncID == "" {
		t.Fatalf("sync_id missing in %#v", out)
	}

	// Poll cache_sync_status until the orchestrator reports done.
	deadline := time.After(3 * time.Second)
	var statusOut map[string]any
	for {
		statusRes := callTool(t, h, "cache_sync_status", nil)
		statusOut = structured(t, statusRes)
		sync, _ := statusOut["sync"].(map[string]any)
		if sync != nil && sync["status"] == "done" {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("sync did not report done; status snapshot=%#v", statusOut["sync"])
		case <-time.After(20 * time.Millisecond):
		}
	}

	sync := statusOut["sync"].(map[string]any)
	if sync["sync_id"] != syncID {
		t.Errorf("status sync_id=%v, want %s", sync["sync_id"], syncID)
	}
	stages := sync["stages"].([]any)
	if len(stages) != 4 {
		t.Fatalf("stages len = %d, want 4", len(stages))
	}
	groupsStage := stages[0].(map[string]any)
	if groupsStage["name"] != "groups" || groupsStage["status"] != "done" || groupsStage["items"].(float64) != 1 {
		t.Errorf("groups stage = %#v", groupsStage)
	}
	newslettersStage := stages[1].(map[string]any)
	if newslettersStage["name"] != "newsletters" || newslettersStage["items"].(float64) != 1 {
		t.Errorf("newsletters stage = %#v", newslettersStage)
	}
	contactsStage := stages[3].(map[string]any)
	if contactsStage["name"] != "contacts" || contactsStage["status"] != "done" || contactsStage["items"].(float64) != 2 {
		t.Errorf("contacts stage = %#v", contactsStage)
	}

	// The copied contacts are searchable by address book and by push name.
	for _, q := range []string{"zelda", "only push"} {
		res := callTool(t, h, "search_contacts", map[string]any{"query": q})
		if res.IsError {
			t.Fatalf("search_contacts %q: %+v", q, res)
		}
		if list, _ := structured(t, res)["contacts"].([]any); len(list) != 1 {
			t.Errorf("search_contacts %q = %d contacts, want 1", q, len(list))
		}
	}

	// Confirm the rows actually landed in the cache.
	for _, jid := range []string{groupJID.String(), nlJID.String()} {
		var ct string
		err := h.store.DB().QueryRowContext(context.Background(),
			`SELECT chat_type FROM chats WHERE jid = ?`, jid).Scan(&ct)
		if err != nil {
			t.Errorf("expected chat %s in cache: %v", jid, err)
		}
	}
}

// -- Pipe-adapter helpers (match the pattern in internal/mcp/server_test.go)

type writeCloser struct{ *io.PipeWriter }

func (writeCloser) Close() error { return nil }

type readCloser struct{ io.ReadCloser }

// Ensure errors.Is is available for any future test cases that need it.
var _ = errors.Is

// --- send_reaction integration tests ---

// seedReactionTarget writes the message send_reaction reacts to: one sent by
// someone else in a group, and one of our own in the same chat.
func seedReactionTarget(t *testing.T, store *cache.Store) {
	t.Helper()
	ctx := context.Background()
	ts := time.Unix(1_700_000_000, 0).UTC()
	msgs := []cache.Message{
		{ID: "m-theirs", ChatJID: "777@g.us", SenderJID: "111@s.whatsapp.net", Timestamp: ts, Kind: cache.KindText, Body: "morning"},
		{ID: "m-mine", ChatJID: "777@g.us", SenderJID: "15551234567@s.whatsapp.net", Timestamp: ts, Kind: cache.KindText, Body: "ship it", IsFromMe: true},
	}
	for _, m := range msgs {
		if err := store.InsertMessage(ctx, m); err != nil {
			t.Fatalf("seed reaction target %s: %v", m.ID, err)
		}
	}
}

func newReactionHarness(t *testing.T, mock *mockWA) *testHarness {
	t.Helper()
	return newHarness(t, true, func(store *cache.Store) { seedReactionTarget(t, store) }, mock)
}

func TestSendReaction_Success_MirrorsIntoCache(t *testing.T) {
	t.Parallel()
	own := types.NewJID("15551234567", types.DefaultUserServer)
	sentAt := time.Unix(1_700_100_000, 0).UTC()
	mock := &mockWA{ownJID: own, sendResp: whatsmeow.SendResponse{ID: "3EBREACT", Timestamp: sentAt}}
	h := newReactionHarness(t, mock)

	res := callTool(t, h, "send_reaction", map[string]any{
		"chat_jid":   "777@g.us",
		"message_id": "m-theirs",
		"emoji":      "👍",
	})
	if res.IsError {
		t.Fatalf("tool error: %+v", res)
	}
	s := structured(t, res)
	if s["message_id"] != "3EBREACT" {
		t.Errorf("message_id=%v, want 3EBREACT", s["message_id"])
	}
	if s["target_id"] != "m-theirs" {
		t.Errorf("target_id=%v, want m-theirs", s["target_id"])
	}
	if s["emoji"] != "👍" || s["action"] != "add" {
		t.Errorf("emoji=%v action=%v, want 👍 / add", s["emoji"], s["action"])
	}
	if got, _ := s["sent_ts"].(float64); int64(got) != sentAt.Unix() {
		t.Errorf("sent_ts=%v, want %d", got, sentAt.Unix())
	}

	// The reaction must be keyed off the *target's* author, not ours —
	// otherwise it is attached to the wrong message in a group.
	if mock.lastReactionSender.String() != "111@s.whatsapp.net" {
		t.Errorf("BuildReaction sender=%s, want the target's author 111@s.whatsapp.net", mock.lastReactionSender)
	}
	key := mock.lastSendMs.GetReactionMessage().GetKey()
	if key.GetFromMe() {
		t.Error("reaction key FromMe=true for someone else's message")
	}
	if key.GetParticipant() != "111@s.whatsapp.net" {
		t.Errorf("reaction key Participant=%q, want 111@s.whatsapp.net", key.GetParticipant())
	}

	var emoji, sender string
	var isFromMe int
	if err := h.store.DB().QueryRowContext(context.Background(),
		`SELECT emoji, sender_jid, is_from_me FROM reactions WHERE chat_jid = ? AND target_id = ?`,
		"777@g.us", "m-theirs").Scan(&emoji, &sender, &isFromMe); err != nil {
		t.Fatalf("scan mirrored reaction: %v", err)
	}
	if emoji != "👍" || isFromMe != 1 || sender != "" {
		t.Errorf("mirrored row: emoji=%q sender=%q is_from_me=%d; want 👍 / empty sender / 1", emoji, sender, isFromMe)
	}
}

func TestSendReaction_OwnMessageUsesEmptySender(t *testing.T) {
	t.Parallel()
	own := types.NewJID("15551234567", types.DefaultUserServer)
	mock := &mockWA{ownJID: own, sendResp: whatsmeow.SendResponse{ID: "3EBREACT2"}}
	h := newReactionHarness(t, mock)

	res := callTool(t, h, "send_reaction", map[string]any{
		"chat_jid": "777@g.us", "message_id": "m-mine", "emoji": "🎉",
	})
	if res.IsError {
		t.Fatalf("tool error: %+v", res)
	}
	// An empty sender is how whatsmeow is told the target is our own message.
	if !mock.lastReactionSender.IsEmpty() {
		t.Errorf("BuildReaction sender=%s, want empty for our own message", mock.lastReactionSender)
	}
	if !mock.lastSendMs.GetReactionMessage().GetKey().GetFromMe() {
		t.Error("reaction key FromMe=false for our own message")
	}
}

func TestSendReaction_EmptyEmojiRemovesMirroredRow(t *testing.T) {
	t.Parallel()
	own := types.NewJID("15551234567", types.DefaultUserServer)
	mock := &mockWA{ownJID: own, sendResp: whatsmeow.SendResponse{ID: "3EBREACT3"}}
	h := newReactionHarness(t, mock)

	if res := callTool(t, h, "send_reaction", map[string]any{
		"chat_jid": "777@g.us", "message_id": "m-theirs", "emoji": "👍",
	}); res.IsError {
		t.Fatalf("add: %+v", res)
	}
	res := callTool(t, h, "send_reaction", map[string]any{
		"chat_jid": "777@g.us", "message_id": "m-theirs", "emoji": "",
	})
	if res.IsError {
		t.Fatalf("remove: %+v", res)
	}
	if s := structured(t, res); s["action"] != "remove" {
		t.Errorf("action=%v, want remove", s["action"])
	}

	var count int
	if err := h.store.DB().QueryRowContext(context.Background(),
		`SELECT COUNT(*) FROM reactions WHERE chat_jid = ? AND target_id = ?`,
		"777@g.us", "m-theirs").Scan(&count); err != nil {
		t.Fatalf("count: %v", err)
	}
	if count != 0 {
		t.Errorf("reaction row still present after removal, count=%d", count)
	}
}

func TestSendReaction_UncachedTargetIsNotFound(t *testing.T) {
	t.Parallel()
	mock := &mockWA{ownJID: types.NewJID("15551234567", types.DefaultUserServer)}
	h := newReactionHarness(t, mock)

	res := callTool(t, h, "send_reaction", map[string]any{
		"chat_jid": "777@g.us", "message_id": "m-unknown", "emoji": "👍",
	})
	expectError(t, res, mcp.ErrNotFound)
	if mock.sendCalls != 0 {
		t.Errorf("SendMessage called %d times for an unresolvable target, want 0", mock.sendCalls)
	}
}

func TestSendReaction_ExplicitSenderJIDOverridesCache(t *testing.T) {
	t.Parallel()
	mock := &mockWA{
		ownJID:   types.NewJID("15551234567", types.DefaultUserServer),
		sendResp: whatsmeow.SendResponse{ID: "3EBREACT4"},
	}
	h := newReactionHarness(t, mock)

	// Not in the cache, but the caller knows the author.
	res := callTool(t, h, "send_reaction", map[string]any{
		"chat_jid": "777@g.us", "message_id": "m-unknown", "emoji": "👍",
		"sender_jid": "222@s.whatsapp.net",
	})
	if res.IsError {
		t.Fatalf("tool error: %+v", res)
	}
	if mock.lastReactionSender.String() != "222@s.whatsapp.net" {
		t.Errorf("BuildReaction sender=%s, want the supplied 222@s.whatsapp.net", mock.lastReactionSender)
	}
}

func TestSendReaction_MalformedSenderJIDIsInvalidArgument(t *testing.T) {
	t.Parallel()
	mock := &mockWA{ownJID: types.NewJID("15551234567", types.DefaultUserServer)}
	h := newReactionHarness(t, mock)

	// A typo'd sender_jid is the caller's mistake, not a missing message —
	// reporting not_found would send them off to run cache_sync for nothing.
	// types.ParseJID accepts all of these — it turns a bare string into
	// "<string>@s.whatsapp.net" and tolerates an empty half — so the tool has
	// to reject them itself.
	for name, sender := range map[string]string{
		"no server":    "not-a-jid",
		"empty user":   "@s.whatsapp.net",
		"empty server": "111@",
	} {
		t.Run(name, func(t *testing.T) {
			res := callTool(t, h, "send_reaction", map[string]any{
				"chat_jid": "777@g.us", "message_id": "m-theirs", "emoji": "👍",
				"sender_jid": sender,
			})
			expectError(t, res, mcp.ErrInvalidArgument)
		})
	}
	if mock.sendCalls != 0 {
		t.Errorf("SendMessage called %d times, want 0", mock.sendCalls)
	}
}

func TestSendReaction_RejectsNewsletterChat(t *testing.T) {
	t.Parallel()
	mock := &mockWA{ownJID: types.NewJID("15551234567", types.DefaultUserServer)}
	h := newReactionHarness(t, mock)

	res := callTool(t, h, "send_reaction", map[string]any{
		"chat_jid": "123@newsletter", "message_id": "m1", "emoji": "👍",
	})
	expectError(t, res, mcp.ErrInvalidArgument)
	if mock.sendCalls != 0 {
		t.Errorf("SendMessage called %d times for a newsletter, want 0", mock.sendCalls)
	}
}

func TestSendReaction_RejectsInvalidEmoji(t *testing.T) {
	t.Parallel()
	mock := &mockWA{ownJID: types.NewJID("15551234567", types.DefaultUserServer)}
	h := newReactionHarness(t, mock)

	for name, emoji := range map[string]string{
		"whitespace": "   ",
		"multiword":  "not an emoji",
		"too long":   strings.Repeat("a", 65),
	} {
		t.Run(name, func(t *testing.T) {
			res := callTool(t, h, "send_reaction", map[string]any{
				"chat_jid": "777@g.us", "message_id": "m-theirs", "emoji": emoji,
			})
			expectError(t, res, mcp.ErrInvalidArgument)
		})
	}
}

func TestSendReaction_NotLoggedInMapsToNotConnected(t *testing.T) {
	t.Parallel()
	mock := &mockWA{
		ownJID:  types.NewJID("15551234567", types.DefaultUserServer),
		sendErr: wa.ErrNotLoggedIn,
	}
	h := newReactionHarness(t, mock)

	res := callTool(t, h, "send_reaction", map[string]any{
		"chat_jid": "777@g.us", "message_id": "m-theirs", "emoji": "👍",
	})
	expectError(t, res, mcp.ErrNotConnected)
}

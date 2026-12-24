package server

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	mcpclient "github.com/mark3labs/mcp-go/client"
	mcpclienttransport "github.com/mark3labs/mcp-go/client/transport"
	mcpgo "github.com/mark3labs/mcp-go/mcp"

	"github.com/angel-manuel/whatsapp-mcp-docker/internal/mcp"
	"github.com/angel-manuel/whatsapp-mcp-docker/internal/sessions"
)

const testGatewayKey = "test-gateway-key-0123456789abcdef"

// testAPI is an HTTP server hosting real (unpaired, offline) sessions:
// real whatsmeow stores, caches and media stores in a temp dir. Unpaired
// sessions never dial WhatsApp, so this runs without a network.
type testAPI struct {
	t    *testing.T
	url  string
	root string
	mgr  *sessions.Manager
}

func newTestAPI(t *testing.T, maxSessions int) *testAPI {
	t.Helper()
	return newTestAPIWithOperatorKey(t, maxSessions, testOperatorKey)
}

// newTestAPIWithOperatorKey is newTestAPI with OPERATOR_KEY set to
// operatorKey (empty = unset).
func newTestAPIWithOperatorKey(t *testing.T, maxSessions int, operatorKey string) *testAPI {
	t.Helper()
	dataDir := t.TempDir()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	reg, err := sessions.OpenRegistry(context.Background(), filepath.Join(dataDir, "sessions.db"))
	if err != nil {
		t.Fatalf("OpenRegistry: %v", err)
	}
	opts := sessions.Options{
		Name:               "whatsapp-mcp-test",
		Version:            "test",
		Transport:          mcp.TransportHTTP,
		MediaSweepInterval: time.Hour,
		Logger:             logger,
	}
	root := filepath.Join(dataDir, "sessions")
	var mgr *sessions.Manager
	opts.CloseSession = func(ctx context.Context, id string) (sessions.Deleted, error) {
		return mgr.Delete(ctx, id)
	}
	mgr = sessions.NewManager(reg, root, maxSessions,
		func(id, dir string) (sessions.Instance, error) { return sessions.Open(id, dir, opts) },
		logger)
	if err := mgr.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	ts := httptest.NewServer(NewHandler(mgr, testGatewayKey, operatorKey, logger))
	t.Cleanup(func() {
		ts.Close()
		_ = mgr.Close()
		_ = reg.Close()
	})
	return &testAPI{t: t, url: ts.URL, root: root, mgr: mgr}
}

func newToken(t *testing.T) string {
	t.Helper()
	tok, err := sessions.NewToken()
	if err != nil {
		t.Fatalf("NewToken: %v", err)
	}
	return tok
}

// request sends one request. gatewayKey and token are omitted when empty.
func (a *testAPI) request(method, path, gatewayKey, token, contentType string, body io.Reader) (*http.Response, []byte) {
	a.t.Helper()
	req, err := http.NewRequest(method, a.url+path, body)
	if err != nil {
		a.t.Fatalf("NewRequest: %v", err)
	}
	if gatewayKey != "" {
		req.Header.Set(GatewayKeyHeader, gatewayKey)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		a.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp, raw
}

// do sends a request with the right gateway key.
func (a *testAPI) do(method, path, token, contentType string, body io.Reader) (*http.Response, []byte) {
	a.t.Helper()
	return a.request(method, path, testGatewayKey, token, contentType, body)
}

func (a *testAPI) list() []sessions.Info {
	a.t.Helper()
	resp, raw := a.request(http.MethodGet, "/sessions", "", testOperatorKey, "", nil)
	if resp.StatusCode != http.StatusOK {
		a.t.Fatalf("GET /sessions: %d %s", resp.StatusCode, raw)
	}
	var body struct {
		Sessions []sessions.Info `json:"sessions"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		a.t.Fatalf("decode: %v", err)
	}
	return body.Sessions
}

// client opens an initialized MCP client for token. Its first request
// implicitly creates the session.
func (a *testAPI) client(token string) *mcpclient.Client {
	a.t.Helper()
	client, err := mcpclient.NewStreamableHttpClient(a.url+"/mcp",
		mcpclienttransport.WithHTTPHeaders(map[string]string{
			"Authorization":  "Bearer " + token,
			GatewayKeyHeader: testGatewayKey,
		}))
	if err != nil {
		a.t.Fatalf("client: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := client.Start(ctx); err != nil {
		a.t.Fatalf("Start: %v", err)
	}
	initReq := mcpgo.InitializeRequest{}
	initReq.Params.ProtocolVersion = mcpgo.LATEST_PROTOCOL_VERSION
	initReq.Params.ClientInfo = mcpgo.Implementation{Name: "t", Version: "0"}
	if _, err := client.Initialize(ctx, initReq); err != nil {
		a.t.Fatalf("Initialize: %v", err)
	}
	a.t.Cleanup(func() { _ = client.Close() })
	return client
}

func callTool(t *testing.T, c *mcpclient.Client, name string, args map[string]any) *mcpgo.CallToolResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	req := mcpgo.CallToolRequest{}
	req.Params.Name = name
	req.Params.Arguments = args
	res, err := c.CallTool(ctx, req)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return res
}

func errorCode(raw []byte) string {
	var e struct{ Code string }
	_ = json.Unmarshal(raw, &e)
	return e.Code
}

// mcpInit is a raw initialize request body, for tests that need the HTTP
// status of the very first POST /mcp.
const mcpInit = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"0"}}}`

func (a *testAPI) initRaw(token string) (*http.Response, []byte) {
	a.t.Helper()
	req, err := http.NewRequest(http.MethodPost, a.url+"/mcp", strings.NewReader(mcpInit))
	if err != nil {
		a.t.Fatal(err)
	}
	req.Header.Set(GatewayKeyHeader, testGatewayKey)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		a.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp, raw
}

// Every route but /healthz and the operator API requires the gateway key,
// and it is checked before the bearer token: a valid session token without the key gets
// nowhere, and a missing key is reported as such even with no bearer.
func TestGatewayKey_RequiredOnTenantRoutes(t *testing.T) {
	t.Parallel()
	api := newTestAPI(t, 5)
	tok := newToken(t)
	api.client(tok) // a real, existing session

	routes := []struct{ method, path string }{
		{http.MethodPost, "/mcp"},
		{http.MethodGet, "/mcp"},
		{http.MethodPost, "/media"},
		{http.MethodGet, "/media/" + strings.Repeat("ab", 32)},
		{http.MethodPost, "/sessions"},
		{http.MethodGet, "/no-such-route"},
	}
	for _, rt := range routes {
		for _, key := range []string{"", "wrong", testGatewayKey + "x", strings.ToUpper(testGatewayKey)} {
			for _, bearer := range []string{"", tok} {
				resp, raw := api.request(rt.method, rt.path, key, bearer, "application/json", strings.NewReader(mcpInit))
				if resp.StatusCode != http.StatusUnauthorized || errorCode(raw) != "gateway_key" {
					t.Errorf("%s %s key=%q bearer=%v: %d %s, want 401 gateway_key",
						rt.method, rt.path, key, bearer != "", resp.StatusCode, raw)
				}
			}
		}
	}
	if got := api.list(); len(got) != 1 {
		t.Fatalf("requests without the gateway key changed the sessions: %+v", got)
	}

	resp, _ := api.request(http.MethodGet, "/healthz", "", "", "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Errorf("/healthz without key: %d, want 200", resp.StatusCode)
	}
}

// The first POST /mcp with a new token creates an unpaired session and
// serves the request; later requests reuse it.
func TestImplicitSession_CreatedOnFirstMCPRequest(t *testing.T) {
	t.Parallel()
	api := newTestAPI(t, 5)
	if got := api.list(); len(got) != 0 {
		t.Fatalf("fresh server has sessions: %+v", got)
	}

	ids := map[string]bool{}
	for range 2 {
		tok := newToken(t)
		c := api.client(tok)
		res := callTool(t, c, "ping", nil)
		if res.IsError {
			t.Fatalf("ping: %+v", res)
		}
		ids[sessions.SessionIDForToken(tok)] = true
		// A second client on the same token lands on the same session.
		callTool(t, api.client(tok), "ping", nil)
	}
	list := api.list()
	if len(list) != 2 {
		t.Fatalf("list = %+v, want 2 sessions", list)
	}
	for _, info := range list {
		if !ids[info.ID] || info.Status != sessions.StatusUnpaired || info.CreatedAt.IsZero() || info.LastActive.IsZero() {
			t.Errorf("session %+v: want an unpaired session with derived id and times", info)
		}
	}
}

func TestImplicitSession_RejectsWeakTokens(t *testing.T) {
	t.Parallel()
	api := newTestAPI(t, 5)
	for _, tok := range []string{
		"short",
		"0123456789abcdef0123456789abcde", // 31
		strings.Repeat("a", 64),
		"0123456789abcdef0123456789abcdef+/=",
	} {
		resp, raw := api.initRaw(tok)
		if resp.StatusCode != http.StatusUnauthorized || errorCode(raw) != "invalid_token" {
			t.Errorf("token %q: %d %s, want 401 invalid_token", tok, resp.StatusCode, raw)
		}
	}
	resp, raw := api.do(http.MethodPost, "/mcp", "", "application/json", strings.NewReader(mcpInit))
	if resp.StatusCode != http.StatusUnauthorized || resp.Header.Get("WWW-Authenticate") == "" {
		t.Errorf("no bearer: %d %s, want 401 with WWW-Authenticate", resp.StatusCode, raw)
	}
	if got := api.list(); len(got) != 0 {
		t.Fatalf("weak tokens created sessions: %+v", got)
	}
}

// Media routes never create sessions: an unknown token is 401 there.
func TestImplicitSession_NotCreatedByMediaRoutes(t *testing.T) {
	t.Parallel()
	api := newTestAPI(t, 5)
	tok := newToken(t)
	for _, rt := range []struct{ method, path string }{
		{http.MethodPost, "/media?filename=x.txt"},
		{http.MethodGet, "/media/" + strings.Repeat("ab", 32)},
		{http.MethodGet, "/mcp"},
		{http.MethodDelete, "/mcp"},
	} {
		resp, raw := api.do(rt.method, rt.path, tok, "text/plain", strings.NewReader("x"))
		if resp.StatusCode != http.StatusUnauthorized || errorCode(raw) != "unauthorized" {
			t.Errorf("%s %s with an unknown token: %d %s, want 401", rt.method, rt.path, resp.StatusCode, raw)
		}
	}
	if got := api.list(); len(got) != 0 {
		t.Fatalf("media requests created sessions: %+v", got)
	}

	// Once /mcp has created the session, media works with the same token.
	api.client(tok)
	resp, raw := api.do(http.MethodPost, "/media?filename=x.txt", tok, "text/plain", strings.NewReader("x"))
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("upload after creation: %d %s", resp.StatusCode, raw)
	}
}

func TestImplicitSession_RespectsMaxSessions(t *testing.T) {
	t.Parallel()
	api := newTestAPI(t, 1)
	api.client(newToken(t))
	resp, raw := api.initRaw(newToken(t))
	if resp.StatusCode != http.StatusServiceUnavailable || errorCode(raw) != "session_limit" {
		t.Fatalf("over MAX_SESSIONS: %d %s, want 503 session_limit", resp.StatusCode, raw)
	}
	if got := api.list(); len(got) != 1 {
		t.Fatalf("list = %+v, want the one session", got)
	}
}

// Simultaneous first requests with one new token make one session.
func TestImplicitSession_ConcurrentFirstUse(t *testing.T) {
	t.Parallel()
	api := newTestAPI(t, 5)
	tok := newToken(t)
	const n = 8
	var wg sync.WaitGroup
	codes := make([]int, n)
	for i := range n {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			resp, _ := api.initRaw(tok)
			codes[i] = resp.StatusCode
		}(i)
	}
	wg.Wait()
	for i, c := range codes {
		if c != http.StatusOK {
			t.Errorf("request %d: status %d", i, c)
		}
	}
	if got := api.list(); len(got) != 1 {
		t.Fatalf("list = %+v, want exactly one session", got)
	}
}

func TestSessionsAPI_PostIsGoneAndDeleteErrors(t *testing.T) {
	t.Parallel()
	api := newTestAPI(t, 5)
	resp, raw := api.do(http.MethodPost, "/sessions", "", "application/json", strings.NewReader(`{"id":"x"}`))
	if resp.StatusCode != http.StatusGone || errorCode(raw) != "gone" {
		t.Errorf("POST /sessions: %d %s, want 410 gone", resp.StatusCode, raw)
	}
	resp, raw = api.request(http.MethodDelete, "/sessions/nobody", "", testOperatorKey, "", nil)
	if resp.StatusCode != http.StatusNotFound || errorCode(raw) != "not_found" {
		t.Errorf("DELETE unknown: %d %s, want 404 not_found", resp.StatusCode, raw)
	}
	resp, _ = api.request(http.MethodDelete, "/sessions/..%2Fetc", "", testOperatorKey, "", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("DELETE traversal: %d, want 404", resp.StatusCode)
	}
}

// The property per-session media directories exist for: a digest uploaded
// through one session's token is invisible to every other session, so a
// tenant can neither read another's attachment nor learn that it exists.
func TestSessionRoutes_MediaIsolatedBetweenSessions(t *testing.T) {
	t.Parallel()
	api := newTestAPI(t, 5)
	alice, bob := newToken(t), newToken(t)
	api.client(alice)
	api.client(bob)

	resp, raw := api.do(http.MethodPost, "/media?filename=secret.txt", alice, "text/plain",
		strings.NewReader("alice's secret"))
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("upload: %d %s", resp.StatusCode, raw)
	}
	var desc struct {
		MediaPath string `json:"media_path"`
	}
	if err := json.Unmarshal(raw, &desc); err != nil || desc.MediaPath == "" {
		t.Fatalf("descriptor %s: %v", raw, err)
	}

	resp, raw = api.do(http.MethodGet, desc.MediaPath, alice, "", nil)
	if resp.StatusCode != http.StatusOK || string(raw) != "alice's secret" {
		t.Fatalf("owner GET: %d %q", resp.StatusCode, raw)
	}
	resp, raw = api.do(http.MethodGet, desc.MediaPath, bob, "", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("other session GET: %d %q, want 404", resp.StatusCode, raw)
	}
}

func TestDeleteSession_RevokesTokenAndWipesData(t *testing.T) {
	t.Parallel()
	api := newTestAPI(t, 5)
	alice, bob := newToken(t), newToken(t)
	api.client(alice)
	api.client(bob)
	aliceID := sessions.SessionIDForToken(alice)

	resp, raw := api.request(http.MethodDelete, "/sessions/"+aliceID, "", testOperatorKey, "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("DELETE: %d %s", resp.StatusCode, raw)
	}
	var del sessions.Deleted
	_ = json.Unmarshal(raw, &del)
	if del.ID != aliceID || del.RemoteLogout {
		t.Errorf("Deleted = %+v; an unpaired session has nothing to log out", del)
	}

	resp, _ = api.do(http.MethodGet, "/media/"+strings.Repeat("ab", 32), alice, "", nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("deleted token on media: status %d, want 401", resp.StatusCode)
	}
	if _, err := os.Stat(filepath.Join(api.root, aliceID)); !os.IsNotExist(err) {
		t.Errorf("session directory survived: %v", err)
	}
	if got := api.list(); len(got) != 1 || got[0].ID != sessions.SessionIDForToken(bob) {
		t.Errorf("list = %+v, want only bob", got)
	}
}

// session_close: a tenant deletes its own session. It needs confirm:true,
// works unpaired, and afterwards the token is unknown until the next
// POST /mcp creates a fresh session.
func TestSessionClose_DeletesOwnSession(t *testing.T) {
	t.Parallel()
	api := newTestAPI(t, 5)
	tok, other := newToken(t), newToken(t)
	c := api.client(tok)
	api.client(other)
	id := sessions.SessionIDForToken(tok)

	resp, raw := api.do(http.MethodPost, "/media?filename=a.txt", tok, "text/plain", strings.NewReader("data"))
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("upload: %d %s", resp.StatusCode, raw)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	tools, err := c.ListTools(ctx, mcpgo.ListToolsRequest{})
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	var found bool
	for _, tool := range tools.Tools {
		if tool.Name == sessions.SessionCloseToolName {
			found = true
			if tool.Annotations.DestructiveHint == nil || !*tool.Annotations.DestructiveHint ||
				!strings.Contains(tool.Description, "DESTRUCTIVE") {
				t.Errorf("session_close is not marked destructive: %+v", tool)
			}
		}
	}
	if !found {
		t.Fatal("session_close not offered")
	}

	if res := callTool(t, c, sessions.SessionCloseToolName, nil); !res.IsError {
		t.Fatalf("session_close without confirm succeeded: %+v", res)
	}
	if got := len(api.list()); got != 2 {
		t.Fatalf("an unconfirmed close removed a session: %d left", got)
	}

	res := callTool(t, c, sessions.SessionCloseToolName, map[string]any{"confirm": true})
	if res.IsError {
		t.Fatalf("session_close: %+v", res)
	}
	out, _ := json.Marshal(res.StructuredContent)
	if !strings.Contains(string(out), `"closed":true`) {
		t.Errorf("result = %s", out)
	}

	if _, err := os.Stat(filepath.Join(api.root, id)); !os.IsNotExist(err) {
		t.Errorf("closed session's data survived: %v", err)
	}
	if got := api.list(); len(got) != 1 || got[0].ID == id {
		t.Fatalf("list = %+v, want only the other session", got)
	}
	resp, _ = api.do(http.MethodPost, "/media?filename=a.txt", tok, "text/plain", strings.NewReader("data"))
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("closed token on media: %d, want 401", resp.StatusCode)
	}

	// The next POST /mcp creates a fresh, empty session under the same token.
	callTool(t, api.client(tok), "ping", nil)
	list := api.list()
	if len(list) != 2 {
		t.Fatalf("list = %+v, want the re-created session back", list)
	}
	if _, err := os.Stat(filepath.Join(api.root, id, "media")); err != nil {
		t.Fatalf("re-created session has no media dir: %v", err)
	}
	ents, _ := os.ReadDir(filepath.Join(api.root, id, "media"))
	for _, e := range ents {
		if !e.IsDir() {
			t.Errorf("re-created session still holds media %s", e.Name())
		}
	}
}

func TestHealthz_CountsWithoutIDs(t *testing.T) {
	t.Parallel()
	api := newTestAPI(t, 5)
	tok := newToken(t)
	api.client(tok)

	resp, raw := api.request(http.MethodGet, "/healthz", "", testOperatorKey, "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if strings.Contains(string(raw), sessions.SessionIDForToken(tok)) {
		t.Fatalf("healthz leaks a session id: %s", raw)
	}
	var body struct {
		Status   string         `json:"status"`
		Sessions map[string]int `json:"sessions"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	if body.Status != "ok" || body.Sessions["unpaired"] != 1 {
		t.Errorf("body = %s", raw)
	}

	resp, _ = api.request(http.MethodPost, "/healthz", "", "", "", nil)
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST /healthz: %d, want 405", resp.StatusCode)
	}
}

const testOperatorKey = "test-operator-key-fedcba9876543210"

// The operator routes need the operator key as the bearer, and nothing else.
func TestOperatorKey_GuardsOperatorRoutes(t *testing.T) {
	t.Parallel()
	api := newTestAPI(t, 5)
	tok := newToken(t)
	api.client(tok)
	id := sessions.SessionIDForToken(tok)

	for _, rt := range []struct{ method, path string }{
		{http.MethodGet, "/sessions"},
		{http.MethodDelete, "/sessions/" + id},
	} {
		for _, bearer := range []string{"", tok, testGatewayKey, testOperatorKey + "x", strings.ToUpper(testOperatorKey)} {
			resp, raw := api.request(rt.method, rt.path, testGatewayKey, bearer, "", nil)
			if resp.StatusCode != http.StatusUnauthorized || errorCode(raw) != "operator_key" {
				t.Errorf("%s %s bearer=%q: %d %s, want 401 operator_key", rt.method, rt.path, bearer, resp.StatusCode, raw)
			}
		}
	}

	// No gateway key on either request.
	resp, raw := api.request(http.MethodGet, "/sessions", "", testOperatorKey, "", nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), id) {
		t.Fatalf("GET /sessions with operator key: %d %s, want 200 listing %s", resp.StatusCode, raw, id)
	}
	if strings.Count(string(raw), `"id"`) != 1 {
		t.Errorf("the operator bearer created a session: %s", raw)
	}
	resp, raw = api.request(http.MethodDelete, "/sessions/"+id, "", testOperatorKey, "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("DELETE with operator key: %d %s, want 200", resp.StatusCode, raw)
	}
}

// Without OPERATOR_KEY there is no operator API, whatever the caller holds.
func TestOperatorRoutes_AbsentWithoutOperatorKey(t *testing.T) {
	t.Parallel()
	api := newTestAPIWithOperatorKey(t, 5, "")
	tok := newToken(t)
	api.client(tok)
	id := sessions.SessionIDForToken(tok)

	for _, bearer := range []string{"", tok, testGatewayKey} {
		for _, rt := range []struct{ method, path string }{
			{http.MethodGet, "/sessions"},
			{http.MethodDelete, "/sessions/" + id},
		} {
			resp, raw := api.request(rt.method, rt.path, testGatewayKey, bearer, "", nil)
			if resp.StatusCode != http.StatusNotFound || strings.Contains(string(raw), id) {
				t.Errorf("%s %s bearer=%q: %d %s, want 404", rt.method, rt.path, bearer, resp.StatusCode, raw)
			}
			resp, raw = api.request(rt.method, rt.path, "", bearer, "", nil)
			if resp.StatusCode != http.StatusUnauthorized || errorCode(raw) != "gateway_key" {
				t.Errorf("%s %s without gateway key: %d %s, want 401 gateway_key", rt.method, rt.path, resp.StatusCode, raw)
			}
		}
		resp, raw := api.request(http.MethodGet, "/healthz", "", bearer, "", nil)
		if resp.StatusCode != http.StatusOK || strings.TrimSpace(string(raw)) != `{"status":"ok"}` {
			t.Errorf("/healthz: %d %s, want no counts", resp.StatusCode, raw)
		}
	}
	// The session is untouched by the DELETE attempts.
	if resp, raw := api.initRaw(tok); resp.StatusCode != http.StatusOK {
		t.Errorf("session after refused deletes: %d %s", resp.StatusCode, raw)
	}
}

// The operator key can never become a tenant session token.
func TestOperatorKey_IsNotASessionToken(t *testing.T) {
	t.Parallel()
	api := newTestAPI(t, 5)
	for _, path := range []string{"/mcp", "/media"} {
		resp, raw := api.request(http.MethodPost, path, testGatewayKey, testOperatorKey, "application/json", strings.NewReader(mcpInit))
		if resp.StatusCode != http.StatusUnauthorized || errorCode(raw) != "invalid_token" {
			t.Errorf("POST %s with the operator key: %d %s, want 401 invalid_token", path, resp.StatusCode, raw)
		}
	}
	_, raw := api.request(http.MethodGet, "/sessions", "", testOperatorKey, "", nil)
	if strings.Contains(string(raw), `"id"`) {
		t.Errorf("a session was created: %s", raw)
	}
}

// With OPERATOR_KEY, anonymous /healthz no longer says how many tenants
// the gateway hosts; a request bearing the operator key still sees counts.
func TestOperatorKey_HidesHealthzCounts(t *testing.T) {
	t.Parallel()
	api := newTestAPI(t, 5)
	api.client(newToken(t))

	for _, bearer := range []string{"", "wrong", testGatewayKey} {
		resp, raw := api.request(http.MethodGet, "/healthz", "", bearer, "", nil)
		if resp.StatusCode != http.StatusOK || strings.TrimSpace(string(raw)) != `{"status":"ok"}` {
			t.Errorf("/healthz bearer=%q: %d %s, want 200 {\"status\":\"ok\"}", bearer, resp.StatusCode, raw)
		}
	}

	resp, raw := api.request(http.MethodGet, "/healthz", "", testOperatorKey, "", nil)
	var body struct {
		Status   string         `json:"status"`
		Sessions map[string]int `json:"sessions"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	if resp.StatusCode != http.StatusOK || body.Status != "ok" || body.Sessions["unpaired"] != 1 {
		t.Errorf("/healthz with operator key: %d %s, want counts", resp.StatusCode, raw)
	}
}

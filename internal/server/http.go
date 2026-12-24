package server

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	applog "github.com/angel-manuel/whatsapp-mcp-docker/internal/log"
	"github.com/angel-manuel/whatsapp-mcp-docker/internal/sessions"
)

// GatewayKeyHeader carries the deployment-wide gateway key.
const GatewayKeyHeader = "X-Gateway-Key"

// secret is a configured credential, kept as its SHA-256: comparing digests
// in constant time leaks neither its content nor its length.
type secret struct {
	set bool
	sum [sha256.Size]byte
}

func newSecret(v string) secret {
	return secret{set: v != "", sum: sha256.Sum256([]byte(v))}
}

// matches reports whether got is the secret. An unset secret matches nothing.
func (s secret) matches(got string) bool {
	sum := sha256.Sum256([]byte(got))
	return subtle.ConstantTimeCompare(sum[:], s.sum[:]) == 1 && s.set
}

// matchesBearer reports whether r carries the secret as its bearer token.
func (s secret) matchesBearer(r *http.Request) bool {
	token, ok := bearer(r)
	return ok && s.matches(token)
}

// NewHandler builds the full HTTP surface.
//
// Tenant routes first require X-Gateway-Key to match gatewayKey; only then
// is the bearer token looked at.
//
//   - POST /mcp: the bearer token selects the session. A well-formed token
//     nobody has used yet implicitly creates a fresh, unpaired session.
//   - /mcp (other methods), /media, /media/{sha256}: the bearer token must
//     select an existing session; an unknown one is 401. Media routes never
//     create sessions: a brand-new session has no media to serve and
//     cannot send any, so creating one there would only burn MAX_SESSIONS.
//
// Operator routes, GET /sessions and DELETE /sessions/{id}, exist only with
// an operatorKey and need only "Authorization: Bearer <operatorKey>". That
// bearer is never read as a session token.
//
// /healthz is an unauthenticated liveness probe. It adds per-status session
// counts, never an id, for a request bearing the operator key.
func NewHandler(mgr *sessions.Manager, gatewayKey, operatorKey string, log *slog.Logger) http.Handler {
	h := &handler{mgr: mgr, log: log, operatorKey: newSecret(operatorKey)}
	tenant := http.NewServeMux()
	tenant.HandleFunc("/mcp", h.routeToSession)
	tenant.HandleFunc("/media", h.routeToSession)
	tenant.HandleFunc("/media/", h.routeToSession)
	tenant.HandleFunc("/sessions", h.sessionsRemoved)

	root := http.NewServeMux()
	root.HandleFunc("/healthz", h.healthz)
	root.Handle("/", gatewayKeyGuard(gatewayKey)(tenant))
	if h.operatorKey.set {
		operatorRoutes(root, h.operatorKey, h.listSessions, h.deleteSession)
	}
	return root
}

// operatorRoutes registers the operator API on mux, behind the operator key.
func operatorRoutes(mux *http.ServeMux, key secret, list, del http.HandlerFunc) {
	mux.HandleFunc("GET /sessions", requireOperatorKey(key, list))
	mux.HandleFunc("DELETE /sessions/{id}", requireOperatorKey(key, del))
}

type handler struct {
	mgr *sessions.Manager
	log *slog.Logger
	// operatorKey is OPERATOR_KEY; unset means there is no operator API.
	operatorKey secret
}

// requireOperatorKey answers 401 operator_key unless the request bears the
// operator key.
func requireOperatorKey(key secret, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !key.matchesBearer(r) {
			unauthorized(w, "operator_key", "this operator route needs Authorization: Bearer <OPERATOR_KEY>")
			return
		}
		next(w, r)
	}
}

// gatewayKeyGuard answers 401 unless the request carries the gateway key.
func gatewayKeyGuard(key string) func(http.Handler) http.Handler {
	want := newSecret(key)
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !want.matches(r.Header.Get(GatewayKeyHeader)) {
				writeError(w, http.StatusUnauthorized, "gateway_key",
					"missing or wrong "+GatewayKeyHeader+" header")
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// authTokenGuard answers 401 unless the request bears AUTH_TOKEN. It is the
// only check in personal mode: there is no other token to tell apart.
func authTokenGuard(token string) func(http.Handler) http.Handler {
	want := newSecret(token)
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !want.matchesBearer(r) {
				unauthorized(w, "unauthorized", "missing or wrong bearer token")
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// NewPersonalHandler serves one session to requests bearing authToken, with
// /healthz open as a liveness probe. There is no gateway key, no operator
// API, and no way to create another session.
func NewPersonalHandler(session http.Handler, authToken string) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/mcp", session)
	mux.Handle("/media", session)
	mux.Handle("/media/", session)

	root := http.NewServeMux()
	root.HandleFunc("/healthz", (&handler{}).healthz)
	root.Handle("/", authTokenGuard(authToken)(mux))
	return root
}

// bearer extracts the token from an "Authorization: Bearer <token>" header.
func bearer(r *http.Request) (string, bool) {
	const prefix = "Bearer "
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, prefix) {
		return "", false
	}
	return strings.TrimPrefix(auth, prefix), true
}

func unauthorized(w http.ResponseWriter, code, msg string) {
	w.Header().Set("WWW-Authenticate", `Bearer realm="whatsapp-mcp"`)
	writeError(w, http.StatusUnauthorized, code, msg)
}

// routeToSession resolves the bearer token to a session — creating one on
// POST /mcp — and serves the request with that session's handler.
func (h *handler) routeToSession(w http.ResponseWriter, r *http.Request) {
	token, ok := bearer(r)
	if !ok {
		unauthorized(w, "unauthorized", "missing bearer token")
		return
	}
	if h.operatorKey.matches(token) {
		// Never let the operator credential double as a tenant's session
		// token: that would mint a session keyed by it.
		unauthorized(w, "invalid_token", "the operator key is not a session token")
		return
	}
	create := r.Method == http.MethodPost && r.URL.Path == "/mcp"
	_, inst, err := h.mgr.Resolve(r.Context(), token, create)
	switch {
	case err == nil:
	case errors.Is(err, sessions.ErrInvalidToken):
		unauthorized(w, "invalid_token", "bearer token must be 32-512 characters of A-Z a-z 0-9 - . _ ~ "+
			"and look random; mint it with at least 32 random bytes, base64url-encoded")
		return
	case errors.Is(err, sessions.ErrUnknownToken):
		unauthorized(w, "unauthorized", "unknown bearer token; a session is created by the first POST /mcp")
		return
	case errors.Is(err, sessions.ErrUnavailable):
		writeError(w, http.StatusServiceUnavailable, "session_unavailable",
			"this session failed to open at startup; see the server log")
		return
	case errors.Is(err, sessions.ErrLimit):
		w.Header().Set("Retry-After", "3600")
		writeError(w, http.StatusServiceUnavailable, "session_limit",
			"MAX_SESSIONS reached: this server cannot host another session")
		return
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return // the client went away while its session was being opened
	default:
		h.internalError(w, "sessions.resolve", err)
		return
	}
	if inst == nil || inst.Handler() == nil {
		writeError(w, http.StatusServiceUnavailable, "session_unavailable",
			"this session failed to open; see the server log")
		return
	}
	inst.Handler().ServeHTTP(w, r)
}

func (h *handler) listSessions(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"sessions": h.mgr.List()})
}

// sessionsRemoved answers /sessions for a request that did not reach the
// operator API: 410 for the old POST, and a plain 404 for the rest, which is
// also what hides the API when no operator key is configured.
func (h *handler) sessionsRemoved(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.NotFound(w, r)
		return
	}
	writeError(w, http.StatusGone, "gone",
		"POST /sessions was removed in 0.9: sessions are created implicitly by the first POST /mcp "+
			"with a new bearer token. See \"Upgrading from 0.8\" in README.md")
}

func (h *handler) deleteSession(w http.ResponseWriter, r *http.Request) {
	deleted, err := h.mgr.Delete(r.Context(), r.PathValue("id"))
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, deleted)
	case errors.Is(err, sessions.ErrNotFound):
		writeError(w, http.StatusNotFound, "not_found", "no session with this id")
	default:
		h.internalError(w, "sessions.admin", err)
	}
}

func (h *handler) internalError(w http.ResponseWriter, event string, err error) {
	applog.WithEvent(h.log, event).Error("request failed", slog.String("err", err.Error()))
	writeError(w, http.StatusInternalServerError, "internal", "internal error; see the server log")
}

// healthz reports process liveness. It is 200 whenever the server is up:
// with many sessions, one phone going offline must not mark the whole
// container unhealthy. Per-status counts say how many tenants this gateway
// hosts, so only a request bearing the operator key sees them.
func (h *handler) healthz(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !h.operatorKey.matchesBearer(r) {
		writeJSON(w, http.StatusOK, map[string]any{"status": "ok"})
		return
	}
	counts := map[sessions.Status]int{}
	for _, info := range h.mgr.List() {
		counts[info.Status]++
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "sessions": counts})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	body, err := json.Marshal(v)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, _ = w.Write(append(body, '\n'))
}

func writeError(w http.ResponseWriter, code int, errCode, msg string) {
	writeJSON(w, code, map[string]string{"error": msg, "code": errCode})
}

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

// NewHandler builds the full HTTP surface. Every route except /healthz
// first requires X-Gateway-Key to match gatewayKey; only then is the
// bearer token looked at.
//
//   - POST /mcp: the bearer token selects the session. A well-formed token
//     nobody has used yet implicitly creates a fresh, unpaired session.
//   - /mcp (other methods), /media, /media/{sha256}: the bearer token must
//     select an existing session; an unknown one is 401. Media routes never
//     create sessions: a brand-new session has no media to serve and
//     cannot send any, so creating one there would only burn MAX_SESSIONS.
//   - GET /sessions, DELETE /sessions/{id}: operator listing and removal.
//     POST /sessions is gone (410): sessions are implicit.
//   - /healthz: unauthenticated liveness, with per-status session counts
//     and never an id.
func NewHandler(mgr *sessions.Manager, gatewayKey string, log *slog.Logger) http.Handler {
	h := &handler{mgr: mgr, log: log}
	mux := http.NewServeMux()
	mux.HandleFunc("/mcp", h.routeToSession)
	mux.HandleFunc("/media", h.routeToSession)
	mux.HandleFunc("/media/", h.routeToSession)
	mux.HandleFunc("GET /sessions", h.listSessions)
	mux.HandleFunc("POST /sessions", h.createSessionGone)
	mux.HandleFunc("DELETE /sessions/{id}", h.deleteSession)

	gated := requireGatewayKey(gatewayKey, mux)
	root := http.NewServeMux()
	root.HandleFunc("/healthz", h.healthz)
	root.Handle("/", gated)
	return root
}

type handler struct {
	mgr *sessions.Manager
	log *slog.Logger
}

// requireGatewayKey answers 401 unless the request carries the gateway
// key. Both sides are hashed before the constant-time compare so neither
// the content nor the length of the key leaks through timing.
func requireGatewayKey(key string, next http.Handler) http.Handler {
	want := sha256.Sum256([]byte(key))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got := sha256.Sum256([]byte(r.Header.Get(GatewayKeyHeader)))
		if key == "" || subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
			writeError(w, http.StatusUnauthorized, "gateway_key",
				"missing or wrong "+GatewayKeyHeader+" header")
			return
		}
		next.ServeHTTP(w, r)
	})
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

func (h *handler) createSessionGone(w http.ResponseWriter, _ *http.Request) {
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
// container unhealthy. Per-status counts are included for monitoring; ids
// are not, because this is the one route outside the gateway key.
func (h *handler) healthz(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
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

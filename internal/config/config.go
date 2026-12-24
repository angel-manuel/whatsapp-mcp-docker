// Package config loads and validates runtime configuration from environment
// variables. Every variable documented in REQUIREMENTS.md "Configuration"
// table is resolved here.
package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Transport is the MCP transport mode.
type Transport string

// Transport modes.
const (
	TransportHTTP  Transport = "http"
	TransportStdio Transport = "stdio"
)

// Config is the fully-resolved runtime configuration.
type Config struct {
	Transport Transport
	BindAddr  string
	Port      int
	DataDir   string
	LogLevel  string
	LogFormat string
	// GatewayKey is the deployment-wide key every HTTP request except
	// /healthz must present in X-Gateway-Key. Mandatory in HTTP mode;
	// ignored in stdio mode. Read from GATEWAY_KEY or GATEWAY_KEY_FILE.
	GatewayKey string
	// AuthToken selects personal mode: HTTP serves one session, at the root
	// of DataDir, to requests bearing this token and nothing else. It
	// excludes GatewayKey. Ignored in stdio mode. Read from AUTH_TOKEN or
	// AUTH_TOKEN_FILE.
	AuthToken string
	// OperatorKey turns on the operator routes GET /sessions and DELETE
	// /sessions/{id}, which then need only "Authorization: Bearer <key>",
	// and shows /healthz's session counts to that bearer. Unset, those
	// routes do not exist. HTTP mode only. Read from OPERATOR_KEY or
	// OPERATOR_KEY_FILE.
	OperatorKey string
	// MaxSessions caps how many WhatsApp sessions this process hosts. Each
	// one holds a live websocket and its own database handles.
	MaxSessions int
	// SessionIdleTTL, when positive, deletes sessions idle for this long
	// (see sessions.Manager.Sweep). Zero never deletes them.
	SessionIdleTTL time.Duration
	// DatabaseURL, when set to a postgres:// URL, moves the session registry
	// and every session's whatsmeow store and cache into Postgres, one
	// schema per session. Media still lives under DataDir. Empty keeps
	// everything in SQLite files under DataDir.
	DatabaseURL string
	// LockWait, when positive, makes startup retry the data-dir flock and
	// the Postgres advisory lock for up to this long instead of exiting as
	// soon as another process holds one. In HTTP mode the listener comes up
	// first, so a platform that rolls deploys (start new, then stop old)
	// sees a healthy instance while the old one shuts down. Zero keeps the
	// fail-fast behaviour.
	LockWait time.Duration
	// StdioSession names the single session served in stdio mode, which has
	// no HTTP admin API to create one. It is created on first start.
	StdioSession string
	// legacyAdminToken records that the removed ADMIN_TOKEN variable is
	// still set, so Validate can refuse to start instead of silently
	// ignoring it.
	legacyAdminToken bool
	// authTokenErr is an AUTH_TOKEN / AUTH_TOKEN_FILE problem found while
	// loading, reported by Validate only in HTTP mode.
	authTokenErr error
	// gatewayKeyErr is a GATEWAY_KEY / GATEWAY_KEY_FILE problem found while
	// loading, reported by Validate only in HTTP mode.
	gatewayKeyErr error
	// operatorKeyErr is the same for OPERATOR_KEY / OPERATOR_KEY_FILE.
	operatorKeyErr error
	MTLSCAFile     string
	MTLSCertFile   string
	MTLSKeyFile    string
	PairDeviceName string
	FFmpegPath     string
	EnablePprof    bool

	// MediaMaxBytes caps the total size of the downloaded-media store at
	// {DataDir}/media. Zero disables the cap. Enforced by evicting the
	// least-recently-requested blobs.
	MediaMaxBytes int64
	// MediaTTL evicts downloaded media older than this. Zero disables
	// age-based eviction.
	MediaTTL time.Duration
	// MediaSweepInterval is how often retention runs. A sweep also runs at
	// startup regardless of this value.
	MediaSweepInterval time.Duration
	// MediaMaxUploadBytes caps a single POST /media body. Unlike
	// MediaMaxBytes this is a hard refusal (413), not an eviction trigger:
	// it bounds what one request can push onto the volume between sweeps.
	// Zero means media.DefaultMaxUploadBytes.
	MediaMaxUploadBytes int64
}

// DefaultMediaMaxBytes is the out-of-the-box cap on {DataDir}/media: 1 GiB.
// Media is mostly a re-downloadable cache, so it ships with a bound rather
// than growing until the volume fills.
const DefaultMediaMaxBytes int64 = 1 << 30

// DefaultMediaMaxUploadBytes is the out-of-the-box cap on a single
// POST /media body: 100 MiB. It exists so one oversized request cannot fill
// the volume before the retention sweeper next runs.
const DefaultMediaMaxUploadBytes int64 = 100 << 20

// DefaultMaxSessions is the out-of-the-box cap on hosted sessions.
const DefaultMaxSessions = 20

// MinGatewayKeyLen is the shortest GATEWAY_KEY accepted: 32 characters,
// e.g. `openssl rand -hex 32` (64) comfortably clears it.
const MinGatewayKeyLen = 32

// MinOperatorKeyLen is the shortest OPERATOR_KEY accepted.
const MinOperatorKeyLen = 32

// MinSessionIdleTTL is the shortest non-zero SESSION_IDLE_TTL accepted.
// Below it the sweeper would race ordinary pauses in use.
const MinSessionIdleTTL = time.Hour

// SessionsDir holds one subdirectory per session, each laid out the way
// DATA_DIR itself was before multi-session: session.db, cache.db, media/.
func (c *Config) SessionsDir() string {
	return filepath.Join(c.DataDir, "sessions")
}

// RegistryPath is the SQLite database mapping session ids to token hashes.
func (c *Config) RegistryPath() string {
	return filepath.Join(c.DataDir, "sessions.db")
}

// Load reads the process environment into a Config and validates it.
func Load() (*Config, error) {
	bindAddr, bindAddrSet := lookupNonEmpty("BIND_ADDR")
	if !bindAddrSet {
		bindAddr = "0.0.0.0"
	}
	cfg := &Config{
		Transport:      Transport(strings.ToLower(getEnv("TRANSPORT", "http"))),
		BindAddr:       bindAddr,
		DataDir:        getEnv("DATA_DIR", "/data"),
		LogLevel:       strings.ToLower(getEnv("LOG_LEVEL", "info")),
		LogFormat:      strings.ToLower(getEnv("LOG_FORMAT", "json")),
		DatabaseURL:    os.Getenv("DATABASE_URL"),
		StdioSession:   getEnv("STDIO_SESSION", "default"),
		MTLSCAFile:     os.Getenv("MTLS_CA_FILE"),
		MTLSCertFile:   os.Getenv("MTLS_CERT_FILE"),
		MTLSKeyFile:    os.Getenv("MTLS_KEY_FILE"),
		PairDeviceName: getEnv("WHATSAPP_DEVICE_NAME", "whatsapp-mcp"),
		FFmpegPath:     getEnv("FFMPEG_PATH", "/usr/bin/ffmpeg"),
	}

	_, cfg.legacyAdminToken = lookupNonEmpty("ADMIN_TOKEN")
	cfg.AuthToken, cfg.authTokenErr = loadSecret("AUTH_TOKEN")
	cfg.GatewayKey, cfg.gatewayKeyErr = loadSecret("GATEWAY_KEY")
	cfg.OperatorKey, cfg.operatorKeyErr = loadSecret("OPERATOR_KEY")

	var err error
	if cfg.Port, err = getEnvInt("PORT", 8081); err != nil {
		return nil, err
	}
	if cfg.MaxSessions, err = getEnvInt("MAX_SESSIONS", DefaultMaxSessions); err != nil {
		return nil, err
	}
	if cfg.EnablePprof, err = getEnvBool("ENABLE_PPROF", false); err != nil {
		return nil, err
	}
	if cfg.MediaMaxBytes, err = getEnvInt64("MEDIA_MAX_BYTES", DefaultMediaMaxBytes); err != nil {
		return nil, err
	}
	if cfg.MediaTTL, err = getEnvDuration("MEDIA_TTL", 0); err != nil {
		return nil, err
	}
	if cfg.MediaSweepInterval, err = getEnvDuration("MEDIA_SWEEP_INTERVAL", time.Hour); err != nil {
		return nil, err
	}
	if cfg.MediaMaxUploadBytes, err = getEnvInt64("MEDIA_MAX_UPLOAD_BYTES", DefaultMediaMaxUploadBytes); err != nil {
		return nil, err
	}
	if cfg.SessionIdleTTL, err = getEnvDuration("SESSION_IDLE_TTL", 0); err != nil {
		return nil, err
	}
	if cfg.LockWait, err = getEnvDuration("LOCK_WAIT", 0); err != nil {
		return nil, err
	}

	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// Personal reports whether AUTH_TOKEN selects the single-session HTTP mode.
func (c *Config) Personal() bool {
	return c.Transport == TransportHTTP && c.AuthToken != ""
}

// ErrLegacyAdminToken is returned when the 0.8 ADMIN_TOKEN variable is
// still set. Its job — guarding /sessions — is now done by OPERATOR_KEY,
// which turns those routes on; ignoring it silently could leave an operator
// believing a credential is in force that no longer exists.
var ErrLegacyAdminToken = errors.New("ADMIN_TOKEN was removed in 0.9. Unset it and set GATEWAY_KEY, which every " +
	"tenant request must send as X-Gateway-Key; to keep GET /sessions and DELETE /sessions/{id}, set OPERATOR_KEY; " +
	"see \"Upgrading from 0.8\" in README.md")

// loadSecret reads name or name_FILE (one trailing newline stripped), e.g.
// GATEWAY_KEY or GATEWAY_KEY_FILE. Setting both is an error: which one
// wins would be a guess.
func loadSecret(name string) (string, error) {
	key, keySet := lookupNonEmpty(name)
	path, fileSet := lookupNonEmpty(name + "_FILE")
	switch {
	case keySet && fileSet:
		return "", fmt.Errorf("set %s or %s_FILE, not both", name, name)
	case fileSet:
		raw, err := os.ReadFile(path)
		if err != nil {
			return "", fmt.Errorf("%s_FILE: %w", name, err)
		}
		return strings.TrimSuffix(strings.TrimSuffix(string(raw), "\n"), "\r"), nil
	default:
		return key, nil
	}
}

// Validate enforces invariants that cannot be expressed in the field types.
// In particular: the removed ADMIN_TOKEN is refused by name, and HTTP
// transport rejects the MTLS_* vars outright because no TLS listener exists
// to honour them.
func (c *Config) Validate() error {
	if c.legacyAdminToken {
		return ErrLegacyAdminToken
	}

	switch c.Transport {
	case TransportHTTP, TransportStdio:
	default:
		return fmt.Errorf("TRANSPORT must be %q or %q, got %q",
			TransportHTTP, TransportStdio, c.Transport)
	}

	switch c.LogLevel {
	case "debug", "info", "warn", "error":
	default:
		return fmt.Errorf("LOG_LEVEL must be debug|info|warn|error, got %q", c.LogLevel)
	}

	switch c.LogFormat {
	case "json", "text":
	default:
		return fmt.Errorf("LOG_FORMAT must be json|text, got %q", c.LogFormat)
	}

	if c.Port < 1 || c.Port > 65535 {
		return fmt.Errorf("PORT must be 1-65535, got %d", c.Port)
	}

	if c.DataDir == "" {
		return errors.New("DATA_DIR must not be empty")
	}

	if c.DatabaseURL != "" &&
		!strings.HasPrefix(c.DatabaseURL, "postgres://") &&
		!strings.HasPrefix(c.DatabaseURL, "postgresql://") {
		// Never echo the value: it usually carries a password.
		return errors.New("DATABASE_URL must be a postgres:// or postgresql:// URL")
	}

	if c.MaxSessions < 1 {
		return fmt.Errorf("MAX_SESSIONS must be at least 1, got %d", c.MaxSessions)
	}
	if !ValidSessionID(c.StdioSession) {
		return fmt.Errorf("STDIO_SESSION must match %s, got %q", sessionIDPattern, c.StdioSession)
	}

	if c.MediaMaxBytes < 0 {
		return fmt.Errorf("MEDIA_MAX_BYTES must not be negative, got %d", c.MediaMaxBytes)
	}
	if c.MediaTTL < 0 {
		return fmt.Errorf("MEDIA_TTL must not be negative, got %s", c.MediaTTL)
	}
	if c.MediaSweepInterval < 0 {
		return fmt.Errorf("MEDIA_SWEEP_INTERVAL must not be negative, got %s", c.MediaSweepInterval)
	}
	if c.MediaMaxUploadBytes < 0 {
		return fmt.Errorf("MEDIA_MAX_UPLOAD_BYTES must not be negative, got %d", c.MediaMaxUploadBytes)
	}
	if c.SessionIdleTTL < 0 || (c.SessionIdleTTL > 0 && c.SessionIdleTTL < MinSessionIdleTTL) {
		return fmt.Errorf("SESSION_IDLE_TTL must be 0 (never) or at least %s, got %s",
			MinSessionIdleTTL, c.SessionIdleTTL)
	}

	if c.LockWait < 0 {
		return fmt.Errorf("LOCK_WAIT must not be negative, got %s", c.LockWait)
	}

	if c.Transport == TransportHTTP {
		return c.validateHTTPAuth()
	}
	return nil
}

// mtlsVarsSet names whichever MTLS_* vars carry a value. The vars are still
// read from the environment purely so they can be rejected by name: silently
// ignoring an operator's mTLS config would recreate the false sense of
// security this check exists to remove.
func (c *Config) mtlsVarsSet() []string {
	var set []string
	for _, v := range []struct {
		name, value string
	}{
		{"MTLS_CA_FILE", c.MTLSCAFile},
		{"MTLS_CERT_FILE", c.MTLSCertFile},
		{"MTLS_KEY_FILE", c.MTLSKeyFile},
	} {
		if v.value != "" {
			set = append(set, v.name)
		}
	}
	return set
}

// validateHTTPAuth requires AUTH_TOKEN or a gateway key and rejects the MTLS_* vars,
// which used to look like stronger auth than a bearer token and were in
// fact weaker.
//
// There is no anonymous HTTP mode: with neither, anyone who can reach
// the port could mint sessions by inventing tokens, so the server refuses
// to start rather than serve that.
//
// The check is fatal: nothing in this binary builds a
// tls.Config or calls ServeTLS, so setting the trio previously either killed
// startup deep in the MCP layer (trio alone) or — worse — brought up a
// plaintext listener with no client-certificate check while the operator
// believed they had mutual TLS. Failing here, by name,
// is the only honest answer until a TLS listener exists.
func (c *Config) validateHTTPAuth() error {
	if set := c.mtlsVarsSet(); len(set) > 0 {
		return fmt.Errorf("%s: mTLS is not implemented — this server has no TLS "+
			"listener, so these silently served plaintext. Unset them and terminate "+
			"TLS in a reverse proxy; bearer tokens are the only auth this server enforces",
			strings.Join(set, ", "))
	}
	if err := errors.Join(c.authTokenErr, c.gatewayKeyErr); err != nil {
		return err
	}
	if c.Personal() {
		if c.GatewayKey != "" || c.OperatorKey != "" || c.operatorKeyErr != nil {
			return errors.New("AUTH_TOKEN serves one personal session and cannot be combined with GATEWAY_KEY " +
				"or OPERATOR_KEY, which are for hosting many; unset one side")
		}
		return nil
	}
	if c.GatewayKey == "" {
		return errors.New("TRANSPORT=http needs AUTH_TOKEN (one personal session, sent as a bearer token) or " +
			"GATEWAY_KEY (many sessions, sent as X-Gateway-Key). Generate either with `openssl rand -hex 32`; " +
			"AUTH_TOKEN_FILE and GATEWAY_KEY_FILE read it from a file")
	}
	if len(c.GatewayKey) < MinGatewayKeyLen {
		// Never echo the value.
		return fmt.Errorf("GATEWAY_KEY must be at least %d characters, got %d; generate one with `openssl rand -hex 32`",
			MinGatewayKeyLen, len(c.GatewayKey))
	}
	return c.validateOperatorKey()
}

// validateOperatorKey checks the optional OPERATOR_KEY. It must not equal
// the gateway key: the point of it is a credential tenants do not hold.
func (c *Config) validateOperatorKey() error {
	if c.operatorKeyErr != nil {
		return c.operatorKeyErr
	}
	if c.OperatorKey == "" {
		return nil
	}
	if len(c.OperatorKey) < MinOperatorKeyLen {
		// Never echo the value.
		return fmt.Errorf("OPERATOR_KEY must be at least %d characters, got %d; generate one with `openssl rand -hex 32`",
			MinOperatorKeyLen, len(c.OperatorKey))
	}
	if c.OperatorKey == c.GatewayKey {
		return errors.New("OPERATOR_KEY must differ from GATEWAY_KEY: every tenant request carries the gateway key, " +
			"so reusing it would protect the operator routes with nothing")
	}
	return nil
}

func getEnv(key, def string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}
	return def
}

// lookupNonEmpty returns the env var value and whether it was both set and
// non-empty. An empty value is treated the same as unset for "explicit-ness".
func lookupNonEmpty(key string) (string, bool) {
	v, ok := os.LookupEnv(key)
	if !ok || v == "" {
		return "", false
	}
	return v, true
}

func getEnvInt(key string, def int) (int, error) {
	v, ok := os.LookupEnv(key)
	if !ok || v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", key, err)
	}
	return n, nil
}

func getEnvInt64(key string, def int64) (int64, error) {
	v, ok := os.LookupEnv(key)
	if !ok || v == "" {
		return def, nil
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", key, err)
	}
	return n, nil
}

// getEnvDuration parses a Go duration string ("30m", "168h", "0").
func getEnvDuration(key string, def time.Duration) (time.Duration, error) {
	v, ok := os.LookupEnv(key)
	if !ok || v == "" {
		return def, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", key, err)
	}
	return d, nil
}

func getEnvBool(key string, def bool) (bool, error) {
	v, ok := os.LookupEnv(key)
	if !ok || v == "" {
		return def, nil
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return false, fmt.Errorf("%s: %w", key, err)
	}
	return b, nil
}

// sessionIDPattern is the shape of a session id. It doubles as a directory
// name under SessionsDir, so it admits no separators, dots or uppercase
// (case-insensitive filesystems would otherwise alias two ids).
const sessionIDPattern = `^[a-z0-9][a-z0-9_-]{0,62}$`

var sessionIDRe = regexp.MustCompile(sessionIDPattern)

// ValidSessionID reports whether id is an acceptable session id.
func ValidSessionID(id string) bool { return sessionIDRe.MatchString(id) }

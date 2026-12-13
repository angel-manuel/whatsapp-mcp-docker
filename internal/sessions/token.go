// Package sessions hosts many WhatsApp sessions in one process. Each session
// is one linked phone with its own bearer token and its own data directory
// (session.db, cache.db, media/), so nothing a session stores is reachable
// through another session's token.
//
// Sessions are implicit: the gateway in front of this server mints a token
// per tenant, and the first POST /mcp carrying an unknown (but well-formed)
// token creates an empty, unpaired session for it. The token itself is
// never persisted: the registry keeps only its SHA-256. Tokens must carry
// at least 32 characters of a URL-safe alphabet, so a fast hash is
// sufficient — there is no low-entropy secret for a slow KDF to protect —
// and a lookup by hash needs no constant-time comparison, since the
// attacker controls the hash input, not the bytes being compared.
package sessions

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
)

// tokenBytes is the entropy of a token minted by NewToken.
const tokenBytes = 32

// Token shape limits. MinTokenLen admits 32 hex characters (128 bits) and
// anything longer; MaxTokenLen only bounds what gets hashed per request.
const (
	MinTokenLen = 32
	MaxTokenLen = 512
	// minDistinctTokenChars rejects tokens that are long but obviously not
	// random ("aaaa…", "0000…", "abab…"). A random 32-character hex token
	// has fewer than 8 distinct characters with probability ~4e-8, so this
	// never bites a real one.
	minDistinctTokenChars = 8
)

// TokenHash is the SHA-256 of a session token: the only form of it stored.
type TokenHash [sha256.Size]byte

// NewToken returns a fresh random token: 32 bytes, base64url, no padding.
// The gateway mints its own tokens; this is for tests and local tooling.
func NewToken() (string, error) {
	b := make([]byte, tokenBytes)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("sessions: generate token: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// HashToken returns the stored form of token.
func HashToken(token string) TokenHash {
	return sha256.Sum256([]byte(token))
}

// ValidTokenShape reports whether token is acceptable as a session token:
// MinTokenLen..MaxTokenLen characters from the RFC 3986 unreserved set
// (A-Z a-z 0-9 - . _ ~), with at least minDistinctTokenChars distinct
// characters. Anything else is rejected before it is hashed or looked up,
// so a typo'd short token never silently creates a session.
func ValidTokenShape(token string) bool {
	if len(token) < MinTokenLen || len(token) > MaxTokenLen {
		return false
	}
	var seen [128]bool
	distinct := 0
	for i := 0; i < len(token); i++ {
		c := token[i]
		if !unreserved(c) {
			return false
		}
		if !seen[c] {
			seen[c] = true
			distinct++
		}
	}
	return distinct >= minDistinctTokenChars
}

func unreserved(c byte) bool {
	switch {
	case 'A' <= c && c <= 'Z', 'a' <= c && c <= 'z', '0' <= c && c <= '9':
		return true
	case c == '-', c == '.', c == '_', c == '~':
		return true
	}
	return false
}

// sessionIDDomain separates the id derivation from the stored hash, so an
// id seen in a log or in GET /sessions reveals no bits of the stored hash.
const sessionIDDomain = "whatsapp-mcp/session-id\x00"

// SessionIDForToken derives the id of the session a token selects: "t"
// followed by 128 bits of a domain-separated SHA-256 of the token, in hex
// (33 characters). It is deterministic — the same token always lands on
// the same directory and Postgres schema — and it satisfies
// config.ValidSessionID. Ids are internal: tenants never see or choose them.
func SessionIDForToken(token string) string {
	sum := sha256.Sum256([]byte(sessionIDDomain + token))
	return "t" + hex.EncodeToString(sum[:16])
}

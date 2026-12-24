// Package auth implements admin tokens, sessions and rate limiting.
package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"strings"
	"sync"
	"time"
)

// NewToken generates 32 random bytes and returns the raw token (hex) and
// its SHA-256 hash (hex). Used by `svcmap token new`.
func NewToken() (raw, hash string, err error) {
	buf := make([]byte, 32)
	if _, err = rand.Read(buf); err != nil {
		return "", "", err
	}
	raw = hex.EncodeToString(buf)
	// The stored hash must be SHA-256 of the raw token STRING, matching
	// Tokens.Matches.
	sum := sha256.Sum256([]byte(raw))
	return raw, hex.EncodeToString(sum[:]), nil
}

// NewTokenFromSeed derives a deterministic token from a seed string.
// Intended for tests and scripted environments only — NOT for production
// secrets (the seed space is unbounded but the derivation is public).
func NewTokenFromSeed(seed string) (raw, hash string) {
	sum := sha256.Sum256([]byte("svcmap-seed:" + seed))
	raw = hex.EncodeToString(sum[:])
	inner := sha256.Sum256([]byte(raw))
	return raw, hex.EncodeToString(inner[:])
}

// Tokens holds the accepted admin token hashes (ADMIN_TOKEN_HASHES).
type Tokens struct {
	hashes [][sha256.Size]byte
}

// NewTokens parses a comma-separated list of hex SHA-256 hashes.
func NewTokens(envValue string) (*Tokens, error) {
	t := &Tokens{}
	for _, part := range strings.Split(envValue, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		b, err := hex.DecodeString(part)
		if err != nil || len(b) != sha256.Size {
			return nil, &TokensError{Part: part}
		}
		var sum [sha256.Size]byte
		copy(sum[:], b)
		t.hashes = append(t.hashes, sum)
	}
	if len(t.hashes) == 0 {
		return nil, &TokensError{Part: envValue}
	}
	return t, nil
}

// TokensError reports an invalid ADMIN_TOKEN_HASHES value.
type TokensError struct{ Part string }

func (e *TokensError) Error() string {
	return "ADMIN_TOKEN_HASHES: invalid hex sha256 entry: " + e.Part
}

// Matches reports whether raw is one of the accepted tokens. All hashes are
// compared to avoid leaking which position matched.
func (t *Tokens) Matches(raw string) bool {
	sum := sha256.Sum256([]byte(raw))
	var match int
	for _, h := range t.hashes {
		match |= subtle.ConstantTimeCompare(sum[:], h[:])
	}
	return match == 1
}

// Sessions stores session ids (hashed) in SQLite with a TTL.
type Sessions struct {
	db  *sql.DB
	ttl time.Duration
}

// NewSessions creates the session store; ttl comes from SESSION_TTL.
func NewSessions(d *sql.DB, ttl time.Duration) *Sessions {
	return &Sessions{db: d, ttl: ttl}
}

// TTL returns the session lifetime.
func (s *Sessions) TTL() time.Duration { return s.ttl }

// Create makes a new session and returns the raw cookie value.
func (s *Sessions) Create() (string, time.Time, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", time.Time{}, err
	}
	raw := hex.EncodeToString(buf)
	sum := sha256.Sum256(buf)
	now := time.Now()
	expires := now.Add(s.ttl)
	_, err := s.db.Exec(
		`INSERT INTO sessions (id_hash, created_at, expires_at) VALUES (?, ?, ?)
		 ON CONFLICT(id_hash) DO UPDATE SET expires_at = excluded.expires_at`,
		sum[:], now.Unix(), expires.Unix())
	if err != nil {
		return "", time.Time{}, err
	}
	return raw, expires, nil
}

// Valid reports whether the cookie value maps to a live session.
func (s *Sessions) Valid(raw string) bool {
	buf, err := hex.DecodeString(raw)
	if err != nil || len(buf) != 32 {
		return false
	}
	sum := sha256.Sum256(buf)
	var expires int64
	err = s.db.QueryRow(`SELECT expires_at FROM sessions WHERE id_hash = ?`, sum[:]).Scan(&expires)
	if err != nil {
		return false
	}
	return expires > time.Now().Unix()
}

// Delete removes a session (logout).
func (s *Sessions) Delete(raw string) {
	buf, err := hex.DecodeString(raw)
	if err != nil || len(buf) != 32 {
		return
	}
	sum := sha256.Sum256(buf)
	_, _ = s.db.Exec(`DELETE FROM sessions WHERE id_hash = ?`, sum[:])
}

// Cleanup removes expired sessions.
func (s *Sessions) Cleanup() {
	_, _ = s.db.Exec(`DELETE FROM sessions WHERE expires_at <= ?`, time.Now().Unix())
}

// Limiter is a sliding-window per-key rate limiter.
type Limiter struct {
	mu     sync.Mutex
	max    int
	window time.Duration
	hits   map[string][]time.Time
}

// NewLimiter allows at most max events per window per key.
func NewLimiter(max int, window time.Duration) *Limiter {
	return &Limiter{max: max, window: window, hits: make(map[string][]time.Time)}
}

// Allow reports whether the key may proceed now.
func (l *Limiter) Allow(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	cutoff := now.Add(-l.window)
	kept := l.hits[key][:0]
	for _, t := range l.hits[key] {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	if len(kept) >= l.max {
		l.hits[key] = kept
		return false
	}
	l.hits[key] = append(kept, now)
	if len(l.hits) > 4096 { // bounded memory
		for k, v := range l.hits {
			if len(v) == 0 || v[len(v)-1].Before(cutoff) {
				delete(l.hits, k)
			}
		}
	}
	return true
}

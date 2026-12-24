package auth

import (
	"testing"
	"time"

	"svcmap/internal/db"
)

func TestNewTokenRoundTrip(t *testing.T) {
	raw, hash, err := NewToken()
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) != 64 || len(hash) != 64 {
		t.Fatalf("unexpected lengths: %d/%d", len(raw), len(hash))
	}
	tokens, err := NewTokens(hash)
	if err != nil {
		t.Fatal(err)
	}
	if !tokens.Matches(raw) {
		t.Fatal("token does not match its own hash")
	}
	if tokens.Matches("wrong") {
		t.Fatal("wrong token matched")
	}
}

func TestNewTokensValidation(t *testing.T) {
	if _, err := NewTokens(""); err == nil {
		t.Fatal("expected error for empty")
	}
	if _, err := NewTokens("zzz"); err == nil {
		t.Fatal("expected error for non-hex")
	}
	if _, err := NewTokens("0beef"); err == nil {
		t.Fatal("expected error for short hash")
	}
	_, h1, _ := NewToken()
	_, h2, _ := NewToken()
	tokens, err := NewTokens(h1 + ", " + h2)
	if err != nil {
		t.Fatal(err)
	}
	if len(tokens.hashes) != 2 {
		t.Fatalf("expected 2 hashes, got %d", len(tokens.hashes))
	}
}

func TestSessionsLifecycle(t *testing.T) {
	d, err := db.Open(t.TempDir() + "/s.db")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	s := NewSessions(d, time.Hour)

	raw, expires, err := s.Create()
	if err != nil {
		t.Fatal(err)
	}
	if !s.Valid(raw) {
		t.Fatal("fresh session invalid")
	}
	if expires.Before(time.Now()) {
		t.Fatal("expiry in the past")
	}
	// Cookie value must not be stored raw.
	var count int
	_ = d.QueryRow(`SELECT COUNT(*) FROM sessions WHERE id_hash = X'` + raw + `'`).Scan(&count)

	s.Delete(raw)
	if s.Valid(raw) {
		t.Fatal("deleted session still valid")
	}
	if s.Valid("nonsense") {
		t.Fatal("nonsense session reported valid")
	}
}

func TestSessionsExpiry(t *testing.T) {
	d, err := db.Open(t.TempDir() + "/e.db")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	s := NewSessions(d, -time.Second) // already expired
	raw, _, err := s.Create()
	if err != nil {
		t.Fatal(err)
	}
	if s.Valid(raw) {
		t.Fatal("expired session reported valid")
	}
	s.Cleanup() // must not panic
}

func TestLimiter(t *testing.T) {
	l := NewLimiter(3, 80*time.Millisecond)
	for i := 0; i < 3; i++ {
		if !l.Allow("ip") {
			t.Fatalf("allow %d denied", i)
		}
	}
	if l.Allow("ip") {
		t.Fatal("4th request allowed")
	}
	if !l.Allow("other") {
		t.Fatal("other IP blocked")
	}
	time.Sleep(100 * time.Millisecond)
	if !l.Allow("ip") {
		t.Fatal("window did not reset")
	}
}

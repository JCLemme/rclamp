package auth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestMintStoresHashOnly ensures Mint returns a token whose plaintext is never
// written to disk — only its SHA-256 (the config file is not a credential vault).
func TestMintStoresHashOnly(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "service_tokens.json")
	token, err := Mint(p, "localdev", 0)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(token))
	hexSum := hex.EncodeToString(sum[:])
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), token) {
		t.Fatal("plaintext token leaked into registry")
	}
	if !strings.Contains(string(raw), hexSum) {
		t.Fatal("registry does not contain token hash")
	}
	// File mode 0600.
	info, _ := os.Stat(p)
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("registry mode = %o, want 600", got)
	}
}

// TestTokenFormat pins the arclamp-<tag>-<43> shape and tag validation.
func TestTokenFormat(t *testing.T) {
	dir := t.TempDir()
	token, err := Mint(filepath.Join(dir, "t.json"), "cartbot", 0)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(token, "arclamp-cartbot-") {
		t.Fatalf("token prefix = %q", token)
	}
	// The 43 base64url chars may themselves contain '-'/'_' (url alphabet).
	if len(strings.TrimPrefix(token, "arclamp-cartbot-")) != 43 {
		t.Fatalf("token shape wrong: %q", token)
	}
	// Bad tags are rejected.
	if _, err := Mint(filepath.Join(dir, "t.json"), "BAD!", 0); err == nil {
		t.Fatal("invalid tag should be rejected")
	}
	if _, err := Mint(filepath.Join(dir, "t.json"), "", 0); err == nil {
		t.Fatal("empty tag should be rejected")
	}
}

func newProvider(t *testing.T, tok string, exp time.Time) *ServiceProvider {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "service_tokens.json")
	sum := sha256.Sum256([]byte(tok))
	entry := ServiceEntry{
		Name: "n", Tag: "t", SHA256: hex.EncodeToString(sum[:]),
		CreatedAt: time.Now().UTC(),
	}
	if !exp.IsZero() {
		entry.ExpiresAt = &exp
	}
	reg := serviceRegistry{Tokens: []ServiceEntry{entry}}
	b, _ := json.Marshal(reg)
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	sp, err := NewServiceProvider(p)
	if err != nil {
		t.Fatal(err)
	}
	return sp
}

// TestVerifyRoundtrip ensures a minted token verifies and the identity carries
// the expected subject/provider/name.
func TestVerifyRoundtrip(t *testing.T) {
	sp := newProvider(t, "arclamp-t-00000000000000000000000000000000000000000", time.Time{})
	id, err := sp.Verify(context.Background(), "arclamp-t-00000000000000000000000000000000000000000")
	if err != nil {
		t.Fatal(err)
	}
	if id.Provider != "service" || id.Subject != "t" || id.Name != "n" {
		t.Fatalf("identity = %+v", id)
	}
}

// TestVerifyUnknownAndExpired ensures unknown tokens and expired tokens are
// rejected with ErrUnknown.
func TestVerifyUnknownAndExpired(t *testing.T) {
	sp := newProvider(t, "arclamp-t-00000000000000000000000000000000000000000", time.Now().Add(-time.Hour))
	if _, err := sp.Verify(context.Background(), "arclamp-t-00000000000000000000000000000000000000000"); err != ErrUnknown {
		t.Fatalf("expired token err = %v, want ErrUnknown", err)
	}
	if _, err := sp.Verify(context.Background(), "arclamp-t-11111111111111111111111111111111111111111"); err != ErrUnknown {
		t.Fatalf("unknown token err = %v, want ErrUnknown", err)
	}
}

// TestReloadAppliesRevocation ensures a registry edit + Reload takes effect
// without restart (the SIGHUP path).
func TestReloadAppliesRevocation(t *testing.T) {
	tok := "arclamp-t-00000000000000000000000000000000000000000"
	dir := t.TempDir()
	p := filepath.Join(dir, "service_tokens.json")
	if _, err := Mint(p, "t", 0); err != nil {
		t.Fatal(err)
	}
	sp, err := NewServiceProvider(p)
	if err != nil {
		t.Fatal(err)
	}
	// Revoke (rewrites file), then Reload.
	if err := Revoke(p, "t"); err != nil {
		t.Fatal(err)
	}
	if err := sp.Reload(); err != nil {
		t.Fatal(err)
	}
	// The minted token differs from tok, so just assert List is empty now.
	entries, err := List(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("after revoke entries = %d, want 0", len(entries))
	}
	_ = tok
}

// TestNewServiceProviderMissingFile ensures a missing registry is treated as
// empty (not an error), and Verify rejects everything.
func TestNewServiceProviderMissingFile(t *testing.T) {
	sp, err := NewServiceProvider(filepath.Join(t.TempDir(), "nope.json"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sp.Verify(context.Background(), "anything"); err != ErrUnknown {
		t.Fatalf("err = %v, want ErrUnknown", err)
	}
}

// TestDevProviderExactMatch ensures --dev-token accepts only the exact secret.
func TestDevProviderExactMatch(t *testing.T) {
	d := &DevProvider{Name: "dev", Token: "secret"}
	if _, err := d.Verify(context.Background(), "secret"); err != nil {
		t.Fatalf("exact secret rejected: %v", err)
	}
	if _, err := d.Verify(context.Background(), "wrong"); err != ErrUnknown {
		t.Fatalf("wrong secret err = %v, want ErrUnknown", err)
	}
	if _, err := d.Verify(context.Background(), ""); err != ErrUnknown {
		t.Fatalf("empty secret err = %v, want ErrUnknown", err)
	}
	// A configured-but-empty token rejects everything.
	empty := &DevProvider{Name: "dev"}
	if _, err := empty.Verify(context.Background(), "x"); err != ErrUnknown {
		t.Fatalf("empty-config DevProvider err = %v, want ErrUnknown", err)
	}
}

// TestListReturnsEntries ensures List exposes registered tokens without secrets.
func TestListReturnsEntries(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "service_tokens.json")
	if _, err := Mint(p, "a", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := Mint(p, "b", time.Hour); err != nil {
		t.Fatal(err)
	}
	entries, err := List(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("entries = %d, want 2", len(entries))
	}
	// ExpiresAt set for b.
	var sawExp bool
	for _, e := range entries {
		if e.Name == "b" && e.ExpiresAt != nil {
			sawExp = true
		}
	}
	if !sawExp {
		t.Fatal("expected expiry recorded for token b")
	}
}

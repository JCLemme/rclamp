package auth

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func newStore(t *testing.T) *TokenStore {
	t.Helper()
	dir := t.TempDir()
	reg := filepath.Join(dir, "service_tokens.json")
	key := filepath.Join(dir, "token.key")
	if err := os.WriteFile(key, []byte("test-key-0123456789abcdef"), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := NewTokenStore(reg, key)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// TestMintStoresHashOnly ensures Mint returns a token whose plaintext is never
// written to disk — only its SHA-256 (the config file is not a credential vault).
func TestMintStoresHashOnly(t *testing.T) {
	s := newStore(t)
	tok, entry, err := s.Mint("site", 0, nil, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(s.path)
	if strings.Contains(string(raw), tok) {
		t.Fatal("plaintext token stored in registry")
	}
	if !strings.Contains(string(raw), entry.SHA256) {
		t.Fatal("sha256 missing from registry")
	}
}

// TestTokenFormat pins the arclamp-<tag>-<43> shape and name validation.
func TestTokenFormat(t *testing.T) {
	s := newStore(t)
	tok, _, err := s.Mint("bad name!", 0, nil, nil, "")
	if err == nil {
		t.Fatal("want error for invalid name")
	}
	tok, _, err = s.Mint("demo", 0, nil, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(tok, "arclamp-demo-") {
		t.Fatalf("token = %q, want arclamp-demo- prefix", tok)
	}
	if len(tok) != len("arclamp-demo-")+43 {
		t.Fatalf("token length = %d, want %d", len(tok), len("arclamp-demo-")+43)
	}
}

// TestVerifyRoundtrip ensures a minted token verifies, claims survive, and a
// token with no permissions is full access.
func TestVerifyRoundtrip(t *testing.T) {
	s := newStore(t)
	tok, entry, err := s.Mint("site", 0, []string{"control"}, []string{"prod"}, "")
	if err != nil {
		t.Fatal(err)
	}
	id, err := s.Verify(context.Background(), tok)
	if err != nil {
		t.Fatal(err)
	}
	if id.Subject() != "site" || id.Name() != "site" {
		t.Errorf("subject/name = %q/%q, want site/site", id.Subject(), id.Name())
	}
	if id.TokenID() != entry.ID {
		t.Errorf("token id = %q, want %q", id.TokenID(), entry.ID)
	}
	if !id.HasPerm("control") || id.HasPerm("mint") {
		t.Errorf("HasPerm wrong: control=%v mint=%v, want control-only", id.HasPerm("control"), id.HasPerm("mint"))
	}
	pub := ToPublic(entry)
	if pub.ID != entry.ID || len(pub.Permissions) != 1 || pub.Permissions[0] != "control" {
		t.Errorf("public projection = %+v, want id/perms carried", pub)
	}
	fullTok, _, _ := s.Mint("ops", 0, nil, nil, "")
	fullID, err := s.Verify(context.Background(), fullTok)
	if err != nil {
		t.Fatal(err)
	}
	if !fullID.HasPerm("mint") {
		t.Error("no-permissions token must be full access (HasPerm true)")
	}
}

// TestVerifyUnknownAndExpired ensures unknown and expired tokens return ErrUnknown.
func TestVerifyUnknownAndExpired(t *testing.T) {
	s := newStore(t)
	if _, err := s.Verify(context.Background(), "arclamp-nope-AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"); err != ErrUnknown {
		t.Fatalf("unknown token err = %v, want ErrUnknown", err)
	}
	tok, _, err := s.Mint("temp", time.Nanosecond, nil, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Millisecond)
	if _, err := s.Verify(context.Background(), tok); err != ErrUnknown {
		t.Fatalf("expired token err = %v, want ErrUnknown", err)
	}
}

// TestVerifyTamperedClaimsFailClosed ensures editing an entry's claims without
// the signing key breaks verification (fails closed) instead of widening.
func TestVerifyTamperedClaimsFailClosed(t *testing.T) {
	s := newStore(t)
	tok, _, err := s.Mint("site", 0, []string{"control"}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	// Edit the registry entry's claims as an attacker with file write would:
	// parse, change permissions, re-write. Without the signing key this must
	// break verification (fails closed), not widen the grant.
	raw, _ := os.ReadFile(s.path)
	var reg Entries
	if err := json.Unmarshal(raw, &reg); err != nil {
		t.Fatal(err)
	}
	reg.Tokens[0].Permissions = []string{"mint"}
	out, _ := json.MarshalIndent(reg, "", "  ")
	if err := os.WriteFile(s.path, append(out, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.Reload(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Verify(context.Background(), tok); err != ErrUnknown {
		t.Fatalf("tampered token err = %v, want ErrUnknown (fails closed)", err)
	}
}

// TestReloadAppliesRevocation ensures a registry edit + Reload takes effect
// without restart (the SIGHUP path).
func TestReloadAppliesRevocation(t *testing.T) {
	dir := t.TempDir()
	reg := filepath.Join(dir, "service_tokens.json")
	key := filepath.Join(dir, "token.key")
	if err := os.WriteFile(key, []byte("test-key-0123456789abcdef"), 0o600); err != nil {
		t.Fatal(err)
	}
	s1, err := NewTokenStore(reg, key)
	if err != nil {
		t.Fatal(err)
	}
	tok, entry, err := s1.Mint("site", 0, nil, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s1.Revoke(entry.ID); err != nil {
		t.Fatal(err)
	}
	// A fresh store (reload path) must also reject the revoked token.
	s2, err := NewTokenStore(reg, key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s2.Verify(context.Background(), tok); err != ErrUnknown {
		t.Fatalf("revoked token after reload err = %v, want ErrUnknown", err)
	}
}

// TestRevokeCascade ensures revoking a token also revokes every descendant in
// the minted_by tree, while unrelated tokens survive.
func TestRevokeCascade(t *testing.T) {
	s := newStore(t)
	rootTok, rootE, _ := s.Mint("root", 0, nil, nil, "")
	midTok, midE, _ := s.Mint("mid", 0, nil, nil, rootE.ID)
	leafTok, leafE, _ := s.Mint("leaf", 0, nil, nil, midE.ID)
	otherTok, otherE, _ := s.Mint("other", 0, nil, nil, "")

	revoked, err := s.Revoke(midE.ID)
	if err != nil {
		t.Fatal(err)
	}
	assertIDs := func(got []TokenID, want ...TokenID) {
		t.Helper()
		if len(got) != len(want) {
			t.Fatalf("revoked = %v, want %v", got, want)
		}
		for _, w := range want {
			found := false
			for _, g := range got {
				if g == w {
					found = true
				}
			}
			if !found {
				t.Fatalf("revoked %v missing %v", got, w)
			}
		}
	}
	assertIDs(revoked, midE.ID, leafE.ID)

	// mid and leaf are dead; root and other still verify.
	if _, err := s.Verify(context.Background(), midTok); err != ErrUnknown {
		t.Errorf("mid token still valid after revoke")
	}
	if _, err := s.Verify(context.Background(), leafTok); err != ErrUnknown {
		t.Errorf("leaf token still valid after ancestor revoke")
	}
	if _, err := s.Verify(context.Background(), rootTok); err != nil {
		t.Errorf("unrelated root token failed: %v", err)
	}
	if _, err := s.Verify(context.Background(), otherTok); err != nil {
		t.Errorf("unrelated other token failed: %v", err)
	}
	_ = otherE
}

// TestMissingKeyFailsBoot ensures NewTokenStore errors when the signing key is
// absent (claims cannot be verified without it).
func TestMissingKeyFailsBoot(t *testing.T) {
	dir := t.TempDir()
	if _, err := NewTokenStore(filepath.Join(dir, "reg.json"), filepath.Join(dir, "nope.key")); err == nil {
		t.Fatal("want boot error for missing key")
	}
}

// TestDevProviderExactMatch ensures --dev-token accepts only the exact secret
// and is full access (has mint).
func TestDevProviderExactMatch(t *testing.T) {
	d := &DevProvider{Name: "dev", Token: "sekret"}
	if _, err := d.Verify(context.Background(), "wrong"); err != ErrUnknown {
		t.Fatalf("wrong token err = %v, want ErrUnknown", err)
	}
	id, err := d.Verify(context.Background(), "sekret")
	if err != nil {
		t.Fatal(err)
	}
	if !id.HasPerm("mint") {
		t.Error("dev token must be full access")
	}
}

// TestMintRejectsNegativeExpiry pins item e: a negative expiry must be
// rejected outright — it used to silently mint a *never-expiring* token, the
// exact opposite of the caller's intent.
func TestMintRejectsNegativeExpiry(t *testing.T) {
	store := newStore(t)
	if _, _, err := store.Mint("neg", -time.Hour, nil, nil, ""); err == nil {
		t.Fatal("Mint with negative expiry succeeded, want error")
	} else if !errors.Is(err, ErrBadExpiry) {
		t.Fatalf("error = %v, want ErrBadExpiry", err)
	}
	if _, _, err := store.Mint("zero", 0, nil, nil, ""); err != nil {
		t.Fatalf("Mint with zero expiry (permanent) failed: %v", err)
	}
	// An already-minted negative is impossible; a positive expiry still works.
	tok, ent, err := store.Mint("ok", time.Hour, nil, nil, "")
	if err != nil {
		t.Fatalf("Mint positive expiry: %v", err)
	}
	if tok == "" || ent.ExpiresAt == nil {
		t.Fatal("positive expiry entry missing ExpiresAt")
	}
}

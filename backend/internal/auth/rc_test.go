package auth

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// TestRCExpiredCacheReintrospects ensures a cached RC identity is not served
// forever: once the bound expiry (min of claim exp and ttl) passes, Verify
// re-introspects instead of returning the stale entry.
func TestRCExpiredCacheReintrospects(t *testing.T) {
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"active": true, "sub": "u1", "email": "u1@rc",
			"exp": time.Now().Add(10 * time.Minute).Unix(), // claim exp far off
		})
	}))
	defer srv.Close()

	// Tiny TTL so the min(exp, ttl) bound expires quickly.
	p := NewRCProvider(RCConfig{IntrospectionURL: srv.URL, CacheTTL: 80 * time.Millisecond})

	// First verify introspects and caches a live entry.
	if _, err := p.Verify(context.Background(), "tok-1"); err != nil {
		t.Fatalf("first verify: %v", err)
	}
	// Immediate second call: live cache hit, no new introspection.
	if _, err := p.Verify(context.Background(), "tok-1"); err != nil {
		t.Fatalf("cached verify: %v", err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("introspection calls = %d after cache hit, want 1", got)
	}

	// Wait past the ttl bound, then verify: the expired cache is dropped and
	// re-introspection occurs.
	time.Sleep(150 * time.Millisecond)
	if _, err := p.Verify(context.Background(), "tok-1"); err != nil {
		t.Fatalf("post-expiry verify: %v", err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("introspection calls = %d after expiry, want 2", got)
	}
}

// TestRCOutageFailsClosed ensures a provider outage (network/AS failure) is
// reported as an error, never degraded to ErrUnknown (a failed introspection
// must fail closed, not authenticate-by-absence).
func TestRCOutageFailsClosed(t *testing.T) {
	// Unstarted listener: connection refused.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	url := srv.URL
	srv.Close() // now down
	p := NewRCProvider(RCConfig{IntrospectionURL: url, CacheTTL: time.Minute})
	if _, err := p.Verify(context.Background(), "tok-outage"); err == nil {
		t.Fatal("expected error on introspection outage")
	}
}

// TestRCInactiveToken returns ErrUnknown for an active:false introspection.
func TestRCInactiveToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"active": false})
	}))
	defer srv.Close()
	p := NewRCProvider(RCConfig{IntrospectionURL: srv.URL, CacheTTL: time.Minute})
	if _, err := p.Verify(context.Background(), "tok-inactive"); err != ErrUnknown {
		t.Fatalf("err = %v, want ErrUnknown", err)
	}
}

// TestRCCachedSurvivesOutage ensures a cached identity keeps authenticating
// when the AS is down (cached identities succeed; only uncached fail closed).
func TestRCCachedSurvivesOutage(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"active": true, "sub": "u1", "email": "u1@rc",
			"exp": time.Now().Add(10 * time.Minute).Unix(),
		})
	}))
	p := NewRCProvider(RCConfig{IntrospectionURL: srv.URL, CacheTTL: time.Minute})
	// Prime the cache.
	if _, err := p.Verify(context.Background(), "tok-cached"); err != nil {
		t.Fatal(err)
	}
	// AS goes down.
	srv.Close()
	// Cached identity still authenticates.
	if _, err := p.Verify(context.Background(), "tok-cached"); err != nil {
		t.Fatalf("cached verify failed after outage: %v", err)
	}
}

// TestRCNon200FailsClosed ensures an AS response with a non-200 status (401
// bad client creds, 5xx) is a provider outage that fails closed as an error,
// never degraded to ErrUnknown (which would assert the token is merely
// absent/expired and mask the AS failure).
func TestRCNon200FailsClosed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "nope", http.StatusInternalServerError)
	}))
	defer srv.Close()
	p := NewRCProvider(RCConfig{IntrospectionURL: srv.URL, CacheTTL: time.Minute})
	if _, err := p.Verify(context.Background(), "tok-status"); err == nil {
		t.Fatal("expected error for non-200 introspection status")
	} else if err == ErrUnknown {
		t.Fatalf("non-200 must fail closed, got ErrUnknown: %v", err)
	}
}

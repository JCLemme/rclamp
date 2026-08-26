package auth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// RCConfig is the Recurse Center introspection provider config (§3.3).
type RCConfig struct {
	IntrospectionURL string
	ClientID         string
	ClientSecret     string
	CacheTTL         time.Duration
}

// RCProvider introspects opaque bearer tokens at the RC AS over RFC 7662 and
// caches the result in-memory, keyed by token hash, bound to the claim exp.
// On introspection outage: cached identities succeed, uncached requests fail
// closed via a provider error.
type RCProvider struct {
	cfg   RCConfig
	http  *http.Client
	mu    sync.Mutex
	cache map[string]rcCacheEntry
}

type rcCacheEntry struct {
	identity Identity
	expires  time.Time
}

type rcIntrospect struct {
	Active  bool   `json:"active"`
	Subject string `json:"sub"`
	Email   string `json:"email"`
	Profile string `json:"bio,omitempty"`
	Exp     int64  `json:"exp"`
}

func NewRCProvider(cfg RCConfig) *RCProvider {
	return &RCProvider{
		cfg:   cfg,
		http:  &http.Client{Timeout: 5 * time.Second},
		cache: map[string]rcCacheEntry{},
	}
}

func (r *RCProvider) Verify(ctx context.Context, token string) (Identity, error) {
	key := sha256Key(token)

	// Cache hit?
	r.mu.Lock()
	if e, ok := r.cache[key]; ok {
		r.mu.Unlock()
		if e.expires.IsZero() || time.Now().Before(e.expires) {
			return e.identity, nil
		}
		// Cached entry expired (token exp or ttl): drop it and re-introspect (§3.3)
		// so a revoked/expired token stops authenticating once its TTL passes.
		r.mu.Lock()
		delete(r.cache, key)
		r.mu.Unlock()
	} else {
		r.mu.Unlock()
	}

	// Introspect.
	form := url.Values{}
	form.Set("token", token)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.cfg.IntrospectionURL, strings.NewReader(form.Encode()))
	if err != nil {
		return Identity{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth(r.cfg.ClientID, r.cfg.ClientSecret)
	resp, err := r.http.Do(req)
	if err != nil {
		return Identity{}, fmt.Errorf("introspection outage: %w", err)
	}
	defer resp.Body.Close()
	// Any non-200 is an AS/provider failure, not "token unknown": a 401 from
	// bad client creds or a 5xx must fail closed (an error), never degrade to
	// ErrUnknown (which would falsify an absent/expired token).
	if resp.StatusCode != http.StatusOK {
		return Identity{}, fmt.Errorf("introspection status %d", resp.StatusCode)
	}
	var in rcIntrospect
	// Bound the response body so a hostile/misbehaving AS can't force a huge
	// allocation through the decoder.
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&in); err != nil {
		return Identity{}, fmt.Errorf("introspection decode: %w", err)
	}
	if !in.Active {
		return Identity{}, ErrUnknown
	}
	name := in.Email
	if name == "" {
		name = in.Subject
	}
	id := Identity{Subject: in.Subject, Provider: "rc", Name: name}
	if in.Exp > 0 {
		id.Expiry = timeUnix(in.Exp)
	}
	// Cache bound to min(exp, cache_ttl).
	ttl := r.cfg.CacheTTL
	if ttl <= 0 {
		ttl = 300 * time.Second
	}
	cut := time.Now().Add(ttl)
	if id.Expiry != (time.Time{}) && id.Expiry.Before(cut) {
		cut = id.Expiry
	}
	r.mu.Lock()
	r.cache[key] = rcCacheEntry{identity: id, expires: cut}
	r.mu.Unlock()
	return id, nil
}

func sha256Key(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func timeUnix(sec int64) time.Time { return time.Unix(sec, 0) }

package auth

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
)

// tokenSpec is the scheme: arclamp-<tag>-<43 base64url chars>.
var tagRe = regexp.MustCompile(`^[a-z0-9-]{1,24}$`)

// TokenID is a short random identifier for a registered token: the stable
// public handle used by the API and audit. The token string and its sha256
// never leave the server.
type TokenID string

// ServiceEntry is a stored service token (hash only, never the token).
type ServiceEntry struct {
	ID          TokenID    `json:"id"`
	Name        string     `json:"name"`
	Tag         string     `json:"tag"`
	SHA256      string     `json:"sha256"`
	Permissions []string   `json:"permissions,omitempty"`
	Tags        []string   `json:"tags,omitempty"`
	CreatedAt   time.Time  `json:"created_at"`
	ExpiresAt   *time.Time `json:"expires_at,omitempty"`
	MintedBy    TokenID    `json:"minted_by,omitempty"`
	MintedAt    time.Time  `json:"minted_at"`
	RevokedAt   *time.Time `json:"revoked_at,omitempty"`
	// Integrity is hmac-sha256 over the entry's JSON minus this field, keyed
	// by the external signing key (--token-key). Any claim edit without the
	// key breaks verification (fails closed) instead of silently widening.
	Integrity string `json:"integrity"`
}

// Entries is the JSON shape of the registry file.
type Entries struct {
	Tokens []ServiceEntry `json:"tokens"`
}

// ErrEntryNotFound marks a lookup/revoke for a missing id.
var ErrEntryNotFound = fmt.Errorf("token not found")

// ErrBadName marks a mint whose name fails the tag pattern.
var ErrBadName = fmt.Errorf("bad token name")

// ErrBadExpiry marks a mint with an invalid expiry (negative = permanent
// by accident — the exact opposite of the caller's intent).
var ErrBadExpiry = fmt.Errorf("bad token expiry")

// TokenStore is the in-memory registry (sha256 -> entry) plus the external
// signing key; all mutation is in-process and persisted to the JSON file.
type TokenStore struct {
	mu     sync.RWMutex
	path   string
	key    []byte
	tokens map[string]ServiceEntry
}

// NewTokenStore loads the registry from path (missing file = empty store) and
// the signing key from keyPath (boot error if missing: without it, registry
// claims cannot be verified).
func NewTokenStore(path, keyPath string) (*TokenStore, error) {
	s := &TokenStore{path: path, tokens: map[string]ServiceEntry{}}
	if err := s.loadKey(keyPath); err != nil {
		return nil, err
	}
	if err := s.Reload(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *TokenStore) loadKey(keyPath string) error {
	raw, err := os.ReadFile(keyPath)
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("token signing key %s missing: boot error (claims cannot be verified without it)", keyPath)
		}
		return fmt.Errorf("token key: %w", err)
	}
	key := []byte(strings.TrimSpace(string(raw)))
	if len(key) < 16 {
		return fmt.Errorf("token key %s: want >=16 bytes", keyPath)
	}
	s.mu.Lock()
	s.key = key
	s.mu.Unlock()
	return nil
}

// Reload rereads the registry from disk (SIGHUP path).
func (s *TokenStore) Reload() error {
	raw, err := os.ReadFile(s.path)
	if err != nil {
		if os.IsNotExist(err) {
			s.mu.Lock()
			s.tokens = map[string]ServiceEntry{}
			s.mu.Unlock()
			return nil
		}
		return err
	}
	var reg Entries
	if err := json.Unmarshal(raw, &reg); err != nil {
		return fmt.Errorf("service_tokens.json: %w", err)
	}
	m := make(map[string]ServiceEntry, len(reg.Tokens))
	for _, t := range reg.Tokens {
		m[t.SHA256] = t
	}
	s.mu.Lock()
	s.tokens = m
	s.mu.Unlock()
	return nil
}

// integrity computes the hmac over the entry's canonical JSON (Integrity
// blanked) so files and the in-memory copy sign identical bytes.
func (s *TokenStore) integrity(e ServiceEntry) string {
	e.Integrity = ""
	raw, _ := json.Marshal(e)
	mac := hmac.New(sha256.New, s.key)
	mac.Write(raw)
	return hex.EncodeToString(mac.Sum(nil))
}

func (s *TokenStore) setEntry(e ServiceEntry) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tokens[e.SHA256] = e
	return s.persistLocked()
}

func (s *TokenStore) persistLocked() error {
	reg := Entries{Tokens: make([]ServiceEntry, 0, len(s.tokens))}
	for _, e := range s.tokens {
		reg.Tokens = append(reg.Tokens, e)
	}
	out, _ := json.MarshalIndent(reg, "", "  ")
	return os.WriteFile(s.path, append(out, '\n'), 0o600)
}

// Verify checks a token: sha256 lookup, constant-time hash compare (defensive;
// the map key is already the hash), integrity check (tampered entry fails
// closed), revocation, and expiry.
func (s *TokenStore) Verify(ctx context.Context, token string) (Identity, error) {
	sum := sha256.Sum256([]byte(token))
	hexSum := hex.EncodeToString(sum[:])
	s.mu.RLock()
	entry, ok := s.tokens[hexSum]
	s.mu.RUnlock()
	if !ok {
		return Identity{}, ErrUnknown
	}
	if subtle.ConstantTimeCompare([]byte(hexSum), []byte(entry.SHA256)) != 1 {
		return Identity{}, ErrUnknown
	}
	if subtle.ConstantTimeCompare([]byte(entry.Integrity), []byte(s.integrity(entry))) != 1 {
		return Identity{}, ErrUnknown
	}
	if entry.RevokedAt != nil || (entry.ExpiresAt != nil && time.Now().After(*entry.ExpiresAt)) {
		return Identity{}, ErrUnknown
	}
	return Identity{Profile: entry}, nil
}

// Mint creates a token (arclamp-<tag>-<43>), persists its hash, and returns
// the plaintext exactly once plus the entry for the API response.
func (s *TokenStore) Mint(name string, expiresIn time.Duration, permissions, tags []string, mintedBy TokenID) (string, ServiceEntry, error) {
	if !tagRe.MatchString(name) {
		return "", ServiceEntry{}, fmt.Errorf("%w: must match %s", ErrBadName, tagRe)
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", ServiceEntry{}, err
	}
	token := "arclamp-" + name + "-" + base64.RawURLEncoding.EncodeToString(raw)

	sum := sha256.Sum256([]byte(token))
	idRaw := make([]byte, 6)
	if _, err := rand.Read(idRaw); err != nil {
		return "", ServiceEntry{}, err
	}
	now := time.Now().UTC()
	entry := ServiceEntry{
		ID:          TokenID(hex.EncodeToString(idRaw)),
		Name:        name,
		Tag:         name,
		SHA256:      hex.EncodeToString(sum[:]),
		Permissions: permissions,
		Tags:        tags,
		CreatedAt:   now,
		MintedBy:    mintedBy,
		MintedAt:    now,
	}
	if expiresIn < 0 {
		return "", ServiceEntry{}, fmt.Errorf("%w: negative expiry", ErrBadExpiry)
	}
	if expiresIn > 0 {
		ex := now.Add(expiresIn)
		entry.ExpiresAt = &ex
	}
	entry.Integrity = s.integrity(entry)
	if err := s.setEntry(entry); err != nil {
		return "", ServiceEntry{}, err
	}
	return token, entry, nil
}

// EntryByID returns the entry for an id (revoked entries still return; the
// caller checks RevokedAt).
func (s *TokenStore) EntryByID(id TokenID) (ServiceEntry, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, e := range s.tokens {
		if e.ID == id {
			return e, nil
		}
	}
	return ServiceEntry{}, ErrEntryNotFound
}

// EntriesList returns every entry (metadata only to the wire shape).
func (s *TokenStore) EntriesList() []ServiceEntry {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]ServiceEntry, 0, len(s.tokens))
	for _, e := range s.tokens {
		out = append(out, e)
	}
	return out
}

// Revoke marks an entry revoked (soft delete): the token stops verifying and
// the entry stays in the file so the minted_by tree stays reconstructable.
// Cascade: every descendant of the revoked id is revoked too.
func (s *TokenStore) Revoke(id TokenID) ([]TokenID, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	root, ok := s.findByIDLocked(id)
	if !ok {
		return nil, ErrEntryNotFound
	}
	now := time.Now().UTC()
	revoked := []TokenID{}
	var walk func(TokenID)
	walk = func(pid TokenID) {
		var kids []TokenID
		for _, e := range s.tokens {
			if e.MintedBy == pid && e.RevokedAt == nil {
				e.RevokedAt = &now
				e.Integrity = s.integrity(e)
				s.tokens[e.SHA256] = e
				revoked = append(revoked, e.ID)
				kids = append(kids, e.ID)
			}
		}
		for _, k := range kids {
			walk(k)
		}
	}
	root.RevokedAt = &now
	root.Integrity = s.integrity(root)
	s.tokens[root.SHA256] = root
	revoked = append(revoked, root.ID)
	walk(root.ID)
	if err := s.persistLocked(); err != nil {
		return nil, err
	}
	return revoked, nil
}

func (s *TokenStore) findByIDLocked(id TokenID) (ServiceEntry, bool) {
	for _, e := range s.tokens {
		if e.ID == id {
			return e, true
		}
	}
	return ServiceEntry{}, false
}

// DevProvider is the escape-hatch in-memory identity for --dev-token. Unlike
// a real provider it accepts only the exact configured secret (§3.2): any
// other bearer token is rejected so the auth path stays meaningful in dev.
type DevProvider struct {
	Name  string
	Token string
}

func (d *DevProvider) Verify(ctx context.Context, token string) (Identity, error) {
	if d.Token == "" || subtle.ConstantTimeCompare([]byte(d.Token), []byte(token)) != 1 {
		return Identity{}, ErrUnknown
	}
	return Identity{Profile: ServiceEntry{Name: d.Name, Tag: d.Name, Permissions: []string{"mint"}}}, nil
}

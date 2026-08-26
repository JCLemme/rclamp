package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"sync"
	"time"
)

// tokenSpec is the scheme: arclamp-<tag>-<43 base64url chars>.
var tagRe = regexp.MustCompile(`^[a-z0-9-]{1,24}$`)

// ServiceEntry is a stored service token (hash only, never the token).
type ServiceEntry struct {
	Name      string     `json:"name"`
	Tag       string     `json:"tag"`
	SHA256    string     `json:"sha256"`
	CreatedAt time.Time  `json:"created_at"`
	ExpiresAt *time.Time `json:"expires_at"`
}

type serviceRegistry struct {
	Tokens []ServiceEntry `json:"tokens"`
}

// ServiceProvider verifies long-lived service tokens against a hashed
// registry (§3.2). The file is re-read on SIGHUP via Reload.
type ServiceProvider struct {
	mu     sync.RWMutex
	path   string
	tokens map[string]ServiceEntry // sha256 -> entry
}

// NewServiceProvider loads the registry from path (or empty if missing).
func NewServiceProvider(path string) (*ServiceProvider, error) {
	p := &ServiceProvider{path: path}
	if err := p.Reload(); err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	return p, nil
}

// Reload rereads the registry from disk.
func (p *ServiceProvider) Reload() error {
	raw, err := os.ReadFile(p.path)
	if err != nil {
		if os.IsNotExist(err) {
			p.mu.Lock()
			p.tokens = map[string]ServiceEntry{}
			p.mu.Unlock()
			return nil
		}
		return err
	}
	var reg serviceRegistry
	if err := json.Unmarshal(raw, &reg); err != nil {
		return fmt.Errorf("service_tokens.json: %w", err)
	}
	m := make(map[string]ServiceEntry, len(reg.Tokens))
	for _, t := range reg.Tokens {
		m[t.SHA256] = t
	}
	p.mu.Lock()
	p.tokens = m
	p.mu.Unlock()
	return nil
}

// Verify checks a token hash against the registry (§3.2).
func (p *ServiceProvider) Verify(ctx context.Context, token string) (Identity, error) {
	sum := sha256.Sum256([]byte(token))
	hexSum := hex.EncodeToString(sum[:])
	p.mu.RLock()
	defer p.mu.RUnlock()
	entry, ok := p.tokens[hexSum]
	if !ok {
		return Identity{}, ErrUnknown
	}
	// ConstantTime not strictly needed (map hit is the secret check), but the
	// stored value is already the hash; compare its bytes defensively.
	if subtle.ConstantTimeCompare([]byte(hexSum), []byte(entry.SHA256)) != 1 {
		return Identity{}, ErrUnknown
	}
	if entry.ExpiresAt != nil && time.Now().After(*entry.ExpiresAt) {
		return Identity{}, ErrUnknown
	}
	return Identity{Subject: entry.Tag, Provider: "service", Name: entry.Name}, nil
}

// Mint generates a new unguessable token, stores its hash, and returns the
// plaintext exactly once.
func Mint(path, tag string, expiresIn time.Duration) (string, error) {
	if !tagRe.MatchString(tag) {
		return "", fmt.Errorf("tag must match %s", tagRe)
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	b64 := base64.RawURLEncoding.EncodeToString(raw) // 43 chars
	token := "arclamp-" + tag + "-" + b64

	var reg serviceRegistry
	if b, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(b, &reg)
	}
	sum := sha256.Sum256([]byte(token))
	entry := ServiceEntry{Name: tag, Tag: tag, SHA256: hex.EncodeToString(sum[:]), CreatedAt: time.Now().UTC()}
	if expiresIn > 0 {
		ex := time.Now().UTC().Add(expiresIn)
		entry.ExpiresAt = &ex
	}
	reg.Tokens = append(reg.Tokens, entry)
	out, _ := json.MarshalIndent(reg, "", "  ")
	if err := os.WriteFile(path, append(out, '\n'), 0o600); err != nil {
		return "", err
	}
	return token, nil
}

// List returns the registered tokens (without secrets).
func List(path string) ([]ServiceEntry, error) {
	var reg serviceRegistry
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &reg); err != nil {
		return nil, err
	}
	return reg.Tokens, nil
}

// Revoke removes a token by name (then SIGHUP re-loads it).
func Revoke(path, name string) error {
	var reg serviceRegistry
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, &reg); err != nil {
		return err
	}
	var keep []ServiceEntry
	for _, t := range reg.Tokens {
		if t.Name != name {
			keep = append(keep, t)
		}
	}
	reg.Tokens = keep
	out, _ := json.MarshalIndent(reg, "", "  ")
	return os.WriteFile(path, append(out, '\n'), 0o600)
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
	return Identity{Subject: "dev", Provider: "dev", Name: d.Name}, nil
}

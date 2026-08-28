// Package auth provides the bearer-token verifier and the identity model for
// the API (§3). Service tokens (§3.2) and the --dev-token escape hatch are the
// credential sources; RC OAuth was removed by decision (2026-08-28).
package auth

import (
	"context"
	"time"
)

// ErrUnknown marks an absent/expired/revoked/unknown bearer token.
var ErrUnknown = errUnknown{}

type errUnknown struct{}

func (errUnknown) Error() string { return "token not recognized" }

// Identity is an authenticated caller (§3.1), carrying the full registry
// entry (claims: permissions, tags, minted_by).
type Identity struct {
	Profile ServiceEntry
}

// Subject is the audit subject: the token's tag.
func (id Identity) Subject() string { return id.Profile.Tag }

// Name is the display name (the tag today).
func (id Identity) Name() string { return id.Profile.Name }

// TokenID is the stable public handle of the presenting token.
func (id Identity) TokenID() TokenID { return id.Profile.ID }

// MintedBy is the id of the token that minted this one (zero = bootstrap CLI).
func (id Identity) MintedBy() TokenID { return id.Profile.MintedBy }

// Permissions is the token's permission list (empty = full access).
func (id Identity) Permissions() []string { return id.Profile.Permissions }

// HasPerm reports whether the caller may do perm. An empty permissions list
// is full access (absent claims historically meant full access, and the
// bootstrap token has none); otherwise the exact string must be present.
func (id Identity) HasPerm(perm string) bool {
	if len(id.Profile.Permissions) == 0 {
		return true
	}
	for _, p := range id.Profile.Permissions {
		if p == perm {
			return true
		}
	}
	return false
}

// Verifier checks a bearer token. ErrUnknownToken = absent/expired/unknown;
// any other error means the provider itself failed.
type Verifier interface {
	Verify(ctx context.Context, token string) (Identity, error)
}

// Any accepts the first provider that accepts; a provider outage must fail
// closed (return the outage), never weaken to unknown.
type Any []Verifier

func (a Any) Verify(ctx context.Context, token string) (Identity, error) {
	var lastErr error
	for _, v := range a {
		id, err := v.Verify(ctx, token)
		if err == nil {
			return id, nil
		}
		if err != ErrUnknown {
			// Provider outage — fail closed.
			lastErr = err
		}
	}
	if lastErr != nil {
		return Identity{}, lastErr
	}
	return Identity{}, ErrUnknown
}

// ToPublic projects a registry entry into the API-safe wire shape (no hash,
// no integrity field — those never leave the server).
func ToPublic(e ServiceEntry) PublicEntry {
	return PublicEntry{
		ID:          e.ID,
		Name:        e.Name,
		Permissions: e.Permissions,
		Tags:        e.Tags,
		CreatedAt:   e.CreatedAt,
		ExpiresAt:   e.ExpiresAt,
		MintedBy:    e.MintedBy,
		MintedAt:    e.MintedAt,
		RevokedAt:   e.RevokedAt,
	}
}

// PublicEntry is the API-safe projection of a registry entry.
type PublicEntry struct {
	ID          TokenID    `json:"id"`
	Name        string     `json:"name"`
	Permissions []string   `json:"permissions,omitempty"`
	Tags        []string   `json:"tags,omitempty"`
	CreatedAt   time.Time  `json:"created_at"`
	ExpiresAt   *time.Time `json:"expires_at,omitempty"`
	MintedBy    TokenID    `json:"minted_by,omitempty"`
	MintedAt    time.Time  `json:"minted_at"`
	RevokedAt   *time.Time `json:"revoked_at,omitempty"`
}

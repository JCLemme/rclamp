// Package auth provides both credential verifiers and the identity model for
// the OAuth resource-server endpoints (§3).
package auth

import (
	"context"
	"time"
)

// ErrUnknown marks an absent/expired/unknown bearer token.
var ErrUnknown = errUnknown{}

type errUnknown struct{}

func (errUnknown) Error() string { return "token not recognized" }

// Identity is an authenticated caller (§3.1).
type Identity struct {
	Subject  string
	Provider string // "rc" | "service" | "dev"
	Name     string
	Expiry   time.Time // zero = never
}

// Verifier checks a bearer token. ErrUnknownToken = absent/expired/unknown;
// any other error means the provider itself failed (network, AS outage).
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

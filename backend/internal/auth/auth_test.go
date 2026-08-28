package auth

import (
	"context"
	"errors"
	"testing"
)

// fakeVer is a programmable Verifier for testing Any's provider-composition.
type fakeVer struct {
	id  Identity
	err error
}

func (f fakeVer) Verify(ctx context.Context, token string) (Identity, error) {
	return f.id, f.err
}

func ident(name string) Identity {
	return Identity{Profile: ServiceEntry{Name: name, Tag: name}}
}

var errOutage = errors.New("provider outage")

// TestAnyFirstAccept returns the first provider that accepts.
func TestAnyFirstAccept(t *testing.T) {
	a := Any{
		fakeVer{id: ident("a"), err: nil},
		fakeVer{id: ident("b"), err: nil},
	}
	id, err := a.Verify(context.Background(), "t")
	if err != nil {
		t.Fatal(err)
	}
	if id.Name() != "a" {
		t.Fatalf("accepted %q, want first 'a'", id.Name())
	}
}

// TestAnySkipsUnknown then accepts the next provider that recognizes the token.
func TestAnySkipsUnknown(t *testing.T) {
	a := Any{
		fakeVer{err: ErrUnknown},
		fakeVer{id: ident("b")},
	}
	id, err := a.Verify(context.Background(), "t")
	if err != nil {
		t.Fatal(err)
	}
	if id.Name() != "b" {
		t.Fatalf("accepted %q, want 'b'", id.Name())
	}
}

// TestAnyOutageFailsClosed ensures a provider outage (non-ErrUnknown error) is
// not silently downgraded to unknown even if a later provider says unknown:
// one provider's outage must not weaken auth.
func TestAnyOutageFailsClosed(t *testing.T) {
	a := Any{
		fakeVer{err: errOutage},
		fakeVer{err: ErrUnknown},
	}
	if _, err := a.Verify(context.Background(), "t"); err != errOutage {
		t.Fatalf("err = %v, want outage (%v) not ErrUnknown", err, errOutage)
	}
}

// TestAnyAllUnknown returns ErrUnknown when no provider recognizes the token.
func TestAnyAllUnknown(t *testing.T) {
	a := Any{
		fakeVer{err: ErrUnknown},
		fakeVer{err: ErrUnknown},
	}
	if _, err := a.Verify(context.Background(), "t"); err != ErrUnknown {
		t.Fatalf("err = %v, want ErrUnknown", err)
	}
}

// TestAnyEmptyRejects returns ErrUnknown for an empty verifier set.
func TestAnyEmptyRejects(t *testing.T) {
	a := Any{}
	if _, err := a.Verify(context.Background(), "t"); err != ErrUnknown {
		t.Fatalf("err = %v, want ErrUnknown", err)
	}
}

package sandbox

import "testing"

// TestCheckValidSource ensures a syntactically valid shader compiles cleanly.
func TestCheckValidSource(t *testing.T) {
	if err := Check(`function update(prev, current_time, initial_time) { return { lights: [] }; }`); err != nil {
		t.Fatalf("valid source rejected: %v", err)
	}
}

// TestCheckInvalidSource ensures a syntax error surfaces a compilation failure.
func TestCheckInvalidSource(t *testing.T) {
	if err := Check(`function update({`); err == nil {
		t.Fatal("expected compile error for invalid source")
	}
}

// TestCheckDoesNotExecute ensures --check only compiles and never runs the
// source: top-level code that would throw when executed must still compile.
func TestCheckDoesNotExecute(t *testing.T) {
	if err := Check(`var x = 1; throw new Error("boom");`); err != nil {
		t.Fatalf("compile-only check executed/errored: %v", err)
	}
}

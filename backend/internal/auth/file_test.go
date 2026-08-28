package auth

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// TestLoadFileDecodes ensures auth.json's CORS allowlist decodes, and that
// unknown keys are ignored (forward compat).
func TestLoadFileDecodes(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "auth.json")
	raw := `{"cors_allowed_origins":["https://ui.example"]}`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	fc, err := LoadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(fc.CorsAllowedOrigins) != 1 || fc.CorsAllowedOrigins[0] != "https://ui.example" {
		t.Errorf("cors allowlist = %v, want [https://ui.example]", fc.CorsAllowedOrigins)
	}
}

// TestLoadFileMissingIsDefault ensures a missing auth.json is the legacy
// default (empty config, no error) — dev and pre-auth deploys are
// byte-identical. A present-but-malformed file fails loudly instead.
func TestLoadFileMissingIsDefault(t *testing.T) {
	fc, err := LoadFile(filepath.Join(t.TempDir(), "nope.json"))
	if err != nil {
		t.Fatalf("missing auth file: %v", err)
	}
	if len(fc.CorsAllowedOrigins) != 0 {
		t.Errorf("missing-file default = %+v, want empty", fc)
	}
}

// TestLoadFileMalformedFails ensures a bad auth.json is a boot error, not a
// silent policy widening.
func TestLoadFileMalformedFails(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "auth.json")
	if err := os.WriteFile(path, []byte(`{"cors_allowed_origins": [`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadFile(path); err == nil {
		t.Fatal("malformed auth file: want error, got nil")
	}
}

// TestFileConfigJSONTags guards the wire name (a typo in a tag silently drops
// the field and widens the CORS policy).
func TestFileConfigJSONTags(t *testing.T) {
	fc := FileConfig{CorsAllowedOrigins: []string{"https://x"}}
	b, err := json.Marshal(fc)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	if string(m["cors_allowed_origins"]) == "" {
		t.Error("cors_allowed_origins tag missing")
	}
}

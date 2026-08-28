package auth

import (
	"encoding/json"
	"fmt"
	"os"
)

// FileConfig is the on-disk auth.json: the security settings that do not
// belong in lights.json — the M10.2 CORS allowlist (which also gates the
// websocket origin check).
type FileConfig struct {
	CorsAllowedOrigins []string `json:"cors_allowed_origins"`
}

// LoadFile reads auth.json. A missing file is the legacy default — an empty
// FileConfig, which the caller resolves to permissive CORS (this keeps dev
// and pre-auth deployments byte-identical). A present but malformed file is
// an error: a miswritten auth file must fail boot loudly, not silently widen
// the CORS policy.
func LoadFile(path string) (FileConfig, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return FileConfig{}, nil
		}
		return FileConfig{}, err
	}
	var fc FileConfig
	if err := json.Unmarshal(raw, &fc); err != nil {
		return FileConfig{}, fmt.Errorf("auth file %s: %w", path, err)
	}
	return fc, nil
}

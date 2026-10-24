package api

import (
	"errors"
	"net/http"
	"time"

	"arclamp/internal/auth"
)

// requireMint wraps a token-management handler: the caller must hold the
// "mint" permission. An empty permissions list (bootstrap token, dev token)
// is full access and passes.
func (s *Server) requireMint(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := identityFrom(r.Context())
		if !ok {
			writeErr(w, http.StatusUnauthorized, "unauthorized", "missing identity")
			return
		}
		if !id.HasPerm("mint") {
			writeErr(w, http.StatusForbidden, "forbidden", "requires mint permission")
			return
		}
		next(w, r)
	}
}

// listTokens returns the registry without secrets (hashes never leave the
// server; PublicEntry drops them).
func (s *Server) listTokens(w http.ResponseWriter, r *http.Request) {
	entries := s.store.EntriesList()
	out := make([]auth.PublicEntry, 0, len(entries))
	for _, e := range entries {
		out = append(out, auth.ToPublic(e))
	}
	writeJSON(w, http.StatusOK, out)
}

// mintToken creates a token using the presenting token's identity as
// minted_by. The plaintext is returned exactly once.
func (s *Server) mintToken(w http.ResponseWriter, r *http.Request) {
	id, _ := identityFrom(r.Context())
	var body struct {
		Name        string   `json:"name"`
		ExpiresInS  int64    `json:"expires_in_s"`
		Permissions []string `json:"permissions"`
		Tags        []string `json:"tags"`
	}
	if err := decodeBody(r, &body); err != nil {
		s.bodyErr(w, err)
		return
	}
	token, entry, err := s.store.Mint(body.Name, time.Duration(body.ExpiresInS)*time.Second, body.Permissions, body.Tags, id.TokenID())
	if err != nil {
		if errors.Is(err, auth.ErrBadName) || errors.Is(err, auth.ErrBadExpiry) {
			writeErr(w, http.StatusBadRequest, "bad_name", err.Error())
			return
		}
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	s.auditLine(id, "token.mint", map[string]any{
		"token_id": string(entry.ID),
		"target":   entry.Name,
	})
	writeJSON(w, http.StatusCreated, map[string]any{
		"id":          entry.ID,
		"name":        entry.Name,
		"token":       token,
		"permissions": entry.Permissions,
		"tags":        entry.Tags,
		"expires_at":  entry.ExpiresAt,
		"minted_by":   entry.MintedBy,
		"minted_at":   entry.MintedAt,
	})
}

// revokeToken soft-revokes the token and its whole minted_by subtree.
func (s *Server) revokeToken(w http.ResponseWriter, r *http.Request) {
	id, _ := identityFrom(r.Context())
	rid := auth.TokenID(r.PathValue("id"))
	if rid == "" {
		writeErr(w, http.StatusBadRequest, "bad_id", "token id required")
		return
	}
	revoked, err := s.store.Revoke(rid)
	if err != nil {
		if errors.Is(err, auth.ErrEntryNotFound) {
			writeErr(w, http.StatusNotFound, "not_found", "no such token")
			return
		}
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	for _, rid := range revoked {
		s.auditLine(id, "token.revoke", map[string]any{"token_id": string(rid)})
	}
	writeJSON(w, http.StatusOK, map[string]any{"revoked": revoked, "count": len(revoked)})
}

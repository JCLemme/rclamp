package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"strconv"

	"arclamp/internal/room"
)

func (s *Server) getScene(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.mgr.Snapshot())
}

func (s *Server) deleteScene(w http.ResponseWriter, r *http.Request) {
	id, _ := identityFrom(r.Context())
	s.mgr.DeleteAll()
	s.auditLine(id, "scene.delete", nil)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) createShader(w http.ResponseWriter, r *http.Request) {
	id, _ := identityFrom(r.Context())
	var body struct {
		Script   string          `json:"script"`
		Position json.RawMessage `json:"position"` // null | int | "top" | "bottom"
	}
	if err := jsonLimit(r, &body); err != nil {
		s.bodyErr(w, err)
		return
	}
	if err := s.validateScript(body.Script); err != nil {
		writeErr(w, http.StatusBadRequest, "js_compile", err.Error())
		return
	}
	pos := parsePosition(body.Position, s.mgr.Len())
	sid, err := s.mgr.AddShader(body.Script, pos, id.Name)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	d, _ := s.mgr.GetShader(sid)
	s.auditLine(id, "scene.create", map[string]any{"shader_id": sid})
	writeJSON(w, http.StatusCreated, d)
}

func (s *Server) getShader(w http.ResponseWriter, r *http.Request) {
	sid := pathID(r)
	d, ok := s.mgr.GetShader(sid)
	if !ok {
		writeErr(w, http.StatusNotFound, "not_found", "no such shader")
		return
	}
	writeJSON(w, http.StatusOK, d)
}

func (s *Server) putShader(w http.ResponseWriter, r *http.Request) {
	idn := pathID(r)
	actor, _ := identityFrom(r.Context())
	if idn == 0 {
		var tpl room.Template
		if err := jsonLimit(r, &tpl); err != nil {
			s.bodyErr(w, err)
			return
		}
		if err := s.validateRoomTemplate(&tpl); err != nil {
			writeErr(w, http.StatusBadRequest, "bad_template", err.Error())
			return
		}
		s.mgr.RoomTone().Set(&tpl)
		s.auditLine(actor, "roomtone.set", map[string]any{})
		d, _ := s.mgr.GetShader(0)
		writeJSON(w, http.StatusOK, d)
		return
	}
	var body struct {
		Script string `json:"script"`
	}
	if err := jsonLimit(r, &body); err != nil {
		s.bodyErr(w, err)
		return
	}
	if err := s.validateScript(body.Script); err != nil {
		writeErr(w, http.StatusBadRequest, "js_compile", err.Error())
		return
	}
	if !s.mgr.SetScript(idn, body.Script, actor.Name) {
		writeErr(w, http.StatusNotFound, "not_found", "no such shader")
		return
	}
	s.auditLine(actor, "shader.put", map[string]any{"shader_id": idn})
	d, _ := s.mgr.GetShader(idn)
	writeJSON(w, http.StatusOK, d)
}

func (s *Server) deleteShader(w http.ResponseWriter, r *http.Request) {
	idn := pathID(r)
	actor, _ := identityFrom(r.Context())
	if idn == 0 {
		writeErr(w, http.StatusConflict, "roomtone", "roomtone cannot be deleted")
		return
	}
	if !s.mgr.DeleteShader(idn) {
		writeErr(w, http.StatusNotFound, "not_found", "no such shader")
		return
	}
	s.auditLine(actor, "shader.delete", map[string]any{"shader_id": idn})
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) moveShader(w http.ResponseWriter, r *http.Request) {
	idn := pathID(r)
	actor, _ := identityFrom(r.Context())
	if idn == 0 {
		writeErr(w, http.StatusConflict, "roomtone", "roomtone position is fixed")
		return
	}
	var body struct {
		Position json.RawMessage `json:"position"`
	}
	if err := jsonLimit(r, &body); err != nil {
		s.bodyErr(w, err)
		return
	}
	pos := parsePosition(body.Position, s.mgr.Len())
	oldPos, newPos, ok := s.mgr.MoveShader(idn, pos)
	if !ok {
		writeErr(w, http.StatusNotFound, "not_found", "no such shader")
		return
	}
	s.auditLine(actor, "shader.move", map[string]any{
		"shader_id": idn,
		"from":      strconv.Itoa(oldPos),
		"to":        strconv.Itoa(newPos),
	})
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) setMuted(w http.ResponseWriter, r *http.Request) {
	idn := pathID(r)
	actor, _ := identityFrom(r.Context())
	if idn == 0 {
		writeErr(w, http.StatusConflict, "roomtone", "roomtone cannot be muted")
		return
	}
	var body struct {
		Muted *bool `json:"muted"`
	}
	if err := jsonLimit(r, &body); err != nil {
		s.bodyErr(w, err)
		return
	}
	if body.Muted == nil {
		writeErr(w, http.StatusBadRequest, "bad_body", "muted required")
		return
	}
	if !s.mgr.SetMuted(idn, *body.Muted) {
		writeErr(w, http.StatusNotFound, "not_found", "no such shader")
		return
	}
	if *body.Muted {
		s.auditLine(actor, "shader.mute", map[string]any{"shader_id": idn})
	} else {
		s.auditLine(actor, "shader.unmute", map[string]any{"shader_id": idn})
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) getLights(w http.ResponseWriter, r *http.Request) {
	cfg := s.mgr.Config()
	// Channels are returned as an ordered list so WS decoders can map ordinal
	// bits back to names (Go maps lose JSON key order).
	type channelOut struct {
		Name  string `json:"name"`
		Depth int    `json:"depth"`
	}
	type lightOut struct {
		ID       int          `json:"id"`
		Type     string       `json:"type"`
		Channels []channelOut `json:"channels"`
	}
	out := make([]lightOut, 0, len(cfg.Lights))
	for _, lc := range cfg.Lights {
		ch := make([]channelOut, 0, len(lc.Channels.Names))
		for _, name := range lc.Channels.Names {
			ch = append(ch, channelOut{Name: name, Depth: lc.Channels.Depth[name]})
		}
		out = append(out, lightOut{ID: lc.ID, Type: lc.Type, Channels: ch})
	}
	writeJSON(w, http.StatusOK, map[string]any{"id_width": cfg.IDWidth, "lights": out})
}

func (s *Server) getHealth(w http.ResponseWriter, r *http.Request) {
	radios := []RadioHealth{}
	if s.radioHealth != nil {
		radios = s.radioHealth()
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"nodes":   s.mgr.HealthReport(),
		"radios":  radios,
		"dry_run": s.dryRun,
	})
}

// --- helpers ---

func pathID(r *http.Request) int64 {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	return id
}

// parsePosition maps {"position": N|"top"|"bottom"} to an insertion index.
// "bottom" (and default/invalid) returns maxPos, which create appends at the end;
// move clamps it to the last element index.
func parsePosition(raw json.RawMessage, maxPos int) int {
	if len(raw) == 0 {
		return maxPos
	}
	var n int
	if err := json.Unmarshal(raw, &n); err == nil {
		return n
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return maxPos
	}
	switch s {
	case "top":
		return 1
	case "bottom":
		return maxPos
	default:
		return maxPos
	}
}

// errBodyTooLarge rejects a request body past the §10.1 256 KiB cap without
// silently truncating it into a partial decode.
var errBodyTooLarge = errors.New("body exceeds 256 KiB limit")

// jsonLimit decodes a body bounded to 256 KiB (§10.1). A body larger than the
// cap is rejected outright rather than truncated into a bogus (likely
// uncompilable) script.
func jsonLimit(r *http.Request, v any) error {
	b, err := io.ReadAll(io.LimitReader(r.Body, (256<<10)+1))
	if err != nil {
		return fmt.Errorf("read body: %w", err)
	}
	if len(b) > 256<<10 {
		return errBodyTooLarge
	}
	if err := json.Unmarshal(b, v); err != nil {
		return fmt.Errorf("bad body: %w", err)
	}
	return nil
}

// bodyErr maps a request-body error to the HTTP status: oversize → 413,
// malformed → 400.
func (s *Server) bodyErr(w http.ResponseWriter, err error) {
	if errors.Is(err, errBodyTooLarge) {
		writeErr(w, http.StatusRequestEntityTooLarge, "too_large", err.Error())
		return
	}
	s.bodyErr(w, err)
}

func (s *Server) validateScript(script string) error {
	cmd := exec.Command(s.sandboxBin, "--check")
	cmd.Stdin = bytes.NewBufferString(s.prelude() + "\n" + script)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err == nil {
		return nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		// The sandbox ran and the script genuinely failed to compile: reject.
		msg := stderr.String()
		if msg == "" {
			msg = err.Error()
		}
		return fmt.Errorf("script failed to compile: %s", msg)
	}
	// Any other failure (exit 2, or the --check binary could not start) is a
	// best-effort infra hiccup: accept the write; the runtime heal path is the
	// trust boundary, not this pre-check (M10.1).
	return nil
}

func (s *Server) validateRoomTemplate(t *room.Template) error {
	known := map[string]bool{}
	validIDs := map[int]bool{}
	for _, light := range s.mgr.Config().Lights {
		validIDs[light.ID] = true
		for _, name := range light.Channels.Names {
			known[name] = true
		}
	}
	for name := range t.All {
		if !known[name] {
			return fmt.Errorf("unknown channel %q in all", name)
		}
	}
	for id, ch := range t.Lights {
		if !validIDs[id] {
			return fmt.Errorf("unknown light id %d", id)
		}
		for name := range ch {
			if !known[name] {
				return fmt.Errorf("unknown channel %q for light %d", name, id)
			}
		}
	}
	return nil
}

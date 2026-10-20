package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"strconv"
	"time"

	"arclamp/internal/room"
	"arclamp/internal/scene"
	"arclamp/internal/state"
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
		Type     string          `json:"type"`
		Script   string          `json:"script"`
		Position json.RawMessage `json:"position"` // null | int | "top" | "bottom" | {"after"|"before": id}
		// Optional: the shader starts with them, from its first frame,
		// instead of being masked or muted a moment after it starts. Left
		// out, it's unmasked and unmuted.
		Mask  []int `json:"mask"`
		Muted bool  `json:"muted"`
	}
	if err := jsonLimit(r, &body); err != nil {
		s.bodyErr(w, err)
		return
	}
	// Only JS shaders are creatable today; the roomtone exists from boot and
	// has no create path, so anything but "js" is rejected outright (before
	// the compile check — no point spawning a sandbox for a bad type).
	if body.Type != scene.TypeJS {
		writeErr(w, http.StatusBadRequest, "bad_type", `only "js" shaders can be created`)
		return
	}
	if err := s.checkMask(body.Mask); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_body", err.Error())
		return
	}
	place, err := parsePlace(body.Position)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "bad_body", err.Error())
		return
	}
	if err := s.validateScript(r, body.Script); err != nil {
		writeErr(w, http.StatusBadRequest, "js_compile", err.Error())
		return
	}
	res, ok := s.applyOne(w, id, scene.Op{Kind: scene.OpCreate, Script: body.Script, Place: place,
		Initial: scene.Initial{Mask: body.Mask, Muted: body.Muted}})
	if !ok {
		return
	}
	d, _ := res.Shader(res.Ops[0].ID)
	writeJSON(w, http.StatusCreated, d)
}

func (s *Server) getShader(w http.ResponseWriter, r *http.Request) {
	sid, ok := pathID(w, r)
	if !ok {
		return
	}
	d, ok := s.mgr.GetShader(sid)
	if !ok {
		writeErr(w, http.StatusNotFound, "not_found", "no such shader")
		return
	}
	writeJSON(w, http.StatusOK, d)
}

func (s *Server) putShader(w http.ResponseWriter, r *http.Request) {
	idn, ok := pathID(w, r)
	if !ok {
		return
	}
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
		// Merge semantics (§4.3): the body is a delta over the running
		// template — an empty PUT (or one naming no lights) changes nothing,
		// so it can never darken the room by accident; a PUT naming one light
		// leaves every other light exactly as it was.
		res, ok := s.applyOne(w, actor, scene.Op{Kind: scene.OpRoomtone, Template: &tpl})
		if !ok {
			return
		}
		d, _ := res.Shader(0)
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
	if err := s.validateScript(r, body.Script); err != nil {
		writeErr(w, http.StatusBadRequest, "js_compile", err.Error())
		return
	}
	res, ok := s.applyOne(w, actor, scene.Op{Kind: scene.OpScript, Shader: scene.Target{ID: idn}, Script: body.Script})
	if !ok {
		return
	}
	d, _ := res.Shader(idn)
	writeJSON(w, http.StatusOK, d)
}

func (s *Server) deleteShader(w http.ResponseWriter, r *http.Request) {
	idn, ok := pathID(w, r)
	if !ok {
		return
	}
	actor, _ := identityFrom(r.Context())
	if idn == 0 {
		writeErr(w, http.StatusConflict, "roomtone", "roomtone cannot be deleted")
		return
	}
	if _, ok := s.applyOne(w, actor, scene.Op{Kind: scene.OpDelete, Shader: scene.Target{ID: idn}}); !ok {
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) moveShader(w http.ResponseWriter, r *http.Request) {
	idn, ok := pathID(w, r)
	if !ok {
		return
	}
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
	place, err := parsePlace(body.Position)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "bad_body", err.Error())
		return
	}
	if _, ok := s.applyOne(w, actor, scene.Op{Kind: scene.OpMove, Shader: scene.Target{ID: idn}, Place: place}); !ok {
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) setMuted(w http.ResponseWriter, r *http.Request) {
	idn, ok := pathID(w, r)
	if !ok {
		return
	}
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
	if _, ok := s.applyOne(w, actor, scene.Op{Kind: scene.OpMuted, Shader: scene.Target{ID: idn}, Muted: *body.Muted}); !ok {
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// setMask replaces the lights a shader may not change: its whole mask, by
// light id ([] clears it).
func (s *Server) setMask(w http.ResponseWriter, r *http.Request) {
	idn, ok := pathID(w, r)
	if !ok {
		return
	}
	actor, _ := identityFrom(r.Context())
	if idn == 0 {
		writeErr(w, http.StatusConflict, "roomtone", "roomtone cannot be masked")
		return
	}
	var body struct {
		Mask *[]int `json:"mask"`
	}
	if err := jsonLimit(r, &body); err != nil {
		s.bodyErr(w, err)
		return
	}
	if body.Mask == nil {
		writeErr(w, http.StatusBadRequest, "bad_body", "mask required")
		return
	}
	if err := s.checkMask(*body.Mask); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_body", err.Error())
		return
	}
	if _, ok := s.applyOne(w, actor, scene.Op{Kind: scene.OpMask, Shader: scene.Target{ID: idn}, Mask: *body.Mask}); !ok {
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// checkMask makes sure every id in a mask (setMask's, createShader's, or a
// batch op's) is a light.
func (s *Server) checkMask(mask []int) error {
	lights := s.mgr.Layout().Lights
	for _, id := range mask {
		if _, ok := lights[id]; !ok {
			return fmt.Errorf("no light %d", id)
		}
	}
	return nil
}

func (s *Server) getLights(w http.ResponseWriter, r *http.Request) {
	cfg := s.mgr.Config()
	// Channels are an ordered list of names, so WS decoders can map ordinal
	// bits back to names.
	type lightOut struct {
		ID       int             `json:"id"`
		Type     string          `json:"type"`
		Tags     []string        `json:"tags"`
		Coords   *state.Coords   `json:"coords"`
		Rail     *state.RailSpot `json:"rail"`
		Channels []string        `json:"channels"`
	}
	out := make([]lightOut, 0, len(cfg.Lights))
	for _, lc := range cfg.Lights {
		out = append(out, lightOut{ID: lc.ID, Type: lc.Type, Tags: lc.Tags, Coords: lc.Coords, Rail: lc.Rail, Channels: lc.Channels.Names})
	}
	rails := cfg.Rails
	if rails == nil {
		rails = []state.Rail{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"id_width": cfg.IDWidth, "rails": rails, "lights": out})
}

func (s *Server) getHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.health())
}

// health is GET /v1/scene/health's body, and each health event's.
func (s *Server) health() map[string]any {
	radios := []RadioHealth{}
	if s.radioHealth != nil {
		radios = s.radioHealth()
	}
	return map[string]any{
		"nodes":   s.mgr.HealthReport(),
		"radios":  radios,
		"dry_run": s.dryRun,
	}
}

// evalShader runs a JS statement in the shader's live sandbox context
// (§10.1): the same globals its update() sees, without touching the stored
// script. A JS exception or compile error is a 200 with ok:false — those are
// results, not transport failures. Live state only: a respawn discards it.
func (s *Server) evalShader(w http.ResponseWriter, r *http.Request) {
	idn, ok := pathID(w, r)
	if !ok {
		return
	}
	actor, _ := identityFrom(r.Context())
	var body struct {
		Code *string `json:"code"`
	}
	if err := jsonLimit(r, &body); err != nil {
		s.bodyErr(w, err)
		return
	}
	if body.Code == nil {
		writeErr(w, http.StatusBadRequest, "bad_body", "code required")
		return
	}
	s.auditLine(actor, "shader.eval", map[string]any{"shader_id": idn, "code": *body.Code})
	ctx, cancel := context.WithTimeout(r.Context(), evalTimeout)
	defer cancel()
	res, err := s.mgr.Eval(ctx, idn, *body.Code)
	if err != nil {
		switch {
		case errors.Is(err, scene.ErrNotFound):
			writeErr(w, http.StatusNotFound, "not_found", "no such shader")
		case errors.Is(err, scene.ErrRoomtone):
			writeErr(w, http.StatusConflict, "roomtone", "roomtone has no sandbox")
		case errors.Is(err, scene.ErrBusy):
			writeErr(w, http.StatusServiceUnavailable, "busy", err.Error())
		case errors.Is(err, context.DeadlineExceeded):
			writeErr(w, http.StatusGatewayTimeout, "timeout", "eval timed out")
		default:
			// ctx.Canceled (request ended early) also lands here; the client
			// is gone either way.
			writeErr(w, http.StatusConflict, "no_sandbox", "shader has no live sandbox")
		}
		return
	}
	if res.OK {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": res.Value, "truncated": res.Truncated})
	} else {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": res.Value})
	}
}

// evalTimeout bounds one eval end to end (queueing + execution). The sandbox
// watchdog bounds the JS itself at EvalDeadline; this covers delivery. A var,
// not a const, so the timeout test doesn't burn five seconds.
var evalTimeout = 5 * time.Second

// --- helpers ---

// pathID parses the {id} path segment. A non-numeric id names no shader and
// must 404 — a failed parse must never alias id 0, which used to turn
// PUT /v1/shader/abc into a roomtone template write (the dark-room bug).
func pathID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeErr(w, http.StatusNotFound, "not_found", "no such shader")
		return 0, false
	}
	return id, true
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

// errPosition is how a position that's an object, but not an anchor, is
// refused.
var errPosition = errors.New(`position must be an index, "top", "bottom", {"after": <shader>} or {"before": <shader>}`)

// parsePlace maps a create's or a move's position to a scene.Place: what
// parsePosition takes (with scene.Bottom for the end, so it's resolved
// under the scene lock), or {"after": <shader>} or {"before": <shader>} to
// put it right after or right before that shader in render order, the
// shader named as parseTarget reads one. Any other object is refused,
// unlike an unknown string: it's an anchor gone wrong, and the bottom (the
// shader rendered last, overriding the rest) would be the worst guess.
func parsePlace(raw json.RawMessage) (scene.Place, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '{' {
		return scene.Place{Index: parsePosition(raw, scene.Bottom)}, nil
	}
	var anchor map[string]json.RawMessage
	if err := json.Unmarshal(raw, &anchor); err != nil || len(anchor) != 1 {
		return scene.Place{}, errPosition
	}
	for side, by := range anchor {
		if side != "after" && side != "before" {
			return scene.Place{}, errPosition
		}
		t, err := parseTarget(by)
		if err != nil {
			return scene.Place{}, fmt.Errorf("position's %q %v", side, err)
		}
		if side == "after" {
			return scene.Place{After: &t}, nil
		}
		return scene.Place{Before: &t}, nil
	}
	return scene.Place{}, errPosition
}

// parseTarget reads a shader named in a batch op or a position: its id, or
// the ref of a create earlier in the same batch.
func parseTarget(raw json.RawMessage) (scene.Target, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return scene.Target{}, errors.New("required")
	}
	var id int64
	if err := json.Unmarshal(raw, &id); err == nil {
		return scene.Target{ID: id}, nil
	}
	var ref string
	if err := json.Unmarshal(raw, &ref); err == nil && ref != "" {
		return scene.Target{Ref: ref}, nil
	}
	return scene.Target{}, errors.New("must be a shader id, or the ref of a create before it in the batch")
}

// Request body caps (§10.1). A body is capped at maxBody, so a script sent
// on its own is too. A batch (POST /v1/scene/batch) carries many scripts,
// so it has its own cap, maxBatchBody, and holds each script in it to
// maxScript, as one sent on its own is held (nearly: maxBody counts the
// JSON around it too). maxBatchOps caps how many ops a batch has, since
// they're all checked and made under the scene lock, between pump ticks.
const (
	maxBody      = 256 << 10
	maxScript    = 256 << 10
	maxBatchBody = 4 << 20
	maxBatchOps  = 1000
)

// errBodyTooLarge rejects a request body past the §10.1 256 KiB cap without
// silently truncating it into a partial decode; errBatchTooLarge a batch
// past its 4 MiB cap.
var (
	errBodyTooLarge  = errors.New("body exceeds 256 KiB limit")
	errBatchTooLarge = errors.New("body exceeds 4 MiB limit")
)

// jsonLimit decodes a body bounded to 256 KiB (§10.1). A body larger than the
// cap is rejected outright rather than truncated into a bogus (likely
// uncompilable) script.
func jsonLimit(r *http.Request, v any) error {
	return readJSON(r, v, maxBody, errBodyTooLarge)
}

// readJSON decodes a body bounded to limit bytes, refusing a longer one
// with tooLarge.
func readJSON(r *http.Request, v any, limit int, tooLarge error) error {
	b, err := io.ReadAll(io.LimitReader(r.Body, int64(limit)+1))
	if err != nil {
		return fmt.Errorf("read body: %w", err)
	}
	if len(b) > limit {
		return tooLarge
	}
	if err := json.Unmarshal(b, v); err != nil {
		return fmt.Errorf("bad body: %w", err)
	}
	return nil
}

// bodyErr maps a request-body error to the HTTP status: oversize → 413,
// malformed → 400. (The previous tail recursed on itself — any malformed
// body hung the handler.)
func (s *Server) bodyErr(w http.ResponseWriter, err error) {
	if errors.Is(err, errBodyTooLarge) || errors.Is(err, errBatchTooLarge) {
		writeErr(w, http.StatusRequestEntityTooLarge, "too_large", err.Error())
		return
	}
	writeErr(w, http.StatusBadRequest, "bad_body", err.Error())
}

// scriptCheckTimeout bounds one write-time --check compile. A hung compile
// (pathological script, wedged sandbox binary) must not pin a handler
// goroutine and a V8 process forever; on timeout the write is accepted — the
// runtime heal path (sandbox watchdog + respawn cap) is the trust boundary,
// not this pre-check (M10.1). The user opted out of a concurrency cap: the
// OOM killer is the contention backstop.
const scriptCheckTimeout = 5 * time.Second

func (s *Server) validateScript(r *http.Request, script string) error {
	ctx, cancel := context.WithTimeout(r.Context(), scriptCheckTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, s.sandboxBin, "--check")
	cmd.Stdin = bytes.NewBufferString(s.prelude() + "\n" + script)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err == nil {
		return nil
	}
	if ctx.Err() == context.DeadlineExceeded {
		// --check infra hang: best-effort accept (same contract as an
		// unavailable binary). The live shader's own watchdog and respawn cap
		// is where a genuinely bad script is caught.
		s.logger.Warn("script check timed out; accepting write", "err", err)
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

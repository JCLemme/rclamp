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
	s.scheduleOrApply(w, r, id, &schedOp{
		apply: func(tx *scene.Tx) opResult {
			tx.DeleteAll()
			return opResult{status: http.StatusNoContent}
		},
		audit: func(res opResult) { s.auditLine(id, "scene.delete", nil) },
		reply: func(w http.ResponseWriter, res opResult) { w.WriteHeader(res.status) },
	})
}

func (s *Server) createShader(w http.ResponseWriter, r *http.Request) {
	id, _ := identityFrom(r.Context())
	var body struct {
		Type     string          `json:"type"`
		Script   string          `json:"script"`
		Position json.RawMessage `json:"position"` // null | int | "top" | "bottom"
		// Optional: the shader starts with them, from its first frame,
		// instead of being masked or muted a moment after it starts. Left
		// out, it's unmasked and unmuted.
		Mask  []int `json:"mask"`
		Muted bool  `json:"muted"`
	}
	if err := decodeBody(r, &body); err != nil {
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
	// The schedule is read before the shader starts, so a bad one costs no
	// sandbox and a future one gets its 202 however long the start takes.
	due, scheduled, err := scheduledDue(r, time.Now())
	if err != nil {
		writeErr(w, http.StatusBadRequest, "bad_schedule", err.Error())
		return
	}
	// The shader's sandbox starts and loads the script before the shader goes
	// in (scene.PrepareShader), so it renders in the first frame it's in,
	// already masked and muted as asked. Its compile is the create's
	// write-time check (§10.1), in place of --check.
	p, err := s.mgr.PrepareShader(body.Type, body.Script, id.Name(), scene.Initial{Mask: body.Mask, Muted: body.Muted})
	if err != nil {
		var ce *scene.CompileError
		if errors.As(err, &ce) {
			writeErr(w, http.StatusBadRequest, "js_compile", err.Error())
			return
		}
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	var sid int64
	s.scheduleOrApplyAt(w, id, due, scheduled, &schedOp{
		// Position resolves when the op applies: "bottom" means bottom when
		// the scene changes, not when the request arrived.
		apply: func(tx *scene.Tx) opResult {
			var ok bool
			sid, ok = tx.AddPrepared(p, parsePosition(body.Position, tx.Len()))
			if !ok {
				return opResult{http.StatusInternalServerError, "internal", "prepared shader already used"}
			}
			return opResult{status: http.StatusCreated}
		},
		discard: p.Discard,
		// Its id is known now, so a scheduled create's 202 says it: what's
		// scheduled for the shader after (or with) it can name it.
		created: p.ID(),
		audit: func(res opResult) {
			if res.status >= 400 {
				return
			}
			s.auditLine(id, "scene.create", map[string]any{"shader_id": sid})
			// Audited as if masked and muted just after: the same lines those
			// endpoints write.
			if len(body.Mask) > 0 {
				s.auditLine(id, "shader.mask", map[string]any{"shader_id": sid, "lights": len(body.Mask)})
			}
			if body.Muted {
				s.auditLine(id, "shader.mute", map[string]any{"shader_id": sid})
			}
		},
		reply: func(w http.ResponseWriter, res opResult) {
			d, _ := s.mgr.GetShader(sid)
			writeJSON(w, res.status, d)
		},
	})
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
		if err := decodeBody(r, &tpl); err != nil {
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
		s.scheduleOrApply(w, r, actor, &schedOp{
			apply: func(tx *scene.Tx) opResult {
				s.mgr.RoomTone().Merge(&tpl)
				return opResult{status: http.StatusOK}
			},
			audit: func(res opResult) {
				if len(tpl.Lights) > 0 {
					s.auditLine(actor, "roomtone.set", map[string]any{})
				}
			},
			reply: func(w http.ResponseWriter, res opResult) {
				d, _ := s.mgr.GetShader(0)
				writeJSON(w, res.status, d)
			},
		})
		return
	}
	var body struct {
		Script string `json:"script"`
	}
	if err := decodeBody(r, &body); err != nil {
		s.bodyErr(w, err)
		return
	}
	if err := s.validateScript(r, body.Script); err != nil {
		writeErr(w, http.StatusBadRequest, "js_compile", err.Error())
		return
	}
	s.scheduleOrApply(w, r, actor, &schedOp{
		apply: func(tx *scene.Tx) opResult {
			if !tx.SetScript(idn, body.Script, actor.Name()) {
				return opResult{http.StatusNotFound, "not_found", "no such shader"}
			}
			return opResult{status: http.StatusOK}
		},
		audit: func(res opResult) {
			if res.status < 400 {
				s.auditLine(actor, "shader.put", map[string]any{"shader_id": idn})
			}
		},
		reply: func(w http.ResponseWriter, res opResult) {
			d, _ := s.mgr.GetShader(idn)
			writeJSON(w, res.status, d)
		},
	})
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
	s.scheduleOrApply(w, r, actor, &schedOp{
		apply: func(tx *scene.Tx) opResult {
			if !tx.DeleteShader(idn) {
				return opResult{http.StatusNotFound, "not_found", "no such shader"}
			}
			return opResult{status: http.StatusNoContent}
		},
		audit: func(res opResult) {
			if res.status < 400 {
				s.auditLine(actor, "shader.delete", map[string]any{"shader_id": idn})
			}
		},
		reply: func(w http.ResponseWriter, res opResult) { w.WriteHeader(res.status) },
	})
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
	if err := decodeBody(r, &body); err != nil {
		s.bodyErr(w, err)
		return
	}
	var oldPos, newPos int
	s.scheduleOrApply(w, r, actor, &schedOp{
		apply: func(tx *scene.Tx) opResult {
			var moved bool
			oldPos, newPos, moved = tx.MoveShader(idn, parsePosition(body.Position, tx.Len()))
			if !moved {
				return opResult{http.StatusNotFound, "not_found", "no such shader"}
			}
			return opResult{status: http.StatusNoContent}
		},
		audit: func(res opResult) {
			if res.status < 400 {
				s.auditLine(actor, "shader.move", map[string]any{
					"shader_id": idn,
					"from":      strconv.Itoa(oldPos),
					"to":        strconv.Itoa(newPos),
				})
			}
		},
		reply: func(w http.ResponseWriter, res opResult) { w.WriteHeader(res.status) },
	})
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
	if err := decodeBody(r, &body); err != nil {
		s.bodyErr(w, err)
		return
	}
	if body.Muted == nil {
		writeErr(w, http.StatusBadRequest, "bad_body", "muted required")
		return
	}
	s.scheduleOrApply(w, r, actor, &schedOp{
		apply: func(tx *scene.Tx) opResult {
			if !tx.SetMuted(idn, *body.Muted) {
				return opResult{http.StatusNotFound, "not_found", "no such shader"}
			}
			return opResult{status: http.StatusNoContent}
		},
		audit: func(res opResult) {
			if res.status >= 400 {
				return
			}
			if *body.Muted {
				s.auditLine(actor, "shader.mute", map[string]any{"shader_id": idn})
			} else {
				s.auditLine(actor, "shader.unmute", map[string]any{"shader_id": idn})
			}
		},
		reply: func(w http.ResponseWriter, res opResult) { w.WriteHeader(res.status) },
	})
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
	if err := decodeBody(r, &body); err != nil {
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
	s.scheduleOrApply(w, r, actor, &schedOp{
		apply: func(tx *scene.Tx) opResult {
			if !tx.SetMask(idn, *body.Mask) {
				return opResult{http.StatusNotFound, "not_found", "no such shader"}
			}
			return opResult{status: http.StatusNoContent}
		},
		audit: func(res opResult) {
			if res.status < 400 {
				s.auditLine(actor, "shader.mask", map[string]any{"shader_id": idn, "lights": len(*body.Mask)})
			}
		},
		reply: func(w http.ResponseWriter, res opResult) { w.WriteHeader(res.status) },
	})
}

// checkMask makes sure every id in a mask (setMask's, or createShader's) is
// a light.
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

// getTime is the clock frames are made by and stamped with (initial_time), in
// ms, to the microsecond: read as near the answer as can be, so a client can
// work out its own clock's offset from it by the request's round trip.
func (s *Server) getTime(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"now_ms": float64(time.Now().UnixMicro()) / 1000})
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
		// Frames the top of the scene didn't make in time (scene/chain.go).
		"frames": s.mgr.FrameStats(),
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
	if err := decodeBody(r, &body); err != nil {
		s.bodyErr(w, err)
		return
	}
	if body.Code == nil {
		writeErr(w, http.StatusBadRequest, "bad_body", "code required")
		return
	}
	// A scheduled eval queues first, runs at the due time, and audits when it
	// runs (evals can't join the scene transaction — see schedule.go).
	if due, sched, err := scheduledDue(r, time.Now()); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_schedule", err.Error())
		return
	} else if sched {
		j := &scheduledJob{
			due:   due,
			actor: actor,
			eval: &evalSchedOp{
				shader: idn,
				code:   *body.Code,
				audit: func() {
					s.auditLine(actor, "shader.eval", map[string]any{"shader_id": idn, "code": *body.Code})
				},
			},
		}
		jid, enq := s.sched.enqueue(j)
		if !enq {
			writeErr(w, http.StatusTooManyRequests, "schedule_full", "too many scheduled requests queued")
			return
		}
		s.logger.Info("eval scheduled", "user", actor.Name(), "job", jid, "shader", idn, "due", due.Format(time.RFC3339))
		writeJSON(w, http.StatusAccepted, map[string]any{"id": jid, "scheduled_at": due.Format(time.RFC3339Nano)})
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

// decodeBody decodes the JSON request body into v. The whole body is read:
// scripts are legitimate large uploads, so there is no size cap here.
func decodeBody(r *http.Request, v any) error {
	b, err := io.ReadAll(r.Body)
	if err != nil {
		return fmt.Errorf("read body: %w", err)
	}
	if err := json.Unmarshal(b, v); err != nil {
		return fmt.Errorf("bad body: %w", err)
	}
	return nil
}

// bodyErr maps a request-body error to the HTTP status: malformed → 400.
// (The previous tail recursed on itself — any malformed body hung the handler.)
func (s *Server) bodyErr(w http.ResponseWriter, err error) {
	writeErr(w, http.StatusBadRequest, "bad_body", err.Error())
}

// scriptCheckTimeout bounds one write-time --check compile (a PUT's; a
// create's check is its own sandbox, scene.PrepareShader). A hung compile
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

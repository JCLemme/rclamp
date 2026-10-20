package api

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"arclamp/internal/auth"
	"arclamp/internal/room"
	"arclamp/internal/scene"
)

// POST /v1/scene/batch makes several changes to the scene at once, or none
// of them (scene.ApplyBatch). Each op is the body of the endpoint it
// mirrors, plus "op" saying which and, for an op on a shader, "shader"
// naming it: by id, or by the "ref" a create earlier in the batch gave it.
// Each is checked as its endpoint checks its body, and an op that fails is
// answered with that endpoint's status, code and message, after "op N: ".
// The single-change endpoints go through the same scene.ApplyBatch, each
// with a batch of one op (applyOne).

// batchOp is one op of a batch, as sent: the fields of every endpoint's
// body, each op using its own.
type batchOp struct {
	Op       string          `json:"op"`
	Ref      string          `json:"ref"`
	Shader   json.RawMessage `json:"shader"`
	Type     string          `json:"type"`
	Script   string          `json:"script"`
	Position json.RawMessage `json:"position"`
	Mask     *[]int          `json:"mask"`
	Muted    *bool           `json:"muted"`
}

// roomtoneRefusal is how each op on the roomtone is refused, as its
// endpoint refuses it. (PUT /v1/shader/0 takes a template, not a script:
// a batch sets it with a roomtone op.)
var roomtoneRefusal = map[string]string{
	scene.OpScript: "roomtone has no script",
	scene.OpDelete: "roomtone cannot be deleted",
	scene.OpMove:   "roomtone position is fixed",
	scene.OpMuted:  "roomtone cannot be muted",
	scene.OpMask:   "roomtone cannot be masked",
}

// opError is why an op was refused: the status, code and message its
// endpoint answers with.
type opError struct {
	status    int
	code, msg string
}

func badOp(format string, args ...any) *opError {
	return &opError{http.StatusBadRequest, "bad_body", fmt.Sprintf(format, args...)}
}

// batchResult is what one op did, in a batch's response.
type batchResult struct {
	Op   string `json:"op"`
	ID   int64  `json:"id"`
	Ref  string `json:"ref,omitempty"`
	From int    `json:"from,omitempty"`
	To   int    `json:"to,omitempty"`
}

func (s *Server) applyBatch(w http.ResponseWriter, r *http.Request) {
	actor, _ := identityFrom(r.Context())
	var body struct {
		Ops []json.RawMessage `json:"ops"`
	}
	if err := readJSON(r, &body, maxBatchBody, errBatchTooLarge); err != nil {
		s.bodyErr(w, err)
		return
	}
	if body.Ops == nil {
		writeErr(w, http.StatusBadRequest, "bad_body", "ops required")
		return
	}
	if len(body.Ops) > maxBatchOps {
		writeErr(w, http.StatusRequestEntityTooLarge, "too_large", fmt.Sprintf("batch has %d ops; the limit is %d", len(body.Ops), maxBatchOps))
		return
	}
	// First, without the scene: each op as its endpoint checks its body,
	// then the refs, then (slowest) each script's compile. None of this
	// may hold the scene lock: it would stall the pump.
	ops := make([]scene.Op, len(body.Ops))
	for i, raw := range body.Ops {
		op, e := s.parseOp(raw)
		if e != nil {
			writeOpErr(w, i, e)
			return
		}
		ops[i] = op
	}
	if err := scene.CheckRefs(ops); err != nil {
		writeBatchErr(w, err)
		return
	}
	compiled := map[string]error{} // each script compiled once
	for i, op := range ops {
		if op.Kind != scene.OpCreate && op.Kind != scene.OpScript {
			continue
		}
		err, done := compiled[op.Script]
		if !done {
			err = s.validateScript(r, op.Script)
			compiled[op.Script] = err
		}
		if err != nil {
			writeOpErr(w, i, &opError{http.StatusBadRequest, "js_compile", err.Error()})
			return
		}
	}
	// Then against the scene, all at once.
	res, err := s.mgr.ApplyBatch(ops, actor.Name())
	if err != nil {
		writeBatchErr(w, err)
		return
	}
	batch := newBatchID()
	results := make([]batchResult, len(ops))
	for i, op := range ops {
		s.auditOp(actor, op, res.Ops[i], batch)
		results[i] = batchResult{Op: op.Kind, ID: res.Ops[i].ID, From: res.Ops[i].From, To: res.Ops[i].To}
		if op.Kind == scene.OpCreate {
			results[i].Ref = op.Ref
		}
	}
	shaders, removed := res.Shaders, res.Removed
	if shaders == nil {
		shaders = []scene.ShaderDescriptor{}
	}
	if removed == nil {
		removed = []int64{}
	}
	writeJSON(w, http.StatusOK, struct {
		Batch   string                   `json:"batch"`
		Results []batchResult            `json:"results"`
		Shaders []scene.ShaderDescriptor `json:"shaders"`
		Removed []int64                  `json:"removed"`
	}{batch, results, shaders, removed})
}

// parseOp reads one op of a batch and checks it as its endpoint checks its
// body, in the same order: all but the script's compile, which comes once
// every op has been read, and what needs the scene, which ApplyBatch
// checks.
func (s *Server) parseOp(raw json.RawMessage) (scene.Op, *opError) {
	var b batchOp
	if err := json.Unmarshal(raw, &b); err != nil {
		return scene.Op{}, badOp("bad op: %v", err)
	}
	op := scene.Op{Kind: b.Op}
	switch b.Op {
	case scene.OpCreate:
		if b.Type != scene.TypeJS {
			return op, &opError{http.StatusBadRequest, "bad_type", `only "js" shaders can be created`}
		}
		if b.Mask != nil {
			if err := s.checkMask(*b.Mask); err != nil {
				return op, badOp("%v", err)
			}
			op.Initial.Mask = *b.Mask
		}
		op.Initial.Muted = b.Muted != nil && *b.Muted
		place, err := parsePlace(b.Position)
		if err != nil {
			return op, badOp("%v", err)
		}
		op.Ref, op.Script, op.Place = b.Ref, b.Script, place
	case scene.OpScript, scene.OpDelete, scene.OpMove, scene.OpMask, scene.OpMuted:
		t, err := parseTarget(b.Shader)
		if err != nil {
			return op, badOp("shader %v", err)
		}
		if t.Ref == "" && t.ID == 0 {
			return op, &opError{http.StatusConflict, "roomtone", roomtoneRefusal[b.Op]}
		}
		op.Shader = t
		switch b.Op {
		case scene.OpScript:
			op.Script = b.Script
		case scene.OpMove:
			if op.Place, err = parsePlace(b.Position); err != nil {
				return op, badOp("%v", err)
			}
		case scene.OpMask:
			if b.Mask == nil {
				return op, badOp("mask required")
			}
			if err := s.checkMask(*b.Mask); err != nil {
				return op, badOp("%v", err)
			}
			op.Mask = *b.Mask
		case scene.OpMuted:
			if b.Muted == nil {
				return op, badOp("muted required")
			}
			op.Muted = *b.Muted
		}
	case scene.OpRoomtone:
		// The op is PUT /v1/shader/0's body: {"lights": {...}}.
		var tpl room.Template
		if err := json.Unmarshal(raw, &tpl); err != nil {
			return op, badOp("bad op: %v", err)
		}
		if err := s.validateRoomTemplate(&tpl); err != nil {
			return op, &opError{http.StatusBadRequest, "bad_template", err.Error()}
		}
		op.Template = &tpl
	case "":
		return op, badOp("op required")
	default:
		return op, badOp("unknown op %q", b.Op)
	}
	if len(op.Script) > maxScript {
		return op, &opError{http.StatusRequestEntityTooLarge, "too_large", "script exceeds 256 KiB limit"}
	}
	return op, nil
}

// applyOne makes one op, for the endpoint it mirrors, as a batch of its
// own, and audits it as that endpoint always has. If it can't be made, it
// answers as that endpoint always has, and returns false.
func (s *Server) applyOne(w http.ResponseWriter, actor auth.Identity, op scene.Op) (*scene.BatchResult, bool) {
	res, err := s.mgr.ApplyBatch([]scene.Op{op}, actor.Name())
	if err != nil {
		status, code := batchErrStatus(err)
		msg := err.Error()
		var be *scene.BatchError
		switch {
		case errors.Is(err, scene.ErrNotFound):
			msg = "no such shader"
		case errors.As(err, &be):
			msg = be.Msg
		}
		writeErr(w, status, code, msg)
		return nil, false
	}
	s.auditOp(actor, op, res.Ops[0], "")
	return res, true
}

// batchErrStatus is the status and code for why ApplyBatch refused a batch.
func batchErrStatus(err error) (int, string) {
	switch {
	case errors.Is(err, scene.ErrNotFound), errors.Is(err, scene.ErrNoAnchor):
		return http.StatusNotFound, "not_found"
	case errors.Is(err, scene.ErrRoomtone):
		return http.StatusConflict, "roomtone"
	case errors.Is(err, scene.ErrBadOp):
		return http.StatusBadRequest, "bad_body"
	}
	return http.StatusInternalServerError, "internal"
}

// writeOpErr answers a batch refused for op i: the error body, with "op".
func writeOpErr(w http.ResponseWriter, i int, e *opError) {
	writeJSON(w, e.status, map[string]any{"error": fmt.Sprintf("op %d: %s", i, e.msg), "code": e.code, "op": i})
}

// writeBatchErr answers a batch ApplyBatch (or CheckRefs) refused.
func writeBatchErr(w http.ResponseWriter, err error) {
	status, code := batchErrStatus(err)
	var be *scene.BatchError
	if !errors.As(err, &be) {
		writeErr(w, status, code, err.Error())
		return
	}
	writeOpErr(w, be.Op, &opError{status, code, be.Msg})
}

// auditOp writes the audit lines for an op that was made: the lines its
// endpoint writes, with the batch's id when it was part of one.
func (s *Server) auditOp(actor auth.Identity, op scene.Op, res scene.OpResult, batch string) {
	line := func(action string, extra map[string]any) {
		if batch != "" {
			extra["batch"] = batch
		}
		s.auditLine(actor, action, extra)
	}
	sid := res.ID
	switch op.Kind {
	case scene.OpCreate:
		line("scene.create", map[string]any{"shader_id": sid})
		// A create with a mask or muted is audited as if they'd been set
		// just after: the same lines those endpoints write.
		if len(op.Initial.Mask) > 0 {
			line("shader.mask", map[string]any{"shader_id": sid, "lights": len(op.Initial.Mask)})
		}
		if op.Initial.Muted {
			line("shader.mute", map[string]any{"shader_id": sid})
		}
	case scene.OpScript:
		line("shader.put", map[string]any{"shader_id": sid})
	case scene.OpDelete:
		line("shader.delete", map[string]any{"shader_id": sid})
	case scene.OpMove:
		line("shader.move", map[string]any{"shader_id": sid, "from": strconv.Itoa(res.From), "to": strconv.Itoa(res.To)})
	case scene.OpMask:
		line("shader.mask", map[string]any{"shader_id": sid, "lights": len(op.Mask)})
	case scene.OpMuted:
		if op.Muted {
			line("shader.mute", map[string]any{"shader_id": sid})
		} else {
			line("shader.unmute", map[string]any{"shader_id": sid})
		}
	case scene.OpRoomtone:
		// Only a merge that names a light changes anything.
		if op.Template != nil && len(op.Template.Lights) > 0 {
			line("roomtone.set", map[string]any{})
		}
	}
}

// newBatchID names a batch, in its response and on its audit lines: 12 hex
// digits, like a token id.
func newBatchID() string {
	b := make([]byte, 6)
	rand.Read(b) // never fails (Go 1.24+)
	return hex.EncodeToString(b)
}

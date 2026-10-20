package api

import (
	"errors"
	"net/http"
	"strconv"

	"arclamp/internal/auth"
	"arclamp/internal/scene"
)

// The shader endpoints make their changes through scene.ApplyBatch, each
// as a batch of one op (applyOne), so a position by another shader is
// resolved where the change is made, under the scene lock.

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
	s.auditOp(actor, op, res.Ops[0])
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

// auditOp writes the audit lines for an op that was made: the lines its
// endpoint writes.
func (s *Server) auditOp(actor auth.Identity, op scene.Op, res scene.OpResult) {
	line := func(action string, extra map[string]any) {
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

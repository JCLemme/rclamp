package scene

import "fmt"

// Tx is a batch of scene mutations applied under one Manager lock hold
// (Transact). The pump holds the same lock for a whole tick, so a batch can
// never straddle one: the scene as sinks observe it changes exactly between
// two ticks, never partway through a batch. Scheduled same-instant API
// requests (§10.1) apply through one Tx, which is what their atomicity
// guarantee is made of.
type Tx struct{ m *Manager }

// Transact runs fn with the scene lock held; fn applies its mutations via
// tx. Only the Tx methods are safe inside fn — the locking Manager methods
// (AddShader, GetShader, Eval, …) would self-deadlock — and fn must stay
// in-memory: the pump (and every frame) is stalled for the duration.
func (m *Manager) Transact(fn func(tx *Tx)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	fn(&Tx{m: m})
}

// Len is the number of scene nodes (roomtone included).
func (tx *Tx) Len() int { return len(tx.m.nodes) }

// AddShader inserts a shader at the given position and starts its worker.
// Position is clamped as in Manager.AddShader; TypeJS only.
func (tx *Tx) AddShader(typ, script string, position int, user string) (int64, error) {
	if typ != TypeJS {
		return 0, fmt.Errorf("unsupported shader type %q (only %q can be created)", typ, TypeJS)
	}
	return tx.m.addShaderLocked(typ, script, position, user, Initial{})
}

// AddPrepared puts a prepared shader (PrepareShader) in at the given
// position, clamped as in AddShader, and returns its id; false if it was
// already added or discarded. Its sandbox is already running.
func (tx *Tx) AddPrepared(p *PreparedShader, position int) (int64, bool) {
	return tx.m.addPreparedLocked(p, position)
}

// DeleteShader removes a shader (roomtone cannot be removed).
func (tx *Tx) DeleteShader(id int64) bool { return tx.m.deleteShaderLocked(id) }

// DeleteAll removes every non-room shader.
func (tx *Tx) DeleteAll() { tx.m.deleteAllLocked() }

// MoveShader moves a shader to an absolute position, returning the old and
// new positions and whether the node exists.
func (tx *Tx) MoveShader(id int64, position int) (int, int, bool) {
	return tx.m.moveShaderLocked(id, position)
}

// SetScript updates a shader's script (the previous one becomes its LKG).
func (tx *Tx) SetScript(id int64, script string, user string) bool {
	return tx.m.setScriptLocked(id, script, user)
}

// SetMuted toggles a shader's mute (roomtone rejected).
func (tx *Tx) SetMuted(id int64, muted bool) bool { return tx.m.setMutedLocked(id, muted) }

// SetMask replaces the lights a shader may not change; an empty list clears
// the mask. Callers check the ids are lights.
func (tx *Tx) SetMask(id int64, lights []int) bool { return tx.m.setMaskLocked(id, lights) }

// EvalForFrame queues code for shader id's sandbox, to run before its render
// of frame (ms since 1970): a scheduled eval in its frame, as the frame's
// scene changes are (§10.1). It fails at once as Eval does (no such shader,
// the room tone, no sandbox); otherwise Wait has its outcome. Evals can't
// join the transaction itself: they run in the shader's own process.
func (tx *Tx) EvalForFrame(id int64, code string, frame int64) (*PendingEval, error) {
	return tx.m.evalForFrameLocked(id, code, frame)
}

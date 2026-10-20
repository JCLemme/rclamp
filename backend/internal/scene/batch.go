package scene

import (
	"errors"
	"fmt"
	"math"
	"slices"

	"arclamp/internal/room"
)

// A batch (ApplyBatch) is a list of changes to the scene, made all at once
// or not at all. Each op is checked against the scene as the ops before it
// would leave it, and only if every one can be made are they all made, in
// order, under one hold of the manager lock, with one rewiring of the
// mailboxes at the end. Everything that reads the scene under that lock
// sees it before the batch or after it, never partway: the pump's tick
// (roomTick: the room tone, which shaders are bridged, what goes to the
// sinks), Snapshot and so the scene events. The shaders' outputs then
// settle over the next beats, as they do after any single change: each
// sandbox renders against its latest input, asynchronously.

// Op kinds. Each is the change one endpoint makes on its own.
const (
	OpCreate   = "create"   // POST /v1/scene/shader
	OpScript   = "script"   // PUT /v1/shader/{id}
	OpDelete   = "delete"   // DELETE /v1/shader/{id}
	OpMove     = "move"     // POST /v1/shader/{id}/position
	OpMask     = "mask"     // POST /v1/shader/{id}/mask
	OpMuted    = "muted"    // POST /v1/shader/{id}/muted
	OpRoomtone = "roomtone" // PUT /v1/shader/0
)

// Op is one change in a batch. Kind says which, and so which fields it
// uses: a create, Script, Initial and Place, and Ref if later ops in the
// batch name the shader it makes; script, Shader and Script; delete,
// Shader; move, Shader and Place; mask, Shader and Mask; muted, Shader and
// Muted; roomtone, Template, merged into the room tone as RoomTone.Merge
// does. As for AddShader and SetMask, scripts and masks are the caller's
// to check first.
type Op struct {
	Kind     string
	Ref      string
	Shader   Target
	Script   string
	Initial  Initial
	Place    Place
	Mask     []int
	Muted    bool
	Template *room.Template
}

// Target names a shader: by ID, or by the Ref of a create earlier in the
// same batch (when Ref is set, ID is unused).
type Target struct {
	ID  int64
	Ref string
}

// Place is where a create or a move puts its shader, in render order. With
// neither After nor Before, it's Index, as AddShader and MoveShader take
// it: clamped into the scene, so 1 renders first (right after the
// roomtone, overridden by every other shader) and Bottom renders last.
// After puts it right after the shader named: it renders next, so it's
// above that shader and overrides it. Before puts it right before the
// shader named, which then overrides it. Both are set only by mistake;
// After wins.
type Place struct {
	Index  int
	After  *Target
	Before *Target
}

// Bottom is the Place index for the end of the scene: rendered last.
const Bottom = math.MaxInt

// OpResult is what an op did: the shader it acted on (a create's is the
// one it made; a roomtone op's is the roomtone, 0), and for a move, its
// position before and after.
type OpResult struct {
	ID       int64
	From, To int
}

// BatchResult is what a batch did: each op's result, in order; the
// descriptor of every shader it changed, in scene order, taken under the
// same hold of the lock (those whose position shifted because of a create,
// delete or move are included); and the ids of the shaders it deleted.
type BatchResult struct {
	Ops     []OpResult
	Shaders []ShaderDescriptor
	Removed []int64
}

// Shader returns the batch's descriptor of shader id, if it changed it.
func (b *BatchResult) Shader(id int64) (ShaderDescriptor, bool) {
	for _, d := range b.Shaders {
		if d.ID == id {
			return d, true
		}
	}
	return ShaderDescriptor{}, false
}

// Why a batch was refused, besides ErrNotFound (a shader it acts on isn't
// in the scene by then) and ErrRoomtone (it acts on the roomtone).
var (
	// ErrNoAnchor: a Place puts the shader after or before one that isn't
	// in the scene by then.
	ErrNoAnchor = errors.New("no such shader to place it by")
	// ErrBadOp: the op can't be made whatever the scene: a ref that names
	// no earlier create, or one already taken; a shader placed by itself,
	// or before the roomtone; an unknown kind.
	ErrBadOp = errors.New("bad op")
)

// BatchError is why ApplyBatch made none of a batch's changes: op Op
// (counting from 0) can't be made, as Msg says. Kind is ErrNotFound,
// ErrNoAnchor, ErrRoomtone or ErrBadOp, which errors.Is matches.
type BatchError struct {
	Op   int
	Kind error
	Msg  string
}

func (e *BatchError) Error() string { return fmt.Sprintf("op %d: %s", e.Op, e.Msg) }
func (e *BatchError) Unwrap() error { return e.Kind }

// CheckRefs checks a batch's refs, which don't depend on the scene: no two
// creates have the same Ref, and every Ref an op names (as its Shader, or
// in its Place) is a create's earlier in the batch. ApplyBatch checks them
// itself; this lets a caller refuse a batch before slower checks.
func CheckRefs(ops []Op) error {
	made := map[string]int{} // ref: the create that has it
	for i, op := range ops {
		for _, t := range op.named() {
			if _, ok := made[t.Ref]; t.Ref != "" && !ok {
				return &BatchError{Op: i, Kind: ErrBadOp, Msg: fmt.Sprintf("ref %q names no create before it", t.Ref)}
			}
		}
		if op.Kind == OpCreate && op.Ref != "" {
			if j, ok := made[op.Ref]; ok {
				return &BatchError{Op: i, Kind: ErrBadOp, Msg: fmt.Sprintf("ref %q is op %d's already", op.Ref, j)}
			}
			made[op.Ref] = i
		}
	}
	return nil
}

// named returns the shaders an op names: the one it acts on, and the one
// it's placed by.
func (op *Op) named() []Target {
	var ts []Target
	switch op.Kind {
	case OpScript, OpDelete, OpMove, OpMask, OpMuted:
		ts = append(ts, op.Shader)
	}
	if op.Kind == OpCreate || op.Kind == OpMove {
		if op.Place.After != nil {
			ts = append(ts, *op.Place.After)
		}
		if op.Place.Before != nil {
			ts = append(ts, *op.Place.Before)
		}
	}
	return ts
}

// ApplyBatch makes a batch's changes, all of them or none (see the top of
// this file), as user. A shader an op acts on must be in the scene by then,
// and not the roomtone, as for the single-change methods; if one isn't, or
// anything else is wrong with an op, the error is a *BatchError naming it.
// It holds the lock while it checks, so whatever is slow to check (a
// script's compile) is the caller's to do first.
func (m *Manager) ApplyBatch(ops []Op, user string) (*BatchResult, error) {
	if err := CheckRefs(ops); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	steps, err := m.planLocked(ops)
	if err != nil {
		return nil, err
	}
	return m.applyLocked(ops, steps, user), nil
}

// step is an op made concrete by planLocked: the shader it acts on, and
// for a create or a move, the position it goes to.
type step struct {
	id  int64
	pos int
}

// planLocked checks every op against the scene as the ops before it would
// leave it, changing nothing: it plays the batch out on a copy of the
// scene's order, giving each create the id addShaderLocked will.
func (m *Manager) planLocked(ops []Op) ([]step, error) {
	order := make([]int64, len(m.nodes))
	for i, n := range m.nodes {
		order[i] = n.id
	}
	nextID := m.nextID
	refs := map[string]int64{}
	deleted := map[int64]int{} // shader: the op that deleted it
	steps := make([]step, len(ops))

	// resolve returns the shader t names, and how to name it in an error.
	resolve := func(t Target) (int64, string) {
		if t.Ref == "" {
			return t.ID, fmt.Sprint(t.ID)
		}
		id, ok := refs[t.Ref]
		if !ok {
			id = -1 // in no scene; CheckRefs refuses this first anyway
		}
		return id, fmt.Sprintf("%q", t.Ref)
	}
	// gone is why a shader isn't in the scene, if an earlier op deleted it.
	gone := func(id int64) string {
		if j, ok := deleted[id]; ok {
			return fmt.Sprintf(" (op %d deleted it)", j)
		}
		return ""
	}
	// place resolves p to a position in rest, the scene's order without
	// the shader being placed (self), as addShaderLocked and
	// moveShaderLocked take it.
	place := func(i int, rest []int64, p Place, self int64) (int, error) {
		anchor, side := p.After, "after"
		if anchor == nil {
			anchor, side = p.Before, "before"
		}
		if anchor == nil {
			return min(max(p.Index, 1), len(rest)), nil
		}
		id, name := resolve(*anchor)
		if id == self {
			return 0, &BatchError{Op: i, Kind: ErrBadOp, Msg: fmt.Sprintf("can't put shader %s %s itself", name, side)}
		}
		at := slices.Index(rest, id)
		switch {
		case at < 0:
			return 0, &BatchError{Op: i, Kind: ErrNoAnchor, Msg: fmt.Sprintf("no such shader %s to put it %s%s", name, side, gone(id))}
		case p.After != nil:
			return at + 1, nil
		case at == 0:
			return 0, &BatchError{Op: i, Kind: ErrBadOp, Msg: "nothing renders before the roomtone"}
		}
		return at, nil
	}

	for i, op := range ops {
		switch op.Kind {
		case OpCreate:
			pos, err := place(i, order, op.Place, nextID)
			if err != nil {
				return nil, err
			}
			steps[i] = step{id: nextID, pos: pos}
			order = slices.Insert(order, pos, nextID)
			if op.Ref != "" {
				refs[op.Ref] = nextID
			}
			nextID++
		case OpScript, OpDelete, OpMove, OpMask, OpMuted:
			id, name := resolve(op.Shader)
			at := slices.Index(order, id)
			if at < 0 {
				return nil, &BatchError{Op: i, Kind: ErrNotFound, Msg: fmt.Sprintf("no such shader %s%s", name, gone(id))}
			}
			if at == 0 { // the roomtone, always first
				return nil, &BatchError{Op: i, Kind: ErrRoomtone, Msg: fmt.Sprintf("shader %s is the roomtone: it can't take a %s op", name, op.Kind)}
			}
			steps[i] = step{id: id}
			switch op.Kind {
			case OpDelete:
				order = slices.Delete(order, at, at+1)
				deleted[id] = i
			case OpMove:
				rest := slices.Delete(order, at, at+1)
				pos, err := place(i, rest, op.Place, id)
				if err != nil {
					return nil, err
				}
				steps[i].pos = pos
				order = slices.Insert(rest, pos, id)
			}
		case OpRoomtone:
			steps[i] = step{id: 0}
		default:
			return nil, &BatchError{Op: i, Kind: ErrBadOp, Msg: fmt.Sprintf("unknown op %q", op.Kind)}
		}
	}
	return steps, nil
}

// applyLocked makes a planned batch's changes. None can fail: planLocked
// played them out on this same scene, under this same hold of the lock.
func (m *Manager) applyLocked(ops []Op, steps []step, user string) *BatchResult {
	was := make(map[int64]int, len(m.nodes)) // shader: its position before
	for i, n := range m.nodes {
		was[n.id] = i
	}
	res := &BatchResult{Ops: make([]OpResult, len(ops))}
	changed := map[int64]bool{}
	var made []*node
	for i, op := range ops {
		s := steps[i]
		r := OpResult{ID: s.id}
		switch op.Kind {
		case OpCreate:
			// Its id is s.id: planLocked counted from the same nextID.
			made = append(made, m.addShaderLocked(op.Script, s.pos, user, op.Initial))
		case OpScript:
			m.setScriptLocked(s.id, op.Script, user)
		case OpDelete:
			m.deleteShaderLocked(s.id)
			res.Removed = append(res.Removed, s.id)
		case OpMove:
			r.From, r.To, _ = m.moveShaderLocked(s.id, s.pos)
		case OpMask:
			m.setMaskLocked(s.id, op.Mask)
		case OpMuted:
			m.setMutedLocked(s.id, op.Muted)
		case OpRoomtone:
			m.rt.Merge(op.Template)
		}
		changed[s.id] = true
		res.Ops[i] = r
	}
	m.rebuildMailboxesLocked()
	for _, n := range made {
		// Unless a later op deleted it, or a script op already started it.
		if n.w == nil && m.nodeAt(n.id) != nil {
			startWorker(m, n)
		}
	}
	for i, d := range m.snapshotLocked() {
		if pos, ok := was[d.ID]; changed[d.ID] || !ok || pos != i {
			res.Shaders = append(res.Shaders, d)
		}
	}
	return res
}

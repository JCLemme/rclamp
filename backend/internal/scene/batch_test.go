package scene

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"arclamp/internal/room"
)

// batchScene is a scene of three shaders: 1, 2 and 3, in that order.
func batchScene(t *testing.T) *Manager {
	t.Helper()
	m := sceneTestManager(t)
	for _, s := range []string{"s1", "s2", "s3"} {
		if _, err := m.AddShader("js", s, Bottom, "u", Initial{}); err != nil {
			t.Fatal(err)
		}
	}
	return m
}

// sceneOrder is the scene's shader ids, in render order.
func sceneOrder(m *Manager) []int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]int64, len(m.nodes))
	for i, n := range m.nodes {
		out[i] = n.id
	}
	return out
}

// checkWired fails unless every node reads the mailbox the node before it
// writes, as rebuildMailboxesLocked leaves them.
func checkWired(t *testing.T, m *Manager) {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.boxes) != len(m.nodes) {
		t.Fatalf("%d mailboxes for %d nodes", len(m.boxes), len(m.nodes))
	}
	for i, n := range m.nodes {
		var in *Mailbox
		if i > 0 {
			in = m.boxes[i-1]
		}
		if n.in.Load() != in || n.out.Load() != m.boxes[i] {
			t.Fatalf("node %d at %d isn't wired to its neighbors", n.id, i)
		}
	}
}

// sceneState is everything a batch can change, as one string: each shader
// in order with its script, mute and mask, the room tone, the next id.
func sceneState(m *Manager) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var b strings.Builder
	for _, n := range m.nodes {
		fmt.Fprintf(&b, "%d %q lkg %q muted %v mask %v by %s; ", n.id, n.script, n.lkg, n.muted.Load(), n.maskIDs(), n.modifiedBy)
	}
	fmt.Fprintf(&b, "room %v; next %d", m.rt.Get().Lights, m.nextID)
	return b.String()
}

func after(t Target) Place    { return Place{After: &t} }
func before(t Target) Place   { return Place{Before: &t} }
func target(id int64) Target  { return Target{ID: id} }
func named(ref string) Target { return Target{Ref: ref} }

// TestApplyBatch: a batch that creates a shader (naming it with a ref),
// masks and mutes it, moves others by it, deletes one and sets the room
// tone leaves the scene as those changes would one by one, wired, with the
// new shader running, and says what it did.
func TestApplyBatch(t *testing.T) {
	m := batchScene(t) // [0 1 2 3]
	res, err := m.ApplyBatch([]Op{
		{Kind: OpCreate, Ref: "n", Script: "sn", Place: before(target(2))}, // [0 1 4 2 3]
		{Kind: OpMask, Shader: named("n"), Mask: []int{33}},                //
		{Kind: OpMuted, Shader: named("n"), Muted: true},                   //
		{Kind: OpMove, Shader: target(3), Place: after(named("n"))},        // [0 1 4 3 2]
		{Kind: OpMove, Shader: target(2), Place: before(named("n"))},       // [0 1 2 4 3]
		{Kind: OpDelete, Shader: target(1)},                                // [0 2 4 3]
		{Kind: OpMove, Shader: target(3), Place: Place{Index: 1}},          // [0 3 2 4]
		{Kind: OpRoomtone, Template: &room.Template{Lights: map[int]map[string]float32{33: {"brightness": 0.25}}}},
	}, "batcher")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := sceneOrder(m), []int64{0, 3, 2, 4}; !reflect.DeepEqual(got, want) {
		t.Fatalf("order = %v, want %v", got, want)
	}
	checkWired(t, m)
	want := []OpResult{{ID: 4}, {ID: 4}, {ID: 4}, {ID: 3, From: 4, To: 3}, {ID: 2, From: 4, To: 2}, {ID: 1}, {ID: 3, From: 3, To: 1}, {ID: 0}}
	if !reflect.DeepEqual(res.Ops, want) {
		t.Fatalf("results = %+v, want %+v", res.Ops, want)
	}
	if !reflect.DeepEqual(res.Removed, []int64{1}) {
		t.Fatalf("removed = %v, want [1]", res.Removed)
	}
	// Every shader changed: the roomtone's template, 3 and 2 moved, 4 new.
	var got []int64
	for _, d := range res.Shaders {
		got = append(got, d.ID)
	}
	if !reflect.DeepEqual(got, []int64{0, 3, 2, 4}) {
		t.Fatalf("descriptors of %v, want 0, 3, 2, 4", got)
	}
	for _, d := range m.Snapshot() {
		masked := d.ID == 4
		if d.Muted != masked || (masked && !reflect.DeepEqual(d.Mask, []int{33})) || (!masked && d.Mask != nil) {
			t.Fatalf("shader %d: muted %v, mask %v; only 4 should be muted and masked from 33", d.ID, d.Muted, d.Mask)
		}
		if bd, _ := res.Shader(d.ID); bd.Position != d.Position || bd.Muted != d.Muted {
			t.Fatalf("batch's descriptor of %d = %+v, scene's %+v", d.ID, bd, d)
		}
	}
	if d, _ := res.Shader(4); d.Script != "sn" || d.CreatedBy != "batcher" || d.Position != 3 {
		t.Fatalf("new shader = %+v", d)
	}
	if got := m.rt.Get().Lights[33]["brightness"]; got != 0.25 {
		t.Fatalf("room tone brightness of 33 = %v, want 0.25", got)
	}
	m.mu.Lock()
	started := m.nodeAt(4).w != nil
	m.mu.Unlock()
	if !started {
		t.Fatal("the new shader's worker never started")
	}
}

// TestBatchPlaces: "after X" puts a shader right after X in render order,
// so X's output is its input; "before X" right before, so its output is
// X's input. Indexes are as AddShader and MoveShader take them.
func TestBatchPlaces(t *testing.T) {
	for _, tc := range []struct {
		name string
		op   Op
		want []int64
	}{
		{"move after the roomtone", Op{Kind: OpMove, Shader: target(2), Place: after(target(0))}, []int64{0, 2, 1, 3}},
		{"move after the last", Op{Kind: OpMove, Shader: target(2), Place: after(target(3))}, []int64{0, 1, 3, 2}},
		{"move after the one before", Op{Kind: OpMove, Shader: target(2), Place: after(target(1))}, []int64{0, 1, 2, 3}},
		{"move before the first", Op{Kind: OpMove, Shader: target(2), Place: before(target(1))}, []int64{0, 2, 1, 3}},
		{"move before the one after", Op{Kind: OpMove, Shader: target(2), Place: before(target(3))}, []int64{0, 1, 2, 3}},
		{"move to the bottom", Op{Kind: OpMove, Shader: target(2), Place: Place{Index: Bottom}}, []int64{0, 1, 3, 2}},
		{"move to 0", Op{Kind: OpMove, Shader: target(2), Place: Place{Index: 0}}, []int64{0, 2, 1, 3}},
		{"create after the first", Op{Kind: OpCreate, Place: after(target(1))}, []int64{0, 1, 4, 2, 3}},
		{"create after the last", Op{Kind: OpCreate, Place: after(target(3))}, []int64{0, 1, 2, 3, 4}},
		{"create before the first", Op{Kind: OpCreate, Place: before(target(1))}, []int64{0, 4, 1, 2, 3}},
		{"create at the bottom", Op{Kind: OpCreate, Place: Place{Index: Bottom}}, []int64{0, 1, 2, 3, 4}},
		{"create at 99", Op{Kind: OpCreate, Place: Place{Index: 99}}, []int64{0, 1, 2, 3, 4}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := batchScene(t)
			res, err := m.ApplyBatch([]Op{tc.op}, "u")
			if err != nil {
				t.Fatal(err)
			}
			if got := sceneOrder(m); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("order = %v, want %v", got, tc.want)
			}
			checkWired(t, m)
			m.mu.Lock()
			defer m.mu.Unlock()
			n := m.nodeAt(res.Ops[0].ID)
			if a := tc.op.Place.After; a != nil && n.in.Load() != m.nodeAt(a.ID).out.Load() {
				t.Fatalf("placed after %d, but its input isn't %d's output", a.ID, a.ID)
			}
			if b := tc.op.Place.Before; b != nil && n.out.Load() != m.nodeAt(b.ID).in.Load() {
				t.Fatalf("placed before %d, but its output isn't %d's input", b.ID, b.ID)
			}
		})
	}
}

// TestApplyBatchAllOrNothing: a batch with an op that can't be made, after
// ops of every kind that could, changes nothing at all, and its error
// names that op and why.
func TestApplyBatchAllOrNothing(t *testing.T) {
	for _, tc := range []struct {
		name string
		bad  Op
		kind error
		msg  string
	}{
		{"no such shader", Op{Kind: OpMuted, Shader: target(99), Muted: true}, ErrNotFound, "op 8: no such shader 99"},
		{"deleted earlier", Op{Kind: OpMask, Shader: target(1)}, ErrNotFound, "op 8: no such shader 1 (op 4 deleted it)"},
		{"ref of a deleted shader", Op{Kind: OpScript, Shader: named("gone")}, ErrNotFound, `op 8: no such shader "gone" (op 7 deleted it)`},
		{"ref that names nothing", Op{Kind: OpScript, Shader: named("b")}, ErrBadOp, `op 8: ref "b" names no create before it`},
		{"ref named before its create", Op{Kind: OpMove, Shader: target(2), Place: after(named("late"))}, ErrBadOp, `op 8: ref "late" names no create before it`},
		{"ref taken", Op{Kind: OpCreate, Ref: "a"}, ErrBadOp, `op 8: ref "a" is op 0's already`},
		{"no anchor", Op{Kind: OpMove, Shader: target(2), Place: after(target(99))}, ErrNoAnchor, "op 8: no such shader 99 to put it after"},
		{"deleted anchor", Op{Kind: OpCreate, Place: before(target(1))}, ErrNoAnchor, "op 8: no such shader 1 to put it before (op 4 deleted it)"},
		{"placed by itself", Op{Kind: OpMove, Shader: target(2), Place: after(target(2))}, ErrBadOp, "op 8: can't put shader 2 after itself"},
		{"before the roomtone", Op{Kind: OpMove, Shader: target(2), Place: before(target(0))}, ErrBadOp, "op 8: nothing renders before the roomtone"},
		{"the roomtone", Op{Kind: OpDelete, Shader: target(0)}, ErrRoomtone, "op 8: shader 0 is the roomtone: it can't take a delete op"},
		{"unknown", Op{Kind: "paint"}, ErrBadOp, `op 8: unknown op "paint"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := batchScene(t)
			was := sceneState(m)
			res, err := m.ApplyBatch([]Op{
				{Kind: OpCreate, Ref: "a", Script: "sa", Initial: Initial{Mask: []int{1}, Muted: true}},
				{Kind: OpMove, Shader: named("a"), Place: Place{Index: 1}},
				{Kind: OpScript, Shader: target(2), Script: "new"},
				{Kind: OpMask, Shader: target(3), Mask: []int{33}},
				{Kind: OpDelete, Shader: target(1)},
				{Kind: OpRoomtone, Template: &room.Template{Lights: map[int]map[string]float32{33: {"brightness": 0.25}}}},
				{Kind: OpCreate, Ref: "gone"},
				{Kind: OpDelete, Shader: named("gone")},
				tc.bad,
				{Kind: OpMuted, Shader: target(3), Muted: true},
				{Kind: OpCreate, Ref: "late"},
			}, "u")
			var be *BatchError
			if res != nil || !errors.As(err, &be) || be.Op != 8 || !errors.Is(err, tc.kind) || err.Error() != tc.msg {
				t.Fatalf("got %v, %v; want op 8 refused: %q", res, err, tc.msg)
			}
			if now := sceneState(m); now != was {
				t.Fatalf("a refused batch changed the scene\nbefore: %s\nafter:  %s", was, now)
			}
			checkWired(t, m)
		})
	}
}

// TestBatchCreateDeleted: a shader a batch creates and deletes is gone, and
// one it creates and then gives a new script runs that script, the first as
// its last-known-good.
func TestBatchCreateDeleted(t *testing.T) {
	m := sceneTestManager(t)
	res, err := m.ApplyBatch([]Op{
		{Kind: OpCreate, Ref: "a", Script: "a1"},
		{Kind: OpCreate, Ref: "b", Script: "b1"},
		{Kind: OpScript, Shader: named("a"), Script: "a2"},
		{Kind: OpDelete, Shader: named("b")},
	}, "u")
	if err != nil {
		t.Fatal(err)
	}
	if got := sceneOrder(m); !reflect.DeepEqual(got, []int64{0, 1}) {
		t.Fatalf("order = %v, want [0 1]", got)
	}
	if !reflect.DeepEqual(res.Removed, []int64{2}) {
		t.Fatalf("removed = %v, want [2]", res.Removed)
	}
	m.mu.Lock()
	n := m.nodeAt(1)
	w, script, lkg := n.w, n.script, n.lkg
	m.mu.Unlock()
	if w == nil || script != "a2" || lkg != "a1" {
		t.Fatalf("shader 1: worker %v, script %q, lkg %q; want a worker, a2, a1", w != nil, script, lkg)
	}
}

// TestApplyBatchAtomic: nothing that reads the scene under the manager
// lock, as the pump's tick does, ever sees a batch partway through. Two
// batches turn the scene from one arrangement into another and back (each
// creating and deleting a shader on the way, moving all six shaders by
// anchors, and changing mutes, a mask and the room tone) while the pump
// runs and observers read what roomTick reads, as fast as they can. Every
// read must be one arrangement or the other.
func TestApplyBatchAtomic(t *testing.T) {
	m := sceneTestManager(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go m.Run(ctx)
	time.Sleep(50 * time.Millisecond) // let Run initialize m.ctx before AddShader
	for i := range 6 {
		if _, err := m.AddShader("js", fmt.Sprint("s", i+1), Bottom, "u", Initial{}); err != nil {
			t.Fatal(err)
		}
	}
	red := func(v float32) Op {
		return Op{Kind: OpRoomtone, Template: &room.Template{Lights: map[int]map[string]float32{1: {"red": v}}}}
	}
	// A: 1 to 6, 1 muted, light 1's room tone red 0.2.
	toA := []Op{
		{Kind: OpCreate, Ref: "tmp", Place: Place{Index: 1}},
		red(0.2),
		{Kind: OpMuted, Shader: target(6), Muted: false},
		{Kind: OpMove, Shader: target(1), Place: after(named("tmp"))},
		{Kind: OpMove, Shader: target(2), Place: after(target(1))},
		{Kind: OpMove, Shader: target(3), Place: after(target(2))},
		{Kind: OpMove, Shader: target(4), Place: after(target(3))},
		{Kind: OpMove, Shader: target(5), Place: after(target(4))},
		{Kind: OpMask, Shader: target(3), Mask: nil},
		{Kind: OpMuted, Shader: target(1), Muted: true},
		{Kind: OpDelete, Shader: named("tmp")},
	}
	// B: 6 to 1, 6 muted, 3 masked from 33, red 0.9.
	toB := []Op{
		{Kind: OpCreate, Ref: "tmp", Place: Place{Index: 1}},
		red(0.9),
		{Kind: OpMuted, Shader: target(1), Muted: false},
		{Kind: OpMove, Shader: target(6), Place: after(named("tmp"))},
		{Kind: OpMove, Shader: target(5), Place: after(target(6))},
		{Kind: OpMove, Shader: target(4), Place: after(target(5))},
		{Kind: OpMove, Shader: target(3), Place: after(target(4))},
		{Kind: OpMove, Shader: target(2), Place: after(target(3))},
		{Kind: OpMask, Shader: target(3), Mask: []int{33}},
		{Kind: OpMuted, Shader: target(6), Muted: true},
		{Kind: OpDelete, Shader: named("tmp")},
	}
	// look reads the scene as roomTick does: the order, which shaders are
	// muted (bridged), the masks, the room tone.
	look := func() string {
		m.mu.Lock()
		defer m.mu.Unlock()
		var b strings.Builder
		for _, n := range m.nodes {
			fmt.Fprintf(&b, "%d muted %v mask %v; ", n.id, n.muted.Load(), n.maskIDs())
		}
		fmt.Fprintf(&b, "room %v", m.rt.Get().Lights[1]["red"])
		return b.String()
	}
	apply := func(ops []Op) {
		if _, err := m.ApplyBatch(ops, "u"); err != nil {
			t.Fatal(err)
		}
	}
	apply(toA)
	a := look()
	apply(toB)
	b := look()
	if a == b || !strings.HasPrefix(a, "0 muted false mask []; 1 muted true") || !strings.HasPrefix(b, "0 muted false mask []; 6 muted true") {
		t.Fatalf("arrangements:\nA: %s\nB: %s", a, b)
	}

	var (
		done  = make(chan struct{})
		wg    sync.WaitGroup
		mu    sync.Mutex
		looks int
		odd   []string
	)
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-done:
					return
				default:
				}
				s := look()
				mu.Lock()
				looks++
				if s != a && s != b && len(odd) < 5 {
					odd = append(odd, s)
				}
				mu.Unlock()
			}
		}()
	}
	for range 300 {
		apply(toA)
		apply(toB)
	}
	close(done)
	wg.Wait()
	if len(odd) > 0 {
		t.Fatalf("%d looks; saw a batch partway:\n%s\nwant\nA: %s\nB: %s", looks, strings.Join(odd, "\n"), a, b)
	}
	t.Logf("%d looks, each A or B", looks)
}

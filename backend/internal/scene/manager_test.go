package scene

import (
	"encoding/json"
	"io"
	"log/slog"
	"testing"
	"time"

	"arclamp/internal/codec"
	"arclamp/internal/room"
	"arclamp/internal/state"
)

const sceneTestConfig = `{"id_width":1,"light_types":[
  {"name":"br30","channels":["red","green","blue","cold","warm"]},
  {"name":"par30","channels":["brightness"]}],
 "lights":[
  {"id":1,"type":"br30"},
  {"id":33,"type":"par30"}]}`

func sceneTestManager(t *testing.T) *Manager {
	t.Helper()
	var cfg state.Config
	if err := json.Unmarshal([]byte(sceneTestConfig), &cfg); err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	return New(&cfg, []byte(sceneTestConfig), "sandbox", func() string { return "" }, logger)
}

// TestHealthReportUptime ensures GET /v1/scene/health reports the uptime the
// worker stores from each STATUS heartbeat (M3).
func TestHealthReportUptime(t *testing.T) {
	m := sceneTestManager(t)
	m.mu.Lock()
	m.nodes = append(m.nodes, newNode(7, TypeJS, "u"))
	m.boxes = append(m.boxes, &Mailbox{})
	m.nodes[1].uptime.Store(42)
	m.mu.Unlock()

	h := m.HealthReport()
	if len(h) != 2 {
		t.Fatalf("health len = %d, want 2", len(h))
	}
	if h[1].ID != 7 || h[1].UptimeS != 42 {
		t.Fatalf("node uptime = %d, want 42", h[1].UptimeS)
	}
}

// TestRoomTickBridgesRestarting ensures a node in StateRestarting is bypassed
// in the pipeline: its input mailbox is bridged to its output so downstream
// keeps flowing during the process-respawn gap (M4).
func TestRoomTickBridgesRestarting(t *testing.T) {
	m := sceneTestManager(t)
	m.mu.Lock()
	m.nodes = append(m.nodes, newNode(7, TypeJS, "u"))
	m.boxes = append(m.boxes, &Mailbox{})
	m.rebuildMailboxesLocked()
	m.nodes[1].setState(StateRestarting)
	m.mu.Unlock()

	now := time.Now()
	var lastSeq uint64
	m.roomTick(now, &lastSeq)

	// With the fix, the restarting node's output mailbox is bridged to the
	// roomtone state written into mailbox 0.
	st, _ := m.boxes[1].Get()
	if st == nil {
		t.Fatal("restarting node output is nil: not bridged")
	}
	if st.InitialTime != now.UnixMilli() {
		t.Fatalf("bridged state initial_time = %d, want %d", st.InitialTime, now.UnixMilli())
	}
}

// TestMoveShaderReportsPositions ensures MoveShader surfaces the old and new
// positions so the API can audit shader.move from/to (low: from/to were never
// recorded).
func TestMoveShaderReportsPositions(t *testing.T) {
	m := sceneTestManager(t)
	if _, err := m.AddShader("js", "s1", 1, "u", Initial{}); err != nil {
		t.Fatal(err)
	}
	id2, err := m.AddShader("js", "s2", 1, "u", Initial{})
	if err != nil {
		t.Fatal(err)
	}
	// Initial order: [roomtone, s2(pos1), s1(pos2)] (s2 inserted at position 1).
	oldPos, newPos, ok := m.MoveShader(id2, 2)
	if !ok {
		t.Fatalf("MoveShader not ok")
	}
	if oldPos != 1 || newPos != 2 {
		t.Fatalf("move = (%d, %d), want (1, 2)", oldPos, newPos)
	}
	if _, _, ok := m.MoveShader(999, 1); ok {
		t.Fatal("MoveShader on unknown id should be not-ok")
	}
}

// TestAddShaderAppends ensures AddShader appends at the end when given a
// position past the end, and returns a monotonic id.
func TestAddShaderAppends(t *testing.T) {
	m := sceneTestManager(t)
	if m.Len() != 1 {
		t.Fatalf("initial Len = %d, want 1 (roomtone)", m.Len())
	}
	id1, err := m.AddShader("js", "s1", 99, "u", Initial{}) // clamped to len
	if err != nil {
		t.Fatal(err)
	}
	id2, err := m.AddShader("js", "s2", 1, "u", Initial{})
	if err != nil {
		t.Fatal(err)
	}
	// Ids are monotonic and never reused: first-minted < second.
	if !(id1 < id2) {
		t.Fatalf("ids not monotonic: id1=%d id2=%d", id1, id2)
	}
	snap := m.Snapshot()
	order := []int64{}
	for _, d := range snap {
		order = append(order, d.ID)
	}
	if len(order) != 3 || order[0] != 0 || order[1] != id2 || order[2] != id1 {
		t.Fatalf("order = %v", order)
	}
	if m.Len() != 3 {
		t.Fatalf("Len = %d, want 3", m.Len())
	}
}

// TestDeleteShaderRemoves ensures DeleteShader removes the node, rebuilds
// mailboxes, and rejects roomtone/unknown ids.
func TestDeleteShaderRemoves(t *testing.T) {
	m := sceneTestManager(t)
	id, _ := m.AddShader("js", "s1", 1, "u", Initial{})
	if !m.DeleteShader(id) {
		t.Fatal("delete existing shader failed")
	}
	if m.Len() != 1 {
		t.Fatalf("Len = %d, want 1", m.Len())
	}
	if m.DeleteShader(0) {
		t.Fatal("roomtone should not be deletable")
	}
	if m.DeleteShader(999) {
		t.Fatal("unknown id should not be deletable")
	}
}

// TestDeleteAllKeepsRoomtone ensures DeleteAll clears every shader and leaves
// only the roomtone node.
func TestDeleteAllKeepsRoomtone(t *testing.T) {
	m := sceneTestManager(t)
	_, _ = m.AddShader("js", "s1", 1, "u", Initial{})
	_, _ = m.AddShader("js", "s2", 1, "u", Initial{})
	_, _ = m.AddShader("js", "s3", 1, "u", Initial{})
	m.DeleteAll()
	if m.Len() != 1 {
		t.Fatalf("Len = %d, want 1", m.Len())
	}
	snap := m.Snapshot()
	if len(snap) != 1 || snap[0].ID != 0 {
		t.Fatalf("snapshot = %+v, want only roomtone", snap)
	}
}

// TestSetScriptSetsLKG ensures updating a script keeps the previous one as the
// single-level last-known-good rollback, and guards roomtone/unknown ids.
func TestSetScriptSetsLKG(t *testing.T) {
	m := sceneTestManager(t)
	id, _ := m.AddShader("js", "old", 1, "u", Initial{})
	if !m.SetScript(id, "new", "u") {
		t.Fatal("SetScript returned false")
	}
	m.mu.Lock()
	n := m.nodeAt(id)
	lkg := n.lkg
	scr := n.script
	mb, ma := n.getModified()
	m.mu.Unlock()
	if lkg != "old" || scr != "new" {
		t.Fatalf("lkg=%q script=%q, want lkg=old script=new", lkg, scr)
	}
	if mb != "u" {
		t.Fatalf("modified_by = %q, want u", mb)
	}
	if ma == "" {
		t.Fatalf("modified_at empty after SetScript")
	}
	if m.SetScript(0, "x", "u") {
		t.Fatal("SetScript on roomtone should fail")
	}
	if m.SetScript(999, "x", "u") {
		t.Fatal("SetScript on unknown should fail")
	}
}

// TestSetMuted ensures the muted flag toggles and roomtone is rejected.
func TestSetMuted(t *testing.T) {
	m := sceneTestManager(t)
	id, _ := m.AddShader("js", "s1", 1, "u", Initial{})
	if !m.SetMuted(id, true) {
		t.Fatal("mute failed")
	}
	if m.SetMuted(0, true) {
		t.Fatal("mute roomtone should fail")
	}
	if m.SetMuted(999, true) {
		t.Fatal("mute unknown should fail")
	}
	snap := m.Snapshot()
	for _, d := range snap {
		if d.ID == id && !d.Muted {
			t.Fatal("muted flag not reflected in snapshot")
		}
	}
}

// TestMutedNodeOutputIsDiscarded pins §8.1/§8.2 mute semantics: a muted node
// is a pipeline bypass, so its own late-arriving STATE_RESP must be discarded
// at the mailbox rather than overwrite the bridged upstream state (the H1
// bug, where muted output raced the pump bridge).
func TestMutedNodeOutputIsDiscarded(t *testing.T) {
	m := sceneTestManager(t)
	m.mu.Lock()
	m.nodes = append(m.nodes, newNode(7, TypeJS, "m"))
	m.boxes = append(m.boxes, &Mailbox{})
	m.rebuildMailboxesLocked()
	m.mu.Unlock()

	// The pump bridges roomtone upstream through the muted node's mailbox.
	m.nodes[1].muted.Store(true)
	now := time.Now()
	var lastSeq uint64
	m.roomTick(now, &lastSeq)
	bridged, _ := m.boxes[1].Get()
	if bridged == nil {
		t.Fatal("muted node output is nil: not bridged")
	}
	bridged, bridgedSeq := m.boxes[1].Get()

	// A muted sandbox still returns state; it's decoded (for Changing) but
	// discarded, never stored. Neither an undecodable payload nor a real one
	// may touch the mailbox.
	m.handleStateResp(m.nodes[1], []byte("not a real state frame"))
	payload, err := m.packState(&state.State{Lights: []state.LightState{{ID: 33, Channels: map[string]float32{"brightness": 9}}}})
	if err != nil {
		t.Fatal(err)
	}
	m.handleStateResp(m.nodes[1], payload)

	got, seq := m.boxes[1].Get()
	if got != bridged {
		t.Fatal("muted node STATE_RESP overwrote the bridged upstream state")
	}
	if seq != bridgedSeq {
		t.Fatalf("muted output bumped mailbox seq (%d -> %d)", bridgedSeq, seq)
	}
	if st := m.nodes[1].getState(); st != StateRunning {
		t.Fatalf("muted node state = %s, want running", st)
	}
	// What it's trying to change still counts, as for a shader masked from every light.
	if got := m.nodes[1].changing(time.Now(), ChangeWindow); len(got) != 1 || got[0] != 33 {
		t.Fatalf("muted changing = %v, want [33]", got)
	}
}

// TestHandleStateRespPersistsUntouched is the pipeline-level persistence
// guarantee behind the delta model: a shader that returns only light 1 must
// leave every other light in the scene exactly as its live input had them
// (the multi-room hazard). It exercises handleStateResp + state.Merge across
// a real Pack/Unpack boundary, not just the isolated state.Merge unit test.
func TestHandleStateRespPersistsUntouched(t *testing.T) {
	m := sceneTestManager(t)
	m.mu.Lock()
	m.nodes = append(m.nodes, newNode(7, TypeJS, "u"))
	m.boxes = append(m.boxes, &Mailbox{})
	m.rebuildMailboxesLocked()
	m.mu.Unlock()

	// Seed the node's input (box 0 = roomtone) with a multi-light state: the
	// "other room" light 33 is on and must not be darkened by a light-1 delta.
	m.boxes[0].Set(&state.State{InitialTime: 42, Lights: []state.LightState{
		{ID: 1, Channels: map[string]float32{"red": 200, "green": 100, "blue": 50, "cold": 30, "warm": 20}},
		{ID: 33, Channels: map[string]float32{"brightness": 250}},
	}})

	// Shader returns a delta touching only light 1's red channel.
	delta := &state.State{InitialTime: 42, Lights: []state.LightState{
		{ID: 1, Channels: map[string]float32{"red": 7}},
	}}
	payload, err := m.packState(delta)
	if err != nil {
		t.Fatal(err)
	}
	m.handleStateResp(m.nodes[1], payload)

	out, _ := m.boxes[1].Get()
	if out == nil {
		t.Fatal("output mailbox empty")
	}
	if out.InitialTime != 42 {
		t.Fatalf("initial_time = %d, want 42 (delta's)", out.InitialTime)
	}
	if len(out.Lights) != 2 {
		t.Fatalf("output lights = %d, want 2 (complete)", len(out.Lights))
	}
	byID := map[int]map[string]float32{}
	for _, ls := range out.Lights {
		byID[ls.ID] = ls.Channels
	}
	// Light 1: explicit delta wins; untouched channels inherit the input.
	l1 := byID[1]
	if l1["red"] != 7 {
		t.Fatalf("light1 red = %v, want 7 (delta must win)", l1["red"])
	}
	if l1["green"] != 100 || l1["blue"] != 50 || l1["cold"] != 30 || l1["warm"] != 20 {
		t.Fatalf("light1 untouched channels not persisted: %v", l1)
	}
	// Light 33 (the "other room"): entirely untouched -> must be unchanged.
	if byID[33]["brightness"] != 250 {
		t.Fatalf("light33 brightness = %v, want 250 (must persist)", byID[33]["brightness"])
	}
}

// TestSetMask ensures a mask is kept (sorted, once each, on the descriptor),
// cleared by an empty list, and refused for the roomtone and unknown shaders.
func TestSetMask(t *testing.T) {
	m := sceneTestManager(t)
	id, _ := m.AddShader("js", "s1", 1, "u", Initial{})
	if !m.SetMask(id, []int{33, 1, 33}) {
		t.Fatal("mask failed")
	}
	if d, _ := m.GetShader(id); len(d.Mask) != 2 || d.Mask[0] != 1 || d.Mask[1] != 33 {
		t.Fatalf("mask = %v, want [1 33]", d.Mask)
	}
	if !m.SetMask(id, nil) {
		t.Fatal("clearing the mask failed")
	}
	if d, _ := m.GetShader(id); d.Mask != nil {
		t.Fatalf("mask = %v, want none", d.Mask)
	}
	if m.SetMask(0, []int{1}) {
		t.Fatal("mask roomtone should fail")
	}
	if m.SetMask(999, []int{1}) {
		t.Fatal("mask unknown should fail")
	}
}

// TestAddShaderInitial: a shader created masked and muted is just like one
// created and then masked and muted, on its descriptor and in its bits; the
// zero Initial is neither.
func TestAddShaderInitial(t *testing.T) {
	m := sceneTestManager(t)
	id, err := m.AddShader("js", "s1", 1, "u", Initial{Mask: []int{33, 1, 33}, Muted: true})
	if err != nil {
		t.Fatal(err)
	}
	d, _ := m.GetShader(id)
	if !d.Muted || len(d.Mask) != 2 || d.Mask[0] != 1 || d.Mask[1] != 33 {
		t.Fatalf("muted = %v, mask = %v, want muted, [1 33]", d.Muted, d.Mask)
	}
	if b := m.ShaderBits()[0]; !b.Muted || len(b.Mask) != 1 || b.Mask[0] != 0b11 {
		t.Fatalf("bits = %+v, want muted, mask [3]", b)
	}

	plain, err := m.AddShader("js", "s2", 1, "u", Initial{})
	if err != nil {
		t.Fatal(err)
	}
	d, _ = m.GetShader(plain)
	if d.Muted || d.Mask != nil {
		t.Fatalf("muted = %v, mask = %v, want neither", d.Muted, d.Mask)
	}
}

// TestMaskedLightsKeepTheirInput: a shader masked from light 1 still changes
// light 33, but light 1 comes out exactly as its input had it. Both are
// reported as changing: that's what it's trying to change, before its mask.
func TestMaskedLightsKeepTheirInput(t *testing.T) {
	m := sceneTestManager(t)
	m.mu.Lock()
	m.nodes = append(m.nodes, newNode(7, TypeJS, "u"))
	m.boxes = append(m.boxes, &Mailbox{})
	m.rebuildMailboxesLocked()
	m.mu.Unlock()
	mask := map[int]struct{}{1: {}}
	m.nodes[1].mask.Store(&mask)

	m.boxes[0].Set(&state.State{InitialTime: 42, Lights: []state.LightState{
		{ID: 1, Channels: map[string]float32{"red": 200, "green": 100, "blue": 50, "cold": 30, "warm": 20}},
		{ID: 33, Channels: map[string]float32{"brightness": 250}},
	}})
	delta := &state.State{InitialTime: 42, Lights: []state.LightState{
		{ID: 1, Channels: map[string]float32{"red": 7}},
		{ID: 33, Channels: map[string]float32{"brightness": 9}},
	}}
	payload, err := m.packState(delta)
	if err != nil {
		t.Fatal(err)
	}
	m.handleStateResp(m.nodes[1], payload)

	out, _ := m.boxes[1].Get()
	byID := map[int]map[string]float32{}
	for _, ls := range out.Lights {
		byID[ls.ID] = ls.Channels
	}
	if l1 := byID[1]; l1["red"] != 200 || l1["green"] != 100 || l1["warm"] != 20 {
		t.Fatalf("masked light 1 = %v, want its input untouched", l1)
	}
	if byID[33]["brightness"] != 9 {
		t.Fatalf("light 33 brightness = %v, want 9 (not masked)", byID[33]["brightness"])
	}
	if got := m.nodes[1].changing(time.Now(), ChangeWindow); len(got) != 2 || got[0] != 1 || got[1] != 33 {
		t.Fatalf("changing = %v, want [1 33]", got)
	}
}

// TestChangingForgetsOldChanges: a light the shader set to what it already
// was never counts, and one it changed drops out once ChangeWindow passes.
func TestChangingForgetsOldChanges(t *testing.T) {
	n := newNode(7, TypeJS, "u")
	in := map[int]map[string]float32{1: {"brightness": 5}, 33: {"brightness": 5}}
	st := &state.State{Lights: []state.LightState{
		{ID: 1, Channels: map[string]float32{"brightness": 6}},
		{ID: 33, Channels: map[string]float32{"brightness": 5}},
	}}
	t0 := time.Now()
	n.noteChanges(st, in, t0)
	if got := n.changing(t0.Add(ChangeWindow/2), ChangeWindow); len(got) != 1 || got[0] != 1 {
		t.Fatalf("changing = %v, want [1]", got)
	}
	if got := n.changing(t0.Add(2*ChangeWindow), ChangeWindow); len(got) != 0 {
		t.Fatalf("changing after the window = %v, want none", got)
	}
}

// TestMailboxLatestValue pins the latest-value semantics: Set overwrites the
// previous value, and seq increments monotonically.
func TestMailboxLatestValue(t *testing.T) {
	mb := &Mailbox{}
	st1 := &state.State{InitialTime: 1}
	st2 := &state.State{InitialTime: 2}
	got, seq := mb.Get()
	if got != nil || seq != 0 {
		t.Fatalf("empty mailbox = (%v,%d), want (nil,0)", got, seq)
	}
	mb.Set(st1)
	got, seq = mb.Get()
	if got != st1 || seq != 1 {
		t.Fatalf("after st1 = (%v,%d), want (st1,1)", got, seq)
	}
	mb.Set(st2)
	got, seq = mb.Get()
	if got != st2 || seq != 2 {
		t.Fatalf("after st2 = (%v,%d), want latest (st2,2)", got, seq)
	}
}

// TestPackState wraps a complete state through the layout codec.
func TestPackState(t *testing.T) {
	m := sceneTestManager(t)
	st := &state.State{InitialTime: 11, Lights: []state.LightState{{ID: 1, Channels: map[string]float32{"red": 7}}}}
	b, err := m.packState(st)
	if err != nil {
		t.Fatal(err)
	}
	// Unpack through the same layout must round-trip.
	back, err := state.Unpack(b, m.layout)
	if err != nil {
		t.Fatal(err)
	}
	if back.Lights[0].Channels["red"] != 7 {
		t.Fatalf("roundtrip red = %v", back.Lights[0].Channels["red"])
	}
}

// TestScriptPayloadComposition ensures SET_SCRIPT is shader_id (u32 LE) + a
// length-prefixed script string (§7.2), with the initial_state flag unset
// when the node has no upstream state.
func TestScriptPayloadComposition(t *testing.T) {
	m := sceneTestManager(t)
	m.prelude = func() string { return "PRELUDE;" }
	id, _ := m.AddShader("js", "USER_SCRIPT", 1, "u", Initial{})
	m.mu.Lock()
	n := m.nodeAt(id)
	m.mu.Unlock()
	p := m.scriptPayload(n)
	if len(p) < 9 {
		t.Fatal("payload too short")
	}
	sid := int64(p[0]) | int64(p[1])<<8 | int64(p[2])<<16 | int64(p[3])<<24
	if sid != id {
		t.Fatalf("shader_id = %d, want %d", sid, id)
	}
	sl := int(p[4]) | int(p[5])<<8 | int(p[6])<<16 | int(p[7])<<24
	body := "PRELUDE;\nUSER_SCRIPT"
	if sl != len(body) {
		t.Fatalf("script length = %d, want %d", sl, len(body))
	}
	if string(p[8:8+sl]) != body {
		t.Fatalf("script body = %q, want %q", p[8:8+sl], body)
	}
	// Fresh node has no upstream mailbox state: initial_state flag = 0.
	if p[8+sl] != 0 {
		t.Fatalf("initial_state flag = %d, want 0", p[8+sl])
	}
}

// TestGetShader returns a descriptor by id and reports absence correctly.
func TestGetShader(t *testing.T) {
	m := sceneTestManager(t)
	id, _ := m.AddShader("js", "s1", 1, "u", Initial{})
	d, ok := m.GetShader(id)
	if !ok || d.ID != id {
		t.Fatalf("GetShader = (%+v,%v)", d, ok)
	}
	if _, ok := m.GetShader(999); ok {
		t.Fatal("GetShader unknown should be not-ok")
	}
}

// TestSnapshotRoomtoneTemplate ensures the roomtone descriptor carries its
// template (not a script) for GET /v1/shader/0.
func TestSnapshotRoomtoneTemplate(t *testing.T) {
	m := sceneTestManager(t)
	m.RoomTone().Merge(&room.Template{Lights: map[int]map[string]float32{1: {"red": 1}}})
	d, _ := m.GetShader(0)
	if d.Type != TypeRoomtone {
		t.Fatalf("roomtone type = %q, want %q", d.Type, TypeRoomtone)
	}
	if d.Script != "" {
		t.Fatalf("roomtone script = %q, want empty", d.Script)
	}
	if string(d.Template) == "" {
		t.Fatal("roomtone template not rendered")
	}
}

// TestStatusHeartbeatKeepsErrorState pins item 29: a shader that errored still
// sends STATUS heartbeats, and they must not lift StateError back to
// StateRunning (which would un-bridge the dead node and push stale output).
func TestStatusHeartbeatKeepsErrorState(t *testing.T) {
	m := sceneTestManager(t)
	m.mu.Lock()
	m.nodes = append(m.nodes, newNode(7, TypeJS, "u"))
	m.boxes = append(m.boxes, &Mailbox{})
	m.rebuildMailboxesLocked()
	n := m.nodes[1]
	m.mu.Unlock()

	n.setState(StateError)
	n.setErr("boom")
	n.w = &worker{mgr: m, n: n, ctrl: make(chan struct{}, 1), done: make(chan struct{})}
	n.w.handleFrame(codec.Frame{Type: codec.TypeStatus, Payload: codec.StatusPayload(1, 2, 0)})

	if st := n.getState(); st != StateError {
		t.Fatalf("post-heartbeat state = %s, want error", st)
	}
}

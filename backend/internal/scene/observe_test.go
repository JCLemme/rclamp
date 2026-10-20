package scene

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"reflect"
	"testing"
	"time"

	"arclamp/internal/state"
)

// withShader adds shader 7 to a test manager without starting a worker.
func withShader(t *testing.T) *Manager {
	t.Helper()
	m := sceneTestManager(t)
	m.mu.Lock()
	m.nodes = append(m.nodes, newNode(7, TypeJS, "u"))
	m.boxes = append(m.boxes, &Mailbox{})
	m.rebuildMailboxesLocked()
	m.mu.Unlock()
	return m
}

// TestShaderBits: what a render changed is its touched bitfield, before its
// mask and mute (a muted shader still renders); the mask is the same kind of
// bitfield. Lights are bits in config order: light 1 is bit 0, light 33 bit 1.
func TestShaderBits(t *testing.T) {
	m := withShader(t)
	if !m.SetMask(7, []int{33}) || !m.SetMuted(7, true) {
		t.Fatal("mask/mute failed")
	}
	m.boxes[0].Set(&state.State{InitialTime: 42, Lights: []state.LightState{
		{ID: 1, Channels: map[string]float32{"red": 200, "green": 100, "blue": 50, "cold": 30, "warm": 20}},
		{ID: 33, Channels: map[string]float32{"brightness": 250}},
	}})
	payload, err := m.packState(&state.State{InitialTime: 42, Lights: []state.LightState{
		{ID: 1, Channels: map[string]float32{"red": 7}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	m.handleStateResp(m.nodes[1], payload)

	got := m.ShaderBits()
	if len(got) != 1 {
		t.Fatalf("shaders = %d, want 1 (the roomtone isn't one)", len(got))
	}
	b := got[0]
	if b.ID != 7 || !b.Muted || !reflect.DeepEqual(b.Touched, []byte{0b01}) || !reflect.DeepEqual(b.Mask, []byte{0b10}) {
		t.Fatalf("bits = %+v, want id 7, muted, touched [1], mask [2]", b)
	}

	if !m.SetMask(7, nil) {
		t.Fatal("clearing the mask failed")
	}
	if b := m.ShaderBits()[0]; b.Mask != nil {
		t.Fatalf("mask = %v after clearing, want nil", b.Mask)
	}
}

// TestTouchedClearedWhenNotRendering: a shader that's errored, or whose
// process has gone, is bridged, changing nothing.
func TestTouchedClearedWhenNotRendering(t *testing.T) {
	m := withShader(t)
	n := m.nodes[1]
	in := map[int]map[string]float32{1: {"red": 1}, 33: {"brightness": 1}}
	st := &state.State{Lights: []state.LightState{
		{ID: 1, Channels: map[string]float32{"red": 2}},
		{ID: 33, Channels: map[string]float32{"brightness": 1}},
	}}
	n.noteChanges(st, in, time.Now())
	if b := m.ShaderBits()[0]; !reflect.DeepEqual(b.Touched, []byte{0b01}) {
		t.Fatalf("touched = %v, want [1]", b.Touched)
	}
	m.handleError(n, "boom")
	if b := m.ShaderBits()[0]; b.Touched != nil {
		t.Fatalf("touched after an error = %v, want nil", b.Touched)
	}
	n.noteChanges(st, in, time.Now())
	m.onSandboxExit(n)
	if b := m.ShaderBits()[0]; b.Touched != nil {
		t.Fatalf("touched after an exit = %v, want nil", b.Touched)
	}
}

// TestScriptHash: a shader's descriptor has its script's sha256, which
// follows the script (a rollback included), and the roomtone has none.
func TestScriptHash(t *testing.T) {
	m := withShader(t)
	sum := func(s string) string {
		h := sha256.Sum256([]byte(s))
		return hex.EncodeToString(h[:])
	}
	m.mu.Lock()
	m.nodes[1].setScript("function update(s) { return s; }")
	m.nodes[1].lkg = "good"
	m.mu.Unlock()
	d, _ := m.GetShader(7)
	if d.ScriptHash != sum("function update(s) { return s; }") {
		t.Fatalf("script_hash = %q, want the script's sha256", d.ScriptHash)
	}
	m.handleError(m.nodes[1], "boom") // rolls back to "good"
	if d, _ := m.GetShader(7); d.ScriptHash != sum("good") {
		t.Fatalf("script_hash after rollback = %q, want the lkg's", d.ScriptHash)
	}
	if d, _ := m.GetShader(0); d.ScriptHash != "" {
		t.Fatalf("roomtone script_hash = %q, want none", d.ScriptHash)
	}
}

// TestLogs: console lines are kept with their level (the prelude's tag
// taken off), errors too, only the latest LogLines; a follower gets each new
// line, and its channel closes when the shader's removed.
func TestLogs(t *testing.T) {
	m := withShader(t)
	n := m.nodes[1]
	for _, line := range []string{"hello", "[warn] careful", "[error] oops"} {
		level, text := consoleLine(line)
		n.logs.add(level, text, time.Now())
	}
	m.handleError(n, "TypeError: x is undefined")
	lines, ok := m.Logs(7, 0)
	if !ok || len(lines) != 4 {
		t.Fatalf("logs = %v (%v), want 4 lines", lines, ok)
	}
	want := [][2]string{{"log", "hello"}, {"warn", "careful"}, {"error", "oops"}, {"error", "TypeError: x is undefined"}}
	for i, l := range lines {
		if l.Seq != uint64(i+1) || l.Level != want[i][0] || l.Text != want[i][1] {
			t.Fatalf("line %d = %+v, want seq %d %v", i, l, i+1, want[i])
		}
	}
	if after, _ := m.Logs(7, 2); len(after) != 2 || after[0].Seq != 3 {
		t.Fatalf("logs after 2 = %v, want seqs 3, 4", after)
	}
	if _, ok := m.Logs(0, 0); ok {
		t.Fatal("the roomtone has no logs")
	}
	if _, ok := m.Logs(99, 0); ok {
		t.Fatal("no such shader, no logs")
	}

	for i := range LogLines + 10 {
		n.logs.add("log", fmt.Sprint(i), time.Now())
	}
	if lines, _ := m.Logs(7, 0); len(lines) != LogLines || lines[len(lines)-1].Seq != uint64(4+LogLines+10) {
		t.Fatalf("kept %d lines ending at seq %d, want the latest %d", len(lines), lines[len(lines)-1].Seq, LogLines)
	}

	_, next, stop, ok := m.FollowLogs(7, ^uint64(0))
	if !ok {
		t.Fatal("follow failed")
	}
	defer stop()
	n.logs.add("log", "live", time.Now())
	if l := <-next; l.Text != "live" {
		t.Fatalf("followed %+v, want the live line", l)
	}
	m.DeleteShader(7)
	if _, open := <-next; open {
		t.Fatal("the follow should end when the shader's removed")
	}
}

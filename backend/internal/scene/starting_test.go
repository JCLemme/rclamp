package scene

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"arclamp/internal/state"
)

// starting_test.go covers a shader whose sandbox is starting: the hundreds of
// ms between putting it in (or its process respawning) and its first output.
// The rest of the room must keep moving meanwhile, and once the shader's
// output arrives, it must not step the room back in time.

// coldStart is how long slowSandbox holds the sandbox back. On the Pi, a cold
// sandbox start has been measured at over 300 ms.
const coldStart = 300 * time.Millisecond

// slowSandbox writes a wrapper that starts the real sandbox after coldStart,
// so it starts as slowly on any machine as on the Pi. Write it before the
// manager spawns any sandbox: a fork that inherited the file open for writing
// would make exec'ing it fail with ETXTBSY.
func slowSandbox(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "slow-sandbox")
	sh := fmt.Sprintf("#!/bin/sh\nsleep %g\nexec '%s' \"$@\"\n", coldStart.Seconds(), sandboxBin)
	if err := os.WriteFile(path, []byte(sh), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// stampShader writes, to a channel of light 1, the time of the frame it
// rendered (its input's initial_time) in ms since base. The room's frames say
// from it how fresh this shader's output is.
func stampShader(channel string, base int64) string {
	return fmt.Sprintf(`
function update(prev, current_time, initial_time) {
  return { lights: [{ id: 1, channels: { %s: initial_time - %d } }] };
}
`, channel, base)
}

// startingShader repaints its whole input, as a mixing shader does, and marks
// light 33. Its first output after a start is rendered from the scene as it
// was when its process was spawned; repainting that would put the room back
// to then.
const startingShader = `
function update(prev, current_time, initial_time) {
  const lights = prev.lights.filter(l => l.id !== 33)
    .map(l => ({ id: l.id, channels: Object.assign({}, l.channels) }));
  lights.push({ id: 33, channels: { brightness: 77 } });
  return { lights: lights };
}
`

// roomFrame is what a frame the room sent out shows: light 1's red and green
// (the stamps of the shaders below and above) and light 33's brightness (the
// starting shader's mark).
type roomFrame struct {
	at         time.Time
	red, green float32
	mark       float32
}

func (f roomFrame) marked() bool { return f.mark == 77 }

// frameSink keeps every frame the room sends it.
type frameSink struct {
	mu     sync.Mutex
	frames []roomFrame
}

func (s *frameSink) Name() string { return "frames" }

func (s *frameSink) Run(ctx context.Context, in <-chan *state.State) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case st := <-in:
			f := roomFrame{at: time.Now()}
			for _, l := range st.Lights {
				switch l.ID {
				case 1:
					f.red, f.green = l.Channels["red"], l.Channels["green"]
				case 33:
					f.mark = l.Channels["brightness"]
				}
			}
			s.mu.Lock()
			s.frames = append(s.frames, f)
			s.mu.Unlock()
		}
	}
}

func (s *frameSink) snapshot() []roomFrame {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]roomFrame(nil), s.frames...)
}

// waitFor returns the first frame after `after` that cond holds for, failing
// the test with msg if none comes within d.
func (s *frameSink) waitFor(t *testing.T, after time.Time, d time.Duration, msg string, cond func(roomFrame) bool) roomFrame {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		for _, f := range s.snapshot() {
			if f.at.After(after) && cond(f) {
				return f
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal(msg)
	return roomFrame{}
}

// stall is the longest the room went, between from and to, without a frame
// carrying fresher output than it had shown: from the shader below (red) and,
// when there's one above the starting shader, from that one too (green).
func stall(frames []roomFrame, from, to time.Time, above bool) time.Duration {
	var red, green float32
	last, longest := from, time.Duration(0)
	for _, f := range frames {
		fresh := f.red > red && (!above || f.green > green)
		red, green = max(red, f.red), max(green, f.green)
		if !fresh || !f.at.After(from) || f.at.After(to) {
			continue
		}
		longest = max(longest, f.at.Sub(last))
		last = f.at
	}
	return max(longest, to.Sub(last))
}

// stepBack is the furthest back in time the room went from one frame to a
// later one, going by the stamps of the shaders below and above.
func stepBack(frames []roomFrame) time.Duration {
	var red, green, back float32
	for _, f := range frames {
		red, green = max(red, f.red), max(green, f.green)
		back = max(back, red-f.red, green-f.green)
	}
	return time.Duration(back) * time.Millisecond
}

// TestStartingShaderPassesThrough puts a shader in whose sandbox takes
// coldStart to start, on top of the scene and below another shader. Until its
// first output, the room keeps getting fresh frames from the shaders around
// it; then its output shows up. Its process is then killed, and the room
// keeps moving through the respawn the same way. Neither start steps the room
// back to when the process was spawned.
func TestStartingShaderPassesThrough(t *testing.T) {
	for _, tc := range []struct {
		name  string
		above bool // a shader above the starting one, whose input it becomes
	}{
		{"on top", false},
		{"below another", true},
	} {
		t.Run(tc.name, func(t *testing.T) { testStartingShader(t, tc.above) })
	}
}

func testStartingShader(t *testing.T, above bool) {
	// Pump jitter under -race and a busy machine stays well under this; a
	// start that holds the room up takes at least coldStart.
	const tolerance = coldStart / 2

	slow := slowSandbox(t)
	m := realManager(t)
	runManager(t, m)
	time.Sleep(50 * time.Millisecond) // let Run initialize m.ctx before AddShader

	base := time.Now().UnixMilli()
	if _, err := m.AddShader("js", stampShader("red", base), 1, "t"); err != nil {
		t.Fatal(err)
	}
	if above {
		if _, err := m.AddShader("js", stampShader("green", base), 2, "t"); err != nil {
			t.Fatal(err)
		}
	}
	sink := &frameSink{}
	m.RegisterSink(sink)
	sink.waitFor(t, time.Time{}, 5*time.Second, "the room never showed the shaders already in", func(f roomFrame) bool {
		return f.red > 0 && (!above || f.green > 0)
	})
	time.Sleep(100 * time.Millisecond)

	// The new shader goes in on top of the shader below, under the one above.
	m.mu.Lock()
	m.sandboxBin = slow
	m.mu.Unlock()
	added := time.Now()
	id, err := m.AddShader("js", startingShader, 2, "t")
	if err != nil {
		t.Fatal(err)
	}
	started := sink.waitFor(t, added, 5*time.Second, "the new shader's output never reached the room", roomFrame.marked).at
	time.Sleep(200 * time.Millisecond)

	// Its process dies, and the respawn starts as slowly.
	pid := sandboxPID(m, id)
	if pid <= 0 {
		t.Fatalf("no sandbox process (pid=%d)", pid)
	}
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	killed := time.Now()
	gone := sink.waitFor(t, killed, 5*time.Second, "the room kept the dead shader's mark", func(f roomFrame) bool { return !f.marked() }).at
	back := sink.waitFor(t, gone, 5*time.Second, "the shader's output never came back after its respawn", roomFrame.marked).at
	time.Sleep(200 * time.Millisecond)

	frames := sink.snapshot()
	startStall := stall(frames, added, started, above)
	respawnStall := stall(frames, killed, back, above)
	t.Logf("start: first output after %v, room stalled up to %v; respawn: output back after %v, room stalled up to %v; stepped back up to %v",
		started.Sub(added).Round(time.Millisecond), startStall.Round(time.Millisecond),
		back.Sub(killed).Round(time.Millisecond), respawnStall.Round(time.Millisecond),
		stepBack(frames))

	if started.Sub(added) < coldStart {
		t.Fatalf("the new shader started in %v, under the %v its sandbox takes: the start wasn't slow", started.Sub(added), coldStart)
	}
	if startStall > tolerance {
		t.Errorf("the room stalled for %v while the new shader started", startStall)
	}
	if respawnStall > tolerance {
		t.Errorf("the room stalled for %v while the shader respawned", respawnStall)
	}
	if step := stepBack(frames); step > tolerance {
		t.Errorf("the room stepped back %v in time", step)
	}
	// Once started, the room shows the shader's mark over a still-moving scene.
	last := frames[len(frames)-1]
	if !last.marked() {
		t.Errorf("the room's last frame doesn't show the shader's output")
	}
	if s := stall(frames, back, last.at, above); s > tolerance {
		t.Errorf("the room stalled for %v after the shader came back", s)
	}
}

// stampedOutput is a shader's output rendered from input stamped init: it
// sets light 33.
func stampedOutput(t *testing.T, m *Manager, init int64) []byte {
	t.Helper()
	p, err := m.packState(&state.State{InitialTime: init, Lights: []state.LightState{
		{ID: 33, Channels: map[string]float32{"brightness": 9}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// TestRoomTickBridgesStartingShader: the pump passes a shader that hasn't
// rendered yet through, and its first output takes its mailbox back.
func TestRoomTickBridgesStartingShader(t *testing.T) {
	m := withShader(t)
	n := m.nodes[1]
	var lastSeq uint64
	m.roomTick(time.UnixMilli(100), &lastSeq)
	if st, _ := m.boxes[1].Get(); st == nil || st.InitialTime != 100 {
		t.Fatalf("starting shader's output = %+v, want its input passed through", st)
	}

	m.handleStateResp(n, stampedOutput(t, m, 100))
	if !n.rendered.Load() {
		t.Fatal("not rendered after its first output")
	}
	own, seq := m.boxes[1].Get()
	if own.InitialTime != 100 || len(own.Lights) != 2 || own.Lights[1].Channels["brightness"] != 9 {
		t.Fatalf("output = %+v, want the shader's", own)
	}
	m.roomTick(time.UnixMilli(110), &lastSeq)
	if got, s := m.boxes[1].Get(); got != own || s != seq {
		t.Fatal("the pump passed the input through over the shader's output")
	}
}

// TestStartingShaderOlderFirstOutput: a first output older than what the pump
// has passed through since is from the scene as it was when the process was
// spawned. It isn't stored, but the shader is rendering: the pump stops
// passing its input through, and its next output is stored.
func TestStartingShaderOlderFirstOutput(t *testing.T) {
	m := withShader(t)
	n := m.nodes[1]
	var lastSeq uint64
	m.roomTick(time.UnixMilli(400), &lastSeq)
	bridged, seq := m.boxes[1].Get()

	m.handleStateResp(n, stampedOutput(t, m, 100))
	if got, s := m.boxes[1].Get(); got != bridged || s != seq {
		t.Fatalf("stored a first output from %d over the input from %d", got.InitialTime, bridged.InitialTime)
	}
	if !n.rendered.Load() {
		t.Fatal("not rendered after its first output")
	}
	m.roomTick(time.UnixMilli(410), &lastSeq)
	if got, _ := m.boxes[1].Get(); got != bridged {
		t.Fatal("the pump passed the input through over a rendering shader")
	}
	m.handleStateResp(n, stampedOutput(t, m, 410))
	if got, _ := m.boxes[1].Get(); got.InitialTime != 410 {
		t.Fatalf("output from %d, want the shader's next one, from 410", got.InitialTime)
	}
}

// TestSpawnStartsRenderingOver: a new process hasn't rendered, whatever the
// one before it did, so the pump passes the shader through until it has.
func TestSpawnStartsRenderingOver(t *testing.T) {
	w := newStormWorker(sceneTestManager(t))
	w.n.rendered.Store(true)
	w.spawn() // no such binary: the start fails, but it's a new process all the same
	if w.n.rendered.Load() {
		t.Fatal("still rendered after a spawn")
	}
}

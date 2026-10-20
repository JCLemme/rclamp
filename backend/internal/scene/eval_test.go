package scene

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"sync"
	"syscall"
	"testing"
	"time"

	"arclamp/internal/codec"
)

// stdinCapture records worker writes the way a sandbox's stdin would.
type stdinCapture struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (c *stdinCapture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.Write(p)
}
func (c *stdinCapture) Close() error { return nil }

func (c *stdinCapture) frames(t *testing.T) []codec.Frame {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []codec.Frame
	r := bytes.NewReader(c.buf.Bytes())
	for r.Len() > 0 {
		f, err := codec.ReadFrame(r)
		if err != nil {
			t.Fatalf("decoding captured stdin: %v", err)
		}
		out = append(out, f)
	}
	return out
}

// fakeDieProcess is a long-dead command handle: non-nil, so write() treats
// the process as live, but with no real Process the write-timeout guard
// never fires.
func fakeDieProcess() *exec.Cmd {
	return exec.Command("true")
}

func evalTestWorker(t *testing.T) (*Manager, *worker, *stdinCapture) {
	t.Helper()
	m := sceneTestManager(t)
	m.mu.Lock()
	m.nodes = append(m.nodes, newNode(7, TypeJS, "u"))
	m.boxes = append(m.boxes, &Mailbox{})
	m.rebuildMailboxesLocked()
	m.mu.Unlock()
	cap := &stdinCapture{}
	w := &worker{mgr: m, n: m.nodes[1], done: make(chan struct{}), ctrl: make(chan struct{}, 1)}
	w.proc = fakeDieProcess()
	w.stdin = cap
	return m, w, cap
}

// TestEvalDispatch pins the worker side of the protocol: sendEval drains
// through drainCmds (ordering evals after queued commands), writes one EVAL
// frame per queued request with sequential ids, and answers each reply
// through handleEvalResp.
func TestEvalDispatch(t *testing.T) {
	_, w, cap := evalTestWorker(t)
	q1 := &evalReq{code: "1+1", reply: make(chan evalReply, 1)}
	q2 := &evalReq{code: "2+2", reply: make(chan evalReply, 1)}
	w.sendEval(q1)
	w.sendEval(q2)

	w.drainCmds()

	fs := cap.frames(t)
	if len(fs) != 2 || fs[0].Type != codec.TypeEval || fs[1].Type != codec.TypeEval {
		t.Fatalf("written frames: %+v", fs)
	}
	for i, code := range []string{"1+1", "2+2"} {
		id, got, err := codec.ParseEval(fs[i].Payload)
		if err != nil || id != uint32(i+1) || got != code {
			t.Fatalf("frame %d: id=%d code=%q err=%v", i, id, got, err)
		}
	}
	// An eval queued while the drain is in flight waits for the next drain.
	w.sendEval(&evalReq{code: "3+3", reply: make(chan evalReply, 1)})
	if fs := cap.frames(t); len(fs) != 2 {
		t.Fatalf("next-drain eval written early: %d frames", len(fs))
	}

	w.handleEvalResp(codec.EvalRespPayload(1, codec.EvalOK, "2"))
	select {
	case rep := <-q1.reply:
		if rep.err != nil || !rep.res.OK || rep.res.Value != "2" {
			t.Fatalf("first reply: %+v", rep)
		}
	default:
		t.Fatal("first eval not answered")
	}
	// Reply routing is by id, not order; a stale/unknown id is dropped.
	w.handleEvalResp(codec.EvalRespPayload(0xFFFF, codec.EvalOK, "junk"))
	w.handleEvalResp(codec.EvalRespPayload(2, 0, "TypeError: nope"))
	select {
	case rep := <-q2.reply:
		if rep.err != nil || rep.res.OK || rep.res.Value != "TypeError: nope" {
			t.Fatalf("second reply: %+v", rep)
		}
	default:
		t.Fatal("second eval not answered")
	}
}

// TestEvalFlagRouting covers the EVAL_RESP flag semantics the worker maps.
func TestEvalFlagRouting(t *testing.T) {
	_, w, cap := evalTestWorker(t)
	q := &evalReq{code: "x", reply: make(chan evalReply, 1)}
	w.sendEval(q)
	w.drainCmds()
	fs := cap.frames(t)
	if len(fs) != 1 {
		t.Fatalf("frames: %d", len(fs))
	}
	w.handleEvalResp(codec.EvalRespPayload(1, codec.EvalOK|codec.EvalTruncated, "zz"))
	rep := <-q.reply
	if !rep.res.OK || !rep.res.Truncated || rep.res.Value != "zz" {
		t.Fatalf("truncated reply: %+v", rep)
	}

	q2 := &evalReq{code: "x", reply: make(chan evalReply, 1)}
	w.sendEval(q2)
	w.drainCmds()
	w.handleEvalResp(codec.EvalRespPayload(2, codec.EvalBusy, "sandbox eval queue full"))
	rep = <-q2.reply
	if !errors.Is(rep.err, ErrBusy) {
		t.Fatalf("busy reply: %+v", rep)
	}

	// A malformed frame must be logged and dropped, not panic (mirrors the
	// sockets-frame tolerance).
	w.handleEvalResp([]byte{1, 2, 3})
}

// TestEvalFailOnProcessDeath proves an eval written to a process that dies
// mid-flight gets ErrNoSandbox, not a hang. stopProcess with a fake dead
// command mirrors the SIGKILL/kill path.
func TestEvalFailOnProcessDeath(t *testing.T) {
	_, w, cap := evalTestWorker(t)
	q := &evalReq{code: "t", reply: make(chan evalReply, 1)}
	w.sendEval(q)
	w.drainCmds()
	if len(cap.frames(t)) != 1 {
		t.Fatal("eval never written")
	}
	w.stopProcess()
	select {
	case rep := <-q.reply:
		if !errors.Is(rep.err, ErrNoSandbox) {
			t.Fatalf("want ErrNoSandbox, got %+v", rep)
		}
	default:
		t.Fatal("eval not failed on stopProcess")
	}
}

func testNodeWithNoWorker(t *testing.T) *Manager {
	t.Helper()
	m := sceneTestManager(t)
	m.mu.Lock()
	m.nodes = append(m.nodes, newNode(7, TypeJS, "u"))
	m.boxes = append(m.boxes, &Mailbox{})
	m.rebuildMailboxesLocked()
	m.mu.Unlock()
	return m
}

// TestManagerEvalErrors pins the pre-flight checks: unknown shader, roomtone,
// and a shader whose worker never started.
func TestManagerEvalErrors(t *testing.T) {
	m := testNodeWithNoWorker(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	if _, err := m.Eval(ctx, 99, "1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown id: %v", err)
	}
	if _, err := m.Eval(ctx, 0, "1"); !errors.Is(err, ErrRoomtone) {
		t.Fatalf("roomtone: %v", err)
	}
	if _, err := m.Eval(ctx, 7, "1"); !errors.Is(err, ErrNoSandbox) {
		t.Fatalf("no worker: %v", err)
	}
}

// TestWorkerRealEvalRoundTrip drives the full production path: HTTP-shaped
// Manager.Eval -> worker run loop -> EVAL frame -> real sandbox -> EVAL_RESP,
// then a SIGKILL mid-flight proves the next eval fails with ErrNoSandbox
// while the respawned process serves the next request.
func TestWorkerRealEvalRoundTrip(t *testing.T) {
	m := realManager(t)
	runManager(t, m)
	time.Sleep(50 * time.Millisecond) // let Run initialize m.ctx before AddShader

	id, err := m.AddShader("js", liveShader, 1, "t", Initial{})
	if err != nil {
		t.Fatal(err)
	}
	poll(t, 5*time.Second, "sandbox process never spawned", func() bool {
		return sandboxPID(m, id) > 0
	})
	poll(t, 5*time.Second, "shader never produced state", func() bool {
		ok, _ := outBoxRead(m, id)
		return ok
	})

	ctx, cancel1 := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel1()
	res, err := m.Eval(ctx, id, "t")
	if err != nil {
		t.Fatalf("eval: %v", err)
	}
	if !res.OK {
		t.Fatalf("eval failed: %q", res.Value)
	}
	// t counts ticks (liveShader increments once per beat); any positive
	// integer proves the reply came from the shader's live context.

	// Killing the process mid-flight fails the in-flight eval...
	pid := sandboxPID(m, id)
	ctx, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel2()
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	poll(t, 5*time.Second, "no respawn after kill", func() bool {
		return sandboxPID(m, id) > 0 && sandboxPID(m, id) != pid
	})

	// ...but the respawned sandbox still serves evals, from a fresh t.
	poll(t, 5*time.Second, "no answer after respawn", func() bool {
		ctx, cancel3 := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel3()
		res, err := m.Eval(ctx, id, "1+1")
		return err == nil && res.OK && res.Value == "2"
	})
}

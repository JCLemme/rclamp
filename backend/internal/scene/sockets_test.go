package scene

// Sockets reporting: the SOCKETS frame (0x09) → node cache → ShaderDescriptor
// `ports`. The frame type is additive (worker.handleFrame has no default
// case, so unknown types are ignored by older orchestrators), and the report
// is diagnostics: "what is this failed shader still bound to?" It must be
// cleared when the process dies, or the API would advertise sockets nothing
// is listening on.

import (
	"testing"

	"arclamp/internal/codec"
)

// TestSocketsReportedClearedExposed drives the manager methods directly:
// a frame caches the set, an empty frame clears it, process exit clears it,
// and the descriptor exposes it in the snapshot.
func TestSocketsReportedClearedExposed(t *testing.T) {
	m := sceneTestManager(t)
	m.mu.Lock()
	m.nodes = append(m.nodes, newNode(7, TypeJS, "u"))
	m.boxes = append(m.boxes, &Mailbox{})
	m.rebuildMailboxesLocked()
	m.mu.Unlock()
	n := m.nodes[1]

	if d, ok := m.GetShader(7); !ok || len(d.Ports) != 0 {
		t.Fatalf("before any report: ok=%v ports=%v", ok, d.Ports)
	}

	payload := `[{"proto":"udp","host":"0.0.0.0","port":6454,"multicast":["239.255.0.1"]},{"proto":"udp","host":"127.0.0.1","port":9000}]`
	m.handleSockets(n, []byte(payload))
	d, ok := m.GetShader(7)
	if !ok || len(d.Ports) != 2 {
		t.Fatalf("after report: ok=%v ports=%v", ok, d.Ports)
	}
	p := d.Ports[0]
	if p.Proto != "udp" || p.Host != "0.0.0.0" || p.Port != 6454 ||
		len(p.Multicast) != 1 || p.Multicast[0] != "239.255.0.1" {
		t.Fatalf("port info mismatch: %+v", p)
	}

	// Empty report means "holds nothing".
	m.handleSockets(n, []byte(`[]`))
	if d, _ := m.GetShader(7); len(d.Ports) != 0 {
		t.Fatalf("ports not cleared by empty report: %v", d.Ports)
	}

	// Process exit clears regardless of what was last reported.
	m.handleSockets(n, []byte(payload))
	m.onSandboxExit(n)
	if d, _ := m.GetShader(7); len(d.Ports) != 0 {
		t.Fatalf("ports not cleared on exit: %v", d.Ports)
	}

	// A malformed frame must be ignored, not panic.
	m.handleSockets(n, []byte(`{broken`))
}

// TestSocketsFrameWorkerDispatch pins the worker wiring: a SOCKETS frame read
// off the sandbox pipe reaches handleSockets, and stopProcess clears the
// cache (the process is gone; so are its sockets).
func TestSocketsFrameWorkerDispatch(t *testing.T) {
	m := sceneTestManager(t)
	m.mu.Lock()
	m.nodes = append(m.nodes, newNode(7, TypeJS, "u"))
	m.boxes = append(m.boxes, &Mailbox{})
	m.rebuildMailboxesLocked()
	m.mu.Unlock()
	w := &worker{mgr: m, n: m.nodes[1]}

	w.handleFrame(codec.Frame{Type: codec.TypeSockets, Payload: []byte(`[{"proto":"udp","host":"0.0.0.0","port":7000}]`)})
	d, _ := m.GetShader(7)
	if len(d.Ports) != 1 || d.Ports[0].Port != 7000 {
		t.Fatalf("ports after frame = %v", d.Ports)
	}

	w.stopProcess()
	if d, _ := m.GetShader(7); len(d.Ports) != 0 {
		t.Fatalf("ports not cleared by stopProcess: %v", d.Ports)
	}
}
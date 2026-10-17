package radio

import (
	"io"
	"sync"
	"testing"
)

// flushPort records what's done to it, like a serial port that can throw away
// its queued output.
type flushPort struct {
	mu    sync.Mutex
	calls []string
	done  chan struct{}
}

func (p *flushPort) Read([]byte) (int, error) {
	<-p.done
	return 0, io.EOF
}

func (p *flushPort) Write(b []byte) (int, error) { return len(b), nil }

func (p *flushPort) ResetOutputBuffer() error {
	p.record("flush")
	return nil
}

func (p *flushPort) Close() error {
	p.record("close")
	close(p.done)
	return nil
}

func (p *flushPort) record(call string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls = append(p.calls, call)
}

func TestCloseDropsQueuedOutputFirst(t *testing.T) {
	p := &flushPort{done: make(chan struct{})}
	d := NewDevice(p)
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.calls) != 2 || p.calls[0] != "flush" || p.calls[1] != "close" {
		t.Fatalf("calls = %v, want [flush close]", p.calls)
	}
}

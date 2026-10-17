package broadcast

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"arclamp/internal/radio"
)

// stuckPort is a serial port whose Close never returns, like an unplugged one
// on macOS with output still queued.
type stuckPort struct{ release chan struct{} }

func (p stuckPort) Read([]byte) (int, error) {
	<-p.release
	return 0, context.Canceled
}

func (p stuckPort) Write(b []byte) (int, error) { return len(b), nil }

func (p stuckPort) Close() error {
	<-p.release
	return nil
}

func TestReconnectDoesNotWaitForClose(t *testing.T) {
	port := stuckPort{release: make(chan struct{})}
	defer close(port.release)

	st := &Station{Name: "t"}
	New([]*Station{st})
	st.dev.Store(radio.NewDevice(port))
	st.connected.Store(true)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		st.connManager(ctx, []string{filepath.Join(t.TempDir(), "nothing*")})
		close(done)
	}()

	// The port drops; the old device is let go.
	st.triggerReconnect()
	deadline := time.Now().Add(2 * time.Second)
	for st.Connected() {
		if time.Now().After(deadline) {
			t.Fatal("never noticed the disconnect")
		}
		time.Sleep(time.Millisecond)
	}

	// Still scanning for the base, not stuck closing the old port: it stops
	// when asked.
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("connManager is stuck closing the old port")
	}
}

package sink

import (
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"golang.org/x/sys/unix"

	"arclamp/internal/state"
)

// websocket_stress_test.go hammers the WebSocketSink's failure paths that the
// happy-path unit tests never touch: a client that stops reading (the
// drop-oldest back-pressure branch, previously untested), the ?full=json
// broadcast path (previously uncovered), abrupt disconnects mid-broadcast,
// and CloseAll racing new connections. Every test ends by asserting the
// goroutine count settles back to baseline, so a leaked writePump/readPump
// fails the test.

func stressSink(t *testing.T) (*WebSocketSink, *httptest.Server) {
	t.Helper()
	var cfg state.Config
	if err := json.Unmarshal([]byte(testLayoutJSON), &cfg); err != nil {
		t.Fatal(err)
	}
	s := NewWebSocketSink(state.LayoutFromConfig(&cfg), slog.New(slog.NewTextHandler(os.Stderr, nil)))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// ?full=json selects the JSON object-graph format, mirroring the API.
		s.HandleUpgrade(w, r, r.URL.Query().Get("full") == "json")
	}))
	t.Cleanup(srv.Close)
	return s, srv
}

func stressDial(t *testing.T, srv *httptest.Server, urlSuffix string) *websocket.Conn {
	t.Helper()
	dial := websocket.Dialer{HandshakeTimeout: 2 * time.Second}
	conn, _, err := dial.Dial("ws"+strings.TrimPrefix(srv.URL, "http")+urlSuffix, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

// wedgedDial connects a WebSocket client whose receive socket is clamped to a
// ~1 KB TCP window (SO_RCVBUF + TCP_WINDOW_CLAMP defeat kernel autotuning), so
// the server's writes to it will block once the window closes — the classic
// slow-consumer scenario.
func wedgedDial(t *testing.T, srv *httptest.Server) *websocket.Conn {
	t.Helper()
	d := websocket.Dialer{
		HandshakeTimeout: 2 * time.Second,
		NetDialContext: (&net.Dialer{
			Control: func(network, address string, c syscall.RawConn) error {
				var serr error
				if err := c.Control(func(fd uintptr) {
					serr = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_RCVBUF, 512)
					if serr == nil {
						serr = unix.SetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_WINDOW_CLAMP, 1024)
					}
				}); err != nil {
					return err
				}
				return serr
			},
		}).DialContext,
	}
	conn, _, err := d.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("wedged dial: %v", err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

// clientCount returns the number of registered clients.
func clientCount(s *WebSocketSink) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.clients)
}

// runSink starts Run(ctx, in) and returns the feed channel plus cancel.
func runSink(t *testing.T, s *WebSocketSink) (chan *state.State, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	in := make(chan *state.State, 8192)
	done := make(chan struct{})
	go func() {
		_ = s.Run(ctx, in)
		close(done)
	}()
	t.Cleanup(func() {
		cancel() // idempotent; tests may cancel earlier
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("sink Run did not return after cancel")
		}
	})
	return in, cancel
}

// stressState builds a state with a distinguishing InitialTime.
func stressState(marker int64) *state.State {
	return &state.State{
		InitialTime: marker,
		Lights:      []state.LightState{{ID: 1, Channels: map[string]float32{"red": float32(uint8(marker))}}},
	}
}

// pollSink waits up to d for cond; a timeout fails the test.
func pollSink(t *testing.T, d time.Duration, msg string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal(msg)
}

func settleGoroutines(t *testing.T, base, slack int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if runtime.NumGoroutine() <= base+slack {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("goroutine leak: %d > base %d + %d", runtime.NumGoroutine(), base, slack)
}

// flood pushes n states and returns when all were accepted by the sink's Run
// loop. It fails the test if the broadcast ever blocks (the drop-oldest
// contract: a slow client must never stall the pump).
func flood(t *testing.T, in chan *state.State, n int) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := range n {
			in <- stressState(int64(i))
		}
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("broadcast blocked on a slow client: flood stalled")
	}
}

// TestWebSocketSlowClientDoesNotStallHub is the "broken websocket sink" repro:
// a client that connects and never reads must never stall broadcast. The hub
// drops the oldest pending frame for that client (latest-value semantics)
// while a healthy client keeps receiving fresh state.
func TestWebSocketSlowClientDoesNotStallHub(t *testing.T) {
	base := runtime.NumGoroutine()
	s, srv := stressSink(t)
	in, cancel := runSink(t, s)

	// Wedged client: clamped receive window, never reads.
	wedged := wedgedDial(t, srv)
	defer wedged.Close()
	pollSink(t, 2*time.Second, "slow client never registered", func() bool {
		return clientCount(s) == 1
	})

	// A healthy second client must keep receiving fresh states while the
	// wedged client sits there.
	healthy := stressDial(t, srv, "")
	defer healthy.Close()
	pollSink(t, 2*time.Second, "healthy client never registered", func() bool {
		return clientCount(s) == 2
	})
	healthy.SetReadDeadline(time.Now().Add(20 * time.Second))

	// Flood far more states than the wedged client can ever consume. The
	// flood completing within the deadline proves broadcast never blocks.
	const nStates = 40000
	observe := make(chan bool, 64) // observed ch-full (drop engaged)
	stopObs := make(chan struct{})
	var obsWg sync.WaitGroup
	obsWg.Add(1)
	go func() {
		defer obsWg.Done()
		for {
			select {
			case <-stopObs:
				return
			case <-time.After(2 * time.Millisecond):
				s.mu.Lock()
				full := false
				for c := range s.clients {
					if len(c.ch) == cap(c.ch) {
						full = true
					}
				}
				s.mu.Unlock()
				select {
				case observe <- full:
				default:
				}
			}
		}
	}()
	flood(t, in, nStates)
	close(stopObs)
	obsWg.Wait()

	// Drop-oldest was engaged: at some point a client's channel sat full.
	sawFull := false
	for full := range observe {
		if full {
			sawFull = true
			break
		}
	}
	if !sawFull {
		t.Fatal("drop-oldest never engaged: no client channel ever filled")
	}

	// The healthy client reaches the final marker: freshest state delivered.
	gotMarker := int64(-1)
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) && gotMarker < nStates-1 {
		_, payload, err := healthy.ReadMessage()
		if err != nil {
			t.Fatalf("healthy client read: %v", err)
		}
		if st, err := state.Unpack(payload, s.layout); err == nil {
			gotMarker = st.InitialTime
		}
	}
	if gotMarker < nStates-1 {
		t.Fatalf("healthy client stalled during flood: last marker %d", gotMarker)
	}

	cancel()
	settleGoroutines(t, base, 5)
}

// TestWebSocketDeadClientReaped pins the leak contract: a client whose
// connection dies (network drop, tab closed) must be removed from the hub so
// the hub does not accumulate dead clients. The client closes abruptly; the
// server's readPump gets the EOF/RST, unregisters, and healthy clients are
// unaffected.
func TestWebSocketDeadClientReaped(t *testing.T) {
	base := runtime.NumGoroutine()
	s, srv := stressSink(t)
	in, _ := runSink(t, s)

	healthy := stressDial(t, srv, "")
	defer healthy.Close()
	dead := stressDial(t, srv, "")
	pollSink(t, 2*time.Second, "clients never registered", func() bool {
		return clientCount(s) == 2
	})

	// Kill the dead client's transport abruptly: RST instead of FIN.
	if tcp, ok := dead.NetConn().(*net.TCPConn); ok {
		_ = tcp.SetLinger(0)
	}
	dead.Close()

	// The hub must reap it while the healthy client keeps receiving.
	pollSink(t, 5*time.Second, "dead client never removed from hub", func() bool {
		return clientCount(s) == 1
	})
	healthy.SetReadDeadline(time.Now().Add(5 * time.Second))
	flood(t, in, 500)
	gotMarker := int64(-1)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && gotMarker < 499 {
		_, payload, err := healthy.ReadMessage()
		if err != nil {
			t.Fatalf("healthy client read after reaping: %v", err)
		}
		if st, err := state.Unpack(payload, s.layout); err == nil {
			gotMarker = st.InitialTime
		}
	}
	if gotMarker < 499 {
		t.Fatalf("healthy client stalled after reaping: last marker %d", gotMarker)
	}

	settleGoroutines(t, base, 5)
}

// TestWebSocketFanoutBinaryAndJSON covers both broadcast paths — packed
// binary and the JSON object graph — to a mixed crowd, asserting every client
// receives the marker state with the right frame type.
func TestWebSocketFanoutBinaryAndJSON(t *testing.T) {
	base := runtime.NumGoroutine()
	s, srv := stressSink(t)
	in, cancel := runSink(t, s)

	const nClients = 20
	type client struct {
		conn *websocket.Conn
		json bool
	}
	clients := make([]client, 0, nClients)
	for range nClients {
		c := client{json: (len(clients) % 2) == 1}
		suffix := ""
		if c.json {
			suffix = "?full=json"
		}
		c.conn = stressDial(t, srv, suffix)
		clients = append(clients, c)
	}
	defer func() {
		for _, c := range clients {
			c.conn.Close()
		}
	}()
	pollSink(t, 2*time.Second, "clients never all registered", func() bool {
		return clientCount(s) == nClients
	})

	const marker = 424242
	for i := range 5 {
		in <- stressState(int64(marker + i))
	}

	for _, c := range clients {
		c.conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		for {
			mt, payload, err := c.conn.ReadMessage()
			if err != nil {
				t.Fatalf("client (json=%v) read: %v", c.json, err)
			}
			if c.json {
				if mt != websocket.TextMessage {
					t.Fatalf("json client got frame type %d, want text", mt)
				}
				var obj map[string]any
				if err := json.Unmarshal(payload, &obj); err != nil {
					t.Fatalf("json client got non-JSON payload: %v", err)
				}
				if it, ok := obj["initial_time"].(float64); ok && int64(it) == marker+4 {
					break // final marker seen
				}
			} else {
				if mt != websocket.BinaryMessage {
					t.Fatalf("binary client got frame type %d, want binary", mt)
				}
				if st, err := state.Unpack(payload, s.layout); err == nil && st.InitialTime == marker+4 {
					break
				}
			}
		}
	}

	cancel()
	settleGoroutines(t, base, 5)
}

// TestWebSocketAbruptCloseStorm hammers connect-and-immediately-close while
// states flood: no panic, no hub corruption, and the pump keeps serving.
func TestWebSocketAbruptCloseStorm(t *testing.T) {
	base := runtime.NumGoroutine()
	s, srv := stressSink(t)
	in, _ := runSink(t, s)

	// Flood in the background for the whole storm.
	stop := make(chan struct{})
	go func() {
		i := 0
		for {
			select {
			case <-stop:
				return
			case in <- stressState(int64(i)):
				i++
			}
		}
	}()
	defer close(stop)

	for range 30 {
		dial := websocket.Dialer{HandshakeTimeout: time.Second}
		conn, _, err := dial.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
		if err != nil {
			continue // racy close is fine; the hub must survive it
		}
		conn.Close() // abrupt, mid-registration
		time.Sleep(2 * time.Millisecond)
	}

	// Hub is still coherent and accepting: a fresh client registers and
	// receives states.
	fresh := stressDial(t, srv, "")
	defer fresh.Close()
	fresh.SetReadDeadline(time.Now().Add(5 * time.Second))
	pollSink(t, 2*time.Second, "hub did not accept client after storm", func() bool {
		return clientCount(s) >= 1
	})
	for {
		_, _, err := fresh.ReadMessage()
		if err != nil {
			t.Fatalf("fresh client after storm: %v", err)
		}
		break
	}

	// No leaked pumps: a short settle after teardown.
	settleGoroutines(t, base, 10)
}

// TestWebSocketCloseAllHammer races CloseAll against a stream of new
// connections. The regression this pins is the double-close: CloseAll closes
// a client's channel, and readPump's deferred teardown must not close it
// again (the H1 panic).
func TestWebSocketCloseAllHammer(t *testing.T) {
	base := runtime.NumGoroutine()
	s, srv := stressSink(t)

	var wg sync.WaitGroup
	wg.Add(2)

	// Closer.
	go func() {
		defer wg.Done()
		for range 50 {
			s.CloseAll()
			time.Sleep(2 * time.Millisecond)
		}
	}()

	// Dialer.
	aborted := make(chan struct{})
	go func() {
		defer wg.Done()
		defer close(aborted)
		for range 50 {
			dial := websocket.Dialer{HandshakeTimeout: 500 * time.Millisecond}
			conn, _, err := dial.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
			if err != nil {
				continue
			}
			// Read until the server closes us (CloseAll does); a panic in the
			// sink would instead surface as a test crash.
			_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
			for {
				if _, _, err := conn.ReadMessage(); err != nil {
					break
				}
			}
			conn.Close()
		}
	}()
	wg.Wait()
	<-aborted

	// Every client is gone and the hub is fresh.
	pollSink(t, 3*time.Second, "clients remain after CloseAll hammer", func() bool {
		return clientCount(s) == 0
	})

	settleGoroutines(t, base, 10)
}

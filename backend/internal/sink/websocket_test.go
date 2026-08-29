package sink

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"arclamp/internal/state"
)

const testLayoutJSON = `{"id_width":1,"light_types":[{"name":"br30","channels":{"red":8,"green":8,"blue":8,"cold":8,"warm":8}}],"lights":[{"id":1,"type":"br30"}]}`

// TestShutdownNoDoubleClose regression: closing the hub must not panic with a
// "close of closed channel". CloseAll closes the conn and the client channel,
// which unblocks readPump; its deferred teardown must tolerate re-closing a
// client already removed by CloseAll (H1).
func TestShutdownNoDoubleClose(t *testing.T) {
	var cfg state.Config
	if err := json.Unmarshal([]byte(testLayoutJSON), &cfg); err != nil {
		t.Fatal(err)
	}
	s := NewWebSocketSink(state.LayoutFromConfig(&cfg), nil)

	// Handler that upgrades every request into a stream client.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.HandleUpgrade(w, r, false)
	}))
	defer srv.Close()

	dial := websocket.Dialer{}
	conn, _, err := dial.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()

	// Run the sink consumer until ctx cancels (that is when CloseAll runs).
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		s.Run(ctx, make(chan *state.State))
		close(done)
	}()

	// Give the readPump a moment to register and block on ReadMessage.
	time.Sleep(50 * time.Millisecond)

	cancel() // triggers CloseAll: closes conn + channel, and readPump defer re-runs

	select {
	case <-done:
		// No panic (the regression) and the sink drained cleanly.
	case <-time.After(2 * time.Second):
		t.Fatal("sink did not shut down after cancel")
	}
}

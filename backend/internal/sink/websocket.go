package sink

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"arclamp/internal/state"
)

// WebSocketSink is a hub singleton at GET /v1/scene/ws (§9). Each connected
// client gets a dedicated buffered channel; a slow client drops the oldest
// (latest-value semantics). Frames are packed binary STATE by default, or a
// JSON object graph with ?full=json.
type WebSocketSink struct {
	mu      sync.Mutex
	clients map[*wsClient]struct{}
	layout  *state.Layout
	logger  *slog.Logger
	up      websocket.Upgrader

	runCtx context.Context
}

type wsClient struct {
	conn   *websocket.Conn
	ch     chan []byte
	json   bool
	closed bool
}

// NewWebSocketSink builds the hub. CheckOrigin is set by the API handler per
// dev policy.
func NewWebSocketSink(layout *state.Layout, logger *slog.Logger) *WebSocketSink {
	return &WebSocketSink{
		clients: map[*wsClient]struct{}{},
		layout:  layout,
		logger:  logger,
		up: websocket.Upgrader{
			ReadBufferSize:  1024,
			WriteBufferSize: 4096,
			CheckOrigin:     func(r *http.Request) bool { return true },
		},
	}
}

func (s *WebSocketSink) Name() string { return "websocket" }

// SetCheckOrigin installs the origin policy.
func (s *WebSocketSink) SetCheckOrigin(fn func(r *http.Request) bool) {
	s.up.CheckOrigin = fn
}

// Run consumes final states and fans them out to connected clients, dropping
// the oldest for slow clients.
func (s *WebSocketSink) Run(ctx context.Context, in <-chan *state.State) error {
	s.runCtx = ctx
	for {
		select {
		case <-ctx.Done():
			s.CloseAll()
			return nil
		case st, ok := <-in:
			if !ok {
				s.CloseAll()
				return nil
			}
			s.broadcast(st)
		}
	}
}

func (s *WebSocketSink) broadcast(st *state.State) {
	packed, err := state.Pack(st, s.layout)
	if err != nil {
		return
	}
	var jsonRaw []byte
	s.mu.Lock()
	for c := range s.clients {
		var msg []byte
		if c.json {
			if jsonRaw == nil {
				oj := st.ToJSObject(s.layout)
				jsonRaw, _ = json.Marshal(oj)
			}
			msg = jsonRaw
		} else {
			msg = packed
		}
		// Non-blocking enqueue: if the per-client buffer is full, drop the
		// oldest pending frame (documented latest-value semantics) rather than
		// blocking until writePump drains it. Never let a slow WS client
		// back-pressure broadcast -- and therefore the scene pump -- which
		// would stall the radio/light path too.
		select {
		case c.ch <- msg:
		default:
			select {
			case <-c.ch:
			default:
			}
			select {
			case c.ch <- msg:
			default:
			}
		}
	}
	s.mu.Unlock()
}

// HandleUpgrade upgrades the connection, registers the client, and pumps
// frames. fullJSON selects the JSON message format.
func (s *WebSocketSink) HandleUpgrade(w http.ResponseWriter, r *http.Request, fullJSON bool) {
	conn, err := s.up.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	c := &wsClient{conn: conn, ch: make(chan []byte, 8), json: fullJSON}
	s.mu.Lock()
	s.clients[c] = struct{}{}
	s.mu.Unlock()

	go s.writePump(c)
	go s.readPump(c)
}

func (s *WebSocketSink) writePump(c *wsClient) {
	defer c.conn.Close()
	msgType := websocket.BinaryMessage
	if c.json {
		msgType = websocket.TextMessage
	}
	for {
		msg, ok := <-c.ch
		if !ok {
			return
		}
		if msg == nil {
			return
		}
		c.conn.SetWriteDeadline(time.Now().Add(250 * time.Millisecond))
		if err := c.conn.WriteMessage(msgType, msg); err != nil {
			return
		}
	}
}

// removeClient deletes c from the hub and closes its channel exactly once.
// Callers must hold s.mu, so concurrent CloseAll/readPump teardown cannot
// double-close c.ch.
func (s *WebSocketSink) removeClient(c *wsClient) {
	if c.closed {
		return
	}
	c.closed = true
	delete(s.clients, c)
	close(c.ch)
}

// readPump drains the client's inbound and disconnects on any read/close.
func (s *WebSocketSink) readPump(c *wsClient) {
	defer func() {
		c.conn.Close()
		s.mu.Lock()
		s.removeClient(c)
		s.mu.Unlock()
	}()
	for {
		if _, _, err := c.conn.ReadMessage(); err != nil {
			return
		}
	}
}

// CloseAll shuts every client connection and releases their buffers (§8.4).
func (s *WebSocketSink) CloseAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	deadline := time.Now().Add(time.Second)
	for c := range s.clients {
		_ = c.conn.WriteControl(websocket.CloseMessage,
			websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), deadline)
		c.conn.Close()
		s.removeClient(c)
	}
	s.clients = map[*wsClient]struct{}{}
}

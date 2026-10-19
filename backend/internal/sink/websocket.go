package sink

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"

	"arclamp/internal/state"
)

// WebSocketSink is a hub singleton at GET /v1/scene/ws (§9). Each connected
// client gets a dedicated buffered channel; a slow client drops the oldest
// (latest-value semantics). Frames are packed binary STATE by default, or a
// JSON object graph with ?full=json. A client can ask for each frame's
// touched section too, or instead (?include=, see Include).
type WebSocketSink struct {
	mu      sync.Mutex
	clients map[*wsClient]struct{}
	layout  *state.Layout
	logger  *slog.Logger
	up      websocket.Upgrader

	// shaderBits gives a frame's touched section (SetShaderBits). It's only
	// asked while touchedClients, the clients that want it, is above zero.
	shaderBits     func() []ShaderBits
	touchedClients atomic.Int32
	fieldBytes     int

	runCtx context.Context
}

type wsClient struct {
	conn   *websocket.Conn
	ch     chan []byte
	json   bool
	inc    Include
	closed bool
}

// NewWebSocketSink builds the hub. CheckOrigin is set by the API handler per
// dev policy.
func NewWebSocketSink(layout *state.Layout, logger *slog.Logger) *WebSocketSink {
	return &WebSocketSink{
		clients:    map[*wsClient]struct{}{},
		layout:     layout,
		logger:     logger,
		fieldBytes: (len(layout.IDOrder) + 7) / 8,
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

// SetShaderBits installs what each frame's touched section is made from
// (the scene's shaders, in order). Without it the section lists none.
func (s *WebSocketSink) SetShaderBits(fn func() []ShaderBits) {
	s.shaderBits = fn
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

// messageKind is one way a client takes its frames.
type messageKind struct {
	json bool
	inc  Include
}

func (s *WebSocketSink) broadcast(st *state.State) {
	packed, err := state.Pack(st, s.layout)
	if err != nil {
		return
	}
	// The shaders as of this frame, gathered before the hub's lock (it takes
	// the scene's), and only when someone wants them.
	var shaders []ShaderBits
	if s.touchedClients.Load() > 0 && s.shaderBits != nil {
		shaders = s.shaderBits()
	}
	// Each kind of message is made at most once a frame.
	var made map[messageKind][]byte
	s.mu.Lock()
	for c := range s.clients {
		kind := messageKind{json: c.json, inc: c.inc}
		msg := packed
		if kind != (messageKind{inc: FramesOnly}) {
			var ok bool
			if msg, ok = made[kind]; !ok {
				msg = s.message(st, packed, kind, shaders)
				if made == nil {
					made = map[messageKind][]byte{}
				}
				made[kind] = msg
			}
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

// message makes a frame's message for a kind of client other than the
// default (binary frames alone, which is `packed` as it is). Binary: the
// frame, then its touched section; without the frame, just its 12-byte
// header (§7.3) with light_count 0, then the section. JSON: the frame's
// object, with "touched" beside "lights" (or instead of it).
func (s *WebSocketSink) message(st *state.State, packed []byte, k messageKind, shaders []ShaderBits) []byte {
	if k.json {
		obj := map[string]any{"initial_time": st.InitialTime}
		if k.inc.Frames {
			obj = st.ToJSObject(s.layout)
		}
		if k.inc.Touched {
			obj["touched"] = touchedObjects(shaders, s.layout.IDOrder)
		}
		b, _ := json.Marshal(obj)
		return b
	}
	if !k.inc.Touched {
		return packed
	}
	var buf []byte
	if k.inc.Frames {
		buf = append(make([]byte, 0, len(packed)+4+len(shaders)*(5+2*s.fieldBytes)), packed...)
	} else {
		buf = append([]byte{}, packed[:12]...)
		binary.LittleEndian.PutUint16(buf[8:], 0)
	}
	return appendTouched(buf, shaders, s.fieldBytes)
}

// HandleUpgrade upgrades the connection for the frames alone (FramesOnly).
// fullJSON selects the JSON message format.
func (s *WebSocketSink) HandleUpgrade(w http.ResponseWriter, r *http.Request, fullJSON bool) {
	s.HandleUpgradeWith(w, r, fullJSON, FramesOnly)
}

// HandleUpgradeWith upgrades the connection, registers the client, and pumps
// what it asked for (inc) in the format fullJSON selects.
func (s *WebSocketSink) HandleUpgradeWith(w http.ResponseWriter, r *http.Request, fullJSON bool, inc Include) {
	conn, err := s.up.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	c := &wsClient{conn: conn, ch: make(chan []byte, 8), json: fullJSON, inc: inc}
	s.mu.Lock()
	s.clients[c] = struct{}{}
	if inc.Touched {
		s.touchedClients.Add(1)
	}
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
	if c.inc.Touched {
		s.touchedClients.Add(-1)
	}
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

package sink

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"arclamp/internal/state"
)

// Nine lights, so a bitfield takes two bytes.
const touchedLayoutJSON = `{"id_width":1,"light_types":[{"name":"relay","channels":["on"]}],"lights":[
 {"id":1,"type":"relay"},{"id":2,"type":"relay"},{"id":3,"type":"relay"},{"id":4,"type":"relay"},{"id":5,"type":"relay"},
 {"id":6,"type":"relay"},{"id":7,"type":"relay"},{"id":8,"type":"relay"},{"id":9,"type":"relay"}]}`

func touchedSink(t *testing.T) (*WebSocketSink, *state.State) {
	t.Helper()
	var cfg state.Config
	if err := json.Unmarshal([]byte(touchedLayoutJSON), &cfg); err != nil {
		t.Fatal(err)
	}
	s := NewWebSocketSink(state.LayoutFromConfig(&cfg), nil)
	s.SetShaderBits(func() []ShaderBits {
		return []ShaderBits{
			{ID: 3, Touched: []byte{0b0000_0101, 0b1}, Mask: []byte{0b10}},
			{ID: 70000, Muted: true}, // nothing touched or masked yet: zeros
		}
	})
	st := state.NewBlankState(&cfg, 1724842800000, map[string]float32{"on": 1}, nil)
	return s, st
}

func TestParseInclude(t *testing.T) {
	cases := []struct {
		in   []string
		want Include
		bad  bool
	}{
		{in: nil, want: FramesOnly},
		{in: []string{"frames"}, want: Include{Frames: true}},
		{in: []string{"frames,touched"}, want: Include{Frames: true, Touched: true}},
		{in: []string{"touched"}, want: Include{Touched: true}},
		{in: []string{"frames", "touched"}, want: Include{Frames: true, Touched: true}},
		{in: []string{""}, bad: true},
		{in: []string{"frames,nope"}, bad: true},
	}
	for _, c := range cases {
		got, err := ParseInclude(c.in)
		if c.bad != (err != nil) || (!c.bad && got != c.want) {
			t.Errorf("ParseInclude(%q) = %+v, %v; want %+v (error %v)", c.in, got, err, c.want, c.bad)
		}
	}
}

// wantSection is the touched section touchedSink's shaders make.
func wantSection() []byte {
	var b []byte
	b = binary.LittleEndian.AppendUint16(b, 2) // shaders
	b = binary.LittleEndian.AppendUint16(b, 2) // field bytes, for nine lights
	b = binary.LittleEndian.AppendUint32(b, 3)
	b = append(b, 0, 0b101, 0b1, 0b10, 0)
	b = binary.LittleEndian.AppendUint32(b, 70000)
	b = append(b, 1, 0, 0, 0, 0)
	return b
}

// TestTouchedMessages: frames alone are the packed state, as before; frames
// and touched are the packed state then the section; touched alone is the
// header (with no lights) then the section; JSON names the lights by id.
func TestTouchedMessages(t *testing.T) {
	s, st := touchedSink(t)
	packed, err := state.Pack(st, s.layout)
	if err != nil {
		t.Fatal(err)
	}
	shaders := s.shaderBits()

	if got := s.message(st, packed, messageKind{inc: FramesOnly}, shaders); !bytes.Equal(got, packed) {
		t.Fatal("frames alone should be the packed state, unchanged")
	}

	both := s.message(st, packed, messageKind{inc: Include{Frames: true, Touched: true}}, shaders)
	if !bytes.Equal(both, append(append([]byte{}, packed...), wantSection()...)) {
		t.Fatalf("frames+touched = %x, want the packed state then the section", both)
	}

	alone := s.message(st, packed, messageKind{inc: Include{Touched: true}}, shaders)
	head := append([]byte{}, packed[:12]...)
	binary.LittleEndian.PutUint16(head[8:], 0)
	if !bytes.Equal(alone, append(head, wantSection()...)) {
		t.Fatalf("touched alone = %x, want the header (0 lights) then the section", alone)
	}

	var obj struct {
		InitialTime int64             `json:"initial_time"`
		Lights      []json.RawMessage `json:"lights"`
		Touched     []touchedJSON     `json:"touched"`
	}
	raw := s.message(st, packed, messageKind{json: true, inc: Include{Touched: true}}, shaders)
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatal(err)
	}
	want := []touchedJSON{{ID: 3, Touched: []int{1, 3, 9}, Mask: []int{2}}, {ID: 70000, Muted: true, Touched: []int{}, Mask: []int{}}}
	if obj.InitialTime != st.InitialTime || obj.Lights != nil || !reflect.DeepEqual(obj.Touched, want) {
		t.Fatalf("json touched alone = %s", raw)
	}
}

// TestTouchedOverTheWire: a client asking for touched gets it on every frame,
// one that doesn't gets the packed state as ever, side by side.
func TestTouchedOverTheWire(t *testing.T) {
	s, st := touchedSink(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		inc, _ := ParseInclude(r.URL.Query()["include"])
		s.HandleUpgradeWith(w, r, false, inc)
	}))
	defer srv.Close()
	url := "ws" + strings.TrimPrefix(srv.URL, "http")
	plain, _, err := websocket.DefaultDialer.Dial(url, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer plain.Close()
	touched, _, err := websocket.DefaultDialer.Dial(url+"?include=frames,touched", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer touched.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	in := make(chan *state.State, 1)
	go s.Run(ctx, in)
	// Both registered before the frame goes.
	deadline := time.Now().Add(2 * time.Second)
	for {
		s.mu.Lock()
		n := len(s.clients)
		s.mu.Unlock()
		if n == 2 || time.Now().After(deadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	in <- st

	packed, _ := state.Pack(st, s.layout)
	for _, c := range []struct {
		conn *websocket.Conn
		want []byte
	}{{plain, packed}, {touched, append(append([]byte{}, packed...), wantSection()...)}} {
		c.conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		_, msg, err := c.conn.ReadMessage()
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(msg, c.want) {
			t.Fatalf("got %x, want %x", msg, c.want)
		}
	}
	if s.touchedClients.Load() != 1 {
		t.Fatalf("touched clients = %d, want 1", s.touchedClients.Load())
	}
}

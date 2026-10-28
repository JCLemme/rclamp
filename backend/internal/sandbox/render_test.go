package sandbox

import (
	"encoding/json"
	"testing"
	"time"

	"arclamp/internal/codec"
	"arclamp/internal/state"
)

// TestRenderIsForItsFrame: a RENDER renders for its frame. update() gets the
// frame's time as current_time and the input's own stamp as initial_time, and
// the output is stamped with the frame, however old the input was.
func TestRenderIsForItsFrame(t *testing.T) {
	script := testPrelude + `
function update(prev, current_time, initial_time) {
  return { lights: [{ id: 1, channels: { red: current_time % 1000, green: initial_time % 1000 } }] };
}
`
	br, inW, _, _, _, _, _ := newSandbox(t, script)
	defer inW.Close()
	var cfg state.Config
	if err := json.Unmarshal([]byte(testConfigJSON), &cfg); err != nil {
		t.Fatal(err)
	}
	layout := state.LayoutFromConfig(&cfg)

	const inputMS, frameMS = 1710000000123, 1710000000450
	packed, err := state.Pack(state.NewBlankState(&cfg, inputMS, nil, nil), layout)
	if err != nil {
		t.Fatal(err)
	}
	if err := codec.WriteFrame(inW, codec.TypeRender, codec.RenderPayload(frameMS, packed)); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		f := readFrameT(t, br)
		if f.Type != codec.TypeStateResp {
			continue
		}
		st, err := state.Unpack(f.Payload, layout)
		if err != nil || st.InitialTime != frameMS {
			continue // the load's own render, for now
		}
		for _, l := range st.Lights {
			if l.ID == 1 && (l.Channels["red"] != 450 || l.Channels["green"] != 123) {
				t.Fatalf("update saw current_time %%1000 = %v, initial_time %%1000 = %v; want 450 and 123", l.Channels["red"], l.Channels["green"])
			}
		}
		return
	}
	t.Fatal("no output stamped with the RENDER's frame")
}

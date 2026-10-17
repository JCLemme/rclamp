package sink

import (
	"context"
	"log/slog"
	"strconv"

	"arclamp/internal/broadcast"
	"arclamp/internal/state"
)

// RadioSink sits between the backend and the broadcast driver: it consumes
// the complete *state.State and calls orch.SetLights with each light's
// Lemtone value (sent as 0x07) and orch.SetRelays with the relay on/off map
// (`brightness` >= OnThreshold). The broadcaster sends each light's value or
// relay bit only if the light is bound as a bulb or a relay on some station.
// Lights with an id > 255 have no on-air id and are skipped.
//
// This is the one place channel values meet a device: everything upstream
// carries them as the shaders left them, in range or not.
type RadioSink struct {
	orch   *broadcast.Broadcaster
	logger *slog.Logger
}

// NewRadioSink wraps a broadcast driver for the light and relay paths.
func NewRadioSink(orch *broadcast.Broadcaster, logger *slog.Logger) *RadioSink {
	return &RadioSink{orch: orch, logger: logger}
}

func (s *RadioSink) Name() string { return "radio" }

func (s *RadioSink) Run(ctx context.Context, in <-chan *state.State) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case st, ok := <-in:
			if !ok {
				return nil
			}
			if updates := mapState(st); len(updates) > 0 {
				s.orch.SetLights(updates)
			}
			if relays := mapRelays(st); len(relays) > 0 {
				s.orch.SetRelays(relays)
			}
		}
	}
}

// mapState derives each light's Lemtone value from a complete State. Lights
// without a brightness channel have nothing to show and are dropped.
func mapState(st *state.State) map[broadcast.LightID]broadcast.Lemtone {
	updates := make(map[broadcast.LightID]broadcast.Lemtone, len(st.Lights))
	for _, ls := range st.Lights {
		if ls.ID > 0xFF {
			continue // bulb id is uint8; a 2-byte deployment can't be addressed
		}
		v, ok := lemtoneFromChannels(ls.Channels)
		if !ok {
			continue
		}
		updates[broadcast.LightID(strconv.Itoa(ls.ID))] = v
	}
	return updates
}

// mapRelays derives relay on/off from each light's `brightness` channel: on at
// or above OnThreshold.
func mapRelays(st *state.State) map[broadcast.LightID]bool {
	relays := make(map[broadcast.LightID]bool)
	for _, ls := range st.Lights {
		if ls.ID > 0xFF {
			continue
		}
		if v, ok := ls.Channels["brightness"]; ok {
			relays[broadcast.LightID(strconv.Itoa(ls.ID))] = v >= OnThreshold
		}
	}
	return relays
}

// lemtoneFromChannels reads the Lemtone channels (§4.2): a and b (OKLab at
// L = 1; missing is white), brightness (1.0 = LumensPerBrightness) and
// fidelity (missing is 1). Out-of-range values are left for the encoder to
// fit to the wire.
func lemtoneFromChannels(ch map[string]float32) (broadcast.Lemtone, bool) {
	brightness, ok := ch["brightness"]
	if !ok {
		return broadcast.Lemtone{}, false
	}
	v := broadcast.Lemtone{A: ch["a"], B: ch["b"], Lm: brightness * LumensPerBrightness, F: 1}
	if f, ok := ch["fidelity"]; ok {
		v.F = f
	}
	return v, true
}

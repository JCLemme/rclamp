package sink

import (
	"context"
	"log/slog"
	"strconv"

	"arclamp/internal/broadcast"
	"arclamp/internal/state"
)

// RadioSink sits between the backend and the broadcast driver: it consumes
// the complete *state.State and calls orch.SetLights with the RGBCW colour map
// (§6.4) and orch.SetRelays with the relay on/off map (`brightness` >=
// OnThreshold). The broadcaster sends each light's colour or relay bit only if
// the light is bound as a bulb or a relay on some station. Lights with an id
// > 255 have no on-air id and are skipped.
type RadioSink struct {
	orch   *broadcast.Broadcaster
	logger *slog.Logger
}

// NewRadioSink wraps a broadcast driver for the colour path.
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

// mapState derives the radio colour map from a complete State. The mapping is
// locked by §6.2 of the RFC: backend red/green/blue -> R/G/B, cold -> CW,
// warm -> WW. Lights that cannot be represented are dropped.
func mapState(st *state.State) map[broadcast.LightID]broadcast.Color {
	updates := make(map[broadcast.LightID]broadcast.Color, len(st.Lights))
	for _, ls := range st.Lights {
		if ls.ID > 0xFF {
			continue // bulb id is uint8; a 2-byte deployment can't be addressed
		}
		c, ok := colorFromChannels(ls.Channels)
		if !ok {
			continue
		}
		updates[broadcast.LightID(strconv.Itoa(ls.ID))] = c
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

func colorFromChannels(ch map[string]uint8) (broadcast.Color, bool) {
	var c broadcast.Color
	has := false
	if v, ok := ch["red"]; ok {
		c.R = v
		has = true
	}
	if v, ok := ch["green"]; ok {
		c.G = v
		has = true
	}
	if v, ok := ch["blue"]; ok {
		c.B = v
		has = true
	}
	if v, ok := ch["cold"]; ok {
		c.CW = v
		has = true
	}
	if v, ok := ch["warm"]; ok {
		c.WW = v
		has = true
	}
	return c, has
}

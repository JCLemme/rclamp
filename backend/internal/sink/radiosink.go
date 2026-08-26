package sink

import (
	"context"
	"log/slog"
	"strconv"

	"arclamp/internal/broadcast"
	"arclamp/internal/state"
)

// RadioSink sits between the backend and the broadcast driver: it consumes
// the complete *state.State and calls orch.SetLights with the RGBCW-only
// colour map (§6.4). Lights that carry no representable colour (e.g. PAR30
// `brightness`, or an id > 255) are skipped — the radio protocol is RGBCW-only
// today, so they have no wire representation.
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
			updates := mapState(st)
			if len(updates) > 0 {
				s.orch.SetLights(updates)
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

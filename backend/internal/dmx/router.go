package dmx

import "arclamp/internal/state"

// Frame is one complete universe worth of slots. Universe is the logical name
// from dmx.json; transports map it to their own addressing. Slots are
// immutable once published: the hub may hand the same slice to several
// outputs.
type Frame struct {
	Universe string
	Slots    []byte
}

type route struct {
	universe  string
	address   int // 1-based slot
	profile   Profile
	maxLumens float64
}

// Router resolves complete light states onto DMX frames. It holds no state and
// allocates one frame per bound universe per call.
type Router struct {
	byLight   map[int][]route
	universes []string
}

// NewRouter builds the light -> slots index from a validated Config.
func NewRouter(c *Config) *Router {
	r := &Router{
		byLight:   map[int][]route{},
		universes: c.universeNames(),
	}
	for _, b := range c.Bindings {
		r.byLight[b.Light] = append(r.byLight[b.Light], route{
			universe:  b.Universe,
			address:   b.Address,
			profile:   c.Profiles[b.Profile],
			maxLumens: b.maxLumens(),
		})
	}
	return r
}

// Frames renders every bound universe from a complete state. Lights without a
// binding, and channels outside a binding's profile, are ignored.
func (r *Router) Frames(st *state.State) []Frame {
	if st == nil {
		return nil
	}
	slots := make(map[string][]byte, len(r.universes))
	for _, name := range r.universes {
		slots[name] = make([]byte, MaxSlots)
	}
	for _, ls := range st.Lights {
		for _, rt := range r.byLight[ls.ID] {
			dst := slots[rt.universe]
			vals := renderProfile(rt.profile, ls.Channels, rt.maxLumens)
			start := rt.address - 1
			if start < 0 || start+len(vals) > len(dst) {
				continue // config validation makes this unreachable
			}
			copy(dst[start:], vals)
		}
	}
	frames := make([]Frame, 0, len(r.universes))
	for _, name := range r.universes {
		frames = append(frames, Frame{Universe: name, Slots: slots[name]})
	}
	return frames
}

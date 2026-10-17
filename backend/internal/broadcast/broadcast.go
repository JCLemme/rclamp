// Package broadcast is layer 2: it maps logical lights onto physical radios,
// holds the desired colour of every light, and drives each radio.
//
// Two ideas do the heavy lifting:
//
//  1. Latest-wins mailbox. The desired-state table is overwritten by SetLights
//     and read by each broadcaster's worker. A caller that outruns a radio never
//     builds a backlog — stale frames are superseded, so latency can't drift.
//
//  2. Fixed-cadence metronome. Each worker emits its per-wake burst at evenly
//     spaced on-air slots anchored to the wake, so packet phase tracks the
//     scene pump instead of drifting into bunches or gaps. Status sampling
//     runs off the send path, so the USB control round trip never stalls the
//     stream. Overload coalesces to the freshest frame in the mailbox instead
//     of piling up stale in the base.
//
// Each Station binds to a base station by its memorized identity and
// reconnects on its own (see broadcaster.go).
package broadcast

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"arclamp/internal/radio"
)

type LightID string

// Reuse the driver's Lemtone so callers work in one type.
type Lemtone = radio.Lemtone

type Broadcaster struct {
	mu      sync.RWMutex
	values  map[LightID]Lemtone // bulb-bound lights; never set = zero = off
	relays  map[LightID]bool    // desired relay state of relay-bound lights
	version uint64

	bcs   []*Station
	index map[LightID]*Station // light -> owning broadcaster (bulbs and relays)
	idx2  map[LightID]uint8    // light -> on-air device id

	// seq numbers BulbCommands: bulbs only act on a seq higher than any seen
	// since their power-on. Seeded from wall-clock seconds so a restarted host
	// keeps counting above what earlier runs sent (commands are far rarer than
	// one per second, so the clock outruns the counter between restarts).
	seq atomic.Uint32

	wg     sync.WaitGroup
	cancel context.CancelFunc

	// DiscoverGlobs overrides the serial-port globs used to find bases by
	// identity (default is radio.Discover's). Set before Start.
	DiscoverGlobs []string
}

func New(bcs []*Station) *Broadcaster {
	o := &Broadcaster{
		values: map[LightID]Lemtone{},
		relays: map[LightID]bool{},
		bcs:    bcs,
		index:  map[LightID]*Station{},
		idx2:   map[LightID]uint8{},
	}
	o.seq.Store(uint32(time.Now().Unix()))
	for _, b := range bcs {
		b.init()
	}
	o.rebuildIndex()
	return o
}

// rebuildIndex recomputes light -> (broadcaster, device id) from every
// broadcaster's current bulb and relay bindings, so BulbCommands (SetConfig,
// Reboot) reach relays too. Callers hold o.mu (except New, pre-Start).
func (o *Broadcaster) rebuildIndex() {
	idx := make(map[LightID]*Station)
	id2 := make(map[LightID]uint8)
	for _, b := range o.bcs {
		for _, bind := range b.currentBulbs() {
			idx[bind.Light] = b
			id2[bind.Light] = bind.ID
		}
		for _, bind := range b.Relays {
			idx[bind.Light] = b
			id2[bind.Light] = bind.ID
		}
	}
	o.index, o.idx2 = idx, id2
}

// SetBulbs replaces a broadcaster's bulb bindings at runtime (atomically swaps
// the worker's view and rebuilds DFU routing). Existing lights keep their colour.
func (o *Broadcaster) SetBulbs(name string, bulbs []BulbBinding) error {
	b := o.Station(name)
	if b == nil {
		return ErrUnknownStation
	}
	bl := append([]BulbBinding(nil), bulbs...)
	b.bulbsPtr.Store(&bl)
	o.mu.Lock()
	o.rebuildIndex()
	o.mu.Unlock()
	select {
	case b.notify <- struct{}{}:
	default:
	}
	return nil
}

// SetLights overwrites the Lemtone value of each named light. Non-blocking,
// latest-wins.
func (o *Broadcaster) SetLights(updates map[LightID]Lemtone) {
	o.mu.Lock()
	for id, v := range updates {
		o.values[id] = v
	}
	o.version++
	o.mu.Unlock()
	for _, b := range o.bcs {
		select {
		case b.notify <- struct{}{}:
		default:
		}
	}
}

// SetRelays overwrites the desired relay state of each named relay light.
// Non-blocking, latest-wins, like SetLights.
func (o *Broadcaster) SetRelays(updates map[LightID]bool) {
	o.mu.Lock()
	for id, on := range updates {
		o.relays[id] = on
	}
	o.version++
	o.mu.Unlock()
	for _, b := range o.bcs {
		select {
		case b.notify <- struct{}{}:
		default:
		}
	}
}

// snapshotRelays returns the on-air ids of the given relays that are on.
func (o *Broadcaster) snapshotRelays(relays []RelayBinding) []uint8 {
	o.mu.RLock()
	defer o.mu.RUnlock()
	var on []uint8
	for _, r := range relays {
		if o.relays[r.Light] {
			on = append(on, r.ID)
		}
	}
	return on
}

func (o *Broadcaster) snapshot(bulbs []BulbBinding) []radio.LemtoneEntry {
	o.mu.RLock()
	defer o.mu.RUnlock()
	entries := make([]radio.LemtoneEntry, len(bulbs))
	for i, b := range bulbs {
		entries[i] = radio.LemtoneEntry{ID: b.ID, Value: o.values[b.Light]}
	}
	return entries
}

func (o *Broadcaster) Start(ctx context.Context) {
	ctx, o.cancel = context.WithCancel(ctx)
	for _, b := range o.bcs {
		b := b
		o.wg.Add(3)
		go func() { defer o.wg.Done(); b.connManager(ctx, o.DiscoverGlobs) }()
		go func() { defer o.wg.Done(); b.worker(ctx, o) }()
		go func() { defer o.wg.Done(); b.statPoller(ctx) }()
	}
}

func (o *Broadcaster) Stop() {
	if o.cancel != nil {
		o.cancel()
	}
	o.wg.Wait()
}

// Station returns the broadcaster with the given identity name, or nil.
func (o *Broadcaster) Station(name string) *Station {
	for _, b := range o.bcs {
		if b.Name == name {
			return b
		}
	}
	return nil
}

// Stats returns a health snapshot for every broadcaster.
func (o *Broadcaster) Stats() []Stats {
	out := make([]Stats, len(o.bcs))
	for i, b := range o.bcs {
		out[i] = b.Stats()
	}
	return out
}

// command sends a BulbCommand to the bulb behind `light`, `repeat` times on
// whichever radio serves it. Repeats are safe: bulbs dedupe on the seq.
func (o *Broadcaster) command(light LightID, repeat uint16, build func(seq uint32, id uint8) ([]byte, error)) error {
	o.mu.RLock()
	b := o.index[light]
	id := o.idx2[light]
	o.mu.RUnlock()
	if b == nil {
		return ErrUnknownLight
	}
	d := b.dev.Load()
	if d == nil {
		return ErrNotConnected
	}
	pkt, err := build(o.seq.Add(1), id)
	if err != nil {
		return err
	}
	return d.Send(pkt, repeat)
}

// TriggerDFU asks the bulb behind `light` to enter DFU mode (BulbCommand
// EnterDfuMode), sent `repeat` times on whichever radio serves it.
func (o *Broadcaster) TriggerDFU(light LightID, repeat uint16) error {
	return o.command(light, repeat, func(seq uint32, id uint8) ([]byte, error) {
		return radio.BuildEnterDFU(seq, id, 0), nil
	})
}

// SetConfig sets a config key on the bulb behind `light` (BulbCommand
// SetConfig), sent `repeat` times on whichever radio serves it.
func (o *Broadcaster) SetConfig(light LightID, key uint16, value []byte, repeat uint16) error {
	return o.command(light, repeat, func(seq uint32, id uint8) ([]byte, error) {
		return radio.BuildSetConfig(seq, id, 0, key, value)
	})
}

// Reboot asks the bulb behind `light` to reboot (BulbCommand Reboot), sent
// `repeat` times on whichever radio serves it.
func (o *Broadcaster) Reboot(light LightID, repeat uint16) error {
	return o.command(light, repeat, func(seq uint32, id uint8) ([]byte, error) {
		return radio.BuildReboot(seq, id, 0), nil
	})
}

// TriggerLegacyDFU is TriggerDFU for bulbs still on old firmware, which only
// understand the deprecated 0x01 LightUpdate DFU flag (control_flags=1,
// control_data=bulb id). Use it to move stragglers onto firmware that speaks
// BulbCommand; new firmware ignores the 0x01 packet entirely.
func (o *Broadcaster) TriggerLegacyDFU(light LightID, repeat uint16) error {
	return o.command(light, repeat, func(_ uint32, id uint8) ([]byte, error) {
		return radio.BuildLightUpdate(nil, 1, id), nil // legacy packet has no seq
	})
}

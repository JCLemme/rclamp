package broadcast

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"arclamp/internal/radio"
)

var (
	ErrNotConnected   = errors.New("broadcaster not connected")
	ErrUnknownLight   = errors.New("unknown light")
	ErrUnknownStation = errors.New("unknown broadcaster")
)

// PacingConfig tunes the fixed-cadence metronome. Zero values take defaults.
type PacingConfig struct {
	PPS         float64       // fixed on-air packet rate, evenly spaced within a wake (default 500)
	HoldRefresh time.Duration // when idle, re-broadcast the latest state this often (default 300ms)
}

func (p PacingConfig) withDefaults() PacingConfig {
	if p.PPS == 0 {
		p.PPS = 500
	}
	if p.HoldRefresh == 0 {
		p.HoldRefresh = 300 * time.Millisecond
	}
	return p
}

// statPollEvery is how often statPoller samples base status (off the send path).
const statPollEvery = 50 * time.Millisecond

// BulbBinding maps a logical light to its on-air bulb id.
type BulbBinding struct {
	Light LightID
	ID    uint8
}

// RelayBinding maps a logical light to its on-air relay device id (same
// 0..255 id space as bulbs; carried as one bit of the 0x40 RelaysUpdate).
type RelayBinding struct {
	Light LightID
	ID    uint8
}

// Stats is a snapshot of one broadcaster's health.
type Stats struct {
	Name      string
	Connected bool
	Port      string
	Channel   uint8
	Rate      radio.Rate
	PPS       float64 // configured target send rate (packets/sec)
	Drain     float64 // measured on-air packets/sec
	QDepth    uint16
	TxTotal   uint32
	Dropped   uint32
	TxErr     uint32
	TxFail    uint32
	LatAvgUS  uint32
	LatMaxUS  uint32

	// Instrumentation (µs) from the base's status payload.
	ArrMinUS, ArrMaxUS, ArrAvgUS uint32   // pump arrival-gap min/max/avg
	TxDoneMinUS, TxDoneAvgUS     uint32   // on-air tx-done min/avg gap
	TxDoneMaxUS                  uint32   // on-air tx-done max gap
	WaitMaxUS                    uint32   // in-flight gate max wait
	TxPauses                     []uint32 // recent significant tx-done gaps (µs)
}

// Station is one logical radio: it binds to a base station by its memorized
// identity (Name), reconnects on its own, applies its radio config on connect,
// and runs the shallow-queue pacer for the lights it serves.
//
// Construct with the exported fields; change radio config at runtime via the
// Set* methods (which update the field and re-apply to the live device).
type Station struct {
	Name   string // memorized identity to bind to
	Bulbs  []BulbBinding
	Relays []RelayBinding // relay devices: one RelaysUpdate per wake covers all of them
	Pacing PacingConfig

	// Radio config, applied on (re)connect. Change at runtime via Set* methods.
	Channel   uint8
	Rate      radio.Rate
	Bandwidth uint8 // 0 = leave default; 1 = HT20, 2 = HT40
	TxPower   uint8 // 0 = leave default; else 0.25 dBm units

	cfgMu sync.Mutex

	bulbsPtr  atomic.Pointer[[]BulbBinding] // live bindings (swappable at runtime)
	dev       atomic.Pointer[radio.Device]
	connected atomic.Bool
	reconnect chan struct{}
	notify    chan struct{}

	stMu sync.Mutex
	st   Stats
}

func (b *Station) init() {
	b.reconnect = make(chan struct{}, 1)
	b.notify = make(chan struct{}, 1)
	b.Pacing = b.Pacing.withDefaults()
	b.st.Name = b.Name
	bl := append([]BulbBinding(nil), b.Bulbs...)
	b.bulbsPtr.Store(&bl)
}

func (b *Station) currentBulbs() []BulbBinding {
	if p := b.bulbsPtr.Load(); p != nil {
		return *p
	}
	return b.Bulbs
}

// Connected reports whether a live base is currently bound.
func (b *Station) Connected() bool { return b.connected.Load() }

// Stats returns a snapshot of this broadcaster's health.
func (b *Station) Stats() Stats {
	b.stMu.Lock()
	defer b.stMu.Unlock()
	return b.st
}

func (b *Station) triggerReconnect() {
	select {
	case b.reconnect <- struct{}{}:
	default:
	}
}

func (b *Station) applyConfig(d *radio.Device) {
	b.cfgMu.Lock()
	ch, rate, bw, tx := b.Channel, b.Rate, b.Bandwidth, b.TxPower
	b.cfgMu.Unlock()
	_ = d.Stop() // clean baseline: reset the base's latency stats + queue
	_ = d.SetChannel(ch)
	_ = d.SetRate(rate)
	if bw != 0 {
		_ = d.SetBandwidth(bw)
	}
	if tx != 0 {
		_ = d.SetTxPower(tx)
	}
}

// ---- runtime radio controls -------------------------------------------------

func (b *Station) SetChannel(ch uint8) error {
	b.cfgMu.Lock()
	b.Channel = ch
	b.cfgMu.Unlock()
	if d := b.dev.Load(); d != nil {
		return d.SetChannel(ch)
	}
	return ErrNotConnected
}

func (b *Station) SetRate(r radio.Rate) error {
	b.cfgMu.Lock()
	b.Rate = r
	b.cfgMu.Unlock()
	if d := b.dev.Load(); d != nil {
		return d.SetRate(r)
	}
	return ErrNotConnected
}

func (b *Station) SetBandwidth(bw uint8) error {
	b.cfgMu.Lock()
	b.Bandwidth = bw
	b.cfgMu.Unlock()
	if d := b.dev.Load(); d != nil {
		return d.SetBandwidth(bw)
	}
	return ErrNotConnected
}

func (b *Station) SetTxPower(quarterDBm uint8) error {
	b.cfgMu.Lock()
	b.TxPower = quarterDBm
	b.cfgMu.Unlock()
	if d := b.dev.Load(); d != nil {
		return d.SetTxPower(quarterDBm)
	}
	return ErrNotConnected
}

// Provision writes a new memorized identity to the currently-bound base. After
// this the base answers to the new name; update Name to keep tracking it.
func (b *Station) Provision(name string) error {
	d := b.dev.Load()
	if d == nil {
		return ErrNotConnected
	}
	return d.SetIdentity(name)
}

// ---- connection manager: find the base by identity, (re)open, apply config ---
func (b *Station) connManager(ctx context.Context, globs []string) {
	backoff := 200 * time.Millisecond
	for {
		if b.dev.Load() == nil {
			d := b.tryConnect(globs)
			if d == nil {
				select {
				case <-ctx.Done():
					return
				case <-time.After(backoff):
				}
				if backoff < 3*time.Second {
					backoff *= 2
				}
				continue
			}
			backoff = 200 * time.Millisecond
			b.dev.Store(d)
			b.connected.Store(true)
			b.setStat(func(s *Stats) { s.Connected = true })
		}
		select {
		case <-ctx.Done():
			if d := b.dev.Swap(nil); d != nil {
				d.Close()
			}
			return
		case <-b.reconnect:
			b.connected.Store(false)
			b.setStat(func(s *Stats) { s.Connected = false })
			if d := b.dev.Swap(nil); d != nil {
				// Closing an unplugged port can still block (see
				// radio.Device.Close); it mustn't hold up finding the base again.
				go d.Close()
			}
		}
	}
}

// tryConnect scans candidate ports, opens each ONCE, and keeps the one whose
// memorized identity matches b.Name (avoids the open-close-reopen churn that can
// re-enumerate a native-USB port).
func (b *Station) tryConnect(globs []string) *radio.Device {
	if len(globs) == 0 {
		globs = []string{"/dev/cu.usbmodem*"}
	}
	seen := map[string]bool{}
	for _, g := range globs {
		ports, _ := filepath.Glob(g)
		for _, p := range ports {
			if seen[p] {
				continue
			}
			seen[p] = true
			conn, err := radio.OpenSerial(p)
			if err != nil {
				continue
			}
			d := radio.NewDevice(conn)
			time.Sleep(300 * time.Millisecond) // settle after any open-reset
			info, err := d.Ping()
			if err == nil && info.Name == b.Name {
				d.OnError = func(error) { b.triggerReconnect() }
				b.applyConfig(d)
				b.setStat(func(s *Stats) { s.Port = p })
				return d
			}
			d.Close()
		}
	}
	return nil
}

func (b *Station) setStat(f func(*Stats)) {
	b.stMu.Lock()
	f(&b.st)
	b.stMu.Unlock()
}

// ---- pacing worker: fixed-cadence metronome, phase-locked to the pump -------
//
// Each wake (a state change via SetLights, or the idle HoldRefresh) opens a
// burst window; the window's packets go out at evenly spaced slots measured
// from the wake. The schedule never rolls across wakes — the next wake
// re-anchors from wall time — so packet phase tracks the scene pump and can
// neither drift into bunches nor hit a rolling catch-up reset. Overload
// coalesces in the mailbox (latest-wins), not in the base's tx queue.
//
// Status sampling lives in statPoller (a separate goroutine) so the USB
// request/response round trip never stalls the send stream.
func (b *Station) worker(ctx context.Context, o *Broadcaster) {
	pc := b.Pacing
	interval := time.Duration(float64(time.Second) / pc.PPS)
	if interval < time.Microsecond {
		interval = time.Microsecond // absurdly high target rate: send back-to-back
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-b.notify:
		case <-time.After(pc.HoldRefresh):
		}
		drainCh(b.notify)

		d := b.dev.Load()
		if d == nil {
			continue // disconnected: state stays in the table, resent on reconnect
		}
		entries := o.snapshot(b.currentBulbs())
		var frames [][]byte
		for i := 0; i < len(entries); i += radio.MaxEntriesPerPacket {
			j := min(i+radio.MaxEntriesPerPacket, len(entries))
			frames = append(frames, radio.BuildLemtoneUpdate(entries[i:j]))
		}
		if len(b.Relays) > 0 {
			// One 33-byte frame carries every relay's state. Relays fall back to
			// their default after ~15 s of silence, so it rides every wake
			// (including HoldRefresh wakes) like the bulb frames.
			frames = append(frames, radio.BuildRelaysUpdate(o.snapshotRelays(b.Relays)))
		}

		burstStart := time.Now()
		k := 0
		for i, f := range frames {
			if err := d.Send(f, 1); err != nil {
				b.triggerReconnect()
				break
			}
			k++
			if i == len(frames)-1 {
				break // last slot of the window: let the next wake re-anchor
			}
			slot := burstStart.Add(time.Duration(k) * interval)
			if wait := time.Until(slot); wait > 0 {
				select {
				case <-time.After(wait):
				case <-ctx.Done():
					return
				}
			} else if wait < -interval { // this wake arrived late: re-anchor, don't bunch
				burstStart = time.Now()
			}
		}
	}
}

// statPoller samples the base's status on its own cadence so the control
// round trip is off the send path. Drain is derived from the firmware's
// TxTotal counter; PPS is reported as the fixed target rate.
func (b *Station) statPoller(ctx context.Context) {
	ticker := time.NewTicker(statPollEvery)
	defer ticker.Stop()
	var prevTx uint32
	var haveBaseline bool
	prevTime := time.Now()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		d := b.dev.Load()
		if d == nil {
			haveBaseline = false
			continue
		}
		st, err := d.Status()
		if err != nil {
			b.triggerReconnect()
			haveBaseline = false
			continue
		}
		now := time.Now()
		dt := now.Sub(prevTime).Seconds()
		drainRate := 0.0
		if haveBaseline && dt > 0 {
			drainRate = float64(st.TxTotal-prevTx) / dt
		}
		prevTx, prevTime, haveBaseline = st.TxTotal, now, true
		b.setStat(func(s *Stats) {
			s.PPS, s.Drain = b.Pacing.PPS, drainRate
			s.Channel, s.Rate = st.Channel, radio.Rate(st.Rate)
			s.QDepth, s.TxTotal, s.Dropped = st.QDepth, st.TxTotal, st.Dropped
			s.TxErr, s.TxFail = st.TxErr, st.TxFail
			s.LatAvgUS, s.LatMaxUS = st.LatAvg, st.LatMax
			s.ArrMinUS, s.ArrMaxUS, s.ArrAvgUS = st.ArrMin, st.ArrMax, st.ArrAvg
			s.TxDoneMinUS, s.TxDoneAvgUS, s.TxDoneMaxUS = st.TxDoneMin, st.TxDoneAvg, st.TxDoneMax
			s.WaitMaxUS = st.WaitMax
			s.TxPauses = append([]uint32(nil), st.RecentPauses...)
		})
	}
}

func drainCh(ch chan struct{}) {
	for {
		select {
		case <-ch:
		default:
			return
		}
	}
}

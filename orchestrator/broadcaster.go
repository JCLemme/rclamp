package orchestrator

import (
	"context"
	"errors"
	"math"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"stelle/internal/radio"
)

var (
	ErrNotConnected       = errors.New("broadcaster not connected")
	ErrUnknownLight       = errors.New("unknown light")
	ErrUnknownBroadcaster = errors.New("unknown broadcaster")
)

// PacingConfig tunes the shallow-queue regulator. Zero values take defaults.
type PacingConfig struct {
	TargetQD     int           // keep the base's tx queue this shallow (default 1)
	PPSMin       float64       // floor for the pacing rate (default 60)
	PPSMax       float64       // ceiling for the pacing rate (default 1200)
	HoldRefresh  time.Duration // when idle, re-broadcast this often (default 300ms)
	ControlEvery time.Duration // how often to sample qd/drain and re-pace (default 50ms)
}

func (p PacingConfig) withDefaults() PacingConfig {
	if p.TargetQD == 0 {
		p.TargetQD = 1
	}
	if p.PPSMin == 0 {
		p.PPSMin = 60
	}
	if p.PPSMax == 0 {
		p.PPSMax = 1200
	}
	if p.HoldRefresh == 0 {
		p.HoldRefresh = 300 * time.Millisecond
	}
	if p.ControlEvery == 0 {
		p.ControlEvery = 50 * time.Millisecond
	}
	return p
}

// BulbBinding maps a logical light to its on-air bulb id.
type BulbBinding struct {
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
	PPS       float64
	Drain     float64 // measured on-air packets/sec
	QDepth    uint16
	TxTotal   uint32
	Dropped   uint32
	TxErr     uint32
	TxFail    uint32
	LatAvgUS  uint32
	LatMaxUS  uint32
}

// Broadcaster is one logical radio: it binds to a base station by its memorized
// identity (Name), reconnects on its own, applies its radio config on connect,
// and runs the shallow-queue pacer for the lights it serves.
//
// Construct with the exported fields; change radio config at runtime via the
// Set* methods (which update the field and re-apply to the live device).
type Broadcaster struct {
	Name   string // memorized identity to bind to
	Bulbs  []BulbBinding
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

func (b *Broadcaster) init() {
	b.reconnect = make(chan struct{}, 1)
	b.notify = make(chan struct{}, 1)
	b.Pacing = b.Pacing.withDefaults()
	b.st.Name = b.Name
	bl := append([]BulbBinding(nil), b.Bulbs...)
	b.bulbsPtr.Store(&bl)
}

func (b *Broadcaster) currentBulbs() []BulbBinding {
	if p := b.bulbsPtr.Load(); p != nil {
		return *p
	}
	return b.Bulbs
}

// Connected reports whether a live base is currently bound.
func (b *Broadcaster) Connected() bool { return b.connected.Load() }

// Stats returns a snapshot of this broadcaster's health.
func (b *Broadcaster) Stats() Stats {
	b.stMu.Lock()
	defer b.stMu.Unlock()
	return b.st
}

func (b *Broadcaster) triggerReconnect() {
	select {
	case b.reconnect <- struct{}{}:
	default:
	}
}

func (b *Broadcaster) applyConfig(d *radio.Device) {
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

func (b *Broadcaster) SetChannel(ch uint8) error {
	b.cfgMu.Lock()
	b.Channel = ch
	b.cfgMu.Unlock()
	if d := b.dev.Load(); d != nil {
		return d.SetChannel(ch)
	}
	return ErrNotConnected
}

func (b *Broadcaster) SetRate(r radio.Rate) error {
	b.cfgMu.Lock()
	b.Rate = r
	b.cfgMu.Unlock()
	if d := b.dev.Load(); d != nil {
		return d.SetRate(r)
	}
	return ErrNotConnected
}

func (b *Broadcaster) SetBandwidth(bw uint8) error {
	b.cfgMu.Lock()
	b.Bandwidth = bw
	b.cfgMu.Unlock()
	if d := b.dev.Load(); d != nil {
		return d.SetBandwidth(bw)
	}
	return ErrNotConnected
}

func (b *Broadcaster) SetTxPower(quarterDBm uint8) error {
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
func (b *Broadcaster) Provision(name string) error {
	d := b.dev.Load()
	if d == nil {
		return ErrNotConnected
	}
	return d.SetIdentity(name)
}

// ---- connection manager: find the base by identity, (re)open, apply config ---
func (b *Broadcaster) connManager(ctx context.Context, globs []string) {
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
				d.Close()
			}
		}
	}
}

// tryConnect scans candidate ports, opens each ONCE, and keeps the one whose
// memorized identity matches b.Name (avoids the open-close-reopen churn that can
// re-enumerate a native-USB port).
func (b *Broadcaster) tryConnect(globs []string) *radio.Device {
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

func (b *Broadcaster) setStat(f func(*Stats)) {
	b.stMu.Lock()
	f(&b.st)
	b.stMu.Unlock()
}

// ---- pacing worker: shallow-queue regulator, reconnect-aware ----------------
func (b *Broadcaster) worker(ctx context.Context, o *Orchestrator) {
	pc := b.Pacing
	pps := 300.0
	var prevTx uint32
	var haveBaseline bool
	prevTime := time.Now()
	nextControl := time.Now().Add(pc.ControlEvery)
	nextSend := time.Now()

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

		for i := 0; i < len(entries); i += radio.MaxEntriesPerPacket {
			j := min(i+radio.MaxEntriesPerPacket, len(entries))
			if err := d.Send(radio.BuildLightUpdateV2(entries[i:j]), 1); err != nil {
				b.triggerReconnect()
				break
			}
			nextSend = nextSend.Add(time.Duration(float64(time.Second) / pps))
			if wait := time.Until(nextSend); wait > 0 {
				select {
				case <-time.After(wait):
				case <-ctx.Done():
					return
				}
			} else if wait < -50*time.Millisecond {
				nextSend = time.Now()
			}
		}

		now := time.Now()
		if now.After(nextControl) {
			nextControl = now.Add(pc.ControlEvery)
			st, err := d.Status()
			if err != nil {
				b.triggerReconnect()
				continue
			}
			dt := now.Sub(prevTime).Seconds()
			drainRate := 0.0
			if haveBaseline && dt > 0 {
				drainRate = float64(st.TxTotal-prevTx) / dt
			}
			prevTx, prevTime, haveBaseline = st.TxTotal, now, true

			switch {
			case int(st.QDepth) > pc.TargetQD+1:
				pps = math.Max(pc.PPSMin, drainRate*0.85)
			case int(st.QDepth) <= pc.TargetQD:
				pps = math.Min(pc.PPSMax, math.Max(pps, drainRate)+50)
			default:
				if drainRate > 0 {
					pps = math.Max(pc.PPSMin, drainRate)
				}
			}
			b.setStat(func(s *Stats) {
				s.PPS, s.Drain = pps, drainRate
				s.Channel, s.Rate = st.Channel, radio.Rate(st.Rate)
				s.QDepth, s.TxTotal, s.Dropped = st.QDepth, st.TxTotal, st.Dropped
				s.TxErr, s.TxFail = st.TxErr, st.TxFail
				s.LatAvgUS, s.LatMaxUS = st.LatAvg, st.LatMax
			})
		}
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

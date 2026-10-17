package radio

import (
	"encoding/binary"
	"fmt"
	"math"
)

// Command / event codes — mirror firmware main/protocol_cmd.h.
const (
	cmdPing         = 0x01
	cmdSetChannel   = 0x02
	cmdSetRate      = 0x03
	cmdSetBW        = 0x04
	cmdSetTxPower   = 0x05
	cmdSend         = 0x06
	cmdSetKeepalive = 0x07
	cmdGetStatus    = 0x08
	cmdStop         = 0x09
	cmdSetIdentity  = 0x0A
	cmdScan         = 0x0B

	evtPong   = 0x81
	evtAck    = 0x82
	evtErr    = 0x83
	evtStatus = 0x84
	evtLog    = 0x85
	evtScan   = 0x86
)

// Rate is a wifi_phy_rate_t code. For high frame rates use the high-ceiling OFDM
// rates (6M ≈ 1133 pps ceiling); 11M is cleaner but only ≈734 pps.
type Rate uint8

const (
	Rate1M  Rate = 0x00
	Rate2M  Rate = 0x01
	Rate5M5 Rate = 0x02
	Rate11M Rate = 0x03
	Rate24M Rate = 0x09
	Rate12M Rate = 0x0A
	Rate6M  Rate = 0x0B
	Rate54M Rate = 0x0C
)

// Vendor-IE packet tags — the byte after the OUI, selecting the payload format.
const (
	tagLightUpdate        = 0x01 // legacy; new bulb firmware ignores it
	tagPreciseLightUpdate = 0x02
	tagLightUpdateV2      = 0x03
	tagBulbCommand        = 0x04
	tagLemtoneUpdate      = 0x07 // device-independent colour; each bulb solves its own PWM
	tagRelaysUpdate       = 0x40 // relay devices: desired relay state, bitfield over all ids
)

// BulbCommand cmd codes.
const (
	bulbCmdEnterDFU  = 0x00
	bulbCmdSetConfig = 0x01
	bulbCmdReboot    = 0x02
)

// MaxEntriesPerPacket is the bulb/beacon limit — the orchestrator chunks to this.
const MaxEntriesPerPacket = 11

type Color struct{ R, G, B, WW, CW uint8 }

type Entry struct {
	ID    uint8 // bulb_id on the wire
	Color Color
}

// BuildLightUpdate builds the legacy 0x01 LightUpdatePacket: tag, control_flags,
// control_data, entry_count, entries.
//
// Deprecated: bulbs on current firmware ignore tag 0x01. Use BuildLightUpdateV2
// for colours and BuildEnterDFU for DFU; this remains only to trigger DFU on
// bulbs still running older firmware.
func BuildLightUpdate(entries []Entry, controlFlags, controlData uint8) []byte {
	b := make([]byte, 0, 4+len(entries)*6)
	b = append(b, tagLightUpdate, controlFlags, controlData, byte(len(entries)))
	for _, e := range entries {
		b = append(b, e.ID, e.Color.R, e.Color.G, e.Color.B, e.Color.WW, e.Color.CW)
	}
	return b
}

// BuildLightUpdateV2 builds the 0x03 LightUpdateV2 (the vendor-IE payload the
// base wraps in a beacon): tag, entry_count, entries. Like the legacy packet
// but with no control/DFU fields — those moved to BulbCommand.
func BuildLightUpdateV2(entries []Entry) []byte {
	b := make([]byte, 0, 2+len(entries)*6)
	b = append(b, tagLightUpdateV2, byte(len(entries)))
	for _, e := range entries {
		b = append(b, e.ID, e.Color.R, e.Color.G, e.Color.B, e.Color.WW, e.Color.CW)
	}
	return b
}

// PreciseColor is the float32 counterpart of Color, for PreciseLightUpdate.
type PreciseColor struct{ R, G, B, WW, CW float32 }

// BuildPreciseLightUpdate builds the 0x02 PreciseLightUpdate: one bulb, one
// little-endian float32 per channel.
func BuildPreciseLightUpdate(id uint8, c PreciseColor) []byte {
	b := make([]byte, 0, 2+5*4)
	b = append(b, tagPreciseLightUpdate, id)
	for _, f := range [5]float32{c.R, c.G, c.B, c.WW, c.CW} {
		b = binary.LittleEndian.AppendUint32(b, math.Float32bits(f))
	}
	return b
}

// BuildBulbCommand builds the 0x04 BulbCommandPacket addressed to bulb ids
// start..start+bounds (bounds 0 = just start). Bulbs process a command only if
// its seq is strictly greater than the highest they've seen since power-on, so
// re-sending the same packet (e.g. Send with repeat > 1) is safe — it applies
// once — but each new command needs a higher seq.
func BuildBulbCommand(seq uint32, start, bounds, cmd uint8, data []byte) []byte {
	b := make([]byte, 0, 8+len(data))
	b = append(b, tagBulbCommand)
	b = binary.LittleEndian.AppendUint32(b, seq)
	b = append(b, start, bounds, cmd)
	return append(b, data...)
}

// BuildEnterDFU builds a BulbCommand telling the addressed bulbs to enter DFU
// mode (cmd 0x00, no payload).
func BuildEnterDFU(seq uint32, start, bounds uint8) []byte {
	return BuildBulbCommand(seq, start, bounds, bulbCmdEnterDFU, nil)
}

// BuildSetConfig builds a BulbCommand setting a config key (cmd 0x01):
// key (u16 LE), length (u8), value. The value must fit the length byte; the
// whole payload must also fit the base's MaxIEPayload (see Info).
func BuildSetConfig(seq uint32, start, bounds uint8, key uint16, value []byte) ([]byte, error) {
	if len(value) > 255 {
		return nil, fmt.Errorf("config value too long: %d bytes (max 255)", len(value))
	}
	data := make([]byte, 0, 3+len(value))
	data = binary.LittleEndian.AppendUint16(data, key)
	data = append(data, byte(len(value)))
	data = append(data, value...)
	return BuildBulbCommand(seq, start, bounds, bulbCmdSetConfig, data), nil
}

// BuildRelaysUpdate builds the 0x40 RelaysUpdate for relay devices: tag, then a
// 32-byte bitfield over the whole (shared bulb/relay) id space. Bit N — byte
// N/8, bit N%8, LSB-first — is the desired relay state of device id N; ids not
// in `on` are off. It is pure state with no seq: relays fall back to their
// default after ~15 s without one, so it must be rebroadcast continuously.
func BuildRelaysUpdate(on []uint8) []byte {
	b := make([]byte, 33)
	b[0] = tagRelaysUpdate
	for _, id := range on {
		b[1+id/8] |= 1 << (id % 8)
	}
	return b
}

// Lemtone is a device-independent light value (rc-bulb-firmware lemtone/):
// colour as OKLab a and b at L = 1, luminous flux in lumens (0 or less is
// off), and fidelity, 0 (unsaturated colours from RGB) to 1 (from the
// whites). The bulb solves it into its own PWM.
type Lemtone struct{ A, B, Lm, F float32 }

// LemtoneEntry addresses one bulb in a 0x07 table.
type LemtoneEntry struct {
	ID    uint8
	Value Lemtone
}

// The 0x07 value word (rc-bulb-firmware main/protocol.h): 11-bit a and b in
// steps of 0.0008 around an offset, 12-bit log2 lumens at 160 codes per
// doubling with code 2048 = 1 lm and 0 = off, and 6-bit fidelity.
const (
	ltABStep        = 0.0008
	ltAOffset       = 1046
	ltBOffset       = 1424
	ltABMax         = 2047
	ltLumZero       = 2048
	ltLumPerOctave  = 160
	ltLumMax        = 4095
	ltFMax          = 63
	ltBShift        = 11
	ltLumShift      = 22
	ltFShift        = 34
	lemtoneWordSize = 5
)

// LemtoneWord encodes a value into the 40-bit word a 0x07 entry carries, as
// the firmware's lt_word does (rc-bulb-firmware main/selftest.c). Values the
// word can't hold are brought into range first: a colour outside the a/b box
// moves straight toward white (a = b = 0) until it fits, which keeps its hue
// (clamping a and b separately wouldn't: the box is lopsided); lumens and
// fidelity clamp. Non-finite values never reach here from shaders, but are
// handled anyway: NaN colour is white, NaN lumens is off, NaN fidelity is 1.
func LemtoneWord(v Lemtone) uint64 {
	a, b := fitAB(finiteOr(v.A, 0), finiteOr(v.B, 0))
	ca := clampCode(math.Round(a/ltABStep)+ltAOffset, 0, ltABMax)
	cb := clampCode(math.Round(b/ltABStep)+ltBOffset, 0, ltABMax)
	var cl int
	if lm := float64(v.Lm); lm > 0 { // NaN compares false: off
		cl = clampCode(math.Round(math.Log2(lm)*ltLumPerOctave)+ltLumZero, 1, ltLumMax)
	}
	f := float64(v.F)
	if math.IsNaN(f) {
		f = 1
	}
	cf := clampCode(math.Round(f*ltFMax), 0, ltFMax)
	return uint64(ca) | uint64(cb)<<ltBShift | uint64(cl)<<ltLumShift | uint64(cf)<<ltFShift
}

// The a/b range the word can hold.
const (
	ltAMin = -ltAOffset * ltABStep
	ltAMax = (ltABMax - ltAOffset) * ltABStep
	ltBMin = -ltBOffset * ltABStep
	ltBMax = (ltABMax - ltBOffset) * ltABStep
)

// fitAB scales (a, b) toward (0, 0) just far enough to land inside the
// encodable box.
func fitAB(a, b float64) (float64, float64) {
	t := 1.0
	for _, lim := range []struct{ v, lo, hi float64 }{{a, ltAMin, ltAMax}, {b, ltBMin, ltBMax}} {
		if lim.v > lim.hi {
			t = min(t, lim.hi/lim.v)
		} else if lim.v < lim.lo {
			t = min(t, lim.lo/lim.v)
		}
	}
	return a * t, b * t
}

func finiteOr(v float32, def float64) float64 {
	f := float64(v)
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return def
	}
	return f
}

func clampCode(c float64, lo, hi int) int {
	switch {
	case c < float64(lo):
		return lo
	case c > float64(hi):
		return hi
	}
	return int(c)
}

// BuildLemtoneUpdate builds the 0x07 LemtoneUpdate: tag, entry_count, then per
// entry the bulb id and its 40-bit value word, little-endian. Up to
// MaxEntriesPerPacket entries (2 + 11 * 6 = 68 bytes, inside the bulbs'
// 70-byte limit); the first entry with a bulb's id wins.
func BuildLemtoneUpdate(entries []LemtoneEntry) []byte {
	b := make([]byte, 0, 2+len(entries)*(1+lemtoneWordSize))
	b = append(b, tagLemtoneUpdate, byte(len(entries)))
	for _, e := range entries {
		w := LemtoneWord(e.Value)
		b = append(b, e.ID)
		for i := range lemtoneWordSize {
			b = append(b, byte(w>>(8*i)))
		}
	}
	return b
}

// BuildReboot builds a BulbCommand telling the addressed bulbs to reboot
// (cmd 0x02, no payload).
func BuildReboot(seq uint32, start, bounds uint8) []byte {
	return BuildBulbCommand(seq, start, bounds, bulbCmdReboot, nil)
}

type Info struct {
	FW           uint16
	Proto        uint8
	MaxIEPayload uint8
	Name         string // memorized identity (empty if never provisioned)
}

type Status struct {
	Channel, Rate                   uint8
	QDepth                          uint16
	TxTotal, TxErr, TxFail, Dropped uint32
	LatLast, LatMin, LatMax, LatAvg uint32 // firmware-internal submit→tx latency, µs
	// Instrumentation (payload >= 76 bytes): µs gap stats measured in the
	// firmware pump. Arr* = inter-frame arrival gaps at the pump; TxDone* =
	// on-air tx-done gaps; Wait* = in-flight window spin. Zero when a base
	// runs pre-instrumentation firmware.
	ArrLast, ArrMin, ArrMax, ArrAvg             uint32
	TxDoneLast, TxDoneMin, TxDoneMax, TxDoneAvg uint32
	WaitLast, WaitMax                           uint32
	// RecentPauses: the last few significant tx-done gaps (>= 5 ms, µs),
	// oldest first — real gaps in on-air cadence. Nil on old firmware / none.
	RecentPauses []uint32
}

func parseStatus(p []byte) Status {
	var s Status
	if len(p) < 20 {
		return s
	}
	s.Channel = p[0]
	s.Rate = p[1]
	s.QDepth = binary.LittleEndian.Uint16(p[2:])
	s.TxTotal = binary.LittleEndian.Uint32(p[4:])
	s.TxErr = binary.LittleEndian.Uint32(p[8:])
	s.TxFail = binary.LittleEndian.Uint32(p[12:])
	s.Dropped = binary.LittleEndian.Uint32(p[16:])
	if len(p) >= 36 {
		s.LatLast = binary.LittleEndian.Uint32(p[20:])
		s.LatMin = binary.LittleEndian.Uint32(p[24:])
		s.LatMax = binary.LittleEndian.Uint32(p[28:])
		s.LatAvg = binary.LittleEndian.Uint32(p[32:])
	}
	if len(p) >= 76 {
		s.ArrLast = binary.LittleEndian.Uint32(p[36:])
		s.ArrMin = binary.LittleEndian.Uint32(p[40:])
		s.ArrMax = binary.LittleEndian.Uint32(p[44:])
		s.ArrAvg = binary.LittleEndian.Uint32(p[48:])
		s.TxDoneLast = binary.LittleEndian.Uint32(p[52:])
		s.TxDoneMin = binary.LittleEndian.Uint32(p[56:])
		s.TxDoneMax = binary.LittleEndian.Uint32(p[60:])
		s.TxDoneAvg = binary.LittleEndian.Uint32(p[64:])
		s.WaitLast = binary.LittleEndian.Uint32(p[68:])
		s.WaitMax = binary.LittleEndian.Uint32(p[72:])
	}
	if len(p) >= 77 {
		n := int(p[76])
		if n > 16 {
			n = 16
		}
		r := make([]uint32, 0, n)
		for i := range n {
			if len(p) < 77+4*(i+1) {
				break
			}
			r = append(r, binary.LittleEndian.Uint32(p[77+4*i:]))
		}
		if len(r) > 0 {
			s.RecentPauses = r
		}
	}
	return s
}

// ChannelScan is one EVT_SCAN survey line: per-channel sniffer tallies from a
// CMD_SCAN run. Wire layout (19 bytes, LE except the u8s):
//
//	[ch u8][settable u8][frames u32][bytes u32][airtime_us u32]
//	[rssi_avg i16][rssi_max i16][ap_count u8]
//
// RSSIAvg/RSSIMax are 0 when the channel saw no frames. APCount is the number
// of distinct BSSIDs beaconing on the channel (capped at 32 by firmware).
type ChannelScan struct {
	Channel   uint8
	Settable  bool
	Frames    uint32
	Bytes     uint32
	AirtimeUS uint32
	RSSIAvg   int16
	RSSIMax   int16
	APCount   uint8
}

func parseScan(p []byte) ChannelScan {
	var s ChannelScan
	if len(p) < 1 {
		return s
	}
	s.Channel = p[0]
	if len(p) < 2 {
		return s
	}
	s.Settable = p[1] != 0
	if len(p) < 14 {
		return s
	}
	s.Frames = binary.LittleEndian.Uint32(p[2:])
	s.Bytes = binary.LittleEndian.Uint32(p[6:])
	s.AirtimeUS = binary.LittleEndian.Uint32(p[10:])
	if len(p) < 18 {
		return s
	}
	s.RSSIAvg = int16(binary.LittleEndian.Uint16(p[14:]))
	s.RSSIMax = int16(binary.LittleEndian.Uint16(p[16:]))
	if len(p) < 19 {
		return s
	}
	s.APCount = p[18]
	return s
}

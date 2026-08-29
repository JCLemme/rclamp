package radio

import (
	"encoding/binary"
	"testing"
)

// TestParseStatusInstrumentation pins the appended status fields at fixed
// payload offsets [36..75]: arrival-gap stats, tx-done-gap stats, in-flight
// wait. Backward compatible: a <76-byte payload leaves them zero.
func TestParseStatusInstrumentation(t *testing.T) {
	p := make([]byte, 80)
	p[0] = 11                                     // channel
	p[1] = 0x0B                                   // rate 6M
	binary.LittleEndian.PutUint16(p[2:], 3)       // qdepth
	binary.LittleEndian.PutUint32(p[4:], 100_000) // tx_total
	binary.LittleEndian.PutUint32(p[8:], 1)       // tx_err
	binary.LittleEndian.PutUint32(p[12:], 2)      // tx_fail
	binary.LittleEndian.PutUint32(p[16:], 4)      // dropped
	binary.LittleEndian.PutUint32(p[20:], 10)     // lat_last
	binary.LittleEndian.PutUint32(p[24:], 5)      // lat_min
	binary.LittleEndian.PutUint32(p[28:], 5000)   // lat_max
	binary.LittleEndian.PutUint32(p[32:], 12)     // lat_avg
	// instrumentation
	binary.LittleEndian.PutUint32(p[36:], 2000)  // arr_last
	binary.LittleEndian.PutUint32(p[40:], 25)    // arr_min
	binary.LittleEndian.PutUint32(p[44:], 46000) // arr_max
	binary.LittleEndian.PutUint32(p[48:], 1990)  // arr_avg
	binary.LittleEndian.PutUint32(p[52:], 2100)  // txd_last
	binary.LittleEndian.PutUint32(p[56:], 1800)  // txd_min
	binary.LittleEndian.PutUint32(p[60:], 9000)  // txd_max
	binary.LittleEndian.PutUint32(p[64:], 2005)  // txd_avg
	binary.LittleEndian.PutUint32(p[68:], 0)     // wait_last
	binary.LittleEndian.PutUint32(p[72:], 4700)  // wait_max

	s := parseStatus(p)
	if s.Channel != 11 || s.Rate != 0x0B || s.QDepth != 3 || s.TxTotal != 100_000 {
		t.Fatalf("base fields: %+v", s)
	}
	if s.LatMax != 5000 || s.LatAvg != 12 {
		t.Fatalf("lat fields: %+v", s)
	}
	want := Status{
		Channel: 11, Rate: 0x0B, QDepth: 3, TxTotal: 100_000, TxErr: 1, TxFail: 2, Dropped: 4,
		LatLast: 10, LatMin: 5, LatMax: 5000, LatAvg: 12,
		ArrLast: 2000, ArrMin: 25, ArrMax: 46000, ArrAvg: 1990,
		TxDoneLast: 2100, TxDoneMin: 1800, TxDoneMax: 9000, TxDoneAvg: 2005,
		WaitLast: 0, WaitMax: 4700,
	}
	if s != want {
		t.Fatalf("parseStatus = %+v, want %+v", s, want)
	}

	// 36-byte (pre-instrumentation) payload degrades gracefully.
	short := p[:36]
	s2 := parseStatus(short)
	if s2.LatAvg != 12 || s2.ArrMax != 0 || s2.TxDoneMax != 0 || s2.WaitMax != 0 {
		t.Fatalf("short payload should zero instrument fields: %+v", s2)
	}
	if s2.TxTotal != 100_000 {
		t.Fatalf("short payload lost base fields: %+v", s2)
	}
}

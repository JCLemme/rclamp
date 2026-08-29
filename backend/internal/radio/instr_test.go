package radio

import (
	"encoding/binary"
	"testing"
)

// TestParseStatusInstrumentation pins the appended status fields at fixed
// payload offsets [36..75]: arrival-gap stats, tx-done-gap stats, in-flight
// wait. Backward compatible: a <76-byte payload leaves them zero.
func TestParseStatusInstrumentation(t *testing.T) {
	p := make([]byte, 160)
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
	p[76] = 3                                    // pause ring count
	binary.LittleEndian.PutUint32(p[77:], 5200)  // pauses: 5.2ms, 60ms, 8ms
	binary.LittleEndian.PutUint32(p[81:], 60000)
	binary.LittleEndian.PutUint32(p[85:], 8000)

	s := parseStatus(p)
	if s.Channel != 11 || s.Rate != 0x0B || s.QDepth != 3 || s.TxTotal != 100_000 {
		t.Fatalf("base fields: %+v", s)
	}
	if s.LatMax != 5000 || s.LatAvg != 12 {
		t.Fatalf("lat fields: %+v", s)
	}
	// Status has a slice field; compare the scalar groups explicitly.
	if s.Channel != 11 || s.Rate != 0x0B || s.QDepth != 3 || s.TxTotal != 100_000 ||
		s.TxErr != 1 || s.TxFail != 2 || s.Dropped != 4 {
		t.Fatalf("base fields: %+v", s)
	}
	if s.LatLast != 10 || s.LatMin != 5 || s.LatMax != 5000 || s.LatAvg != 12 {
		t.Fatalf("lat fields: %+v", s)
	}
	if s.ArrLast != 2000 || s.ArrMin != 25 || s.ArrMax != 46000 || s.ArrAvg != 1990 {
		t.Fatalf("arr fields: %+v", s)
	}
	if s.TxDoneLast != 2100 || s.TxDoneMin != 1800 || s.TxDoneMax != 9000 || s.TxDoneAvg != 2005 {
		t.Fatalf("txdone fields: %+v", s)
	}
	if s.WaitLast != 0 || s.WaitMax != 4700 {
		t.Fatalf("wait fields: %+v", s)
	}
	gotP := s.RecentPauses
	if len(gotP) != 3 || gotP[0] != 5200 || gotP[1] != 60000 || gotP[2] != 8000 {
		t.Fatalf("pauses = %v", gotP)
	}

	// 36-byte (pre-instrumentation) payload degrades gracefully.
	short := p[:36]
	s2 := parseStatus(short)
	if s2.LatAvg != 12 || s2.ArrMax != 0 || s2.TxDoneMax != 0 || s2.WaitMax != 0 || s2.RecentPauses != nil {
		t.Fatalf("short payload should zero instrument fields: %+v", s2)
	}
	if s2.TxTotal != 100_000 {
		t.Fatalf("short payload lost base fields: %+v", s2)
	}
	// Partial ring: count=3 but only 1 gap present; parse what's there.
	cut := p[:81]
	s3 := parseStatus(cut)
	if len(s3.RecentPauses) != 1 || s3.RecentPauses[0] != 5200 {
		t.Fatalf("partial ring: %+v", s3.RecentPauses)
	}
}

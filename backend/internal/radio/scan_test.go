package radio

import (
	"bytes"
	"encoding/binary"
	"net"
	"strings"
	"testing"
)

// TestParseScan pins the EVT_SCAN wire layout at fixed offsets (19 bytes):
//
//	[ch u8][settable u8][frames u32][bytes u32][airtime_us u32]
//	[rssi_avg i16][rssi_max i16][ap_count u8]
//
// and the lenient degradation of short payloads, mirroring instr_test.go.
func TestParseScan(t *testing.T) {
	p := make([]byte, 19) // [8][1][12][1234][70000][-45][-38][3]
	p[0] = 8
	p[1] = 1
	binary.LittleEndian.PutUint32(p[2:], 12)
	binary.LittleEndian.PutUint32(p[6:], 1234)
	binary.LittleEndian.PutUint32(p[10:], 70000)
	avg, max := int16(-45), int16(-38)
	binary.LittleEndian.PutUint16(p[14:], uint16(avg))
	binary.LittleEndian.PutUint16(p[16:], uint16(max))
	p[18] = 3

	s := parseScan(p)
	if s.Channel != 8 || !s.Settable || s.Frames != 12 || s.Bytes != 1234 ||
		s.AirtimeUS != 70000 || s.RSSIAvg != -45 || s.RSSIMax != -38 || s.APCount != 3 {
		t.Fatalf("full payload: %+v", s)
	}

	// 14-byte payload (no RSSI / AP fields) degrades to zeros.
	s2 := parseScan(p[:14])
	if s2.Channel != 8 || !s2.Settable || s2.Frames != 12 || s2.Bytes != 1234 || s2.AirtimeUS != 70000 {
		t.Fatalf("partial payload lost base fields: %+v", s2)
	}
	if s2.RSSIAvg != 0 || s2.RSSIMax != 0 || s2.APCount != 0 {
		t.Fatalf("partial payload should zero tail fields: %+v", s2)
	}

	// Bare channel byte and empty payload stay safe.
	if s3 := parseScan(p[:1]); s3.Channel != 8 || s3.Settable {
		t.Fatalf("one-byte payload: %+v", s3)
	}
	if s4 := parseScan(nil); s4 != (ChannelScan{}) {
		t.Fatalf("empty payload: %+v", s4)
	}

	// An unsettable channel reads as Settable=false.
	p[1] = 0
	if s5 := parseScan(p); s5.Settable {
		t.Fatalf("settable flag ignored: %+v", s5)
	}
}

// TestDeviceScan drives a real Device over an in-memory pipe and asserts the
// outgoing CMD_SCAN frame (with client-side argument clamping), then consumes
// the EVT_SCAN x N + EVT_ACK reply sequence.
func TestDeviceScan(t *testing.T) {
	client, dev := net.Pipe()
	defer client.Close()
	d := NewDevice(dev)
	defer d.Close()

	go func() {
		fr := newFrameReader(client)
		typ, pl, err := fr.next()
		if err != nil {
			return // closed by the test; not an error
		}
		if typ != cmdScan {
			t.Errorf("fake base: typ = 0x%02x, want cmdScan (0x0B)", typ)
			return
		}
		// Scan(0, 2, 10) must clamp to start=1, dwell=100 (end=2 untouched).
		want := []byte{1, 2, 100, 0}
		if !bytes.Equal(pl, want) {
			t.Errorf("fake base: payload = % x, want % x", pl, want)
		}
		// ch 1 unsettable, ch 2 settable with stats.
		ch1 := make([]byte, 19)
		ch1[0], ch1[1] = 1, 0
		ch2 := make([]byte, 19)
		ch2[0], ch2[1] = 2, 1
		binary.LittleEndian.PutUint32(ch2[2:], 5)
		binary.LittleEndian.PutUint32(ch2[6:], 640)
		binary.LittleEndian.PutUint32(ch2[10:], 9000)
		avg, max := int16(-62), int16(-55)
		binary.LittleEndian.PutUint16(ch2[14:], uint16(avg))
		binary.LittleEndian.PutUint16(ch2[16:], uint16(max))
		ch2[18] = 1
		for _, ev := range [][]byte{ch1, ch2} {
			if _, err := client.Write(encodeFrame(evtScan, ev)); err != nil {
				t.Errorf("fake base write: %v", err)
				return
			}
		}
		client.Write(encodeFrame(evtAck, []byte{cmdScan}))
	}()

	res, err := d.Scan(0, 2, 10) // clamped: 1..2 @ 100 ms
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if len(res) != 2 {
		t.Fatalf("Scan results = %d, want 2", len(res))
	}
	if res[0].Channel != 1 || res[0].Settable {
		t.Fatalf("ch1 = %+v, want unsettable ch 1", res[0])
	}
	if res[1].Channel != 2 || !res[1].Settable || res[1].Frames != 5 ||
		res[1].Bytes != 640 || res[1].AirtimeUS != 9000 || res[1].RSSIAvg != -62 ||
		res[1].RSSIMax != -55 || res[1].APCount != 1 {
		t.Fatalf("ch2 = %+v", res[1])
	}
}

// TestDeviceScanError verifies a firmware NAK (EVT_ERR) surfaces as an error
// instead of being mistaken for a scan result.
func TestDeviceScanError(t *testing.T) {
	client, dev := net.Pipe()
	defer client.Close()
	d := NewDevice(dev)
	defer d.Close()

	go func() {
		fr := newFrameReader(client)
		if _, _, err := fr.next(); err != nil {
			return
		}
		client.Write(encodeFrame(evtErr, []byte{0x03, cmdScan})) // ERR_BAD_ARG
	}()

	if _, err := d.Scan(1, 1, 200); err == nil {
		t.Fatal("Scan: expected device error, got nil")
	} else if !strings.Contains(err.Error(), "device error") {
		t.Fatalf("Scan: got %v, want a device error (bad-arg NAK)", err)
	}
}

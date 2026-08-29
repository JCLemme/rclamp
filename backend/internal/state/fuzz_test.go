package state

import (
	"bytes"
	"encoding/json"
	"testing"
)

// fuzzLayout is the layout the fuzzer runs against: two lights, 1-byte ids.
const fuzzLayoutJSON = `{"id_width":1,"light_types":[
  {"name":"br30","channels":{"red":8,"green":8,"blue":8,"cold":8,"warm":8}},
  {"name":"par30","channels":{"brightness":8}}],
 "lights":[
  {"id":1,"type":"br30"},
  {"id":33,"type":"par30"}]}`

func fuzzConfig(tb testing.TB) *Config {
	tb.Helper()
	var cfg Config
	if err := json.Unmarshal([]byte(fuzzLayoutJSON), &cfg); err != nil {
		tb.Fatal(err)
	}
	return &cfg
}

// FuzzUnpack drives the §7.3 wire decoder with arbitrary bytes. The decoder
// must never panic or hang, and any payload that decodes must re-encode to
// identical bytes (canonical round-trip) — guarding the header-count/byte
// desync class where Pack advertises one count but writes another.
func FuzzUnpack(f *testing.F) {
	cfg := fuzzConfig(f)
	layout := LayoutFromConfig(cfg)

	// Seeds: a valid packed state, a truncated header, a header/count
	// desync (more lights advertised than bytes present — clean#31's shape),
	// and a wrong revision magic.
	valid, _ := Pack(&State{
		InitialTime: 1710000000000,
		Lights: []LightState{
			{ID: 1, Channels: map[string]uint8{"red": 1, "green": 2, "blue": 3, "cold": 4, "warm": 5}},
			{ID: 33, Channels: map[string]uint8{"brightness": 9}},
		},
	}, layout)
	f.Add(valid)
	f.Add(valid[:12])                    // header only
	f.Add(valid[:13])                    // header + one truncated light id
	f.Add(append([]byte{171}, valid...)) // garbage prefix
	wrongRev := append([]byte(nil), valid...)
	wrongRev[11] = 99
	f.Add(wrongRev)
	f.Add(make([]byte, 0))
	f.Add(make([]byte, 12))

	f.Fuzz(func(t *testing.T, data []byte) {
		st, err := Unpack(data, layout)
		if err != nil {
			return // error is a valid outcome; the fuzzer wants no panic/hang
		}
		// Every successful decode must be canonical: re-pack and re-decode
		// yields identical bytes.
		packed, err := Pack(st, layout)
		if err != nil {
			t.Fatalf("Pack(Unpack(%d bytes)) failed: %v", len(data), err)
		}
		again, err := Unpack(packed, layout)
		if err != nil {
			t.Fatalf("re-Unpack failed after successful Pack: %v", err)
		}
		repacked, err := Pack(again, layout)
		if err != nil {
			t.Fatalf("re-Pack failed: %v", err)
		}
		if !bytes.Equal(packed, repacked) {
			t.Fatalf("non-canonical round-trip: %x != %x", packed, repacked)
		}
		// An Unpack with a different id width must not panic either.
		_, _ = Unpack(data, &Layout{IDWidth: 2, Lights: layout.Lights})
	})
}

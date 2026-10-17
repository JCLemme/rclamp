package broadcast

import (
	"errors"
	"testing"
)

func TestSetLightsAndSnapshot(t *testing.T) {
	st := &Station{Name: "a", Bulbs: []BulbBinding{{Light: "1", ID: 1}, {Light: "2", ID: 2}}}
	o := New([]*Station{st})

	o.SetLights(map[LightID]Lemtone{
		"1": {A: 0.07, B: 0.15, Lm: 800, F: 1},
		"2": {A: -0.1, B: 0.2, Lm: 30, F: 0},
	})
	entries := o.snapshot(st.currentBulbs())
	if len(entries) != 2 {
		t.Fatalf("entries = %d", len(entries))
	}
	if entries[0].ID != 1 || entries[0].Value != (Lemtone{A: 0.07, B: 0.15, Lm: 800, F: 1}) {
		t.Fatalf("entry[0] = %+v", entries[0])
	}
	if entries[1].Value != (Lemtone{A: -0.1, B: 0.2, Lm: 30, F: 0}) {
		t.Fatalf("entry[1] = %+v", entries[1])
	}
}

func TestSetRelaysAndSnapshot(t *testing.T) {
	st := &Station{Name: "a", Relays: []RelayBinding{{Light: "64", ID: 64}, {Light: "65", ID: 65}, {Light: "66", ID: 66}}}
	o := New([]*Station{st})
	o.SetRelays(map[LightID]bool{"64": true, "65": false, "66": true, "99": true}) // 99: unbound, ignored
	on := o.snapshotRelays(st.Relays)
	if len(on) != 2 || on[0] != 64 || on[1] != 66 {
		t.Fatalf("on = %v, want [64 66]", on)
	}
}

func TestRelayLightsAreCommandable(t *testing.T) {
	// Relays share the BulbCommand path (SetConfig/Reboot): a relay-bound light
	// must resolve to its station, so the error is "not connected", not "unknown".
	o := New([]*Station{{Name: "a", Relays: []RelayBinding{{Light: "64", ID: 64}}}})
	err := o.command("64", 1, func(uint32, uint8) ([]byte, error) { return nil, nil })
	if !errors.Is(err, ErrNotConnected) {
		t.Fatalf("err = %v, want ErrNotConnected", err)
	}
}

func TestStationLookup(t *testing.T) {
	a := &Station{Name: "a"}
	b := &Station{Name: "b"}
	o := New([]*Station{a, b})
	if o.Station("a") != a || o.Station("b") != b {
		t.Fatal("station lookup failed")
	}
	if o.Station("missing") != nil {
		t.Fatal("unknown station should be nil")
	}
}

func TestCommandUnknownLight(t *testing.T) {
	o := New([]*Station{{Name: "a", Bulbs: []BulbBinding{{Light: "1", ID: 1}}}})
	err := o.command("nope", 1, func(uint32, uint8) ([]byte, error) { return nil, nil })
	if !errors.Is(err, ErrUnknownLight) {
		t.Fatalf("err = %v, want ErrUnknownLight", err)
	}
}

func TestCommandNotConnected(t *testing.T) {
	// Known light but no device bound -> ErrNotConnected.
	o := New([]*Station{{Name: "a", Bulbs: []BulbBinding{{Light: "1", ID: 1}}}})
	err := o.command("1", 1, func(uint32, uint8) ([]byte, error) { return nil, nil })
	if !errors.Is(err, ErrNotConnected) {
		t.Fatalf("err = %v, want ErrNotConnected", err)
	}
}

func TestSetBulbsRebinds(t *testing.T) {
	a := &Station{Name: "a", Bulbs: []BulbBinding{{Light: "1", ID: 1}}}
	b := &Station{Name: "b", Bulbs: []BulbBinding{{Light: "2", ID: 2}}}
	o := New([]*Station{a, b})

	if err := o.SetBulbs("b", []BulbBinding{{Light: "1", ID: 77}}); err != nil {
		t.Fatal(err)
	}
	// Light "1" now routes to station b, bulb 77.
	o.mu.RLock()
	owner := o.index["1"]
	bulb := o.idx2["1"]
	o.mu.RUnlock()
	if owner != b || bulb != 77 {
		t.Fatalf("rebind: owner=%v bulb=%d", owner, bulb)
	}
	if err := o.SetBulbs("missing", nil); err != ErrUnknownStation {
		t.Fatalf("err = %v, want ErrUnknownStation", err)
	}
}

func TestSeqUnchangedWhenDisconnected(t *testing.T) {
	// command() returns before bumping seq when no base is bound: seq only
	// advances on a packet actually sent (bulbs dedupe on strictly-greater seq).
	o := New([]*Station{{Name: "a", Bulbs: []BulbBinding{{Light: "1", ID: 1}}}})
	before := o.seq.Load()
	if err := o.command("1", 1, func(uint32, uint8) ([]byte, error) { return nil, nil }); !errors.Is(err, ErrNotConnected) {
		t.Fatalf("err = %v, want ErrNotConnected", err)
	}
	if o.seq.Load() != before {
		t.Fatal("seq advanced without a send")
	}
}

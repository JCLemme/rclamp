package sandbox

// UDP bridge tests. These exercise the real Go bridges through the real
// prelude (config/dev/prelude.js), driving a live sandbox over its wire
// protocol exactly like the orchestrator does: bind → discover the bound port
// from the SOCKETS frame → throw real datagrams at it → assert on the
// channels update() returns. Binary payloads cover the full byte range so a
// lossy UTF-8 bridge (the failure mode this design exists to avoid) fails the
// assertion.

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"strings"
	"syscall"
	"testing"
	"time"

	"arclamp/internal/codec"
	"arclamp/internal/state"
)

// newUDPSandbox is newSandbox extended to capture SOCKETS frames so tests can
// discover the shader's bound port. When firstCommit is true it drives one
// beat (installing the script and running the first update); error frames
// fail the test immediately so a shader that throws never hangs a commit.
func newUDPSandbox(t *testing.T, script string, firstCommit bool) (br *bufio.Reader, inW io.WriteCloser, logs *[]string, commit func() *state.State, sockets *[]socketInfo, layout *state.Layout) {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	r, err := New(inR, outW)
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = r.Run() }()
	br = bufio.NewReader(outR)
	if fr := readFrameT(t, br); fr.Type != codec.TypeHello {
		t.Fatalf("first frame type %02x want HELLO", fr.Type)
	}
	var cfg state.Config
	if err := json.Unmarshal([]byte(testConfigJSON), &cfg); err != nil {
		t.Fatal(err)
	}
	layout = state.LayoutFromConfig(&cfg)
	if err := codec.WriteFrame(inW, codec.TypeSetLayout, []byte(testConfigJSON)); err != nil {
		t.Fatal(err)
	}
	setScriptFrame(t, inW, 0, script)
	blob := state.NewBlankState(&cfg, 1710000000000, nil, nil)
	logs = &[]string{}
	sockets = &[]socketInfo{}
	commit = func() *state.State {
		packed, err := state.Pack(blob, layout)
		if err != nil {
			t.Fatal(err)
		}
		if err := codec.WriteFrame(inW, codec.TypeState, packed); err != nil {
			t.Fatal(err)
		}
		for {
			f := readFrameT(t, br)
			switch f.Type {
			case codec.TypeLog:
				*logs = append(*logs, string(f.Payload))
			case codec.TypeSockets:
				var infos []socketInfo
				if err := json.Unmarshal(f.Payload, &infos); err == nil {
					*sockets = infos
				}
			case codec.TypeStateResp:
				st, err := state.Unpack(f.Payload, layout)
				if err != nil {
					continue
				}
				blob = st
				return st
			case codec.TypeError:
				t.Fatalf("sandbox errored: %s", f.Payload)
			}
		}
	}
	if firstCommit {
		commit()
	}
	return
}

// waitUDPSockets polls the captured socket set until pred holds, draining
// frames (capturing any SOCKETS frames that arrive) until the deadline.
func waitUDPSockets(t *testing.T, br *bufio.Reader, sockets *[]socketInfo, pred func([]socketInfo) bool, timeout time.Duration) []socketInfo {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if pred(*sockets) {
			return *sockets
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for sockets, have %+v", *sockets)
		}
		f := readFrameT(t, br)
		if f.Type == codec.TypeSockets {
			var infos []socketInfo
			if err := json.Unmarshal(f.Payload, &infos); err == nil {
				*sockets = infos
			}
		}
	}
}

// waitStatus waits for any STATUS heartbeat (proves the tick loop stayed
// healthy and the wire stayed coherent through whatever preceded).
func waitStatus(t *testing.T, br *bufio.Reader, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if time.Now().After(deadline) {
			t.Fatal("no STATUS heartbeat within timeout")
		}
		if f := readFrameT(t, br); f.Type == codec.TypeStatus {
			return
		}
	}
}

// waitLogCount waits until `want` appears at least `count` times in the LOG
// stream (e.g. two "shader loaded" lines after a reload), draining frames.
func waitLogCount(t *testing.T, br *bufio.Reader, logs *[]string, want string, count int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		n := 0
		for _, m := range *logs {
			if strings.Contains(m, want) {
				n++
			}
		}
		if n >= count {
			return
		}
		left := time.Until(deadline)
		if left <= 0 {
			t.Fatalf("timed out waiting for %d occurrences of %q (have %v)", count, want, *logs)
		}
		f, err := readFrameWithin(br, left)
		if err != nil {
			t.Fatalf("waiting for %d occurrences of %q: %v (have %v)", count, want, err, *logs)
		}
		if f.Type == codec.TypeLog {
			*logs = append(*logs, string(f.Payload))
		}
	}
}

// commitUntilLog commits until a log containing want has appeared: a commit
// is rendered on arrival, so the first can come before a datagram just sent
// is queued for the shader to read.
func commitUntilLog(t *testing.T, logs *[]string, commit func() *state.State, want string, timeout time.Duration) {
	t.Helper()
	for deadline := time.Now().Add(timeout); ; time.Sleep(2 * time.Millisecond) {
		commit()
		for _, m := range *logs {
			if strings.Contains(m, want) {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for log containing %q (have %v)", want, *logs)
		}
	}
}

func sendUDP(t *testing.T, host string, port int, data []byte) {
	t.Helper()
	conn, err := net.Dial("udp4", net.JoinHostPort(host, fmt.Sprintf("%d", port)))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Write(data); err != nil {
		t.Fatal(err)
	}
}

func freeUDPPort(t *testing.T) int {
	t.Helper()
	c, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	return c.LocalAddr().(*net.UDPAddr).Port
}

func containsLog(logs *[]string, want string) bool {
	for _, m := range *logs {
		if strings.Contains(m, want) {
			return true
		}
	}
	return false
}

// TestUDPRingDropOldest pins the bounded-queue contract without any V8: push
// over capacity evicts the oldest datagram first, and the counters report the
// evictions. The ring is the flood-safety mechanism, so this is the unit that
// must never silently change.
func TestUDPRingDropOldest(t *testing.T) {
	r := newUDPRing(16)
	for i := 0; i < 100; i++ {
		r.push(udpPacket{data: []byte{byte(i)}})
	}
	recv, dropped, queued := r.stats()
	if recv != 100 || dropped != 84 || queued != 16 {
		t.Fatalf("stats recv=%d dropped=%d queued=%d, want 100/84/16", recv, dropped, queued)
	}
	for i := 84; i < 100; i++ {
		p, ok := r.pop()
		if !ok || p.data[0] != byte(i) {
			t.Fatalf("pop %d = %v/%v, want value %d", i, p.data, ok, i)
		}
	}
	if _, ok := r.pop(); ok {
		t.Fatal("ring not empty after draining")
	}
}

// TestUDPReceiveByteRoundTrip sends two payloads spanning the full byte range
// 0x00–0xFF and asserts the shader sees every byte exactly (charCodeAt). A
// UTF-8-mangling bridge mis-renders bytes >= 0x80 and fails the ok check.
func TestUDPReceiveByteRoundTrip(t *testing.T) {
	script := readRealPrelude(t) + `
var sock = udp.bind({ port: 0 });
function update(prev, current_time, initial_time) {
  var p;
  while ((p = sock.recv()) !== null) {
    var ok = true;
    for (var j = 0; j < p.data.length; j++) {
      if (p.data.charCodeAt(j) !== ((j * 7) & 255)) { ok = false; break; }
    }
    console.log("UDP_PKT len=" + p.data.length + " ok=" + ok + " host=" + p.host + " port=" + p.port);
  }
  return { lights: [{ id: 1, channels: { red: 1, green: 0, blue: 0 } }] };
}
`
	br, inW, logs, commit, sockets, _ := newUDPSandbox(t, script, true)
	defer inW.Close()
	s := waitUDPSockets(t, br, sockets, func(s []socketInfo) bool { return len(s) == 1 }, 5*time.Second)
	if s[0].Proto != "udp" || s[0].Host != "0.0.0.0" || s[0].Port == 0 {
		t.Fatalf("socket report %+v", s[0])
	}
	port := s[0].Port

	pkt256 := make([]byte, 256)
	for j := range pkt256 {
		pkt256[j] = byte((j * 7) & 0xff)
	}
	pkt200 := make([]byte, 200)
	for j := range pkt200 {
		pkt200[j] = byte((j * 7) & 0xff)
	}
	sendUDP(t, "127.0.0.1", port, pkt256)
	sendUDP(t, "127.0.0.1", port, pkt200)
	commitUntilLog(t, logs, commit, "UDP_PKT len=256 ok=true host=127.0.0.1", 3*time.Second)
	commitUntilLog(t, logs, commit, "UDP_PKT len=200 ok=true host=127.0.0.1", 3*time.Second)
}

// TestUDPSendRoundTrip sends from the shader to a test-owned socket and
// asserts the bytes arrive exactly, including 0x80–0xFF (the range a naive
// string bridge corrupts).
func TestUDPSendRoundTrip(t *testing.T) {
	rc, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	port := rc.LocalAddr().(*net.UDPAddr).Port

	script := readRealPrelude(t) + fmt.Sprintf(`
var sock = udp.bind({ port: 0 });
function update(prev, current_time, initial_time) {
  sock.send("127.0.0.1", %d, "\u0000\u0001\u007f\u0080\u00fe\u00ffABC");
  console.log("UDP_SENT");
  return { lights: [{ id: 1, channels: { red: 1, green: 0, blue: 0 } }] };
}
`, port)
	br, inW, logs, _, _, _ := newUDPSandbox(t, script, true)
	defer inW.Close()
	waitLog(t, br, logs, "UDP_SENT", 3*time.Second)

	want := []byte{0x00, 0x01, 0x7f, 0x80, 0xfe, 0xff, 'A', 'B', 'C'}
	_ = rc.SetReadDeadline(time.Now().Add(3 * time.Second))
	buf := make([]byte, 4096)
	n, _, err := rc.ReadFromUDP(buf)
	if err != nil {
		t.Fatalf("no datagram received: %v", err)
	}
	if n != len(want) {
		t.Fatalf("got %d bytes, want %d: % x", n, len(want), buf[:n])
	}
	for i := range want {
		if buf[i] != want[i] {
			t.Fatalf("byte %d = 0x%02x, want 0x%02x (full: % x)", i, buf[i], want[i], buf[:n])
		}
	}
}

// TestUDPSendRejectsNonLatin1 pins the send-side validation: a string with a
// code point > 0xFF throws, and the throw surfaces as a shader error frame
// (the standard failure path), not silent truncation.
func TestUDPSendRejectsNonLatin1(t *testing.T) {
	script := readRealPrelude(t) + `
var sock = udp.bind({ port: 0 });
function update(prev, current_time, initial_time) {
  sock.send("127.0.0.1", 9, "\u0100");
  return { lights: [] };
}
`
	br, inW, _, _, _, layout := newUDPSandbox(t, script, false)
	defer inW.Close()
	// Drive one beat so update() throws.
	var cfg state.Config
	if err := json.Unmarshal([]byte(testConfigJSON), &cfg); err != nil {
		t.Fatal(err)
	}
	packed, _ := state.Pack(state.NewBlankState(&cfg, 1710000000000, nil, nil), layout)
	if err := codec.WriteFrame(inW, codec.TypeState, packed); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if time.Now().After(deadline) {
			t.Fatal("no error frame for non-latin-1 send")
		}
		f := readFrameT(t, br)
		if f.Type == codec.TypeError {
			if !strings.Contains(string(f.Payload), "non-latin-1") {
				t.Fatalf("unexpected error: %s", f.Payload)
			}
			return
		}
	}
}

// TestUDPFloodDropOldest floods a queue:16 socket with 100 datagrams and
// asserts the flood contract: every datagram accounted for (drained+dropped
// = 100), the newest retained (drop-oldest ⇒ last == 99), evictions bounded
// by the ring, and the pipeline still alive afterwards (STATUS heartbeat).
func TestUDPFloodDropOldest(t *testing.T) {
	script := readRealPrelude(t) + `
var sock = udp.bind({ port: 0, queue: 16 });
var got = 0, last = -1;
function update(prev, current_time, initial_time) {
  var p;
  while ((p = sock.recv()) !== null) { got++; last = p.data.charCodeAt(0); }
  var st = sock.stats();
  return { lights: [{ id: 1, channels: {
    red: Math.min(got, 255),
    green: Math.min(Math.max(last, 0), 255),
    blue: Math.min(st.dropped, 255)
  } }] };
}
`
	br, inW, _, commit, sockets, _ := newUDPSandbox(t, script, true)
	defer inW.Close()
	port := waitUDPSockets(t, br, sockets, func(s []socketInfo) bool { return len(s) == 1 }, 5*time.Second)[0].Port

	for i := 0; i < 100; i++ {
		sendUDP(t, "127.0.0.1", port, []byte{byte(i)})
	}
	// Contract: every datagram is accounted for (drained + dropped = 100, so
	// recv never silently lost a packet), the newest survives (drop-oldest,
	// so last == 99 — the 100th packet's byte), at least queue-capacity-1 were
	// evicted, and the shader never drained more than queue+1 (a ±1 beat can
	// let one drain land mid-flood; the ring itself never exceeds cap).
	deadline := time.Now().Add(8 * time.Second)
	var red, green, blue float32
	for {
		st := commit()
		if st != nil && len(st.Lights) > 0 {
			ch := st.Lights[0].Channels
			red, green, blue = ch["red"], ch["green"], ch["blue"]
			if int(red)+int(blue) == 100 {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("flood never converged: r=%v g=%v b=%v", red, green, blue)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if green != 99 || int(red)+int(blue) != 100 || red > 17 || blue < 83 {
		t.Fatalf("flood accounting wrong: got=%v last=%v dropped=%v", red, green, blue)
	}
	// The sandbox must still be alive and coherent after the flood.
	waitStatus(t, br, 3*time.Second)
}

// TestUDPPortConflict holds the target port with a plain socket (no
// SO_REUSEADDR) and asserts the shader's unicast bind throws EADDRINUSE as a
// setup error — accidental collisions fail loudly instead of silently
// splitting delivery.
func TestUDPPortConflict(t *testing.T) {
	held, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	port := held.LocalAddr().(*net.UDPAddr).Port

	script := readRealPrelude(t) + fmt.Sprintf(`
var sock = udp.bind({ port: %d });
function update(prev, current_time, initial_time) { return { lights: [] }; }
`, port)
	br, inW, _, _, _, _ := newUDPSandbox(t, script, false)
	defer inW.Close()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if time.Now().After(deadline) {
			t.Fatal("no error frame for port conflict")
		}
		f := readFrameT(t, br)
		if f.Type == codec.TypeError {
			if !strings.Contains(string(f.Payload), "address already in use") {
				t.Fatalf("unexpected error: %s", f.Payload)
			}
			return
		}
	}
}

// TestUDPReloadRebinds pins the lifecycle contract: a hot script reload closes
// the old socket before setup runs, so the new script can rebind the same port
// and immediately receive. Without close-on-reload the second bind throws and
// the shader dies its first frame out.
func TestUDPReloadRebinds(t *testing.T) {
	script1 := readRealPrelude(t) + `
var sock = udp.bind({ port: 0 });
function update(prev, current_time, initial_time) { return { lights: [] }; }
`
	br, inW, logs, commit, sockets, _ := newUDPSandbox(t, script1, true)
	defer inW.Close()
	port := waitUDPSockets(t, br, sockets, func(s []socketInfo) bool { return len(s) == 1 }, 5*time.Second)[0].Port

	script2 := readRealPrelude(t) + fmt.Sprintf(`
var sock = udp.bind({ port: %d });
function update(prev, current_time, initial_time) {
  var p = sock.recv();
  if (p !== null) console.log("UDP_RELOAD:got");
  return { lights: [] };
}
`, port)
	setScriptFrame(t, inW, 0, script2)
	// Wait until the reload is actually applied: applyScript logs "shader
	// loaded" only after setup (which binds the new socket) completes, so the
	// second occurrence means the rebind happened. The sandbox Run loop
	// services stateCh and scriptCh in random select order, so a commit()
	// issued right after SET_SCRIPT can return on the OLD script's render —
	// waiting on the log is the only reliable "reload applied" signal.
	waitLogCount(t, br, logs, "shader loaded", 2, 5*time.Second)
	waitUDPSockets(t, br, sockets, func(s []socketInfo) bool {
		return len(s) == 1 && s[0].Port == port
	}, 5*time.Second)
	sendUDP(t, "127.0.0.1", port, []byte{1})
	commitUntilLog(t, logs, commit, "UDP_RELOAD:got", 3*time.Second)
}

// TestUDPMulticastRecv joins a multicast group and asserts a packet sent to
// the group arrives. Skipped when the host has no multicast-capable interface
// with an IPv4 address (the kernel-dependent part; the join syscall path is
// what this pins).
func TestUDPMulticastRecv(t *testing.T) {
	ifaceIP, _ := multicastIPv4Iface(t)
	if ifaceIP == nil {
		t.Skip("no multicast-capable interface with an IPv4 address")
	}
	group := net.ParseIP("239.255.0.1")
	port := freeUDPPort(t)
	script := readRealPrelude(t) + fmt.Sprintf(`
var sock = udp.bind({ port: %d, multicast: ["239.255.0.1"] });
function update(prev, current_time, initial_time) {
  var p = sock.recv();
  if (p !== null) console.log("MCAST_DATA:" + p.data.charCodeAt(0));
  return { lights: [{ id: 1, channels: { red: 1, green: 0, blue: 0 } }] };
}
`, port)
	br, inW, logs, commit, sockets, _ := newUDPSandbox(t, script, true)
	defer inW.Close()
	waitUDPSockets(t, br, sockets, func(s []socketInfo) bool {
		return len(s) == 1 && s[0].Port == port &&
			len(s[0].Multicast) == 1 && s[0].Multicast[0] == "239.255.0.1"
	}, 5*time.Second)

	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_DGRAM, 0)
	if err != nil {
		t.Skipf("cannot open datagram socket: %v", err)
	}
	defer syscall.Close(fd)
	if err := syscall.SetsockoptInt(fd, syscall.IPPROTO_IP, syscall.IP_MULTICAST_LOOP, 1); err != nil {
		t.Skipf("cannot set IP_MULTICAST_LOOP: %v", err)
	}
	var ifaddr [4]byte
	copy(ifaddr[:], ifaceIP)
	if err := syscall.SetsockoptInet4Addr(fd, syscall.IPPROTO_IP, syscall.IP_MULTICAST_IF, ifaddr); err != nil {
		t.Skipf("cannot set IP_MULTICAST_IF: %v", err)
	}
	var src [4]byte
	copy(src[:], ifaceIP)
	if err := syscall.Bind(fd, &syscall.SockaddrInet4{Port: 0, Addr: src}); err != nil {
		t.Skipf("cannot bind sender: %v", err)
	}
	var gaddr [4]byte
	copy(gaddr[:], group.To4())
	sa := &syscall.SockaddrInet4{Port: port, Addr: gaddr}

	const payload = 0x42 // 66
	deadline := time.Now().Add(5 * time.Second)
	for {
		if containsLog(logs, "MCAST_DATA:66") {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("multicast packet never received")
		}
		if err := syscall.Sendto(fd, []byte{payload}, 0, sa); err != nil {
			t.Skipf("multicast send failed: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
		commit() // drain whatever arrived this round
	}
}

// multicastIPv4Iface returns the IPv4 address of the first up,
// multicast-capable interface, or nil if none exists.
func multicastIPv4Iface(t *testing.T) (net.IP, string) {
	t.Helper()
	ifaces, err := net.Interfaces()
	if err != nil {
		t.Fatal(err)
	}
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagMulticast == 0 || ifc.Flags&net.FlagUp == 0 {
			continue
		}
		addrs, err := ifc.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipn, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			if v4 := ipn.IP.To4(); v4 != nil {
				return v4, ifc.Name
			}
		}
	}
	return nil, ""
}
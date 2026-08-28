package sandbox

// UDP sockets for shaders. The bridge owns the socket and the single-V8-thread
// rule (docs §5.3): a reader goroutine per socket does the I/O and pushes
// datagrams into a bounded ring; every V8-facing operation (bind, recv, send,
// close, stats) runs on the Run loop. Shaders pull datagrams at their own pace
// inside update() or a timer, so packets never interrupt the tick loop and a
// flood coalesces between beats instead of spawning execution.
//
// Binary data is carried as a latin-1 "binary string" — byte i arrives as code
// point i (U+0000–U+00FF) — because v8go's string bridge is UTF-8 and a raw
// Go []byte would mis-render bytes ≥ 0x80. This matches the atob/btoa surface,
// so shaders can decode base64 payloads and inspect bytes via charCodeAt.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"syscall"

	"arclamp/internal/codec"

	v8 "github.com/tommie/v8go"
)

// maxDatagram is the largest UDP payload (65535 − IPv4 header 20 − UDP 8).
const maxDatagram = 65507

// Queue bounds for the shader-visible `queue:` option (default 1024).
const (
	minQueue = 16
	maxQueue = 65536
)

// udpPacket is one received datagram waiting for the shader.
type udpPacket struct {
	data []byte
	host string
	port int
}

// udpRing is a fixed-capacity FIFO of datagrams. Push drops the oldest when
// full — the sandbox-wide latest-value/drop-oldest policy (stateCh cap 1,
// mailboxes) so a flood bounds memory instead of growing the queue. The
// reader goroutine pushes; the V8 thread pops. Both sides take the mutex; the
// counters are only read under it too (stats).
type udpRing struct {
	mu      sync.Mutex
	slots   []udpPacket
	head    int // index of the oldest slot
	count   int
	recv    uint64 // datagrams accepted into the ring
	dropped uint64 // datagrams evicted on overflow
}

func newUDPRing(cap int) *udpRing {
	return &udpRing{slots: make([]udpPacket, cap)}
}

func (r *udpRing) push(p udpPacket) {
	r.mu.Lock()
	defer r.mu.Unlock()
	tail := (r.head + r.count) % len(r.slots)
	if r.count == len(r.slots) {
		// Full: evict the oldest to make room for the newest.
		r.slots[r.head] = udpPacket{}
		r.head = (r.head + 1) % len(r.slots)
		r.dropped++
	} else {
		r.count++
	}
	r.slots[tail] = p
	r.recv++
}

func (r *udpRing) pop() (udpPacket, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.count == 0 {
		return udpPacket{}, false
	}
	p := r.slots[r.head]
	r.slots[r.head] = udpPacket{}
	r.head = (r.head + 1) % len(r.slots)
	r.count--
	return p, true
}

func (r *udpRing) stats() (recv, dropped, queued uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.recv, r.dropped, uint64(r.count)
}

// udpSocket is one bound UDP socket owned by the shader. Only the reader
// goroutine touches conn/ring from outside the V8 thread; the socket map
// (r.udpSockets) is reconciled solely on the V8 thread.
type udpSocket struct {
	id     int64
	conn   *net.UDPConn
	ring   *udpRing
	host   string   // bind address as requested by the shader
	groups []string // multicast groups joined
	onErr  func(string)
	errMu  sync.Mutex
	errMsg string
}

func (s *udpSocket) setErr(msg string) {
	s.errMu.Lock()
	s.errMsg = msg
	s.errMu.Unlock()
}

func (s *udpSocket) getErr() string {
	s.errMu.Lock()
	defer s.errMu.Unlock()
	return s.errMsg
}

// readLoop receives datagrams and queues them. It never touches V8 (§5.3); on
// a non-close read error it records the failure (recv() then throws) and
// exits. A panic here must not kill the process — a recover + error report
// keeps the shader alive long enough to surface the fault.
func (s *udpSocket) readLoop() {
	defer func() {
		if rec := recover(); rec != nil {
			s.onErr(fmt.Sprintf("reader panic: %v", rec))
		}
	}()
	buf := make([]byte, maxDatagram)
	for {
		n, addr, err := s.conn.ReadFromUDP(buf)
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return // closed by the shader or by reload/teardown
			}
			s.setErr(err.Error())
			return
		}
		s.ring.push(udpPacket{
			data: append([]byte(nil), buf[:n]...),
			host: addr.IP.String(),
			port: addr.Port,
		})
	}
}

// socketInfo is the reported shape of one live socket (the SOCKETS frame and
// the descriptor's `ports` field).
type socketInfo struct {
	Proto     string   `json:"proto"`
	Host      string   `json:"host"`
	Port      int      `json:"port"`
	Multicast []string `json:"multicast,omitempty"`
}

// emitSockets sends a SOCKETS frame describing every socket the shader
// currently holds. Emitted only on bind/close (rare events, never per tick);
// the payload is the complete set, so the orchestrator can cache-and-replace.
// Called exclusively from the V8 thread.
func (r *Runner) emitSockets() {
	infos := make([]socketInfo, 0, len(r.udpSockets))
	for _, s := range r.udpSockets {
		local := s.conn.LocalAddr().(*net.UDPAddr)
		infos = append(infos, socketInfo{
			Proto:     "udp",
			Host:      local.IP.String(),
			Port:      local.Port,
			Multicast: append([]string(nil), s.groups...),
		})
	}
	b, err := json.Marshal(infos)
	if err != nil {
		return
	}
	_ = r.writeOut(codec.TypeSockets, b)
}

// closeAllUDP closes every socket the shader holds and reports the empty set.
// Called at applyScript entry — a fresh socket world per script execution, so
// a hot reload re-runs setup which re-binds idempotently instead of
// double-binding — and at Run teardown (the kernel frees fds on process death
// regardless). V8 thread only.
func (r *Runner) closeAllUDP() {
	if len(r.udpSockets) == 0 {
		return
	}
	for id, s := range r.udpSockets {
		s.conn.Close()
		delete(r.udpSockets, id)
	}
	r.emitSockets()
}

// udpBindOpts is the JSON the prelude passes to __arclamp_udp_bind.
type udpBindOpts struct {
	Port      int      `json:"port"`
	Host      string   `json:"host"`
	Multicast []string `json:"multicast"`
	Queue     int      `json:"queue"`
}

// udpBindCallback implements __arclamp_udp_bind(optsJSON) -> { key, local }.
// It listens on the shader's behalf and returns a numeric socket key; the
// prelude wraps it into a socket object. Bind runs on the V8 thread (setup,
// update, or a timer — all watchdog-armed), so it cannot hang the process.
//
// SO_REUSEADDR is applied only when multicast groups are requested: sharing a
// multicast port across shaders on different groups is the intended pattern
// (sACN/Art-Net on 6454), while an accidental unicast collision must fail
// loudly (EADDRINUSE → bind throws) instead of silently splitting delivery.
func (r *Runner) udpBindCallback(info *v8.FunctionCallbackInfo) (*v8.Value, error) {
	args := info.Args()
	if len(args) == 0 || !args[0].IsString() {
		return nil, v8.NewTypeError(r.iso, "udp.bind: options JSON required")
	}
	var opts udpBindOpts
	if err := json.Unmarshal([]byte(args[0].String()), &opts); err != nil {
		return nil, v8.NewTypeError(r.iso, "udp.bind: "+err.Error())
	}
	if opts.Port < 0 || opts.Port > 65535 {
		return nil, v8.NewTypeError(r.iso, "udp.bind: port out of range")
	}
	host := opts.Host
	if host == "" {
		host = "0.0.0.0"
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return nil, v8.NewTypeError(r.iso, "udp.bind: invalid host: "+host)
	}
	q := opts.Queue
	if q == 0 {
		q = 1024
	}
	if q < minQueue {
		q = minQueue
	}
	if q > maxQueue {
		q = maxQueue
	}
	var groupIPs []net.IP
	for _, g := range opts.Multicast {
		gi := net.ParseIP(g)
		if gi == nil {
			return nil, v8.NewTypeError(r.iso, "udp.bind: invalid multicast group: "+g)
		}
		groupIPs = append(groupIPs, gi)
	}

	lc := net.ListenConfig{}
	if len(groupIPs) > 0 {
		lc.Control = func(network, address string, c syscall.RawConn) error {
			var serr error
			c.Control(func(fd uintptr) {
				serr = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1)
			})
			return serr
		}
	}
	addr := &net.UDPAddr{IP: ip, Port: opts.Port}
	pc, err := lc.ListenPacket(context.Background(), "udp4", addr.String())
	if err != nil {
		return nil, err // thrown to JS: EADDRINUSE, bad address, ...
	}
	uc := pc.(*net.UDPConn)
	// Join the requested groups on the system default multicast interface
	// (v1 does not map the bind host to a specific interface).
	for _, gi := range groupIPs {
		if err := joinGroup(uc, gi); err != nil {
			uc.Close()
			return nil, err
		}
	}

	id := r.udpSeq.Add(1)
	s := &udpSocket{
		id:     id,
		conn:   uc,
		ring:   newUDPRing(q),
		host:   host,
		groups: opts.Multicast,
		onErr:  func(m string) { r.logErrorf("udp socket %d: %s", id, m) },
	}
	r.udpSockets[id] = s
	go s.readLoop()

	local := uc.LocalAddr().(*net.UDPAddr)
	b, _ := json.Marshal(map[string]any{
		"key": id,
		"local": map[string]any{
			"host":      local.IP.String(),
			"port":      local.Port, // the actual port — resolves port: 0
			"multicast": opts.Multicast,
		},
	})
	obj, err := v8.JSONParse(r.ctx, string(b))
	if err != nil {
		return nil, err
	}
	r.emitSockets()
	return obj, nil
}

// udpRecvCallback implements __arclamp_udp_recv(key) -> {data,host,port}|null.
// Pull model: the shader drains at its own pace, so datagrams never wake the
// tick loop. data is a latin-1 string (data.charCodeAt(i) === byte i). A
// closed socket throws; an errored socket throws once its queue is empty.
func (r *Runner) udpRecvCallback(info *v8.FunctionCallbackInfo) (*v8.Value, error) {
	args := info.Args()
	if len(args) == 0 || !args[0].IsNumber() {
		return nil, v8.NewTypeError(r.iso, "udp.recv: socket key required")
	}
	s := r.udpSockets[args[0].Integer()]
	if s == nil {
		return nil, v8.NewTypeError(r.iso, "udp.recv: socket closed")
	}
	if pkt, ok := s.ring.pop(); ok {
		b, _ := json.Marshal(map[string]any{
			"data": latin1String(pkt.data),
			"host": pkt.host,
			"port": pkt.port,
		})
		return v8.JSONParse(r.ctx, string(b))
	}
	if msg := s.getErr(); msg != "" {
		return nil, v8.NewTypeError(r.iso, "udp socket error: "+msg)
	}
	return v8.JSONParse(r.ctx, "null")
}

// udpSendCallback implements __arclamp_udp_send(key, host, port, data).
// Synchronous on the V8 thread — a UDP send is a few-microsecond syscall, so
// no worker goroutine is needed. Only synchronous errors (oversize, bad
// address) throw; asynchronous failures (ICMP unreachable) are dropped, which
// is real UDP semantics, not a bug.
func (r *Runner) udpSendCallback(info *v8.FunctionCallbackInfo) (*v8.Value, error) {
	args := info.Args()
	if len(args) < 4 || !args[1].IsString() || !args[2].IsNumber() || !args[3].IsString() {
		return nil, v8.NewTypeError(r.iso, "udp.send: socket key, host, port, data required")
	}
	s := r.udpSockets[args[0].Integer()]
	if s == nil {
		return nil, v8.NewTypeError(r.iso, "udp.send: socket closed")
	}
	ip := net.ParseIP(args[1].String())
	if ip == nil {
		return nil, v8.NewTypeError(r.iso, "udp.send: invalid host: "+args[1].String())
	}
	port := int(args[2].Integer())
	if port < 1 || port > 65535 {
		return nil, v8.NewTypeError(r.iso, "udp.send: port out of range")
	}
	data, err := latin1Bytes(args[3].String())
	if err != nil {
		return nil, v8.NewTypeError(r.iso, "udp.send: "+err.Error())
	}
	if _, err := s.conn.WriteToUDP(data, &net.UDPAddr{IP: ip, Port: port}); err != nil {
		return nil, err
	}
	return nil, nil
}

// udpCloseCallback implements __arclamp_udp_close(key): closes the socket and
// reports the new socket set. Idempotent — a missing key is a no-op, so
// drain loops and teardown can call it freely.
func (r *Runner) udpCloseCallback(info *v8.FunctionCallbackInfo) *v8.Value {
	args := info.Args()
	if len(args) > 0 && args[0].IsNumber() {
		if s, ok := r.udpSockets[args[0].Integer()]; ok {
			delete(r.udpSockets, args[0].Integer())
			s.conn.Close()
			r.emitSockets()
		}
	}
	return nil
}

// udpStatsCallback implements __arclamp_udp_stats(key) -> {recv, dropped,
// queued}: QoS counters for signal-quality investigation (a shader being
// flooded sees dropped climb; a dropping source sees recv stall).
func (r *Runner) udpStatsCallback(info *v8.FunctionCallbackInfo) (*v8.Value, error) {
	args := info.Args()
	if len(args) == 0 || !args[0].IsNumber() {
		return nil, v8.NewTypeError(r.iso, "udp.stats: socket key required")
	}
	s := r.udpSockets[args[0].Integer()]
	if s == nil {
		return nil, v8.NewTypeError(r.iso, "udp.stats: socket closed")
	}
	recv, dropped, queued := s.ring.stats()
	b, _ := json.Marshal(map[string]any{"recv": recv, "dropped": dropped, "queued": queued})
	return v8.JSONParse(r.ctx, string(b))
}

// joinGroup adds the socket to a multicast group. net.UDPConn's multicast
// helpers were removed in Go 1.23 (moved to x/net/ipv4); the ioctl struct is
// trivial, so it is done inline to keep the dependency surface unchanged.
// An all-zero interface selects the system default multicast interface.
func joinGroup(uc *net.UDPConn, gip net.IP) error {
	rc, err := uc.SyscallConn()
	if err != nil {
		return err
	}
	var mreq syscall.IPMreq
	copy(mreq.Multiaddr[:], gip.To4())
	var serr error
	err = rc.Control(func(fd uintptr) {
		serr = syscall.SetsockoptIPMreq(int(fd), syscall.IPPROTO_IP, syscall.IP_ADD_MEMBERSHIP, &mreq)
	})
	if err != nil {
		return err
	}
	return serr
}

// latin1String maps raw bytes to a JS-safe binary string: byte i becomes code
// point i (U+0000–U+00FF). A Go string holds raw bytes; handing it to v8go
// would mis-render bytes ≥ 0x80 (UTF-8), so bytes are promoted to code points
// here and demoted on the way out (latin1Bytes).
func latin1String(b []byte) string {
	var sb strings.Builder
	sb.Grow(len(b))
	for _, c := range b {
		sb.WriteRune(rune(c))
	}
	return sb.String()
}

// latin1Bytes demotes a JS binary string back to bytes. Each code point must
// be ≤ 0xFF (browser latin-1 semantics); anything larger is an error so
// corrupt data fails loudly instead of being silently truncated.
func latin1Bytes(s string) ([]byte, error) {
	out := make([]byte, len(s))
	i := 0
	for _, c := range s {
		if c > 0xFF {
			return nil, fmt.Errorf("string contains non-latin-1 code point U+%04X", c)
		}
		out[i] = byte(c)
		i++
	}
	return out[:i], nil
}
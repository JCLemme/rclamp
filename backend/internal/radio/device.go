// Package radio is layer 1: a typed client for one base station over its USB
// serial link. It owns the wire protocol and the connection; it knows nothing
// about bulbs, topology, or routing (that's the orchestrator's job).
package radio

import (
	"errors"
	"fmt"
	"io"
	"sync"
	"time"
)

type reply struct {
	typ byte
	pl  []byte
}

// Device is one base station. Config commands are request/response (serialized,
// one outstanding at a time, since ACKs echo only the command type). Send is
// fire-and-forget — the firmware never replies to it.
type Device struct {
	t       io.ReadWriteCloser
	writeMu sync.Mutex // serialize writes to the wire
	cmdMu   sync.Mutex // one outstanding request/response at a time
	respCh  chan reply
	closed  chan struct{}
	scanCh  chan reply  // EVT_SCAN lines (multi-event replies)
	OnError func(error) // optional: called when the read loop dies (e.g. unplug)
}

func NewDevice(t io.ReadWriteCloser) *Device {
	d := &Device{t: t, respCh: make(chan reply, 4), scanCh: make(chan reply, 32), closed: make(chan struct{})}
	go d.readLoop()
	return d
}

func (d *Device) readLoop() {
	fr := newFrameReader(d.t)
	for {
		typ, pl, err := fr.next()
		if err != nil {
			select {
			case <-d.closed:
			default:
				if d.OnError != nil {
					d.OnError(err)
				}
			}
			return
		}
		switch typ {
		case evtPong, evtAck, evtErr, evtStatus:
			select {
			case d.respCh <- reply{typ, pl}:
			default: // nobody waiting — stale, drop
			}
		case evtScan:
			select {
			case d.scanCh <- reply{typ, pl}:
			default: // nobody waiting — stale, drop
			}
		case evtLog: // diagnostics; ignore
		}
	}
}

func (d *Device) write(frame []byte) error {
	d.writeMu.Lock()
	defer d.writeMu.Unlock()
	_, err := d.t.Write(frame)
	return err
}

func (d *Device) request(typ byte, payload []byte, timeout time.Duration) (reply, error) {
	d.cmdMu.Lock()
	defer d.cmdMu.Unlock()
	for { // drain stale replies
		select {
		case <-d.respCh:
		default:
			goto send
		}
	}
send:
	if err := d.write(encodeFrame(typ, payload)); err != nil {
		return reply{}, err
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case r := <-d.respCh:
			switch r.typ {
			case evtErr:
				code := byte(0)
				if len(r.pl) > 0 {
					code = r.pl[0]
				}
				return reply{}, fmt.Errorf("device error 0x%02x", code)
			case evtAck:
				if len(r.pl) > 0 && r.pl[0] == typ {
					return r, nil
				}
				// ack for something else; keep waiting
			default: // PONG / STATUS
				return r, nil
			}
		case <-timer.C:
			return reply{}, errors.New("timeout waiting for reply")
		}
	}
}

func (d *Device) Ping() (Info, error) {
	r, err := d.request(cmdPing, nil, 2*time.Second)
	if err != nil {
		return Info{}, err
	}
	if len(r.pl) < 4 {
		return Info{}, errors.New("short pong")
	}
	return Info{
		FW:           uint16(r.pl[0]) | uint16(r.pl[1])<<8,
		Proto:        r.pl[2],
		MaxIEPayload: r.pl[3],
		Name:         string(r.pl[4:]), // identity name, if provisioned
	}, nil
}

func (d *Device) SetChannel(ch uint8) error {
	_, err := d.request(cmdSetChannel, []byte{ch}, time.Second)
	return err
}
func (d *Device) SetRate(r Rate) error {
	_, err := d.request(cmdSetRate, []byte{byte(r)}, time.Second)
	return err
}
func (d *Device) SetBandwidth(bw uint8) error {
	_, err := d.request(cmdSetBW, []byte{bw}, time.Second)
	return err
}
func (d *Device) SetTxPower(quarterDBm uint8) error {
	_, err := d.request(cmdSetTxPower, []byte{quarterDBm}, time.Second)
	return err
}
func (d *Device) Stop() error {
	_, err := d.request(cmdStop, nil, time.Second)
	return err
}

// SetIdentity provisions the base's memorized name (persisted to NVS). Max 31
// bytes; the tool then recognises this base by that name across reconnects.
func (d *Device) SetIdentity(name string) error {
	if len(name) > 31 {
		name = name[:31]
	}
	_, err := d.request(cmdSetIdentity, []byte(name), time.Second)
	return err
}

// Send is fire-and-forget: wrap a tagged vendor-IE payload (from the Build*
// packet builders) and write it. No reply.
func (d *Device) Send(iePayload []byte, repeat uint16) error {
	pl := make([]byte, 0, 2+len(iePayload))
	pl = append(pl, byte(repeat), byte(repeat>>8))
	pl = append(pl, iePayload...)
	return d.write(encodeFrame(cmdSend, pl))
}

func (d *Device) SetKeepalive(iePayload []byte, intervalMS uint16) error {
	pl := make([]byte, 0, 2+len(iePayload))
	pl = append(pl, byte(intervalMS), byte(intervalMS>>8))
	pl = append(pl, iePayload...)
	_, err := d.request(cmdSetKeepalive, pl, time.Second)
	return err
}

func (d *Device) Status() (Status, error) {
	r, err := d.request(cmdGetStatus, nil, time.Second)
	if err != nil {
		return Status{}, err
	}
	return parseStatus(r.pl), nil
}

// scanChanBounds mirrors the firmware's CMD_SCAN argument clamps so the client
// contract matches what the device actually does.
const (
	scanChanMin    = 1
	scanChanMax    = 14
	scanDwellMinMS = 100
	scanDwellMaxMS = 5000
)

// Scan surveys channels start..end (inclusive, clamped to 1..14) for dwellMs
// each, returning one ChannelScan per channel. The firmware runs the survey
// synchronously in its hostlink task: the radio hops away from the serving
// channel for the whole scan, so bulbs on it miss updates for ≈ dwellMs ×
// (end-start+1) — keep dwell short and scan outside show moments.
func (d *Device) Scan(start, end uint8, dwellMs uint16) ([]ChannelScan, error) {
	start = ClampScanChan(start)
	end = ClampScanChan(end)
	if start > end {
		return nil, errors.New("scan: start > end after clamping")
	}
	dwellMs = ClampScanDwell(dwellMs)

	d.cmdMu.Lock()
	defer d.cmdMu.Unlock()
	for { // drain stale replies from a previous run (both channels)
		select {
		case <-d.scanCh:
		case <-d.respCh:
		default:
			goto send
		}
	}
send:
	pl := []byte{start, end, byte(dwellMs), byte(dwellMs >> 8)}
	if err := d.write(encodeFrame(cmdScan, pl)); err != nil {
		return nil, err
	}
	count := int(end) - int(start) + 1
	timeout := time.Duration(dwellMs)*time.Millisecond*time.Duration(count) + 2*time.Second
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	out := make([]ChannelScan, 0, count)
	for {
		select {
		case r := <-d.scanCh:
			if r.typ == evtScan {
				out = append(out, parseScan(r.pl))
				// Firmware emits exactly one EVT_SCAN per channel before the
				// ACK, so a full set is the completion signal. Waiting on the
				// ACK instead races this select: the ACK (respCh) can win over
				// still-queued events (scanCh) and truncate the results.
				if len(out) == count {
					return out, nil
				}
			} // stray non-scan on this channel: ignore
		case r := <-d.respCh:
			switch r.typ {
			case evtErr:
				code := byte(0)
				if len(r.pl) > 0 {
					code = r.pl[0]
				}
				return nil, fmt.Errorf("device error 0x%02x", code)
			case evtAck:
				// Consumed: with cmdMu held, only this command's reply can be on
				// respCh, and all events arriving led us to return above. Fewer
				// events means a truncated run — keep waiting (timeout bounds it).
			}
		case <-timer.C:
			return nil, errors.New("timeout waiting for scan results")
		}
	}
}

func ClampScanChan(ch uint8) uint8 {
	if ch < scanChanMin {
		return scanChanMin
	}
	if ch > scanChanMax {
		return scanChanMax
	}
	return ch
}

func ClampScanDwell(d uint16) uint16 {
	if d < scanDwellMinMS {
		return scanDwellMinMS
	}
	if d > scanDwellMaxMS {
		return scanDwellMaxMS
	}
	return d
}

// Close stops the read loop and closes the transport. Output still queued for
// the device is thrown away first: on macOS, closing a serial port waits for
// its output to drain, which never happens once the device is unplugged.
func (d *Device) Close() error {
	select {
	case <-d.closed:
	default:
		close(d.closed)
	}
	if f, ok := d.t.(interface{ ResetOutputBuffer() error }); ok {
		_ = f.ResetOutputBuffer()
	}
	return d.t.Close()
}

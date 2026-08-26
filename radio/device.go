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
	OnError func(error) // optional: called when the read loop dies (e.g. unplug)
}

func NewDevice(t io.ReadWriteCloser) *Device {
	d := &Device{t: t, respCh: make(chan reply, 4), closed: make(chan struct{})}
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

func (d *Device) Close() error {
	select {
	case <-d.closed:
	default:
		close(d.closed)
	}
	return d.t.Close()
}

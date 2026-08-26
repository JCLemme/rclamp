package radio

import (
	"bufio"
	"io"
)

// Framing matches the firmware (main/framing.c, protocol_cmd.h):
//   message = [type][payload][crc16-le]  (CRC16-CCITT over type+payload)
//   then COBS-encoded and terminated with a single 0x00 byte.

func crc16(data []byte) uint16 {
	crc := uint16(0xFFFF)
	for _, b := range data {
		crc ^= uint16(b) << 8
		for i := 0; i < 8; i++ {
			if crc&0x8000 != 0 {
				crc = (crc << 1) ^ 0x1021
			} else {
				crc <<= 1
			}
		}
	}
	return crc
}

// cobsEncode encodes src; the caller appends the 0x00 delimiter.
func cobsEncode(src []byte) []byte {
	dst := make([]byte, 1, len(src)+len(src)/254+2) // dst[0] = first code byte
	codeIdx := 0
	code := byte(1)
	for _, b := range src {
		if b == 0 {
			dst[codeIdx] = code
			codeIdx = len(dst)
			dst = append(dst, 0)
			code = 1
		} else {
			dst = append(dst, b)
			code++
			if code == 0xFF {
				dst[codeIdx] = code
				codeIdx = len(dst)
				dst = append(dst, 0)
				code = 1
			}
		}
	}
	dst[codeIdx] = code
	return dst
}

func cobsDecode(src []byte) []byte {
	dst := make([]byte, 0, len(src))
	i := 0
	for i < len(src) {
		code := src[i]
		i++
		if code == 0 {
			return nil
		}
		for k := byte(1); k < code; k++ {
			if i >= len(src) {
				return nil
			}
			dst = append(dst, src[i])
			i++
		}
		if code != 0xFF && i < len(src) {
			dst = append(dst, 0)
		}
	}
	return dst
}

func encodeFrame(typ byte, payload []byte) []byte {
	msg := make([]byte, 0, 1+len(payload)+2)
	msg = append(msg, typ)
	msg = append(msg, payload...)
	c := crc16(msg)
	msg = append(msg, byte(c), byte(c>>8))
	return append(cobsEncode(msg), 0x00)
}

// frameReader pulls decoded, CRC-checked (type, payload) frames off a stream,
// silently skipping malformed ones.
type frameReader struct{ r *bufio.Reader }

func newFrameReader(r io.Reader) *frameReader { return &frameReader{bufio.NewReader(r)} }

func (fr *frameReader) next() (byte, []byte, error) {
	for {
		raw, err := fr.r.ReadBytes(0x00)
		if err != nil {
			return 0, nil, err
		}
		raw = raw[:len(raw)-1] // strip delimiter
		if len(raw) == 0 {
			continue
		}
		dec := cobsDecode(raw)
		if len(dec) < 3 {
			continue
		}
		got := uint16(dec[len(dec)-2]) | uint16(dec[len(dec)-1])<<8
		if crc16(dec[:len(dec)-2]) != got {
			continue
		}
		return dec[0], dec[1 : len(dec)-2], nil
	}
}

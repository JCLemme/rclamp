package sandbox

// Text decoding for the platform's TextDecoder and TextDecoderStream
// (web/encoding.js): every encoding of the WHATWG Encoding Standard, decoded
// here by the standard's own algorithms over its own index tables
// (web/encoding/, vendored from github.com/whatwg/encoding).
//
// A decoder's state lives in JS, in a small SharedArrayBuffer of int32s the
// prelude-side object owns, so nothing here outlives a TextDecoder the shader
// drops mid-stream. Every state is laid out so that all zeros is a fresh
// decoder. The I/O queue lives in JS too: a call decodes the bytes it is
// given, and only a fatal error leaves any behind (handed back to JS, which
// queues them for the next call, as the standard's I/O queue would keep them).

import (
	_ "embed"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"unicode/utf8"

	v8 "github.com/tommie/v8go"
)

//go:embed web/encoding/encodings.json
var encodingsJSON []byte

//go:embed web/encoding/indexes.json
var indexesJSON []byte

// stateWords is the int32 length of a decoder's state buffer: decoder state
// in [0, 6), and [6] the count of bytes a fatal error left in the input
// buffer for the next call.
const stateWords = 8

var (
	labelsOnce sync.Once
	labels     map[string]string // label → encoding name, lowercased

	indexesOnce sync.Once
	indexes     map[string][]int32 // index name → code point per pointer, -1 for none
	gbRanges    [][2]int32         // index gb18030 ranges: (pointer, code point)
)

func loadLabels() {
	var groups []struct {
		Encodings []struct {
			Name   string   `json:"name"`
			Labels []string `json:"labels"`
		} `json:"encodings"`
	}
	if err := json.Unmarshal(encodingsJSON, &groups); err != nil {
		panic("encodings.json: " + err.Error())
	}
	labels = map[string]string{}
	for _, g := range groups {
		for _, e := range g.Encodings {
			for _, l := range e.Labels {
				labels[l] = asciiLower(e.Name)
			}
		}
	}
}

func loadIndexes() {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(indexesJSON, &raw); err != nil {
		panic("indexes.json: " + err.Error())
	}
	indexes = map[string][]int32{}
	for name, m := range raw {
		if name == "gb18030-ranges" { // (pointer, code point) pairs
			if err := json.Unmarshal(m, &gbRanges); err != nil {
				panic("indexes.json " + name + ": " + err.Error())
			}
			continue
		}
		var ps []*int64
		if err := json.Unmarshal(m, &ps); err != nil {
			panic("indexes.json " + name + ": " + err.Error())
		}
		idx := make([]int32, len(ps))
		for i, p := range ps {
			idx[i] = -1
			if p != nil {
				idx[i] = int32(*p)
			}
		}
		indexes[name] = idx
	}
}

// encodingFor is the standard's "get an encoding" for a label: ASCII
// whitespace trimmed, matched ASCII case-insensitively. "" if none.
func encodingFor(label string) string {
	labelsOnce.Do(loadLabels)
	return labels[asciiLower(strings.Trim(label, "\t\n\f\r "))]
}

func asciiLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if 'A' <= c && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	return string(b)
}

// indexCodePoint is "the index code point for pointer in index": -1 for none.
func indexCodePoint(name string, pointer int) rune {
	indexesOnce.Do(loadIndexes)
	idx := indexes[name]
	if pointer < 0 || pointer >= len(idx) {
		return -1
	}
	return rune(idx[pointer])
}

// gb18030RangesCodePoint is "the index gb18030 ranges code point" for pointer.
func gb18030RangesCodePoint(pointer int) rune {
	if (pointer > 39419 && pointer < 189000) || pointer > 1237575 {
		return -1
	}
	if pointer == 7457 {
		return 0xE7C7
	}
	indexesOnce.Do(loadIndexes)
	offset, cpOffset := int32(0), int32(0)
	for _, r := range gbRanges {
		if r[0] > int32(pointer) {
			break
		}
		offset, cpOffset = r[0], r[1]
	}
	return rune(cpOffset + int32(pointer) - offset)
}

// --- the decode loop ---

const eoq = -1 // end-of-queue

// result kinds a handler returns (the standard's finished/continue/error, or
// one or two code points).
const (
	rFinished = iota
	rContinue
	rError
	rCode
)

type result struct {
	kind    int
	cp, cp2 rune // cp2 is -1 unless a second code point follows (Big5)
}

func code(cp rune) result       { return result{kind: rCode, cp: cp, cp2: -1} }
func code2(cp, cp2 rune) result { return result{kind: rCode, cp: cp, cp2: cp2} }

var (
	finished = result{kind: rFinished}
	cont     = result{kind: rContinue}
	failed   = result{kind: rError}
)

// ioQueue is the standard's I/O queue of bytes over one call's input, with
// restored bytes in front.
type ioQueue struct {
	front []byte
	in    []byte
	pos   int
}

func (q *ioQueue) read() int {
	if len(q.front) > 0 {
		b := q.front[0]
		q.front = q.front[1:]
		return int(b)
	}
	if q.pos < len(q.in) {
		q.pos++
		return int(q.in[q.pos-1])
	}
	return eoq
}

// restore puts bytes back at the front of the queue, in order.
func (q *ioQueue) restore(bs ...int) {
	f := make([]byte, 0, len(bs)+len(q.front))
	for _, b := range bs {
		f = append(f, byte(b))
	}
	q.front = append(f, q.front...)
}

// left is what the queue still holds.
func (q *ioQueue) left() []byte {
	return append(append([]byte(nil), q.front...), q.in[q.pos:]...)
}

// decoder is one encoding's decoder handler over the shared int32 state.
type decoder func(s []int32, q *ioQueue, b int) result

func decoderFor(name string) decoder {
	switch name {
	case "utf-8":
		return utf8Decoder
	case "gbk", "gb18030":
		return gb18030Decoder
	case "big5":
		return big5Decoder
	case "euc-jp":
		return eucJPDecoder
	case "iso-2022-jp":
		return iso2022JPDecoder
	case "shift_jis":
		return shiftJISDecoder
	case "euc-kr":
		return eucKRDecoder
	case "utf-16be":
		return func(s []int32, q *ioQueue, b int) result { return utf16Decoder(s, q, b, true) }
	case "utf-16le":
		return func(s []int32, q *ioQueue, b int) result { return utf16Decoder(s, q, b, false) }
	case "x-user-defined":
		return xUserDefinedDecoder
	case "replacement", "":
		return nil
	}
	index := name
	if index == "iso-8859-8-i" {
		index = "iso-8859-8" // the same index; the name differs for layout reasons
	}
	return func(s []int32, q *ioQueue, b int) result { return singleByteDecoder(index, b) }
}

var errFatal = errors.New("fatal")

// decodeBytes runs the standard's decode loop: in over the state s, through
// end-of-queue when flush (a non-stream decode() or a stream's flush). A
// fatal error stops it with errFatal and the bytes the queue still holds.
func decodeBytes(name string, s []int32, in []byte, flush, fatal bool) (string, []byte, error) {
	// Fast path: a fresh UTF-8 decoder over valid UTF-8 decodes to itself.
	if name == "utf-8" && s[0] == 0 && s[1] == 0 && s[2] == 0 && s[3] == 0 && s[4] == 0 && utf8.Valid(in) {
		return string(in), nil, nil
	}
	d := decoderFor(name)
	if d == nil {
		return "", nil, errors.New("unsupported encoding " + name)
	}
	var out strings.Builder
	out.Grow(len(in))
	q := &ioQueue{in: in}
	for {
		b := q.read()
		if b == eoq && !flush {
			return out.String(), nil, nil
		}
		r := d(s, q, b)
		switch r.kind {
		case rFinished:
			return out.String(), nil, nil
		case rError:
			if fatal {
				return "", q.left(), errFatal
			}
			out.WriteRune(0xFFFD)
		case rCode:
			out.WriteRune(r.cp)
			if r.cp2 >= 0 {
				out.WriteRune(r.cp2)
			}
		}
	}
}

func isASCII(b int) bool         { return 0 <= b && b <= 0x7F }
func between(b, lo, hi int) bool { return lo <= b && b <= hi }

// --- decoders, as the Encoding Standard specifies them ---

// UTF-8: s[0] code point, s[1] bytes seen, s[2] bytes needed,
// s[3] = lower boundary − 0x80, s[4] = 0xBF − upper boundary.
func utf8Decoder(s []int32, q *ioQueue, b int) result {
	lower, upper := int(s[3])+0x80, 0xBF-int(s[4])
	if b == eoq {
		if s[2] != 0 {
			s[2] = 0
			return failed
		}
		return finished
	}
	if s[2] == 0 {
		switch {
		case between(b, 0x00, 0x7F):
			return code(rune(b))
		case between(b, 0xC2, 0xDF):
			s[2], s[0] = 1, int32(b&0x1F)
		case between(b, 0xE0, 0xEF):
			if b == 0xE0 {
				s[3] = 0xA0 - 0x80
			}
			if b == 0xED {
				s[4] = 0xBF - 0x9F
			}
			s[2], s[0] = 2, int32(b&0xF)
		case between(b, 0xF0, 0xF4):
			if b == 0xF0 {
				s[3] = 0x90 - 0x80
			}
			if b == 0xF4 {
				s[4] = 0xBF - 0x8F
			}
			s[2], s[0] = 3, int32(b&0x7)
		default:
			return failed
		}
		return cont
	}
	if !between(b, lower, upper) {
		s[0], s[1], s[2], s[3], s[4] = 0, 0, 0, 0, 0
		q.restore(b)
		return failed
	}
	s[3], s[4] = 0, 0
	s[0] = s[0]<<6 | int32(b&0x3F)
	s[1]++
	if s[1] != s[2] {
		return cont
	}
	cp := s[0]
	s[0], s[1], s[2] = 0, 0, 0
	return code(rune(cp))
}

func singleByteDecoder(index string, b int) result {
	if b == eoq {
		return finished
	}
	if isASCII(b) {
		return code(rune(b))
	}
	if cp := indexCodePoint(index, b-0x80); cp >= 0 {
		return code(cp)
	}
	return failed
}

// gb18030 (and GBK): s[0] first, s[1] second, s[2] third.
func gb18030Decoder(s []int32, q *ioQueue, b int) result {
	first, second, third := int(s[0]), int(s[1]), int(s[2])
	if b == eoq {
		if first == 0 && second == 0 && third == 0 {
			return finished
		}
		s[0], s[1], s[2] = 0, 0, 0
		return failed
	}
	if third != 0 {
		if !between(b, 0x30, 0x39) {
			q.restore(second, third, b)
			s[0], s[1], s[2] = 0, 0, 0
			return failed
		}
		cp := gb18030RangesCodePoint((first-0x81)*(10*126*10) + (second-0x30)*(10*126) + (third-0x81)*10 + b - 0x30)
		s[0], s[1], s[2] = 0, 0, 0
		if cp < 0 {
			return failed
		}
		return code(cp)
	}
	if second != 0 {
		if between(b, 0x81, 0xFE) {
			s[2] = int32(b)
			return cont
		}
		q.restore(second, b)
		s[0], s[1] = 0, 0
		return failed
	}
	if first != 0 {
		if between(b, 0x30, 0x39) {
			s[1] = int32(b)
			return cont
		}
		leading := first
		s[0] = 0
		offset := 0x41
		if b < 0x7F {
			offset = 0x40
		}
		cp := rune(-1)
		if between(b, 0x40, 0x7E) || between(b, 0x80, 0xFE) {
			cp = indexCodePoint("gb18030", (leading-0x81)*190+(b-offset))
		}
		if cp >= 0 {
			return code(cp)
		}
		if isASCII(b) {
			q.restore(b)
		}
		return failed
	}
	switch {
	case isASCII(b):
		return code(rune(b))
	case b == 0x80:
		return code(0x20AC)
	case between(b, 0x81, 0xFE):
		s[0] = int32(b)
		return cont
	}
	return failed
}

// Big5: s[0] leading.
func big5Decoder(s []int32, q *ioQueue, b int) result {
	if b == eoq {
		if s[0] != 0 {
			s[0] = 0
			return failed
		}
		return finished
	}
	if s[0] != 0 {
		leading := int(s[0])
		s[0] = 0
		pointer := -1
		offset := 0x62
		if b < 0x7F {
			offset = 0x40
		}
		if between(b, 0x40, 0x7E) || between(b, 0xA1, 0xFE) {
			pointer = (leading-0x81)*157 + (b - offset)
		}
		switch pointer {
		case 1133:
			return code2(0x00CA, 0x0304)
		case 1135:
			return code2(0x00CA, 0x030C)
		case 1164:
			return code2(0x00EA, 0x0304)
		case 1166:
			return code2(0x00EA, 0x030C)
		}
		if cp := indexCodePoint("big5", pointer); pointer >= 0 && cp >= 0 {
			return code(cp)
		}
		if isASCII(b) {
			q.restore(b)
		}
		return failed
	}
	switch {
	case isASCII(b):
		return code(rune(b))
	case between(b, 0x81, 0xFE):
		s[0] = int32(b)
		return cont
	}
	return failed
}

// EUC-JP: s[0] jis0212 (0/1), s[1] leading.
func eucJPDecoder(s []int32, q *ioQueue, b int) result {
	leading := int(s[1])
	if b == eoq {
		if leading != 0 {
			s[1] = 0
			return failed
		}
		return finished
	}
	if leading == 0x8E && between(b, 0xA1, 0xDF) {
		s[1] = 0
		return code(rune(0xFF61 - 0xA1 + b))
	}
	if leading == 0x8F && between(b, 0xA1, 0xFE) {
		s[0], s[1] = 1, int32(b)
		return cont
	}
	if leading != 0 {
		s[1] = 0
		cp := rune(-1)
		if between(leading, 0xA1, 0xFE) && between(b, 0xA1, 0xFE) {
			index := "jis0208"
			if s[0] != 0 {
				index = "jis0212"
			}
			cp = indexCodePoint(index, (leading-0xA1)*94+b-0xA1)
		}
		s[0] = 0
		if cp >= 0 {
			return code(cp)
		}
		if isASCII(b) {
			q.restore(b)
		}
		return failed
	}
	switch {
	case isASCII(b):
		return code(rune(b))
	case b == 0x8E || b == 0x8F || between(b, 0xA1, 0xFE):
		s[1] = int32(b)
		return cont
	}
	return failed
}

// ISO-2022-JP states, ASCII first so a zeroed state is a fresh decoder.
const (
	jpASCII = iota
	jpRoman
	jpKatakana
	jpLeadingByte
	jpTrailingByte
	jpEscapeStart
	jpEscape
)

// ISO-2022-JP: s[0] decoder state, s[1] decoder output state, s[2] leading,
// s[3] output (0/1).
func iso2022JPDecoder(s []int32, q *ioQueue, b int) result {
	switch s[0] {
	case jpASCII, jpRoman, jpKatakana, jpLeadingByte:
		if b == 0x1B {
			s[0] = jpEscapeStart
			return cont
		}
		if b == eoq {
			return finished
		}
		s[3] = 0
		switch s[0] {
		case jpASCII:
			if between(b, 0x00, 0x7F) && b != 0x0E && b != 0x0F {
				return code(rune(b))
			}
		case jpRoman:
			switch {
			case b == 0x5C:
				return code(0x00A5)
			case b == 0x7E:
				return code(0x203E)
			case between(b, 0x00, 0x7F) && b != 0x0E && b != 0x0F:
				return code(rune(b))
			}
		case jpKatakana:
			if between(b, 0x21, 0x5F) {
				return code(rune(0xFF61 - 0x21 + b))
			}
		case jpLeadingByte:
			if between(b, 0x21, 0x7E) {
				s[2], s[0] = int32(b), jpTrailingByte
				return cont
			}
		}
		return failed
	case jpTrailingByte:
		if b == 0x1B {
			s[0] = jpEscapeStart
			return failed
		}
		s[0] = jpLeadingByte
		if between(b, 0x21, 0x7E) {
			if cp := indexCodePoint("jis0208", (int(s[2])-0x21)*94+b-0x21); cp >= 0 {
				return code(cp)
			}
		}
		return failed
	case jpEscapeStart:
		if b == 0x24 || b == 0x28 {
			s[2], s[0] = int32(b), jpEscape
			return cont
		}
		if b != eoq {
			q.restore(b)
		}
		s[3], s[0] = 0, s[1]
		return failed
	case jpEscape:
		leading := int(s[2])
		s[2] = 0
		state := int32(-1)
		switch {
		case leading == 0x28 && b == 0x42:
			state = jpASCII
		case leading == 0x28 && b == 0x4A:
			state = jpRoman
		case leading == 0x28 && b == 0x49:
			state = jpKatakana
		case leading == 0x24 && (b == 0x40 || b == 0x42):
			state = jpLeadingByte
		}
		if state >= 0 {
			s[0], s[1] = state, state
			output := s[3]
			s[3] = 1
			if output == 0 {
				return cont
			}
			return failed
		}
		if b == eoq {
			q.restore(leading)
		} else {
			q.restore(leading, b)
		}
		s[3], s[0] = 0, s[1]
		return failed
	}
	return failed
}

// Shift_JIS: s[0] leading.
func shiftJISDecoder(s []int32, q *ioQueue, b int) result {
	if b == eoq {
		if s[0] != 0 {
			s[0] = 0
			return failed
		}
		return finished
	}
	if s[0] != 0 {
		leading := int(s[0])
		s[0] = 0
		pointer := -1
		offset := 0x41
		if b < 0x7F {
			offset = 0x40
		}
		leadingOffset := 0xC1
		if leading < 0xA0 {
			leadingOffset = 0x81
		}
		if between(b, 0x40, 0x7E) || between(b, 0x80, 0xFC) {
			pointer = (leading-leadingOffset)*188 + b - offset
		}
		if between(pointer, 8836, 10715) {
			return code(rune(0xE000 - 8836 + pointer))
		}
		if cp := indexCodePoint("jis0208", pointer); pointer >= 0 && cp >= 0 {
			return code(cp)
		}
		if isASCII(b) {
			q.restore(b)
		}
		return failed
	}
	switch {
	case isASCII(b) || b == 0x80:
		return code(rune(b))
	case between(b, 0xA1, 0xDF):
		return code(rune(0xFF61 - 0xA1 + b))
	case between(b, 0x81, 0x9F) || between(b, 0xE0, 0xFC):
		s[0] = int32(b)
		return cont
	}
	return failed
}

// EUC-KR: s[0] leading.
func eucKRDecoder(s []int32, q *ioQueue, b int) result {
	if b == eoq {
		if s[0] != 0 {
			s[0] = 0
			return failed
		}
		return finished
	}
	if s[0] != 0 {
		leading := int(s[0])
		s[0] = 0
		cp := rune(-1)
		if between(b, 0x41, 0xFE) {
			cp = indexCodePoint("euc-kr", (leading-0x81)*190+(b-0x41))
		}
		if cp >= 0 {
			return code(cp)
		}
		if isASCII(b) {
			q.restore(b)
		}
		return failed
	}
	switch {
	case isASCII(b):
		return code(rune(b))
	case between(b, 0x81, 0xFE):
		s[0] = int32(b)
		return cont
	}
	return failed
}

// Shared UTF-16: s[0] leading byte + 1 (0 = null), s[1] leading surrogate
// (0 = null; a surrogate is never 0).
func utf16Decoder(s []int32, q *ioQueue, b int, be bool) result {
	if b == eoq {
		if s[0] != 0 || s[1] != 0 {
			s[0], s[1] = 0, 0
			return failed
		}
		return finished
	}
	if s[0] == 0 {
		s[0] = int32(b) + 1
		return cont
	}
	leadingByte := int(s[0]) - 1
	unit := b<<8 + leadingByte
	if be {
		unit = leadingByte<<8 + b
	}
	s[0] = 0
	if s[1] != 0 {
		leadingSurrogate := int(s[1])
		s[1] = 0
		if between(unit, 0xDC00, 0xDFFF) {
			return code(rune(0x10000 + (leadingSurrogate-0xD800)<<10 + (unit - 0xDC00)))
		}
		b1, b2 := unit>>8, unit&0xFF
		if be {
			q.restore(b1, b2)
		} else {
			q.restore(b2, b1)
		}
		return failed
	}
	if between(unit, 0xD800, 0xDBFF) {
		s[1] = int32(unit)
		return cont
	}
	if between(unit, 0xDC00, 0xDFFF) {
		return failed
	}
	return code(rune(unit))
}

func xUserDefinedDecoder(s []int32, q *ioQueue, b int) result {
	if b == eoq {
		return finished
	}
	if isASCII(b) {
		return code(rune(b))
	}
	return code(rune(0xF780 + b - 0x80))
}

// --- bridges ---

// encodingNameCallback implements __arclamp_encoding_name(label): the
// encoding's lowercase name, or null if the label names none.
func (r *Runner) encodingNameCallback(info *v8.FunctionCallbackInfo) (*v8.Value, error) {
	args := info.Args()
	if len(args) == 0 {
		return v8.Null(r.iso), nil
	}
	name := encodingFor(args[0].String())
	if name == "" {
		return v8.Null(r.iso), nil
	}
	return v8.NewValue(r.iso, name)
}

// textDecodeCallback implements __arclamp_text_decode(name, buf, n, state,
// flush, fatal): decodes buf[0, n) (SharedArrayBuffer) with the decoder state
// in state (a SharedArrayBuffer of stateWords int32s) and returns the string.
// On a fatal error it writes the bytes the I/O queue still holds back into
// buf, their count into state[6], and throws a TypeError.
func (r *Runner) textDecodeCallback(info *v8.FunctionCallbackInfo) (*v8.Value, error) {
	args := info.Args()
	if len(args) < 6 || !args[1].IsSharedArrayBuffer() || !args[3].IsSharedArrayBuffer() {
		return nil, r.typeError("text decode: bad arguments")
	}
	name := args[0].String()
	buf, releaseBuf, err := args[1].SharedArrayBufferGetContents()
	if err != nil {
		return nil, r.typeError("text decode: " + err.Error())
	}
	defer releaseBuf()
	n := int(args[2].Integer())
	if n < 0 || n > len(buf) {
		return nil, r.typeError("text decode: length out of range")
	}
	sb, releaseState, err := args[3].SharedArrayBufferGetContents()
	if err != nil || len(sb) < 4*stateWords {
		return nil, r.typeError("text decode: bad state")
	}
	defer releaseState()
	var s [stateWords]int32
	for i := range s {
		s[i] = int32(uint32(sb[4*i]) | uint32(sb[4*i+1])<<8 | uint32(sb[4*i+2])<<16 | uint32(sb[4*i+3])<<24)
	}
	out, left, err := decodeBytes(name, s[:6], append([]byte(nil), buf[:n]...), args[4].Boolean(), args[5].Boolean())
	s[6] = 0
	if err == errFatal {
		s[6] = int32(copy(buf, left))
	}
	for i, w := range s {
		u := uint32(w)
		sb[4*i], sb[4*i+1], sb[4*i+2], sb[4*i+3] = byte(u), byte(u>>8), byte(u>>16), byte(u>>24)
	}
	if err == errFatal {
		return nil, r.typeError("The encoded data was not valid for encoding " + name)
	}
	if err != nil {
		return nil, r.typeError(err.Error())
	}
	return v8.NewValue(r.iso, out)
}

package sandbox

import (
	"fmt"
	"strings"
	"testing"
)

func decodeAll(t *testing.T, name string, in []byte) string {
	t.Helper()
	var s [stateWords]int32
	out, _, err := decodeBytes(name, s[:6], in, true, false)
	if err != nil {
		t.Fatalf("%s % x: %v", name, in, err)
	}
	return out
}

// decodeSplit decodes in as a stream split after every byte, then flushes.
func decodeSplit(t *testing.T, name string, in []byte) string {
	t.Helper()
	var s [stateWords]int32
	var out strings.Builder
	for i := range in {
		part, _, err := decodeBytes(name, s[:6], in[i:i+1], false, false)
		if err != nil {
			t.Fatal(err)
		}
		out.WriteString(part)
	}
	last, _, _ := decodeBytes(name, s[:6], nil, true, false)
	return out.String() + last
}

func TestEncodingLabels(t *testing.T) {
	for label, want := range map[string]string{
		"utf8":              "utf-8",
		" \t UTF-8\n":       "utf-8",
		"latin1":            "windows-1252",
		"ascii":             "windows-1252",
		"iso-8859-1":        "windows-1252",
		"sjis":              "shift_jis",
		"x-sjis":            "shift_jis",
		"gb2312":            "gbk",
		"iso-2022-kr":       "replacement",
		"utf-16":            "utf-16le",
		"csiso88598i":       "iso-8859-8-i",
		"x-user-defined":    "x-user-defined",
		"unicode-1-1-utf-8": "utf-8",
		"utf-32":            "",
		"utf-8\u0000":       "",
		"\u00A0utf-8":       "", // not ASCII whitespace
		"UTF-\u212A":        "", // only ASCII case folds
	} {
		if got := encodingFor(label); got != want {
			t.Errorf("encodingFor(%q) = %q, want %q", label, got, want)
		}
	}
}

// TestEncodingIndexes decodes every pointer of every index through each
// encoding that uses it, as the decoder algorithms compute pointers.
func TestEncodingIndexes(t *testing.T) {
	indexesOnce.Do(loadIndexes)
	check := func(name string, in []byte, want string) {
		t.Helper()
		if got := decodeAll(t, name, in); got != want {
			t.Fatalf("%s % x = %q (%U), want %q (%U)", name, in, got, []rune(got), want, []rune(want))
		}
	}
	for _, name := range []string{"ibm866", "iso-8859-2", "iso-8859-8", "koi8-u", "macintosh", "windows-874", "windows-1252", "windows-1258", "x-mac-cyrillic"} {
		for p, cp := range indexes[name] {
			want := "\uFFFD"
			if cp >= 0 {
				want = string(rune(cp))
			}
			check(name, []byte{byte(0x80 + p)}, want)
		}
	}
	for p, cp := range indexes["gb18030"] {
		if cp < 0 {
			continue
		}
		trail := p % 190
		if trail < 0x3F {
			trail += 0x40
		} else {
			trail += 0x41
		}
		check("gb18030", []byte{byte(p/190 + 0x81), byte(trail)}, string(rune(cp)))
		check("gbk", []byte{byte(p/190 + 0x81), byte(trail)}, string(rune(cp)))
	}
	special := map[int]string{1133: "\u00CA\u0304", 1135: "\u00CA\u030C", 1164: "\u00EA\u0304", 1166: "\u00EA\u030C"}
	for p, cp := range indexes["big5"] {
		want := special[p]
		if want == "" {
			if cp < 0 {
				continue
			}
			want = string(rune(cp))
		}
		trail := p % 157
		if trail < 0x3F {
			trail += 0x40
		} else {
			trail += 0x62
		}
		check("big5", []byte{byte(p/157 + 0x81), byte(trail)}, want)
	}
	for p, cp := range indexes["euc-kr"] {
		if cp >= 0 {
			check("euc-kr", []byte{byte(p/190 + 0x81), byte(p%190 + 0x41)}, string(rune(cp)))
		}
	}
	for p, cp := range indexes["jis0208"] {
		if cp < 0 {
			continue
		}
		if p < 94*94 {
			check("euc-jp", []byte{byte(p/94 + 0xA1), byte(p%94 + 0xA1)}, string(rune(cp)))
			if p/94+0x21 <= 0x7E {
				check("iso-2022-jp", []byte{0x1B, '$', 'B', byte(p/94 + 0x21), byte(p%94 + 0x21)}, string(rune(cp)))
			}
		}
		if p >= 8836 && p <= 10715 {
			continue // Shift_JIS decodes these as EUDC (below)
		}
		lead := p / 188
		if lead < 0x1F {
			lead += 0x81
		} else {
			lead += 0xC1
		}
		trail := p % 188
		if trail < 0x3F {
			trail += 0x40
		} else {
			trail += 0x41
		}
		check("shift_jis", []byte{byte(lead), byte(trail)}, string(rune(cp)))
	}
	check("shift_jis", []byte{0xF0, 0x40}, "\uE000") // pointer 8836
	for p, cp := range indexes["jis0212"] {
		if cp >= 0 {
			check("euc-jp", []byte{0x8F, byte(p/94 + 0xA1), byte(p%94 + 0xA1)}, string(rune(cp)))
		}
	}
	for b := 0x80; b <= 0xFF; b++ {
		check("x-user-defined", []byte{byte(b)}, string(rune(0xF780+b-0x80)))
	}
}

// TestEncodingDecoders covers the four-byte gb18030 ranges, the escape and
// error paths, and that splitting the input at every byte changes nothing.
func TestEncodingDecoders(t *testing.T) {
	cases := []struct {
		name string
		in   []byte
		want string
	}{
		{"utf-8", []byte("h\u20ACllo \U0001F600"), "h\u20ACllo \U0001F600"},
		{"utf-8", []byte{0xF0, 0x9F, 0x98, 0x41}, "\uFFFDA"},
		{"utf-8", []byte{0xED, 0xA0, 0x80}, "\uFFFD\uFFFD\uFFFD"},
		{"utf-8", []byte{0xE0, 0x80, 0x80}, "\uFFFD\uFFFD\uFFFD"},
		{"utf-8", []byte{0xC0, 0x80}, "\uFFFD\uFFFD"},
		{"utf-8", []byte{0xE2, 0x82}, "\uFFFD"},
		{"utf-8", []byte{0xF4, 0x90, 0x80, 0x80}, "\uFFFD\uFFFD\uFFFD\uFFFD"},
		{"gb18030", []byte{0x81, 0x30, 0x81, 0x30}, "\u0080"},
		{"gb18030", []byte{0x90, 0x30, 0x81, 0x30}, "\U00010000"},
		{"gb18030", []byte{0xE3, 0x32, 0x9A, 0x35}, "\U0010FFFF"},
		{"gb18030", []byte{0xE3, 0x32, 0x9A, 0x36}, "\uFFFD"},
		{"gb18030", []byte{0x81, 0x35, 0xF4, 0x37}, "\uE7C7"},
		{"gb18030", []byte{0x80}, "\u20AC"},
		{"gb18030", []byte{0x81, 0x30, 0x41}, "\uFFFD0A"},            // restores second and byte
		{"gb18030", []byte{0x81, 0x30, 0x81, 0x41}, "\uFFFD0\u4E04"}, // restores second, third, byte; 81 41 is then a pair
		{"gb18030", []byte{0x81, 0x7F}, "\uFFFD\u007F"},
		{"gbk", []byte{0x81, 0x30, 0x81, 0x30}, "\u0080"},
		{"big5", []byte{0x81, 0x20}, "\uFFFD "},
		{"big5", []byte{0x88, 0x62, 0x88, 0x64}, "\u00CA\u0304\u00CA\u030C"},
		{"euc-jp", []byte{0x8E, 0xA1}, "\uFF61"},
		{"euc-jp", []byte{0x8F, 0xA1, 0x20}, "\uFFFD "},
		{"euc-jp", []byte{0xA1}, "\uFFFD"},
		{"shift_jis", []byte{0x81, 0x20}, "\uFFFD "},
		{"shift_jis", []byte{0xA1, 0x80, 0x5C}, "\uFF61\u0080\\"},
		{"euc-kr", []byte{0x81, 0x20}, "\uFFFD "},
		{"iso-2022-jp", []byte("\x1b(Jab\\~\x1b(B\\~"), "ab\u00A5\u203E\\~"},
		{"iso-2022-jp", []byte("\x1b(I!_\x1b(B"), "\uFF61\uFF9F"},
		{"iso-2022-jp", []byte("\x1b$B\x1b(Ba"), "\uFFFDa"}, // two escapes in a row
		{"iso-2022-jp", []byte("\x1b$B!"), "\uFFFD"},        // trail byte missing
		{"iso-2022-jp", []byte("\x1b$B!\x1b(Ba"), "\uFFFDa"},
		{"iso-2022-jp", []byte("\x1b("), "\uFFFD("},
		{"iso-2022-jp", []byte("\x1bX"), "\uFFFDX"},
		{"iso-2022-jp", []byte("\x0e"), "\uFFFD"},
		{"utf-16le", []byte{0x41, 0x00, 0x3D, 0xD8, 0x00, 0xDE}, "A\U0001F600"},
		{"utf-16be", []byte{0x00, 0x41, 0xD8, 0x3D, 0xDE, 0x00}, "A\U0001F600"},
		{"utf-16le", []byte{0x00, 0xD8, 0x41, 0x00}, "\uFFFDA"},
		{"utf-16le", []byte{0x00, 0xDC}, "\uFFFD"},
		{"utf-16le", []byte{0x41}, "\uFFFD"},
		{"utf-16le", []byte{0x00, 0xD8}, "\uFFFD"},
		{"windows-1252", []byte{0x80, 0x81, 0x9F}, "\u20AC\u0081\u0178"},
		{"windows-874", []byte{0xDB}, "\uFFFD"},
	}
	for _, c := range cases {
		if got := decodeAll(t, c.name, c.in); got != c.want {
			t.Errorf("%s % x = %+q, want %+q", c.name, c.in, got, c.want)
		}
		if got := decodeSplit(t, c.name, c.in); got != c.want {
			t.Errorf("%s % x split per byte = %+q, want %+q", c.name, c.in, got, c.want)
		}
	}
}

func TestEncodingFatal(t *testing.T) {
	var s [stateWords]int32
	out, left, err := decodeBytes("utf-8", s[:6], []byte{0x61, 0xC0, 0x62}, true, true)
	if err != errFatal || out != "" || fmt.Sprintf("% x", left) != "62" {
		t.Fatalf("fatal utf-8: out %q left % x err %v", out, left, err)
	}
	s = [stateWords]int32{}
	// A Shift_JIS lead byte then an ASCII byte: the ASCII byte is restored, so
	// it is still queued after the error.
	_, left, err = decodeBytes("shift_jis", s[:6], []byte{0x81, 0x20, 0x21}, true, true)
	if err != errFatal || fmt.Sprintf("% x", left) != "20 21" {
		t.Fatalf("fatal shift_jis: left % x err %v", left, err)
	}
	s = [stateWords]int32{}
	if out, _, err := decodeBytes("utf-16le", s[:6], []byte{0x00}, false, true); err != nil || out != "" {
		t.Fatalf("odd utf-16le byte in stream mode: %q %v", out, err)
	}
	if _, _, err := decodeBytes("utf-16le", s[:6], nil, true, true); err != errFatal {
		t.Fatalf("flushing an odd utf-16le byte: %v", err)
	}
}

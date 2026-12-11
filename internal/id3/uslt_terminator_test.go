package id3

import (
	"slices"
	"testing"
)

// USLT text drops its trailing terminators by the encoding's width and alignment, as COMM values do.
func TestDecodeLangTextDropsTrailingTerminators(t *testing.T) {
	const want = "la la\nline two"
	be := func(s string) []byte {
		var out []byte
		for _, r := range s {
			out = append(out, byte(r>>8), byte(r))
		}
		return out
	}
	encodings := []struct {
		name string
		enc  byte
		desc []byte // descriptor with its terminator
		text []byte
		term []byte
	}{
		{"latin1", encLatin1, []byte{0}, []byte(want), []byte{0}},
		{"utf8", encUTF8, []byte{0}, []byte(want), []byte{0}},
		{"utf16 bom", encUTF16, slices.Concat(leBOM, []byte{0, 0}), slices.Concat(leBOM, rawUTF16LE(want)), []byte{0, 0}},
		{"utf16be", encUTF16BE, []byte{0, 0}, be(want), []byte{0, 0}},
	}
	for _, e := range encodings {
		for n := range 3 {
			body := slices.Concat([]byte{e.enc}, []byte("eng"), e.desc, e.text)
			for range n {
				body = append(body, e.term...)
			}
			_, text, ok := decodeLangText(body)
			if !ok || text != want {
				t.Errorf("%s with %d terminators: text %q ok %v, want %q", e.name, n, text, ok, want)
			}
		}
	}
}

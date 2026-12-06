package mp3

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/colespringer/waxlabel/internal/core"
	"github.com/colespringer/waxlabel/internal/testfile"
)

// firstFrameByByte is the scan [firstFrame] replaced: a header decoded at every offset.
func firstFrameByByte(window []byte, from int, confirm func(window []byte, i int, info mpegInfo) bool) (int, mpegInfo, bool) {
	for i := from; i+4 <= len(window); i++ {
		if info, ok := decodeHeader(window[i:]); ok && confirm(window, i, info) {
			return i, info, true
		}
	}
	return 0, mpegInfo{}, false
}

// The scan for a frame skips to the bytes a header opens with and finds what decoding one at every
// offset finds, in random bytes, bytes thick with frame headers and windows of real files.
func TestFirstFrameMatchesTheByteScan(t *testing.T) {
	paths, err := filepath.Glob("../../testdata/*.mp3")
	if err != nil || len(paths) == 0 {
		t.Fatalf("testdata: %v", err)
	}
	var real [][]byte
	for _, p := range paths {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		real = append(real, b)
	}
	markers := [][]byte{{0xFF, 0xFB, 0x90, 0x00}, {0xFF, 0xF3, 0x48, 0xC4}, {0xFF, 0xE3, 0x18, 0xC4}, {0xFF, 0xFF}}
	confirms := map[string]func([]byte, int, mpegInfo) bool{
		"confirmNextFrame":  confirmNextFrame,
		"nextFrameConfirms": nextFrameConfirms,
		"any header":        func([]byte, int, mpegInfo) bool { return true },
	}
	for n, w := range testfile.ScanInputs(1, markers, real...) {
		for name, confirm := range confirms {
			// Every frame the scan finds, each search starting a byte past the last find.
			for from := 0; from <= len(w); {
				i, info, ok := firstFrame(w, from, confirm)
				wi, winfo, wok := firstFrameByByte(w, from, confirm)
				if i != wi || ok != wok || info != winfo {
					t.Fatalf("input %d (%d bytes) from %d, %s: frame at %d (%v), want %d (%v)", n, len(w), from, name, i, ok, wi, wok)
				}
				if !ok {
					break
				}
				from = i + 1
			}
		}
	}
}

// A header with a broken sync or a reserved or invalid version, layer, bitrate or sample rate is
// none, so the scan decodes nothing there.
func TestHeaderValidRejectsReservedValues(t *testing.T) {
	for _, c := range []struct {
		name string
		h    []byte
		ok   bool
	}{
		{"MPEG-1 Layer III, 128 kbps, 44.1 kHz", []byte{0xFF, 0xFB, 0x90, 0x00}, true},
		{"broken sync", []byte{0xFF, 0xDB, 0x90, 0x00}, false},
		{"version 01", []byte{0xFF, 0xEB, 0x90, 0x00}, false},
		{"layer 00", []byte{0xFF, 0xF9, 0x90, 0x00}, false},
		{"bitrate index 15", []byte{0xFF, 0xFB, 0xF0, 0x00}, false},
		{"sample-rate index 3", []byte{0xFF, 0xFB, 0x9C, 0x00}, false},
		{"three bytes", []byte{0xFF, 0xFB, 0x90}, false},
	} {
		if _, ok := decodeHeader(c.h); ok != c.ok || headerValid(c.h) != c.ok {
			t.Errorf("%s: decodes %v, valid %v; want %v", c.name, ok, headerValid(c.h), c.ok)
		}
	}
}

// A damaged frame of the stream an MPEG header opens may be any length a frame of its version,
// layer and sample rate takes at some bitrate, padded or not; of a free-format stream, the length
// its headers show, padded or not, and none where they show none.
func TestFitsTakesTheLengthsOfItsStream(t *testing.T) {
	h := []byte{0xFF, 0xFB, 0x90, 0x00} // MPEG-1 Layer III, 128 kbps, 44.1 kHz
	for n, want := range map[int]bool{417: true, 418: true, 522: true, 104: true, 419: false, 100: false} {
		if got := (Codec{}).Fits(h, n); got != want {
			t.Errorf("Fits(%d) = %v, want %v", n, got, want)
		}
	}
	free := freeFrames([4]byte{0xFF, 0xFB, 0x00, 0xC0}, 653, 3)
	for n, want := range map[int]bool{653: true, 654: true, 652: false, 655: false, 417: false, 1306: false} {
		if got := (Codec{}).Fits(free, n); got != want {
			t.Errorf("free format: Fits(%d) = %v, want %v", n, got, want)
		}
		if (Codec{}).Fits(free[:653+4], n) {
			t.Errorf("free format, two headers: Fits(%d), want no length fitting", n)
		}
		if got := (Codec{}).Fits(free[:2*653], n); got != want {
			t.Errorf("free format, two frames ending the range: Fits(%d) = %v, want %v", n, got, want)
		}
	}
}

// freeFrames is n free-format frames of size bytes opened by header, their bodies zeros.
func freeFrames(header [4]byte, size, n int) []byte {
	frame := make([]byte, size)
	copy(frame, header[:])
	return bytes.Repeat(frame, n)
}

// A free-format frame is as long as the headers of its stream behind it show, padded or not, and of
// no length where they show none; in a window shorter than its span, which runs to the end of its
// range, two frames that end it show their length. Its length and fit are read from no byte past
// that span, which half a resync window holds: for every version and sample rate, Layer III frames
// of the longest length looked for, the second header damaged, show it only by the headers two to
// five frames on, so a window a byte short of the fifth shows none. A Layer I or II frame, which
// opens no stream ([opensFree]), is of no length and spans its header.
func TestUnitLenOfAFreeFormatFrame(t *testing.T) {
	free := freeFrames([4]byte{0xFF, 0xFB, 0x00, 0xC0}, 653, 4)
	padded := slices.Concat(free[:653], []byte{0xFF, 0xFB, 0x02, 0xC0}, free[657:1306], []byte{0x55}, free[1306:])
	for _, c := range []struct {
		name   string
		window []byte
		n      int
		ok     bool
	}{
		{"three headers", free[:2*653+4], 653, true},
		{"its stream's frames padded", padded, 653, true},
		{"padded itself", padded[653:], 654, true},
		{"two headers", free[:653+4], 0, false},
		{"two frames ending the range", free[:2*653], 653, true},
		{"a frame ending the range", free[:653], 0, false},
		{"a frame stating its bitrate", []byte{0xFF, 0xFB, 0x90, 0x00}, 417, true},
	} {
		if n, ok := (Codec{}).UnitLen(c.window); n != c.n && c.ok || ok != c.ok {
			t.Errorf("%s: UnitLen = %d, %v; want %d, %v", c.name, n, ok, c.n, c.ok)
		}
	}
	if span := (Codec{}).UnitSpan([]byte{0xFF, 0xFB, 0x90, 0x00}); span != 4 {
		t.Errorf("a frame stating its bitrate spans %d bytes, want its header's 4", span)
	}
	for _, ver := range []byte{3, 2, 0} {
		for _, layer := range []byte{3, 2, 1} {
			for rate := range byte(3) {
				header := [4]byte{0xFF, 0xE1 | ver<<3 | layer<<1, rate << 2, 0xC0}
				h, _ := decodeHeader(header[:])
				size := maxFreeLen(h)
				w := freeFrames(header, size, 7)
				w[size+1] = 0 // the second header damaged
				span := (Codec{}).UnitSpan(w)
				if h.layer != 3 {
					if n, ok := (Codec{}).UnitLen(w); ok || span != 4 || (Codec{}).Fits(w, size) {
						t.Errorf("%s at %d Hz: UnitLen = %d, %v, span %d; want no length over the header", h.codec, h.sampleRate, n, ok, span)
					}
					continue
				}
				if span > core.ResyncWindow/2 {
					t.Errorf("%s at %d Hz: span %d, want at most half a resync window", h.codec, h.sampleRate, span)
				}
				n, ok := (Codec{}).UnitLen(w)
				if n != size || !ok {
					t.Errorf("%s at %d Hz: UnitLen = %d, %v; want %d", h.codec, h.sampleRate, n, ok, size)
				}
				if n, ok := (Codec{}).UnitLen(w[:span]); n != size || !ok {
					t.Errorf("%s at %d Hz: within its span of %d, UnitLen = %d, %v; want %d", h.codec, h.sampleRate, span, n, ok, size)
				}
				if !(Codec{}).Fits(w[:span], size) || (Codec{}).Fits(w[:span], size+2*slot(h.layer)) {
					t.Errorf("%s at %d Hz: within its span, a damaged frame of %d bytes fits %v", h.codec, h.sampleRate, size, (Codec{}).Fits(w[:span], size))
				}
				if _, ok := (Codec{}).UnitLen(w[:5*size+3]); ok {
					t.Errorf("%s at %d Hz: UnitLen found a length a byte short of the header five frames on", h.codec, h.sampleRate)
				}
			}
		}
	}
}

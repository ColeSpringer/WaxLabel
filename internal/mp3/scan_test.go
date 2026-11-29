package mp3

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/colespringer/waxlabel/internal/testfile"
)

// firstFrameByByte is the scan [firstFrame] replaced: a header decoded at every offset.
func firstFrameByByte(window []byte, confirm func(window []byte, i int, info mpegInfo) bool) (int, mpegInfo, bool) {
	for i := 0; i+4 <= len(window); i++ {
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
				i, info, ok := firstFrame(w[from:], confirm)
				wi, winfo, wok := firstFrameByByte(w[from:], confirm)
				if i != wi || ok != wok || info != winfo {
					t.Fatalf("input %d (%d bytes) from %d, %s: frame at %d (%v), want %d (%v)", n, len(w), from, name, i, ok, wi, wok)
				}
				if !ok {
					break
				}
				from += i + 1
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
// layer and sample rate takes at some bitrate, padded or not.
func TestFitsTakesTheLengthsOfItsStream(t *testing.T) {
	h := []byte{0xFF, 0xFB, 0x90, 0x00} // MPEG-1 Layer III, 128 kbps, 44.1 kHz
	for n, want := range map[int]bool{417: true, 418: true, 522: true, 104: true, 419: false, 100: false} {
		if got := (Codec{}).Fits(h, n); got != want {
			t.Errorf("Fits(%d) = %v, want %v", n, got, want)
		}
	}
}

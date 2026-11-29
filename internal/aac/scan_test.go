package aac

import (
	"testing"

	"github.com/colespringer/waxlabel/internal/testfile"
)

// resyncByByte is the scan [Codec.Resync] replaced: a header decoded at every offset.
func resyncByByte(window []byte) (int, bool) {
	for i := 0; i+adtsHeaderSize <= len(window); i++ {
		h, ok := decodeADTS(window[i:])
		if !ok || i+h.frameLength+adtsHeaderSize > len(window) {
			continue
		}
		if n, ok := decodeADTS(window[i+h.frameLength:]); ok && sameConfig(h, n) {
			return i, true
		}
	}
	return 0, false
}

// The resync skips to the bytes a header opens with and finds what decoding one at every offset
// finds, in random bytes, bytes thick with ADTS headers and windows of real files.
func TestResyncMatchesTheByteScan(t *testing.T) {
	markers := [][]byte{{0xFF, 0xF1, 0x50, 0x80}, {0xFF, 0xF9, 0x4C, 0x80}, {0xFF, 0xF1}, {0xFF, 0xFF}}
	testfile.CheckResync(t, Codec{}.Resync, resyncByByte, 2, markers, "../../testdata/*.aac")
}

// A damaged frame of the stream an ADTS header opens may be any length its 13-bit field holds that
// holds a header, 7 to 8191 bytes; bytes that open with no header fit nothing.
func TestFitsTakesTheLengthsTheFieldHolds(t *testing.T) {
	h := []byte{0xFF, 0xF1, 0x50, 0x80, 0x00, 0xFF, 0xFC}
	for n, want := range map[int]bool{6: false, 7: true, 407: true, 8191: true, 8192: false} {
		if got := (Codec{}).Fits(h, n); got != want {
			t.Errorf("Fits(%d) = %v, want %v", n, got, want)
		}
	}
	if (Codec{}).Fits([]byte{1, 2, 3, 4, 5, 6, 7}, 407) {
		t.Error("bytes that open with no header fit a length")
	}
}

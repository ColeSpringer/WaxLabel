package wavpack

import (
	"encoding/binary"
	"testing"

	"github.com/colespringer/waxlabel/internal/testfile"
)

// resyncByByte is the scan [Codec.Resync] replaced: a marker looked for at every offset.
func resyncByByte(window []byte) (int, bool) {
	c := Codec{}
	for i := range window {
		if b := window[i:]; c.Sniff(b) {
			if _, err := parseBlockHeader(b, 0); err == nil {
				return i, true
			}
		}
	}
	return 0, false
}

// The resync skips to each marker and finds what looking for one at every offset finds, in random
// bytes, bytes thick with markers and windows of real files.
func TestResyncMatchesTheByteScan(t *testing.T) {
	markers := [][]byte{[]byte("wvpk"), []byte("wvpk\x00\x10\x00\x00\x10\x04"), []byte("wv")}
	testfile.CheckResync(t, Codec{}.Resync, resyncByByte, 4, markers, "../../testdata/*.wv")
}

// A WavPack block whose marker is damaged still states its length where the rest of its header
// holds a supported version and a size that covers the header.
func TestStatedLenNeedsAVersionAndASize(t *testing.T) {
	h := make([]byte, blockHeaderLen)
	copy(h, "xxxx")
	binary.LittleEndian.PutUint32(h[4:], 400)
	binary.LittleEndian.PutUint16(h[8:], 0x410)
	if n, ok := (Codec{}).StatedLen(h); !ok || n != 408 {
		t.Errorf("StatedLen = %d, %v; want 408", n, ok)
	}
	binary.LittleEndian.PutUint16(h[8:], 0x101)
	if _, ok := (Codec{}).StatedLen(h); ok {
		t.Error("a header of an unsupported version states a length")
	}
	binary.LittleEndian.PutUint16(h[8:], 0x410)
	binary.LittleEndian.PutUint32(h[4:], 10)
	if _, ok := (Codec{}).StatedLen(h); ok {
		t.Error("a size short of the header states a length")
	}
}

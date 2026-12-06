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

// Blocks are of one stream where the later is of the earlier's version and stream flags and its index
// does not go back: the same sample group's, the earlier not its final block and the later not its
// initial one, or a later group's. A block of no samples, the stream's metadata, belongs at any index.
func TestSameStreamGoesForward(t *testing.T) {
	block := func(index uint64, samples uint32, flags uint32) []byte {
		b := wvBlock(index, samples, 300, nil)
		binary.LittleEndian.PutUint32(b[24:28], flags)
		return b
	}
	whole := uint32(flagMono | flagInitialBlock | flagFinalBlock)
	opens, closes := uint32(flagMono|flagInitialBlock), uint32(flagMono|flagFinalBlock)
	other := wvBlock(200, 100, 300, nil)
	binary.LittleEndian.PutUint16(other[8:10], minVersion)
	for _, c := range []struct {
		name           string
		earlier, later []byte
		want           bool
	}{
		{"the next group", block(100, 100, whole), block(200, 100, whole), true},
		{"a later group", block(100, 100, whole), block(500, 100, whole), true},
		{"the same group", block(100, 100, opens), block(100, 100, closes), true},
		{"a later group behind a group cut short", block(100, 100, opens), block(200, 100, whole), true},
		{"a group again at its own index", block(100, 100, whole), block(100, 100, whole), false},
		{"a group's final block ahead of its initial one", block(100, 100, closes), block(100, 100, opens), false},
		{"an index that goes back", block(100, 100, whole), block(0, 100, whole), false},
		{"a block of no samples behind", block(100, 100, whole), block(0, 0, whole), true},
		{"another version", block(100, 100, whole), other, false},
		{"another sample rate", block(100, 100, whole), block(200, 100, whole|1<<flagRateIndexShift), false},
		{"another sample size", block(100, 100, whole), block(200, 100, whole|1), false},
		{"no block", block(100, 100, whole), []byte("no block opens here, none at all"), false},
	} {
		if got := (Codec{}).SameStream(c.earlier, c.later); got != c.want {
			t.Errorf("%s: SameStream = %v, want %v", c.name, got, c.want)
		}
	}
}

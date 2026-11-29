package musepack

import (
	"slices"
	"testing"

	"github.com/colespringer/waxlabel/internal/testfile"
)

// resyncByByte is the scan [Codec.Resync] replaced: a marker looked for at every offset.
func resyncByByte(window []byte) (int, bool) {
	c := Codec{}
	for i := range window {
		b := window[i:]
		if !c.Sniff(b) {
			continue
		}
		if string(b[:4]) != sv8Magic {
			return i, true
		}
		if _, ok := parsePacket(b[4:], int64(len(b)-4)); ok {
			return i, true
		}
	}
	return 0, false
}

// The resync skips to each marker and finds what looking for one at every offset finds, in random
// bytes, bytes thick with markers and windows of real files.
func TestResyncMatchesTheByteScan(t *testing.T) {
	markers := [][]byte{[]byte("MPCK"), []byte("MP+\x07"), []byte("MP+\x17"), []byte("MP+"), []byte("MPCKSH"), []byte("MP")}
	real := [][]byte{testfile.MPCStream(44100, 0, 2, testfile.MPCAudio(100), testfile.MPCEnd()), slices.Concat([]byte("MP+\x07"), make([]byte, 532))}
	testfile.CheckResync(t, Codec{}.Resync, resyncByByte, 6, markers, "../../testdata/*.mpc", real...)
}

package apen

import (
	"testing"

	"github.com/colespringer/waxlabel/internal/testfile"
)

// resyncByByte is the scan [Codec.Resync] replaced: a marker looked for at every offset.
func resyncByByte(window []byte) (int, bool) {
	c := Codec{}
	for i := range window {
		if b := window[i:]; c.Sniff(b) {
			if _, err := parseVersion(b); err == nil {
				return i, true
			}
		}
	}
	return 0, false
}

// The resync skips to each marker and finds what looking for one at every offset finds, in random
// bytes, bytes thick with markers and windows of real files.
func TestResyncMatchesTheByteScan(t *testing.T) {
	markers := [][]byte{[]byte("MAC "), []byte("MAC \x96\x0f"), []byte("MAC \xe8\x03"), []byte("MA")}
	testfile.CheckResync(t, Codec{}.Resync, resyncByByte, 5, markers, "../../testdata/*.ape")
}

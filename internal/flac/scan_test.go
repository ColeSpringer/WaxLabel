package flac

import (
	"testing"

	"github.com/colespringer/waxlabel/internal/testfile"
)

// resyncByByte is the scan [Codec.Resync] replaced: a marker looked for at every offset.
func resyncByByte(window []byte) (int, bool) {
	c := Codec{}
	for i := range window {
		if b := window[i:]; c.Sniff(b) && len(b) >= 8 && b[4]&0x7F == blkStreamInfo &&
			int(b[5])<<16|int(b[6])<<8|int(b[7]) >= streamInfoLen {
			return i, true
		}
	}
	return 0, false
}

// The resync skips to each marker and finds what looking for one at every offset finds, in random
// bytes, bytes thick with markers and windows of real files.
func TestResyncMatchesTheByteScan(t *testing.T) {
	markers := [][]byte{[]byte("fLaC"), []byte("fLaC\x00\x00\x00\x22"), []byte("fLaC\x80\x00\x00\x22"), []byte("fL")}
	testfile.CheckResync(t, Codec{}.Resync, resyncByByte, 3, markers, "../../testdata/*.flac")
}

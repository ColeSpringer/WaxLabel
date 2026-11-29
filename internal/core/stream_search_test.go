package core

import (
	"bytes"
	"slices"
	"testing"
)

// longCodec is a stream whose first unit, "LONG", is confirmed only with 20 KiB of the unit behind
// it in the window, as an Ogg first page that long would be. It is registered, as the search for a
// stream resyncs with the registered codecs.
type longCodec struct{ Codec }

func init() { Register(longCodec{}) }

func (longCodec) SkipsLeadingID3() bool { return true }

func (longCodec) Format() Format { return FormatUnknown }

func (longCodec) Resync(window []byte) (int, bool) {
	for i := 0; ; i++ {
		j := bytes.Index(window[i:], []byte("LONG"))
		if j < 0 {
			return 0, false
		}
		if i += j; len(window)-i >= 20<<10 {
			return i, true
		}
	}
}

// A first unit that takes 20 KiB to confirm is found wherever it starts, near the end of a window
// too: the windows overlap by more than it needs.
func TestStreamWithinSeesAUnitThatNeedsAThirdOfAWindow(t *testing.T) {
	for _, at := range []int{0, 1000, 30 << 10, 46 << 10, 47 << 10, 60 << 10, 100 << 10} {
		src := slices.Concat(make([]byte, at), []byte("LONG"), make([]byte, 40<<10))
		if got, c, err := (&streamSearch{src: BytesSource(src), limit: 1 << 20}).within(0, int64(len(src))); err != nil || c == nil || got != int64(at) {
			t.Errorf("a unit at %d: found at %d, codec %v, %v", at, got, c, err)
		}
	}
}

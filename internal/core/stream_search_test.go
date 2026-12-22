package core

import (
	"bytes"
	"encoding/binary"
	"slices"
	"testing"
)

// longCodec is a stream whose first unit, "LONG", is confirmed only with 20 KiB of the unit behind
// it in the window, as an Ogg first page that long would be. It is registered, as the search for a
// stream resyncs with the registered codecs.
type longCodec struct{ Codec }

func init() { Register(longCodec{}) }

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

// A search told to stop past the end of the source ends there, whatever windows it holds: here two
// that reach the end, each shorter than half a window, the later one put aside.
func TestStreamWithinStopsAtTheEndOfTheSource(t *testing.T) {
	s := &streamSearch{src: BytesSource(make([]byte, 40<<10)), limit: 1 << 20}
	for _, at := range []int64{10_300, 10_000} {
		if held, err := s.window(at); err != nil || !held {
			t.Fatalf("setup: a window at %d: %v, %v", at, held, err)
		}
	}
	if at, c, err := s.within(20_000, 20_000+ResyncWindow); err != nil || c != nil {
		t.Errorf("found %v at %d, %v; want nothing", c, at, err)
	}
}

// spanCodec is a stream of units "SPAN" whose length is the 32-bit number 100 bytes into the unit,
// past its 64-byte head, so the unit spans 104 bytes ([UnitSpanner]). It is registered, as the
// search for a stream resyncs with the registered codecs.
type spanCodec struct{ Codec }

func init() { Register(spanCodec{}) }

func (spanCodec) Format() Format { return FormatWavPack }

func (spanCodec) Resync(window []byte) (int, bool) {
	i := bytes.Index(window, []byte("SPAN"))
	return i, i >= 0
}

func (spanCodec) UnitLen(window []byte) (int, bool) {
	if len(window) < 104 || !bytes.HasPrefix(window, []byte("SPAN")) {
		return 0, false
	}
	return int(binary.BigEndian.Uint32(window[100:])), true
}

func (spanCodec) SameStream(a, b []byte) bool {
	return bytes.HasPrefix(a, []byte("SPAN")) && bytes.HasPrefix(b, []byte("SPAN"))
}

func (spanCodec) UnitSpan([]byte) int { return 104 }

// A sync inside the last unit walked whose span, the bytes its length is read from, reaches past
// where that unit ends, with no chain of whole units from it on past there, is that unit's content,
// whatever its head: its length lies behind the audio. Two units of 300 bytes, the walk stopping at
// 600, a sync at 520 whose head ends at 584 and whose length, read at 620, runs to the end of the
// source, and a stream of another format at 700: the units are no stream, as a stream of another
// format follows them.
func TestSyncWhoseSpanReachesPastTheAudioIsContent(t *testing.T) {
	src := make([]byte, 700+(40<<10))
	unit := func(at, n int) {
		copy(src[at:], "SPAN")
		binary.BigEndian.PutUint32(src[at+100:], uint32(n))
	}
	unit(0, 300)
	unit(300, 300)
	unit(520, len(src)-520)
	copy(src[700:], "LONG")
	s := &streamSearch{src: BytesSource(src), limit: 1 << 20}
	if _, ok, err := s.counts(0, spanCodec{}); err != nil || ok {
		t.Errorf("counts = %v, %v; want the units no stream", ok, err)
	}
}

// The repeat test asked of no bytes, as a stop where no unit was walked would ask it, settles nothing.
func TestRepeatsOfNoBytesSettleNothing(t *testing.T) {
	src := bytes.Repeat([]byte{0xFF, 0xFB, 0x90, 0x00}, 64)
	s := &streamSearch{src: BytesSource(src), limit: 1 << 20}
	if _, _, once, err := s.repeats(nil, 8, 8, 0); once || err != nil {
		t.Errorf("once %v, err %v; want nothing settled", once, err)
	}
}

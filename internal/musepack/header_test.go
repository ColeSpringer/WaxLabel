package musepack

import (
	"bytes"
	"context"
	"encoding/binary"
	"testing"
)

// sv7Countless is an SV7 stream whose header counts no frames, of frames of n bits each, every body
// bit set, then, as an encoder writes it, the 11 bits counting the last frame's samples, the frame
// that drains the synthesis delay where those and the delay pass a frame (a count of 0 is a whole
// frame), and zeros to the end of their word.
func sv7Countless(frames, n, last int) []byte {
	out := append([]byte("MP+\x07"), make([]byte, 20)...)
	var word uint32
	used := 0
	put := func(v uint32, k int) {
		for i := k - 1; i >= 0; i-- {
			word = word<<1 | v>>i&1
			if used++; used == 32 {
				out, word, used = binary.LittleEndian.AppendUint32(out, word), 0, 0
			}
		}
	}
	frame := func() {
		put(uint32(n), 20)
		for range n {
			put(1, 1)
		}
	}
	put(0x71, 8)
	for range frames {
		frame()
	}
	put(uint32(last), 11)
	if last == 0 || last+sv7SynthDelay > sv7FrameSamples {
		frame()
	}
	if used > 0 {
		out = binary.LittleEndian.AppendUint32(out, word<<(32-used))
	}
	return out
}

// An SV7 stream counting no frames is whole up to what an encoder writes behind its last frame,
// wherever that falls in its word: the last frame's sample count, then, for a count that with the
// synthesis delay passes a frame, the frame that drains the delay. A copy of it cut in its last
// frame, or in the frame behind the count, is not whole, nor is one with bits past the count's word.
func TestSV7WholeTakesWhatFollowsTheLastFrame(t *testing.T) {
	for _, base := range []int{400, 3000} {
		for n := base; n < base+32; n++ {
			for _, last := range []int{0, 600, 700} {
				b := sv7Countless(5, n, last)
				if !sv7Whole(b) {
					t.Errorf("frames of %d bits, a last of %d samples: whole stream read as cut", n, last)
				}
				if sv7Whole(b[:len(b)-(n+20)/8-12]) {
					t.Errorf("frames of %d bits, a last of %d samples: a copy cut in its last frame read as whole", n, last)
				}
				if sv7Whole(append(b, 0xFF, 0xFF, 0xFF, 0xFF)) {
					t.Errorf("frames of %d bits, a last of %d samples: bits past the count's word read as the stream's end", n, last)
				}
			}
			if b := sv7Countless(5, n, 700); sv7Whole(b[:len(b)-12]) {
				t.Errorf("frames of %d bits: a copy cut in the frame behind the count read as whole", n)
			}
		}
	}
}

// A walk of the frames of an SV7 stream counting none stops at the count behind the last, whatever the
// frame behind it that drains the synthesis delay holds: a count of 0 and the high bits of that
// frame's length are no frame.
func TestSV7FramesStopsAtTheLastFrameCount(t *testing.T) {
	for _, n := range []int{400, 2047, 2048, 3000, 6143, 6144} {
		for _, last := range []int{0, 600, 700} {
			b := sv7Countless(40, n, last)
			got, err := sv7Frames(context.Background(), bytes.NewReader(b), 0, int64(len(b)), 1<<20)
			if err != nil || got != 40 {
				t.Errorf("frames of %d bits, a last of %d samples: walked %d frames, error %v; want 40", n, last, got, err)
			}
		}
	}
}

// The reference decoder takes its synthesis delay off a stream that is not true-gapless, and what the
// last frame lacks off one that is, a count of 0 or past a frame being a whole one.
func TestSV7Trim(t *testing.T) {
	for _, c := range []struct {
		word uint32
		want uint64
	}{
		{0, 481},
		{0x7FFFFFFF, 481},
		{1<<31 | 700<<20, 452},
		{1<<31 | 1<<20, 1151},
		{1<<31 | 1152<<20, 0},
		{1 << 31, 0},
		{1<<31 | 1153<<20, 0},
		{1<<31 | 0x7FF<<20 | 0xFFFFF, 0},
	} {
		if got := sv7Trim(c.word); got != c.want {
			t.Errorf("sv7Trim(%#08x) = %d, want %d", c.word, got, c.want)
		}
	}
}

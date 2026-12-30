package mp3

import (
	"bytes"
	"context"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/colespringer/waxlabel/internal/core"
)

// frame24 is an MPEG-2 Layer III frame at 64 kbps and 24 kHz, of 576 samples, its body zero.
func frame24() []byte { return frameKind([4]byte{0xFF, 0xF3, 0x84, 0x00}, 192) }

func frameKind(header [4]byte, n int) []byte {
	f := make([]byte, n)
	copy(f, header[:])
	return f
}

// headed24 is n of them behind an Info frame of their length that counts them and states delay and
// padding.
func headed24(n, delay, padding int) []byte {
	h := lameAt(frame24(), 21, 0x03, uint32(n), "LAME3.100", delay, padding)
	size := uint32(192 * (n + 1))
	for _, at := range []int{21 + 12, 21 + 16 + musicLengthOff} { // the byte count and the music length
		h[at], h[at+1], h[at+2], h[at+3] = byte(size>>24), byte(size>>16), byte(size>>8), byte(size)
	}
	return slices.Concat(h, frames(frame24(), n))
}

// A stream of another version, layer or sample rate opens where three of its frames stand one behind
// another by the lengths they state, whatever their bitrates. Two show none, nor do frames that state
// no bitrate or frames of the stream itself.
func TestOpensOther(t *testing.T) {
	f, _ := decodeHeader(frame44())
	high48 := frameKind([4]byte{0xFF, 0xFB, 0xB4, 0x00}, 576) // 192 kbps at 48 kHz
	layer2 := frameKind([4]byte{0xFF, 0xFD, 0x80, 0x00}, 417) // Layer II at 128 kbps and 44.1 kHz
	for _, c := range []struct {
		name string
		data []byte
		rate int // of the stream that opens, 0 for none
	}{
		{"three frames of another rate", frames(frame48(), 3), 48000},
		{"of several bitrates", slices.Concat(frame48(), high48, frame48()), 48000},
		{"of another version", frames(frame24(), 3), 24000},
		{"of another layer", frames(layer2, 3), 44100},
		{"their last one a header alone", slices.Concat(frames(frame48(), 2), frame48()[:4]), 48000},
		{"their last header cut", slices.Concat(frames(frame48(), 2), frame48()[:3]), 0},
		{"two frames", slices.Concat(frames(frame48(), 2), junkOf(50)), 0},
		{"two frames, then one of the stream", slices.Concat(frames(frame48(), 2), frame44()), 0},
		{"two frames of one kind, then one of a third", slices.Concat(frames(frame48(), 2), frame24()), 0},
		{"frames of the stream", frames(frame44(), 3), 0},
		{"free-format frames of another rate", frames(frameKind([4]byte{0xFF, 0xFB, 0x04, 0x00}, 300), 6), 0},
		{"a frame ahead of free-format ones of its kind", slices.Concat(frame48(), frames(frameKind([4]byte{0xFF, 0xFB, 0x04, 0x00}, 300), 6)), 0},
		{"bytes that are no frame", junkOf(5000), 0},
		{"none", nil, 0},
	} {
		if g, ok := opensOther(c.data, f); ok != (c.rate > 0) || g.sampleRate != c.rate {
			t.Errorf("%s: opens %v at %d Hz, want %d", c.name, ok, g.sampleRate, c.rate)
		}
	}
}

// The walk goes on in the kind of each stream it meets, behind a tag, right behind a frame or past
// bytes that are none, and back: each stream's samples are trimmed at its own rate, then counted at
// the first one's, rounded up. A frame a cut left ahead of one is no frame, whatever opens the file
// behind it.
func TestWalkMPEGFramesOfSeveralKinds(t *testing.T) {
	f, _ := decodeHeader(frame44())
	at := func(frames, spf, trim uint64, rate int) uint64 {
		return core.SamplesAtRate(frames*spf-trim, rate, 44100)
	}
	own := func(n uint64) uint64 { return at(n, 1152, 0, 44100) }
	head := lameFrame(0x0F, 3, "LAME3.100", 576, 1080)
	h24 := headed24(6, 576, 1080)
	trim24 := at(6, 576, 0, 24000) - at(6, 576, 1656, 24000)
	inside := slices.Concat(frames(frame48(), 4), junkOf(50)) // frames that end short of where a tag holding them lands
	for _, c := range []struct {
		name          string
		data          []byte
		frames        uint64
		samples       uint64
		bitrate, tags int
		kinds         int
		trimmed       uint64 // of the samples encoded
	}{
		{"a stream of another kind right behind", slices.Concat(frames(frame44(), 3), frames(frame48(), 4)), 7, own(3) + at(4, 1152, 0, 48000), 128000, 0, 1, 0},
		{"and back", slices.Concat(frames(frame44(), 3), frames(frame48(), 4), frames(frame44(), 5)), 12, own(3) + at(4, 1152, 0, 48000) + own(5), 128000, 0, 2, 0},
		{"behind tags", slices.Concat(frames(frame44(), 3), id3v1Tag(), id3v2Tag(40), frames(frame24(), 5), id3v2Tag(40), frames(frame44(), 3)),
			11, own(3) + at(5, 576, 0, 24000) + own(3), 0, 3, 2, 0},
		{"headed streams", slices.Concat(head, frames(frame44(), 3), id3v2Tag(40), h24, head, frames(frame44(), 3)),
			12, 2*(own(3)-1656) + at(6, 576, 1656, 24000), 0, 1, 2, 2*1656 + trim24},
		{"behind bytes that are no frame", slices.Concat(frames(frame44(), 3), junkOf(70000), frames(frame24(), 5)), 8, own(3) + at(5, 576, 0, 24000), 0, 0, 1, 0},
		{"three kinds", slices.Concat(frames(frame44(), 3), frames(frame48(), 3), frames(frame24(), 3)), 9,
			own(3) + at(3, 1152, 0, 48000) + at(3, 576, 0, 24000), 0, 0, 2, 0},
		{"across two reads", slices.Concat(frames(frame44(), 157), frames(frame48(), 4)), 161, own(157) + at(4, 1152, 0, 48000), 128000, 0, 1, 0},
		{"two frames of another kind in junk", slices.Concat(frames(frame44(), 3), junkOf(50), frames(frame48(), 2), junkOf(50), frames(frame44(), 3)), 6, own(6), 128000, 0, 0, 0},
		{"a tag ahead of two frames of another kind", slices.Concat(frames(frame44(), 3), id3v2Tag(40), frames(frame48(), 2), junkOf(50), frames(frame44(), 3)), 6, own(6), 128000, 0, 0, 0},
		{"a cut frame ahead of a tag and another kind", slices.Concat(frames(frame44(), 3), frame44()[:200], id3v2Tag(40), frames(frame48(), 5)),
			8, own(3) + at(5, 1152, 0, 48000), 128000, 1, 1, 0},
		{"a cut frame ahead of a header frame of another kind", slices.Concat(frames(frame44(), 3), frame44()[:200], h24), 9, own(3) + at(6, 576, 1656, 24000), 0, 0, 1, trim24},
		{"a cut frame ahead of plain frames of another kind", slices.Concat(frames(frame44(), 3), frame44()[:200], frames(frame24(), 7)), 10, own(3) + at(7, 576, 0, 24000), 0, 0, 1, 0},
		// The size is believed where nothing ends there that opens where the tag's frames end, but for a
		// header frame, which opens a file whatever the size lands on.
		{"a tag whose size overstates ahead of a headed stream of another kind", slices.Concat(frames(frame44(), 3), wrongTag(make([]byte, 90), 1000), h24),
			9, own(3) + at(6, 576, 1656, 24000), 0, 1, 1, trim24},
		{"frames of another kind lying raw in a tag, short of its end", slices.Concat(frames(frame44(), 3), tagOf(inside), frames(frame44(), 3)), 6, own(6), 128000, 1, 0, 0},
		{"such a tag that runs to the end", slices.Concat(frames(frame44(), 3), tagOf(inside)), 3, own(3), 128000, 0, 0, 0},
	} {
		ranges := [][2]int64{{0, int64(len(c.data))}}
		src := &span{ReaderAtSized: core.BytesSource(c.data)}
		got, err := walkMPEGFrames(context.Background(), src, f, ranges, testLimits)
		if err != nil || got.frames != c.frames || got.samples != c.samples || got.encoded-got.samples != c.trimmed ||
			got.rate != c.bitrate || got.tags != c.tags || got.kinds != c.kinds {
			t.Errorf("%s: %+v (err %v), want %d frames of %d samples, %d trimmed, at %d bps, %d tags, %d changes of kind",
				c.name, got, err, c.frames, c.samples, c.trimmed, c.bitrate, c.tags, c.kinds)
		}
		if held := walkInMemory(c.data, f, ranges); held != got {
			t.Errorf("%s, held whole: %+v, read %+v", c.name, held, got)
		}
		if bound := int64(len(c.data) + 2*otherSpan + 4*(maxFrameLen+4)); src.n > bound {
			t.Errorf("%s: read %d bytes of %d, want at most %d", c.name, src.n, len(c.data), bound)
		}
	}
}

// The frames before the tags end the audio whatever kind the last stream is of: the window may hold
// that kind alone, change to it behind a tag or right behind a frame, or end inside a header of it.
func TestAudioEndOfSeveralKinds(t *testing.T) {
	head := slices.Concat(xingFrame(300, 300*417), frames(frame44(), 299))
	for _, c := range []struct {
		name   string
		data   []byte
		want   int
		joined bool
		tags   int
		frag   int64
	}{
		{"another kind right behind", slices.Concat(frames(frame44(), 300), frames(frame48(), 5)), 300*417 + 5*384, false, 0, 0},
		{"another kind alone in the window, junk behind it", slices.Concat(frames(frame44(), 300), frames(frame24(), 1000), junkOf(500)), 300*417 + 1000*192, false, 0, 0},
		{"another kind behind tags", slices.Concat(frames(frame44(), 300), id3v1Tag(), id3v2Tag(40), frames(frame24(), 50), junkOf(9)), 300*417 + 178 + 50*192, false, 2, 0},
		{"and back", slices.Concat(frames(frame44(), 300), frames(frame24(), 50), frames(frame44(), 20)), 320*417 + 50*192, false, 0, 0},
		{"a count that ends at another kind", slices.Concat(head, id3v2Tag(40), headed24(50, 0, 0), junkOf(500)), 300*417 + 50 + 51*192, true, 1, 0},
		{"a last header of another kind cut", slices.Concat(frames(frame44(), 300), frames(frame24(), 50), frame24()[:3]), 300*417 + 50*192 + 3, false, 0, 3},
		{"two frames of another kind behind it", slices.Concat(frames(frame44(), 300), frames(frame48(), 2), junkOf(500)), 300 * 417, false, 0, 0},
	} {
		f, ok := headOf(c.data)
		if !ok {
			t.Fatalf("%s: no first frame", c.name)
		}
		got, err := audioEnd(context.Background(), core.BytesSource(c.data), f, 0, int64(len(c.data)), testLimits)
		if err != nil || got.end != int64(c.want) || got.joined != c.joined || got.tags != c.tags || got.frag != c.frag || got.gap != 0 {
			t.Errorf("%s: %+v (err %v), want end %d, joined %v, %d tags, %d bytes of a header", c.name, got, err, c.want, c.joined, c.tags, c.frag)
		}
	}
}

// The headers lead to a stream of another kind and no further: the one before it stands as stated,
// and the walk goes on from the joint.
func TestHopStreamsStopAtAnotherKind(t *testing.T) {
	a := headed(300, frame44(), 576, 1080)
	sa := sumOf(300, 300*417, 1656, 128000, 0)
	h24 := headed24(50, 576, 1080)
	for _, c := range []struct {
		name string
		data []byte
		want streams
		from int
	}{
		{"behind a tag", slices.Concat(a, id3v2Tag(40), h24, a), streams{sa.frames, sa.bytes, sa.encoded, sa.samples, sa.rate, 1, 0, 0}, len(a) + 50},
		{"at its header frame", slices.Concat(a, h24), sa, len(a)},
		{"plain frames behind a tag", slices.Concat(a, id3v2Tag(40), frames(frame48(), 9)), streams{sa.frames, sa.bytes, sa.encoded, sa.samples, sa.rate, 1, 0, 0}, len(a) + 50},
		// Three of them are more than a joint reads first.
		{"plain frames of 1728 bytes behind a tag", slices.Concat(a, id3v2Tag(40), frames(frameKind([4]byte{0xFF, 0xFD, 0xE8, 0x00}, 1728), 9)),
			streams{sa.frames, sa.bytes, sa.encoded, sa.samples, sa.rate, 1, 0, 0}, len(a) + 50},
		// As of its own kind, one may lie in a file behind a cut stream.
		{"plain frames", slices.Concat(a, frames(frame48(), 9)), streams{}, 0},
	} {
		f, _ := headOf(c.data)
		got, from, past, err := hopStreams(context.Background(), core.BytesSource(c.data), f, 0, int64(len(c.data)), testLimits)
		if err != nil || got != c.want || from != int64(c.from) || past != 0 {
			t.Errorf("%s: %+v, left from %d, %d past (err %v); want %+v from %d", c.name, got, from, past, err, c.want, c.from)
		}
	}
}

// Junk dense with sync bytes, each a header of another kind that no third frame bears out, costs a
// walk a constant a byte and little more than one read of it.
func TestWalkMPEGFramesStaysLinearAmongOtherKinds(t *testing.T) {
	f, _ := decodeHeader(frame44())
	const size = 8 << 20
	for name, junk := range map[string][]byte{
		"sync bytes alone":               bytes.Repeat([]byte{0xFF}, size),
		"headers of another kind":        bytes.Repeat([]byte{0xFF, 0xF3, 0x90, 0x00}, size/4), // of 261 bytes, where none stands
		"pairs of frames of other kinds": bytes.Repeat(slices.Concat(frame24(), frame24(), []byte{0xA5}), size/385),
	} {
		data := slices.Concat(frames(frame44(), 3), junk, frames(frame44(), 3))
		src := &span{ReaderAtSized: core.BytesSource(data), lo: math.MaxInt64}
		start := time.Now()
		got, err := walkMPEGFrames(context.Background(), src, f, [][2]int64{{0, int64(len(data))}}, testLimits)
		took := time.Since(start)
		if err != nil || got.frames < 6 {
			t.Errorf("%s: %+v (err %v), want the 6 frames around it at least", name, got, err)
		}
		if bound := int64(len(data))*5/4 + 4*walkBuffer; src.n > bound {
			t.Errorf("%s: read %d bytes of %d, want at most %d", name, src.n, len(data), bound)
		}
		if took > 30*time.Second {
			t.Errorf("%s: %v for %d MiB", name, took, size>>20)
		}
	}
}

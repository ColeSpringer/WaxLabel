package musepack

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/colespringer/waxlabel/internal/core"
)

// sv8Packets lists the packets of the SV8 stream b holds whole, with where each starts, up to the
// first that is none.
func sv8Packets(b []byte) (ps []packet, at []int64) {
	for pos := len(sv8Magic); pos < len(b); {
		p, ok := parsePacket(b[pos:], int64(len(b)-pos))
		if !ok {
			break
		}
		ps, at = append(ps, p), append(at, int64(pos))
		pos += int(p.size)
	}
	return ps, at
}

// Every audio packet of an mpcenc r475 encode, the tests' fixtures, parses frame by frame, from its
// key frame, to 2^block_pwr frames with 7 or fewer of its bits left, the padding to its last byte;
// the last to the rest of the frames the encoder wrote, as many as the stream's count and the
// synthesis delay's 481 samples take at 1152 a frame, the frame behind them running past the packet
// (the pipe-written ones' headers count a placeholder: mpcdec plays their 39 and 77 frames).
func TestSV8PacketsParseToTheirFrames(t *testing.T) {
	for _, c := range []struct {
		path   string
		frames int64
	}{
		{"../../testdata/sv8-stereo.mpc", 77},
		{"../../testdata/sv8-mono.mpc", 84},
		{"../../testdata/sv8-pipe.mpc", 39},
		{"../../testdata/sv8-silent-tail.mpc", 77},
		{"../../testdata/chapters.mpc", 18},
	} {
		b, err := os.ReadFile(c.path)
		if err != nil {
			t.Fatal(err)
		}
		h, err := parseHeader(b)
		if err != nil {
			t.Fatal(err)
		}
		src := core.BytesSource(b)
		ps, at := sv8Packets(b)
		var audio []int
		for i, p := range ps {
			if p.key == keyAudio {
				audio = append(audio, i)
			}
		}
		per := int64(1) << h.blockPwr
		for k, i := range audio {
			p := ps[i]
			stated := (p.size - int64(p.hdrLen)) * 8
			r, err := newSV8Bits(context.Background(), src, at[i]+int64(p.hdrLen), p.size-int64(p.hdrLen), 1<<20)
			if err != nil {
				t.Fatal(err)
			}
			var f sv8Frame
			frames, end := int64(0), int64(0)
			for frames < per {
				if f.read(r, &h, frames == 0); r.pos > stated {
					break
				}
				frames, end = frames+1, r.pos
			}
			want := per
			if k == len(audio)-1 {
				want = c.frames - int64(len(audio)-1)*per
			}
			if left := stated - end; frames != want || left > 7 || r.err != nil {
				t.Errorf("%s, audio packet %d of %d: %d frames, %d bits left (%v); want %d frames, 7 or fewer bits",
					c.path, k+1, len(audio), frames, left, r.err, want)
			}
		}
	}
}

// Each canonical code of the frame syntax fills its code space, one symbol for each code where the
// parse reads symbols.
func TestSV8CodesFillTheirCodeSpace(t *testing.T) {
	codes := map[string]*sv8Code{"bands": &sv8Bands, "Q1": &sv8Q1, "Q9 and up": &sv8Q9}
	for i, name := range []string{"first", "second"} {
		codes[name+" resolution"], codes[name+" SCFI"], codes[name+" DSCF"] = &sv8Res[i], &sv8SCFI[i], &sv8DSCF[i]
		codes[name+" Q2"], codes[name+" Q3 and Q4"] = &sv8Q2[i], &sv8Q34[i]
		for q := range sv8Q {
			codes[fmt.Sprintf("%s Q%d", name, q+5)] = &sv8Q[q][i]
		}
	}
	for name, c := range codes {
		space, n := 0, 0
		for l, k := range c.counts {
			space += int(k) << (16 - (l + 1))
			n += int(k)
		}
		if space != 1<<16 || c.syms != nil && len(c.syms) != n {
			t.Errorf("%s: codes cover %d of %d, %d symbols for %d codes", name, space, 1<<16, len(c.syms), n)
		}
	}
}

// spans records the reads a source serves.
type spans struct {
	core.ReaderAtSized
	got [][2]int64
}

func (s *spans) ReadAt(p []byte, off int64) (int, error) {
	s.got = append(s.got, [2]int64{off, off + int64(len(p))})
	return s.ReaderAtSized.ReadAt(p, off)
}

// Counting the frames of an audio packet reads its payload, each byte once, and nothing outside it,
// nor past the bytes the file holds of it: a whole packet with packets behind it, one cut short, and
// one cut inside its first frame.
func TestSV8FramesReadOnlyTheirPacket(t *testing.T) {
	mono, err := os.ReadFile("../../testdata/sv8-mono.mpc")
	if err != nil {
		t.Fatal(err)
	}
	stereo, err := os.ReadFile("../../testdata/sv8-stereo.mpc")
	if err != nil {
		t.Fatal(err)
	}
	silent, err := os.ReadFile("../../testdata/sv8-silent-tail.mpc")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name   string
		file   []byte
		packet int // which audio packet, from 0
		held   int64
		frames int64
	}{
		{"the third of sv8-mono.mpc", mono, 2, int64(len(mono)), 16},
		{"sv8-stereo.mpc cut at 8000", stereo, 0, 8000, 32},
		{"sv8-stereo.mpc cut at 1200", stereo, 0, 1200, 0},
		{"the last of sv8-silent-tail.mpc, 13 one-bit frames", silent, 1, int64(len(silent)), 13},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, err := parseHeader(c.file)
			if err != nil {
				t.Fatal(err)
			}
			ps, at := sv8Packets(c.file)
			k := -1
			for i, p := range ps {
				if p.key == keyAudio {
					if k++; k == c.packet {
						ps, at = ps[i:], at[i:]
						break
					}
				}
			}
			p, from := ps[0], at[0]
			src := &spans{ReaderAtSized: core.BytesSource(c.file)}
			frames, err := sv8Frames(context.Background(), src, from, p, c.held, h, 1<<20)
			if err != nil || frames != c.frames {
				t.Fatalf("%d frames, %v; want %d", frames, err, c.frames)
			}
			lo, hi := from+int64(p.hdrLen), min(from+p.size, c.held)
			read := int64(0)
			for _, s := range src.got {
				if s[0] < lo || s[1] > hi {
					t.Errorf("read [%d, %d), outside the packet's payload held, [%d, %d)", s[0], s[1], lo, hi)
				}
				read += s[1] - s[0]
			}
			if read > hi-lo {
				t.Errorf("read %d bytes of a payload of %d held; want each byte once", read, hi-lo)
			}
		})
	}
}

// zeros is a source of size zero bytes.
type zeros int64

func (z zeros) ReadAt(p []byte, off int64) (int, error) {
	clear(p)
	return len(p), nil
}

func (z zeros) Size() int64 { return int64(z) }

// The largest audio packet the format allows, 2^14 frames, parses in linear time, frame by frame:
// zero bits, which take each code at its longest, in frames of up to 32 bands, about 28 MB of
// them. Measured here: about 0.13 s, 3.7 s under the race detector; counting each frame from the
// key frame again, quadratic, ran past 200 s. The bound is 30 s.
func TestSV8LargestPacketParsesInLinearTime(t *testing.T) {
	h := header{streamVersion: 8, maxBand: 21, ms: true, blockPwr: 14}
	const size = 64 << 20
	p := packet{key: keyAudio, hdrLen: 5, size: size}
	start := time.Now()
	frames, err := sv8Frames(context.Background(), zeros(size), 0, p, size, h, 1<<20)
	if took := time.Since(start); err != nil || frames != 1<<14-1 || took > 30*time.Second {
		t.Errorf("%d frames, %v, in %s; want %d within 30 s", frames, err, took, 1<<14-1)
	}
}

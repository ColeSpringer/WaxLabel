package mp3

import (
	"bytes"
	"context"
	"encoding/binary"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/colespringer/waxlabel/internal/core"
	"github.com/colespringer/waxlabel/internal/testfile"
)

// apeTag is an APE tag of n bytes of items between its header and footer records, as mp3gain and
// foobar2000 write one.
func apeTag(n int) []byte {
	record := func(flags uint32) []byte {
		b := append([]byte("APETAGEX"), make([]byte, 24)...)
		binary.LittleEndian.PutUint32(b[8:], 2000)
		binary.LittleEndian.PutUint32(b[12:], uint32(n+32))
		binary.LittleEndian.PutUint32(b[20:], flags)
		return b
	}
	return slices.Concat(record(0xA0000000), make([]byte, n), record(0x80000000))
}

// encoded is n of the Layer III frame f as an encoder writes them: the first refers to no data ahead
// of it, and each behind it does.
func encoded(f []byte, n int) []byte {
	next := slices.Clone(f)
	if f[1]&0x08 != 0 { // MPEG-1, a main_data_begin of 9 bits
		next[5] |= 0x80
	} else {
		next[4] = 1
	}
	return slices.Concat(f, frames(next, n-1))
}

// A frame may be a file's first where it is of Layer III, refers to no main data ahead of it and its
// side information holds together: within the standard's limits, for no more data than its bytes hold.
func TestOpensPlain(t *testing.T) {
	with := func(f []byte, set map[int]byte) []byte {
		f = slices.Clone(f)
		for at, b := range set {
			f[at] = b
		}
		return f
	}
	protected := with(frame44(), map[int]byte{1: 0xFA, 4: 0x12, 5: 0x34}) // a CRC, whatever it is, ahead of the side information
	for _, c := range []struct {
		name string
		b    []byte
		want bool
	}{
		{"MPEG-1", frame44(), true},
		{"MPEG-1, data from a byte ahead", with(frame44(), map[int]byte{5: 0x80}), false},
		{"MPEG-1, data from 2 bytes ahead", with(frame44(), map[int]byte{4: 0x01}), false},
		{"MPEG-1, a CRC", protected, true},
		{"MPEG-1, a CRC, data from ahead", with(protected, map[int]byte{6: 0x01}), false},
		{"MPEG-2", frame24(), true},
		{"MPEG-2, data from a byte ahead", with(frame24(), map[int]byte{4: 0x01}), false},
		{"MPEG-2, private bits set", with(frame24(), map[int]byte{5: 0xC0}), true},
		{"more data than the frame holds", with(frame44(), map[int]byte{6: 0x0F, 7: 0xFF}), false},         // a part2_3_length of 4095 bits
		{"a granule out of the standard's limits", with(frame44(), map[int]byte{8: 0xFF, 9: 0x80}), false}, // big_values of 511
		{"Layer II", frameKind([4]byte{0xFF, 0xFD, 0x80, 0x00}, 417), false},
		{"no bitrate", frameOf(417, 0x00), false},
		{"its side information cut", frame44()[:35], false},
	} {
		h, ok := decodeHeader(c.b)
		if got := opensPlain(c.b, h); !ok || got != c.want {
			t.Errorf("%s: %v (header %v), want %v", c.name, got, ok, c.want)
		}
	}
}

// A chapter a cut left short is as long joined as alone, its whole frames, and leaves the next one's
// length alone, wherever in a frame the cut fell and whatever tags end the one and open the other: a
// byte or three into the frame, where the next file's first bytes complete a header, or where the
// length of the cut frame runs just to that file's header frame, to a tag of it, or past them to a
// frame of its audio, so that they lie unseen inside the cut one.
func TestWalkMPEGFramesWhereverACutFell(t *testing.T) {
	bare := append([]byte("TAG\x13;020 1"), make([]byte, 118)...)
	plain := func(n, size int, rate byte, bps int) ([]byte, streams) {
		return frames(frameOf(size, rate), n), sumOf(uint64(n), int64(n*size), 0, bps, 0)
	}
	low, slow := plain(9, 208, 0x50, 64000) // so short that several lie in a cut frame
	level, slevel := plain(3, 417, 0x90, 128000)
	head := lameFrame(0x0F, 9, "Lavc61.19", 1105, 700)
	headed := func(audio []byte, s streams) ([]byte, streams) {
		s.samples -= 1805
		return slices.Concat(head, audio), s
	}
	xing, vbri := frame44(), frame44() // headers that state no delay
	copy(xing[36:], "Xing")
	copy(vbri[36:], "VBRI")
	bare24 := streams{frames: 6, bytes: 6 * 192, rate: 64000, kinds: 1,
		encoded: core.SamplesAtRate(6*576, 24000, 44100), samples: core.SamplesAtRate(6*576, 24000, 44100)}
	lowHeaded, slowHeaded := headed(low, slow)
	levelHeaded, slevelHeaded := headed(slices.Concat(level, level, level), slevel.plus(slevel).plus(slevel))
	other := streams{frames: 6, bytes: 6 * 192, rate: 64000, kinds: 1,
		encoded: core.SamplesAtRate(6*576, 24000, 44100), samples: core.SamplesAtRate(6*576-1656, 24000, 44100)}
	for _, size := range []int{417, 1044} { // 128 and 320 kbps
		cut := frameOf(size, map[int]byte{417: 0x90, 1044: 0xE0}[size])
		f, _ := decodeHeader(cut)
		file := slices.Concat(lameFrame(0x0F, 3, "LAME3.100", 576, 1080), encoded(cut, 2)) // of the three frames it counts
		own := sumOf(2, int64(2*size), 576+529, map[int]int{417: 128000, 1044: 320000}[size], 0)
		for _, c := range []struct {
			name string
			data []byte // what follows the cut
			tags int
			want streams
		}{
			{"a header frame", levelHeaded, 0, slevelHeaded},
			{"a header frame ahead of short frames", lowHeaded, 0, slowHeaded},
			{"a Xing header frame ahead of short frames", slices.Concat(xing, low), 0, slow},
			{"a VBRI header frame ahead of short frames", slices.Concat(vbri, low), 0, slow},
			{"a short tag", slices.Concat(id3v2Tag(40), levelHeaded), 1, slevelHeaded},
			{"a short tag, short frames", slices.Concat(id3v2Tag(40), lowHeaded), 1, slowHeaded},
			{"a tag longer than the frame", slices.Concat(id3v2Tag(2000), levelHeaded), 1, slevelHeaded},
			{"an ID3v1 tag", slices.Concat(id3v1Tag(), levelHeaded), 1, slevelHeaded},
			{"an ID3v1 tag with control bytes", slices.Concat(bare, levelHeaded), 1, slevelHeaded},
			{"an ID3v1 tag, then a tag", slices.Concat(id3v1Tag(), id3v2Tag(40), lowHeaded), 2, slowHeaded},
			{"an APE tag", slices.Concat(apeTag(60), levelHeaded), 0, slevelHeaded},
			{"an APE tag, then an ID3v1 tag and a tag", slices.Concat(apeTag(60), id3v1Tag(), id3v2Tag(40), lowHeaded), 2, slowHeaded},
			{"an APE tag longer than the frame, then a tag", slices.Concat(apeTag(1900), id3v2Tag(40), levelHeaded), 1, slevelHeaded},
			{"a tag, then frames without a header", slices.Concat(id3v2Tag(40), level), 1, slevel},
			{"a tag, then short frames without a header", slices.Concat(id3v2Tag(40), low), 1, slow},
			{"an ID3v1 tag, then short frames without a header", slices.Concat(id3v1Tag(), low), 1, slow},
			{"an ID3v1 tag with control bytes, then short frames without a header", slices.Concat(bare, low), 1, slow},
			{"frames alone", encoded(level[:417], 3), 0, slevel},
			{"short frames alone", encoded(low[:208], 9), 0, slow},
			{"short frames alone, of an encoder that never refers back", low, 0, slow},
			{"frames of another kind alone", encoded(frame24(), 6), 0, bare24},
			{"an APE tag, then short frames without a header", slices.Concat(apeTag(60), low), 0, slow},
			{"a tag, then a stream of another kind", slices.Concat(id3v2Tag(40), headed24(6, 576, 1080)), 1, other},
			{"a stream of another kind", headed24(6, 576, 1080), 0, other},
		} {
			want := own.plus(c.want)
			want.tags = c.tags
			ape := 0 // the bytes of an APE tag, which the stream goes on past as past those of the cut frame
			if bytes.HasPrefix(c.data, []byte("APETAGEX")) {
				ape = 32 + int(binary.LittleEndian.Uint32(c.data[12:]))
			}
			for at := range size {
				want.gap = int64(at + ape)
				if at == 0 && strings.Contains(c.name, "alone") {
					continue // a cut between two frames leaves nothing that tells the next file's from the same one's
				}
				data := slices.Concat(file, cut[:at], c.data)
				ranges := [][2]int64{{0, int64(len(data))}}
				got, err := walkMPEGFrames(context.Background(), core.BytesSource(data), f, ranges, testLimits)
				if err != nil || got != want {
					t.Errorf("%s, cut %d bytes into a frame of %d: %+v (err %v), want %+v", c.name, at, size, got, err, want)
				}
			}
		}
	}
}

// Audio that spells an ID3v1 tag's magic opens no file, wherever in a frame it does, though its 128
// bytes run just to a frame, as in frames shorter than that they do at one place in each.
func TestWalkMPEGFramesLeavesATagSpelledInAudio(t *testing.T) {
	for _, header := range [][4]byte{
		{0xFF, 0xF3, 0x30, 0xC0}, {0xFF, 0xF3, 0x40, 0xC0}, {0xFF, 0xF3, 0x44, 0xC0}, {0xFF, 0xF3, 0x54, 0xC0}, // 24 and 32 kbps at 22.05 kHz, 32 and 40 at 24
		{0xFF, 0xFB, 0x10, 0xC0}, {0xFF, 0xFB, 0x90, 0x00}, // 32 and 128 kbps at 44.1 kHz
	} {
		f, _ := decodeHeader(header[:])
		size := frameLength(f)
		plain := encoded(frameKind(header, size), 12)
		for at := 5*size + 6; at < 6*size-3; at++ {
			data := slices.Clone(plain)
			copy(data[at:], "TAG\x13")
			got, err := walkMPEGFrames(context.Background(), core.BytesSource(data), f, [][2]int64{{0, int64(len(data))}}, testLimits)
			if err != nil || got.frames != 12 || got.tags != 0 {
				t.Errorf("TAG %d bytes into a frame of %d: %+v (err %v), want 12 frames and no tag", at-5*size, size, got, err)
			}
		}
	}
}

// Frames that each hold the magic of a file's opening cost a walk no more for the letters of other
// magics among them: each kind is looked for from where it was last found, not anew from every frame.
func TestWalkMPEGFramesStaysLinearAmongTheLettersOfMagics(t *testing.T) {
	frame := slices.Concat([]byte{0xFF, 0xF3, 0x14, 0xC0}, []byte("IIIIXingIIIIIIIIIIII")) // 8 kbps at 24 kHz
	f, _ := decodeHeader(frame)
	data := bytes.Repeat(frame, 2<<20/len(frame))
	start := time.Now()
	got, err := walkMPEGFrames(context.Background(), core.BytesSource(data), f, [][2]int64{{0, int64(len(data))}}, testLimits)
	if err != nil || got.frames != uint64(len(data)/len(frame)) {
		t.Errorf("%+v (err %v), want every frame", got, err)
	}
	if took := time.Since(start); took > 3*time.Second { // 0.05 s, and 17 where every frame has each letter in the buffer looked at
		t.Errorf("%v for %d MiB", took, len(data)>>20)
	}
}

// Tags whose first frame leads to one run of small frames, each of which has the whole run stepped
// through as far as the buffer holds it, cost a walk a constant a byte however many lead there: lying
// in bytes that are no frame, the run longer than the buffer, or spelled inside frames nothing follows.
func TestWalkMPEGFramesStaysLinearAmongTagsThatShareTheirFrames(t *testing.T) {
	f, _ := decodeHeader(frame44())
	const size = 8 << 20
	// lead is a tag of a PRIV frame that skips skip bytes, which ends inside the last frame of the run.
	lead := func(skip, run int) []byte {
		n := 10 + skip + run - 5
		return slices.Concat([]byte{'I', 'D', '3', 3, 0, 0, byte(n >> 21 & 0x7F), byte(n >> 14 & 0x7F), byte(n >> 7 & 0x7F), byte(n & 0x7F)},
			[]byte("PRIV"), binary.BigEndian.AppendUint32(nil, uint32(skip)), []byte{0, 0})
	}
	small := testfile.ID3Frame(3, "TIT2", []byte{0})
	long, short := bytes.Repeat(small, 5400), bytes.Repeat(small, 2700)
	junk := frames(frame44(), 2)
	for n := 1600; n > 0; n-- {
		junk = append(junk, lead((n-1)*20, len(long))...)
	}
	junk = append(junk, long...)
	loud := frameOf(1044, 0xE0) // 320 kbps
	var spelled []byte
	for n := 15; n > 0; n-- {
		holding := slices.Clone(loud)
		for at := 4; at+20 <= len(holding); at += 20 {
			copy(holding[at:], lead(len(holding)-at-20+1+(n-1)*(2*len(loud)+1), len(short)))
		}
		spelled = slices.Concat(spelled, loud, holding, junkOf(1))
	}
	spelled = append(spelled, short...)
	for name, unit := range map[string][]byte{"among bytes that are no frame": junk, "inside frames": spelled} {
		data := slices.Concat(bytes.Repeat(unit, size/len(unit)), frames(frame44(), 3))
		start := time.Now()
		got, err := walkMPEGFrames(context.Background(), core.BytesSource(data), f, [][2]int64{{0, int64(len(data))}}, testLimits)
		took := time.Since(start)
		if err != nil || got.frames < uint64(size/len(unit)) {
			t.Errorf("%s: %+v (err %v), want a frame a unit at least", name, got, err)
		}
		if took > 3*time.Second { // 0.08 s, and 8 to 11 where each steps through all it leads to
			t.Errorf("%s: %v for %d MiB", name, took, size>>20)
		}
	}
}

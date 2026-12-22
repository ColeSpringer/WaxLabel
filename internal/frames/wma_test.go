package frames

import (
	"bytes"
	"slices"
	"testing"
)

// bitWriter builds a codec packet, most significant bit first.
type bitWriter struct {
	b []byte
	n int // bits written
}

func (w *bitWriter) put(v, n int) *bitWriter {
	for i := n - 1; i >= 0; i-- {
		if w.n%8 == 0 {
			w.b = append(w.b, 0)
		}
		w.b[w.n/8] |= byte(v>>i&1) << (7 - w.n%8)
		w.n++
	}
	return w
}

// zeros writes n bits the count does not read.
func (w *bitWriter) zeros(n int) *bitWriter {
	for range n {
		w.put(0, 1)
	}
	return w
}

// from writes the bits of o from bit i up to bit j.
func (w *bitWriter) from(o *bitWriter, i, j int) *bitWriter {
	for ; i < j; i++ {
		w.put(int(o.b[i/8]>>(7-i%8)), 1)
	}
	return w
}

// packet is what was written, filled to n bytes with zero bits.
func (w *bitWriter) packet(t *testing.T, n int) []byte {
	t.Helper()
	if w.n > 8*n {
		t.Fatalf("setup: %d bits in a packet of %d bytes", w.n, n)
	}
	return append(slices.Clone(w.b), make([]byte, n-len(w.b))...)
}

// counted is the samples the counter of a stream of the format f makes of packets.
func counted(t *testing.T, f WMAFormat, packets ...[]byte) int64 {
	t.Helper()
	n := f.Counter()
	if n == nil {
		t.Fatal("setup: the stream's frames are not counted")
	}
	for _, p := range packets {
		n.Packet(p)
	}
	return n.Samples()
}

// proFormat is a WMA Pro stream of 64-byte codec packets: a header of 6 bits and a count of 10, then
// frames that open with their length in 10 bits and close with whether another follows.
func proFormat() WMAFormat {
	extra := make([]byte, 18)
	extra[14] = 0xE0
	return WMAFormat{Tag: 0x0162, Rate: 44100, Channels: 2, Align: 64, Extra: extra}
}

func proHeader(rest int) *bitWriter { return new(bitWriter).zeros(6).put(rest, 10) }

// frame writes a frame of n bits, more saying whether another follows it in the packet.
func (w *bitWriter) frame(n, more int) *bitWriter { return w.put(n, 10).zeros(n-11).put(more, 1) }

// WMA Pro's frames, 2048 samples each at 44.1 kHz, count where the packets hold them whole, all but
// the first, which the decoder discards: those a packet holds, and one that runs on into the next
// packet, its length in the packet it begins in or split between the two. A packet's frames end at
// one that says so or at a length of zero.
func TestProFrames(t *testing.T) {
	const align, body = 64, 64*8 - 16 // the bits behind a packet's header
	two := proHeader(0).frame(100, 1).frame(120, 0).packet(t, align)
	runsOn := proHeader(0).frame(100, 1).put(body, 10).zeros(body-110).packet(t, align) // the second, 100 bits of it to come
	split := proHeader(0).frame(100, 1).frame(body-107, 1).zeros(7).packet(t, align)    // 7 bits of the third's length
	rest := func(n int) []byte { return proHeader(n).zeros(n).frame(50, 0).packet(t, align) }
	for _, c := range []struct {
		name    string
		objects [][]byte
		want    int64
	}{
		{"none", nil, 0},
		{"the one the decoder discards", [][]byte{proHeader(0).frame(100, 0).packet(t, align)}, 0},
		{"two and padding", [][]byte{two}, 1},
		{"two packets", [][]byte{two, two}, 3},
		{"one begun and not finished", [][]byte{runsOn}, 0},
		{"one that runs on", [][]byte{runsOn, rest(100)}, 2},
		{"one whose length is split", [][]byte{split, rest(100)}, 3},
		{"one that ends the next packet, its count at the most it can state", [][]byte{runsOn, proHeader(1023).packet(t, align)}, 1},
		{"the rest of one whose start is missing", [][]byte{rest(100), two}, 2},
		{"a length of zero", [][]byte{proHeader(0).frame(100, 1).packet(t, align), two}, 2},
		{"two packets in an object", [][]byte{slices.Concat(two, two)}, 3},
		{"an object short of a packet", [][]byte{two, two[:40], two}, 3},
	} {
		if got := counted(t, proFormat(), c.objects...); got != c.want*2048 {
			t.Errorf("%s: %d samples, want %d frames of 2048", c.name, got, c.want)
		}
	}
	for name, change := range map[string]func(*WMAFormat){
		"no length ahead of a frame": func(f *WMAFormat) { f.Extra[14] = 0xA0 },
		"no block align":             func(f *WMAFormat) { f.Align = 0 },
		"no flags":                   func(f *WMAFormat) { f.Extra = f.Extra[:14] },
	} {
		f := proFormat()
		if change(&f); f.Counter() != nil {
			t.Errorf("%s: counted", name)
		}
	}
	for _, noise := range [][]byte{bytes.Repeat([]byte{0xFF}, align), bytes.Repeat([]byte{0x00, 0x40}, align)} {
		if got := counted(t, proFormat(), noise, noise); got < 0 || got > 2048*8*4*align {
			t.Errorf("%d samples of noise", got)
		}
	}
}

// trimmed writes a frame of n bits whose header, one tile of both channels, takes start samples off
// its start and end off its end.
func (w *bitWriter) trimmed(n, more, start, end int) *bitWriter {
	return w.put(n, 10).put(1, 1).put(0, 1).put(0, 1).put(0x55, 8). // the tiles, no transform, and a gain
									put(1, 1).put(1, 1).put(start, 12).put(1, 1).put(end, 12).zeros(n-49).put(more, 1)
}

// A WMA Pro frame plays its samples less those its header takes off either end, as the encoder states
// what it padded the stream's last one with, the header in one packet or split between two. The first
// plays nothing whatever its own says; one taken whole, as the first of a stream joined on, neither.
func TestProFrameTrims(t *testing.T) {
	const align, body = 64, 64*8 - 16
	last := new(bitWriter).trimmed(120, 0, 0, 1461)
	for held := 1; held < last.n; held++ { // bits of the last frame in the packet that begins it
		before := proHeader(0).frame(100, 1).frame(body-100-held, 1).from(last, 0, held).packet(t, align)
		behind := proHeader(last.n-held).from(last, held, last.n).packet(t, align)
		if got := counted(t, proFormat(), before, behind); got != 2*2048-1461 {
			t.Fatalf("%d bits of the last frame in the packet before: %d samples, want a frame and %d", held, got, 2048-1461)
		}
	}
	for _, c := range []struct {
		name   string
		packet *bitWriter
		want   int64
	}{
		{"in one packet", proHeader(0).trimmed(100, 1, 2048, 0).frame(100, 1).trimmed(120, 0, 0, 1461), 2*2048 - 1461},
		{"a stream joined on", proHeader(0).trimmed(100, 1, 2048, 0).trimmed(100, 1, 0, 100).trimmed(100, 1, 2048, 0).frame(100, 0), 2048 - 100 + 2048},
		{"more than the frame holds", proHeader(0).frame(100, 1).trimmed(100, 1, 2000, 2000).frame(100, 0), 2048},
		{"a frame too short for its header", proHeader(0).frame(100, 1).put(20, 10).put(1, 1).zeros(8).put(0, 1), 2048},
	} {
		if got := counted(t, proFormat(), c.packet.packet(t, align)); got != c.want {
			t.Errorf("%s: %d samples, want %d", c.name, got, c.want)
		}
	}
}

// voiceAlign is the length of the test's WMA Voice packets, whose headers count the bits of the
// superframe before in 11.
const voiceAlign = 200

// voiceFormat is a WMA Voice stream at 16 kHz with 16 line spectral pairs, whose frame type n is coded
// as the n-th code.
func voiceFormat() WMAFormat {
	extra := make([]byte, 46)
	extra[19] = 0x10
	tree := new(bitWriter)
	for i := range 17 {
		tree.put(i/3, 3)
	}
	copy(extra[22:], tree.b)
	return WMAFormat{Tag: 0x000A, Rate: 16000, Channels: 1, Align: voiceAlign, Extra: extra}
}

// voiceHeader opens a packet that begins n superframes behind spill bits of the one before, residual
// saying each states its line spectral pairs once.
func voiceHeader(residual, n, spill int) *bitWriter {
	w := new(bitWriter).zeros(4).put(residual, 1)
	for ; n >= 0x3F; n -= 0x3F {
		w.put(0x3F, 6)
	}
	return w.put(n, 6).put(spill, 11).zeros(spill)
}

// voiceBits is what a frame of each type holds past its type's code at 16 kHz: a pitch of 8 bits for
// the types that state one a frame, or of 9 for the first block and 6 for each further one, and its
// other fields.
var voiceBits = [17]int{8, 28, 8 + 54, 8 + 80, 8 + 104, 8 + 108, 8 + 132, 8 + 168,
	9 + 6 + 64, 9 + 6 + 80, 9 + 6 + 104, 9 + 3*6 + 108, 9 + 3*6 + 132, 9 + 3*6 + 168,
	9 + 7*6 + 176, 9 + 7*6 + 208, 9 + 7*6 + 256}

// superframe writes a superframe of a frame of type n and two of type 1 that plays plays samples,
// with stats groups of 10 bits of statistics behind them.
func (w *bitWriter) superframe(residual, plays, stats, n int) *bitWriter {
	w.put(1, 1)
	if plays == 480 {
		w.put(0, 1)
	} else {
		w.put(1, 1).put(plays, 12)
	}
	if residual == 1 {
		w.zeros(60)
	}
	for _, n := range [3]int{n, 1, 1} {
		if residual == 0 {
			w.zeros(34)
		}
		for range n / 3 {
			w.put(3, 2) // on to the next three codes
		}
		w.put(n%3, 2).zeros(voiceBits[n])
	}
	if stats == 0 {
		return w.put(0, 1)
	}
	return w.put(1, 1).put(stats-1, 4).zeros(10 * stats)
}

// WMA Voice's superframes play 480 samples each. Those begun ahead of the last packet are whole; the
// last packet's own are walked, to see which are.
func TestVoiceFrames(t *testing.T) {
	one := new(bitWriter).superframe(1, 480, 0, 1)
	const part = 137 // bits of the third superframe in the packet that begins it
	begun := voiceHeader(1, 3, voiceAlign*8-22-2*one.n-part).from(one, 0, one.n).from(one, 0, one.n).from(one, 0, part).packet(t, voiceAlign)
	for _, c := range []struct {
		name    string
		objects [][]byte
		want    int64
	}{
		{"none", nil, 0},
		{"two whole and one begun", [][]byte{begun}, 2},
		{"three, the packet ahead of the last", [][]byte{begun, voiceHeader(1, 0, one.n-part).packet(t, voiceAlign)}, 3},
		{"a count of 130, over three fields", [][]byte{voiceHeader(1, 130, 0).packet(t, voiceAlign), voiceHeader(1, 0, 8).packet(t, voiceAlign)}, 130},
		{"statistics", [][]byte{voiceHeader(1, 2, 0).superframe(1, 480, 16, 1).superframe(1, 480, 1, 1).packet(t, voiceAlign)}, 2},
		{"music, which no superframe walks", [][]byte{voiceHeader(1, 1, 0).packet(t, voiceAlign)}, 0},
		{"two packets in an object", [][]byte{slices.Concat(begun, begun)}, 5},
		{"an object short of a packet", [][]byte{begun, begun[:40], begun}, 5},
	} {
		if got := counted(t, voiceFormat(), c.objects...); got != c.want*480 {
			t.Errorf("%s: %d samples, want %d superframes of 480", c.name, got, c.want)
		}
	}
	for name, change := range map[string]func(*WMAFormat){
		"a short tree":             func(f *WMAFormat) { f.Extra = f.Extra[:28] },
		"a tree of one code":       func(f *WMAFormat) { clear(f.Extra[22:]) },
		"a rate of no pitch range": func(f *WMAFormat) { f.Rate = 4000 },
		"a rate past any":          func(f *WMAFormat) { f.Rate = 1 << 30 },
		"no block align":           func(f *WMAFormat) { f.Align = 0 },
	} {
		f := voiceFormat()
		if change(&f); f.Counter() != nil {
			t.Errorf("%s: counted", name)
		}
	}
	if noise := bytes.Repeat([]byte{0xFF}, voiceAlign); counted(t, voiceFormat(), noise, noise) < 0 {
		t.Error("samples of noise below none")
	}
}

// A superframe is as long as its frames' types say: whole in a packet that ends with it, and not in
// one a bit shorter, which the bits behind the header stand for.
func TestVoiceFrameTypes(t *testing.T) {
	for n := range voiceBits {
		for residual := range 2 {
			w := new(bitWriter).superframe(residual, 480, 0, n)
			for short, want := range []int64{1, 0} {
				spill := voiceAlign*8 - 22 - w.n + short
				file := voiceHeader(residual, 1, spill).from(w, 0, w.n-short).packet(t, voiceAlign)
				if got := counted(t, voiceFormat(), file); got != want*480 {
					t.Errorf("type %d, residual %d, %d bits short: %d samples, want %d superframes", n, residual, short, got, want)
				}
			}
		}
	}
}

// A frame type's code of more full groups than any has ends the walk of its packet.
func TestVoiceFrameTypeOfNoEnd(t *testing.T) {
	w := voiceHeader(0, 1, 0).put(1, 1).put(0, 1).zeros(34)
	for range 100 {
		w.put(3, 2)
	}
	if got := counted(t, voiceFormat(), w.packet(t, voiceAlign)); got != 0 {
		t.Errorf("%d samples, want none", got)
	}
}

// The stream's last superframe may state that it plays fewer samples, in the last packet or, begun in
// the packet before, there or in part.
func TestVoiceLastSuperframe(t *testing.T) {
	last := new(bitWriter).superframe(1, 160, 0, 1)
	if got := counted(t, voiceFormat(), voiceHeader(1, 1, 0).from(last, 0, last.n).packet(t, voiceAlign)); got != 160 {
		t.Errorf("in the last packet: %d samples, want 160", got)
	}
	for _, ahead := range []int{150, 14, 13, 2, 1} {
		one := new(bitWriter).superframe(1, 480, 0, 1)
		before := voiceHeader(1, 2, voiceAlign*8-22-one.n-ahead).from(one, 0, one.n).from(last, 0, ahead)
		behind := new(bitWriter).put(1, 5).put(0, 6).put(last.n-ahead, 11).from(last, ahead, last.n)
		if got := counted(t, voiceFormat(), before.packet(t, voiceAlign), behind.packet(t, voiceAlign)); got != 480+160 {
			t.Errorf("%d bits of it in the packet before: %d samples, want 480 and 160", ahead, got)
		}
	}
}

// The codecs decode frames of one length each, by version and rate, and for WMA Pro and Lossless by
// their codec flags; WMA Voice and others have none.
func TestWMAFrameLen(t *testing.T) {
	for _, c := range []struct {
		tag   uint16
		rate  int
		flags uint16
		want  int
	}{
		{0x0160, 8000, 0, 512}, {0x0161, 16000, 0, 512},
		{0x0160, 22050, 0, 1024}, {0x0161, 22050, 0, 1024}, {0x0160, 32000, 0, 1024},
		{0x0161, 32000, 0, 2048}, {0x0160, 44100, 0, 2048}, {0x0161, 48000, 0, 2048}, {0x0161, 96000, 6, 2048},
		{0x0162, 44100, 0xE0, 2048}, {0x0162, 96000, 0xE0, 4096}, {0x0163, 192000, 0, 8192}, {0x0163, 22050, 0x1A1, 1024},
		{0x0162, 44100, 0xE2, 4096}, {0x0162, 44100, 0xE4, 1024}, {0x0162, 44100, 0xE6, 512},
		{0x000A, 16000, 0, 0}, {0x0001, 44100, 0, 0},
	} {
		f := WMAFormat{Tag: c.tag, Rate: c.rate, Extra: append(make([]byte, 14), byte(c.flags), byte(c.flags>>8))}
		if got := f.FrameLen(); got != c.want {
			t.Errorf("%#x at %d Hz, flags %#x: frames of %d, want %d", c.tag, c.rate, c.flags, got, c.want)
		}
	}
}

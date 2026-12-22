package asf

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"errors"
	"slices"
	"testing"

	"github.com/colespringer/waxlabel/waxerr"
)

// testPayload is one payload a test packet carries: its stream number, presentation time in ms,
// whether it is compressed, and its body length, or, compressed, the length of each of the two
// objects it carries, whose first bytes count two frames.
type testPayload struct {
	stream     byte
	at         uint32
	compressed bool
	data       int
}

// testPacket builds a data packet with error correction data, byte padding, and payloads whose
// media object number is a byte, offset a dword and replicated data length a byte, each holding its
// media object whole: one payload alone, or several, each with a word length.
func testPacket(send uint32, dur uint16, ps ...testPayload) []byte {
	b := []byte{0x82, 0, 0}
	flags := byte(0x08) // byte padding length
	if len(ps) > 1 {
		flags |= 0x01
	}
	b = append(b, flags, 0x5D, 7) // property flags; padding length 7
	b = binary.LittleEndian.AppendUint32(b, send)
	b = binary.LittleEndian.AppendUint16(b, dur)
	if len(ps) > 1 {
		b = append(b, 0x80|byte(len(ps)))
	}
	for i, p := range ps {
		b = append(b, 0x80|p.stream, byte(i))
		var body []byte
		if p.compressed {
			b = binary.LittleEndian.AppendUint32(b, p.at)
			b = append(b, 1, 23) // replicated data length 1, then the presentation time delta
			for range 2 {
				object := make([]byte, p.data)
				object[0] = 0x02
				body = append(append(body, byte(p.data)), object...)
			}
		} else {
			b = binary.LittleEndian.AppendUint32(b, 0)
			b = append(b, 8)
			b = binary.LittleEndian.AppendUint32(b, uint32(p.data)) // media object size
			b = binary.LittleEndian.AppendUint32(b, p.at)
			body = make([]byte, p.data)
		}
		if len(ps) > 1 {
			b = binary.LittleEndian.AppendUint16(b, uint16(len(body)))
		}
		b = append(b, body...)
	}
	return append(b, make([]byte, 7)...)
}

// timing is a payload's stream and presentation time.
type timing struct {
	stream byte
	at     int64
}

// timings lists the stream and presentation time of each of p's payloads.
func timings(p packet) []timing {
	var ts []timing
	for _, q := range p.payloads {
		ts = append(ts, timing{q.stream, q.at})
	}
	return ts
}

func TestReadPacket(t *testing.T) {
	for _, c := range []struct {
		name      string
		b         []byte
		send, dur int64
		want      []timing
		first     int64 // stream 1's first presentation time, -1 for none
	}{
		{"one payload", testPacket(1114, 371, testPayload{1, 4160, false, 40}), 1114, 371,
			[]timing{{1, 4160}}, 4160},
		{"several", testPacket(743, 139, testPayload{1, 3843, false, 20}, testPayload{1, 3889, false, 20}, testPayload{1, 3935, false, 20}),
			743, 139, []timing{{1, 3843}, {1, 3889}, {1, 3935}}, 3843},
		{"compressed", testPacket(0, 92, testPayload{1, 3000, true, 10}, testPayload{1, 3046, true, 10}), 0, 92,
			[]timing{{1, 3000}, {1, 3046}}, 3000},
		{"compressed alone", testPacket(0, 92, testPayload{2, 3000, true, 10}), 0, 92, []timing{{2, 3000}}, -1},
		{"another stream's", testPacket(5, 40, testPayload{2, 3005, false, 30}, testPayload{1, 3010, false, 30}), 5, 40,
			[]timing{{2, 3005}, {1, 3010}}, 3010},
	} {
		t.Run(c.name, func(t *testing.T) {
			p, ok := readPacket(c.b, int64(len(c.b)))
			if !ok || p.send != c.send || p.dur != c.dur || !slices.Equal(timings(p), c.want) {
				t.Errorf("readPacket = %+v, %v; want send %d dur %d payloads %v", p, ok, c.send, c.dur, c.want)
			}
			if a, ok := p.first(1); ok != (c.first >= 0) || ok && a != c.first {
				t.Errorf("first audio payload at %d, %v; want %d", a, ok, c.first)
			}
		})
	}
	// A packet the file ends inside reads the payloads it holds whole, its 20-byte payloads ending 50
	// and 87 bytes in; one it ends inside the header of reads none.
	whole := testPacket(743, 139, testPayload{1, 3843, false, 20}, testPayload{1, 3889, false, 20})
	for _, c := range []struct {
		n, payloads int
		ok          bool
	}{{5, 0, false}, {14, 0, true}, {49, 0, true}, {50, 1, true}, {86, 1, true}, {87, 2, true}} {
		if p, ok := readPacket(whole[:c.n], int64(len(whole))); ok != c.ok || len(p.payloads) != c.payloads {
			t.Errorf("%d bytes of the packet: %d payloads, %v; want %d, %v", c.n, len(p.payloads), ok, c.payloads, c.ok)
		}
	}
	// A compressed payload's objects are walked, not listed, however many a crafted packet holds: one
	// of zero-length objects, a byte each.
	flood := slices.Concat([]byte{0x82, 0, 0, 0x00, 0x5D, 0, 0, 0, 0, 0, 0, 0x81, 0, 0x1C, 0x0C, 0, 0, 1, 23}, make([]byte, 1<<16))
	p, ok := readPacket(flood, int64(len(flood)))
	if !ok || len(p.payloads) != 1 {
		t.Fatalf("readPacket = %d payloads, %v; want one", len(p.payloads), ok)
	}
	objects := 0
	for range p.payloads[0].objects {
		objects++
	}
	if objects != 1<<16 {
		t.Errorf("the payload holds %d objects, want %d", objects, 1<<16)
	}
	// A whole packet holding a payload past its end is malformed: two payloads, the first's
	// replicated data length a dword with its top bit set.
	huge := []byte{0x82, 0, 0, 0x01, 0x43, 0, 0, 0, 0, 0, 0, 0x42, 0x01, 0, 0, 0, 0x80, 0, 0, 0, 0, 0, 0}
	if _, ok := readPacket(huge, int64(len(huge))); ok {
		t.Error("a replicated data length past the packet read")
	}
}

// The end of the last whole packet holding audio. Sent as its first payload of any stream presents:
// its stated duration's, or its last audio payload's time where video closes it. Sent ahead: the
// step to its last audio payload, from the one before it there or in the packet before.
func TestPacketEnd(t *testing.T) {
	sent := testPacket(743, 139, testPayload{1, 3843, false, 9}, testPayload{1, 3889, false, 9}, testPayload{1, 3982, false, 9})
	early := testPacket(400, 139, testPayload{1, 3843, false, 9}, testPayload{2, 3850, false, 9}, testPayload{1, 3889, false, 9}, testPayload{2, 3900, false, 9})
	alone := testPacket(2228, 371, testPayload{1, 4160, false, 9})
	before := testPacket(1857, 371, testPayload{1, 3975, false, 9})
	for _, c := range []struct {
		name       string
		last, prev []byte
		want       int64
	}{
		{"sent as it presents", sent, nil, 3982},
		{"sent as it presents, one payload", testPacket(224, 46, testPayload{1, 3324, false, 9}), nil, 3324 + 46},
		{"sent within 1 ms of it", testPacket(744, 46, testPayload{1, 3843, false, 9}, testPayload{1, 3889, false, 9}), nil, 3889},
		{"sent as its video presents", testPacket(92, 74, testPayload{2, 3192, false, 9}, testPayload{1, 3226, false, 9}, testPayload{2, 3239, false, 9}, testPayload{1, 3266, false, 9}), nil, 3266},
		{"sent as it presents, video last", testPacket(92, 74, testPayload{1, 3192, false, 9}, testPayload{2, 3226, false, 9}, testPayload{1, 3239, false, 9}, testPayload{2, 3266, false, 9}), nil, 3239},
		{"sent ahead, the step in the packet", early, nil, 3889 + 46},
		{"sent ahead, the step from the packet before", alone, before, 4160 + 185},
		{"sent ahead, nothing before", alone, nil, 4160 + 371},
		{"sent ahead, the last object in fragments", testPacket(400, 139, testPayload{1, 3843, false, 9}, testPayload{1, 3889, false, 9}, testPayload{1, 3889, false, 9}), nil, 3889 + 46},
	} {
		t.Run(c.name, func(t *testing.T) {
			last, _ := readPacket(c.last, int64(len(c.last)))
			var prev *packet
			if c.prev != nil {
				p, _ := readPacket(c.prev, int64(len(c.prev)))
				prev = &p
			}
			if got := packetEnd(last, prev, 1, 3100); got != c.want {
				t.Errorf("packetEnd = %d; want %d", got, c.want)
			}
		})
	}
}

// packets lays out test packets of size bytes each, as a Data Object holds them.
func packets(size int, ps ...[]byte) *bytes.Reader {
	var b []byte
	for _, p := range ps {
		b = append(b, p...)
		b = append(b, make([]byte, size-len(p))...)
	}
	return bytes.NewReader(b)
}

// A cut file's span runs from the first whole packet holding audio to the last one, stepping over
// packets of another stream alone, as a video's do; past maxStep of them at either end it runs
// from the first whole packet's send time or to the last one's send time plus its duration.
func TestPacketSpan(t *testing.T) {
	const size = 256
	video := func(send, dur uint16, at uint32) []byte {
		return testPacket(uint32(send), dur, testPayload{1, at, false, 40})
	}
	// ffmpeg's WMV: audio stream 2, video 1, a packet's duration from its first payload to its last.
	wmv := [][]byte{
		testPacket(0, 46, testPayload{2, 3100, false, 20}, testPayload{1, 3146, false, 20}),
		video(46, 0, 3146),
		video(46, 0, 3146),
		testPacket(46, 40, testPayload{2, 3146, false, 20}, testPayload{1, 3186, false, 20}),
		testPacket(92, 74, testPayload{2, 3192, false, 20}, testPayload{1, 3226, false, 20}, testPayload{2, 3239, false, 20}, testPayload{1, 3266, false, 20}),
		testPacket(166, 80, testPayload{1, 3266, false, 20}, testPayload{2, 3285, false, 20}, testPayload{1, 3306, false, 20}, testPayload{2, 3332, false, 20}, testPayload{1, 3346, false, 20}),
	}
	leadIn := append([][]byte{video(0, 40, 3100)}, wmv[3:]...)
	var longGap [][]byte
	for k := range maxStep {
		longGap = append(longGap, video(uint16(k), 1, uint32(3100+k)))
	}
	longGap = append(longGap, testPacket(maxStep+10, 40, testPayload{2, 3100 + maxStep + 10, false, 20}, testPayload{1, 3150 + maxStep, false, 20}))
	for _, c := range []struct {
		name string
		ps   [][]byte
		want int64
	}{
		{"one packet", wmv[:1], 0},
		{"the last two carry video alone", wmv[:3], 0},
		{"the last carries audio first", wmv[:4], 46},
		{"the last carries video last", wmv[:5], 139},
		{"the last carries video first", wmv[:6], 232},
		{"the first carries video alone", leadIn, 3332 - 3146},
		{"video alone past the bound", longGap, maxStep + 10},
		{"video alone throughout", [][]byte{video(46, 0, 3146), video(86, 40, 3186)}, 80},
	} {
		t.Run(c.name, func(t *testing.T) {
			src := packets(size, c.ps...)
			got, ok, err := packetSpan(src, 0, src.Size(), size, 2, 3100, 1<<20)
			if err != nil || !ok || got != c.want {
				t.Errorf("packetSpan = %d, %v, %v; want %d", got, ok, err, c.want)
			}
		})
	}
}

// testEndOfStream is the chunk ffmpeg's muxer closes a file it cannot seek back in with.
var testEndOfStream = []byte{'$', 'E', 8, 0, 0, 0, 0, 0, 0, 0, 8, 0}

// testSimpleIndex is a Simple Index Object of n entries, as ffmpeg's muxer writes one after a video's
// packets: its GUID and size, a file ID, the time between entries, the most packets an entry spans
// and the entry count, then each entry's packet number and packet count.
func testSimpleIndex(n int) []byte {
	b := []byte{0x90, 0x08, 0x00, 0x33, 0xB1, 0xE5, 0xCF, 0x11, 0x89, 0xF4, 0x00, 0xA0, 0xC9, 0x03, 0x49, 0xCB}
	b = binary.LittleEndian.AppendUint64(b, uint64(56+6*n))
	b = append(b, make([]byte, 16)...)
	b = binary.LittleEndian.AppendUint64(b, 10000000) // an entry a second
	b = binary.LittleEndian.AppendUint32(b, 1)
	b = binary.LittleEndian.AppendUint32(b, uint32(n))
	for k := range n {
		b = binary.LittleEndian.AppendUint32(b, uint32(k))
		b = binary.LittleEndian.AppendUint16(b, 1)
	}
	return b
}

// A Data Object that states no size, as ffmpeg's muxer leaves one on a pipe, runs to the end of the
// file, less the end-of-stream chunk the muxer closes it with, or, in a file with a video stream, to
// the Simple Index Object the muxer writes after the packets, however many packets long. Bytes past
// the last whole packet that are not that chunk are a packet cut short.
func TestUnsizedEnd(t *testing.T) {
	const start, size = 50, 256
	p := testPacket(0, 46, testPayload{1, 3100, false, 40})
	held := slices.Concat(p, make([]byte, size-len(p)))
	three := slices.Concat(make([]byte, start), held, held, held)
	for _, c := range []struct {
		name  string
		file  []byte
		video bool
		end   int64
		cut   bool
	}{
		{"closed by ffmpeg", slices.Concat(three, testEndOfStream), false, start + 3*size, false},
		{"not closed", three, false, start + 3*size, false},
		{"no packets", slices.Concat(make([]byte, start), testEndOfStream), false, start, false},
		{"cut inside a packet", slices.Concat(three, held[:100]), false, start + 3*size + 100, true},
		{"cut 12 bytes into a packet", slices.Concat(three, held[:12]), false, start + 3*size + 12, true},
		{"a video's index, shorter than a packet", slices.Concat(three, testSimpleIndex(10), testEndOfStream), true, start + 3*size, false},
		{"a video's index, over two packets long", slices.Concat(three, testSimpleIndex(100), testEndOfStream), true, start + 3*size, false},
		{"a video's, cut inside a packet", slices.Concat(three, held[:100]), true, start + 3*size + 100, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			end, cut, err := unsizedEnd(bytes.NewReader(c.file), start, size, c.video, 1<<20)
			if err != nil || end != c.end || cut != c.cut {
				t.Errorf("unsizedEnd = %d, %v, %v; want %d, %v", end, cut, err, c.end, c.cut)
			}
		})
	}
}

// testFrag is the part of a media object a test packet's payload carries: its stream, the object's
// presentation time in ms, and n of its bytes from off, the first of them head, of an object of size
// bytes, or, size 0, of one it holds whole.
type testFrag struct {
	stream byte
	at     uint32
	off, n int
	size   int
	head   byte
}

// testFragPacket builds a data packet of size bytes carrying frags, laid out as testPacket lays out
// its payloads, with word padding to fill it: one payload alone, running to the padding, or several.
func testFragPacket(size int, frags ...testFrag) []byte {
	b := []byte{0x82, 0, 0}
	flags := byte(0x10) // word padding length
	if len(frags) > 1 {
		flags |= 0x01
	}
	b = append(b, flags, 0x5D, 0, 0)
	b = append(b, make([]byte, 6)...) // send time and duration
	if len(frags) > 1 {
		b = append(b, 0x80|byte(len(frags)))
	}
	for i, f := range frags {
		b = append(b, 0x80|f.stream, byte(i))
		b = binary.LittleEndian.AppendUint32(b, uint32(f.off))
		b = append(b, 8)
		b = binary.LittleEndian.AppendUint32(b, uint32(cmp.Or(f.size, f.n)))
		b = binary.LittleEndian.AppendUint32(b, f.at)
		if len(frags) > 1 {
			b = binary.LittleEndian.AppendUint16(b, uint16(f.n))
		}
		body := make([]byte, f.n)
		if f.n > 0 {
			body[0] = f.head
		}
		b = append(b, body...)
	}
	binary.LittleEndian.PutUint16(b[5:], uint16(size-len(b)))
	return append(b, make([]byte, size-len(b))...)
}

// ffmpeg's WMA decoder makes a frame of each superframe a file holds whole, or with the bit reservoir
// the frames each one's first byte counts in its low four bits, one fewer in the first; it skips two
// frames and flushes one. A superframe is a media object, whole where its last fragment is, as each
// a compressed payload carries is; a packet the file ends inside holds those it holds whole; another
// stream's objects make no frames.
func TestSuperframes(t *testing.T) {
	const size = 256
	whole := func(head byte) testFrag { return testFrag{stream: 1, at: 3100, n: 40, head: head} }
	part := func(off, n int, head byte) testFrag {
		return testFrag{stream: 1, at: 3100, off: off, n: n, size: 300, head: head}
	}
	video := testFrag{stream: 2, at: 3100, n: 40}
	first := testFragPacket(size, whole(0x07), whole(0x15))
	second := testFragPacket(size, whole(0x26), whole(0x34))
	fragments := [][]byte{testFragPacket(size, part(0, 200, 0x07)), testFragPacket(size, part(200, 100, 0)), testFragPacket(size, part(0, 200, 0x15))}
	compressed := testPacket(0, 92, testPayload{1, 3000, true, 10}, testPayload{1, 3046, true, 10})
	for _, c := range []struct {
		name               string
		file               []byte
		plain, inReservoir int64
	}{
		{"whole packets", slices.Concat(first, second), 4 - 1, 7 + 5 + 6 + 4 - 2},
		{"cut after a payload", slices.Concat(first, second[:71]), 3 - 1, 7 + 5 + 6 - 2},
		{"cut inside a payload", slices.Concat(first, second[:70]), 2 - 1, 7 + 5 - 2},
		{"cut inside a header", slices.Concat(first, second[:5]), 2 - 1, 7 + 5 - 2},
		{"a fragment short", slices.Concat(fragments...), 0, 7 - 2}, // one superframe whole
		{"fragments whole", slices.Concat(slices.Concat(fragments...), testFragPacket(size, part(200, 100, 0))), 2 - 1, 7 + 5 - 2},
		{"beside video", slices.Concat(testFragPacket(size, video, whole(0x07)), testFragPacket(size, whole(0x15), video)), 2 - 1, 7 + 5 - 2},
		{"compressed", slices.Concat(compressed, make([]byte, size-len(compressed))), 4 - 1, 4*2 - 2},
		{"none whole", first[:30], 0, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			for _, flags := range []byte{0, 2} {
				d := &doc{formatTag: 0x0161, sampleRate: 44100, extra: []byte{4: flags, 5: 0}}
				src, n := bytes.NewReader(c.file), d.counter()
				want := c.plain
				if flags == 2 {
					want = c.inReservoir
				}
				ok, err := wholeObjects(src, 0, src.Size(), size, 1, n.Reads(), 1<<20, n.Packet)
				if got := n.Samples(); err != nil || !ok || got != want*2048 {
					t.Errorf("flags %d: %d samples, %v, %v; want %d frames of 2048", flags, got, ok, err, want)
				}
			}
		})
	}
}

// The media objects of a stream the packets hold whole, in order: one a payload holds, one in
// fragments put back together, each a compressed payload carries; not one missing a fragment, nor
// another stream's. No more of each is handed on than asked for.
func TestWholeObjects(t *testing.T) {
	const size = 256
	frag := func(off, n, of int, head byte) testFrag {
		return testFrag{stream: 1, at: 3100, off: off, n: n, size: of, head: head}
	}
	compressed := testPacket(0, 92, testPayload{1, 3000, true, 10}, testPayload{2, 3046, true, 10})
	file := slices.Concat(
		testFragPacket(size, frag(0, 40, 40, 1), testFrag{stream: 2, at: 3100, n: 40, head: 9}, frag(0, 100, 300, 2)),
		testFragPacket(size, frag(100, 200, 300, 3)),
		testFragPacket(size, frag(0, 30, 90, 4)),
		testFragPacket(size, frag(60, 30, 90, 5), frag(0, 20, 20, 6)), // 30 to 60 of the 90 are missing
		compressed, make([]byte, size-len(compressed)))
	object := func(n int, fragments ...[2]int) []byte { // the first byte of each fragment, by its place
		b := make([]byte, n)
		for _, f := range fragments {
			b[f[0]] = byte(f[1])
		}
		return b
	}
	want := [][]byte{object(40, [2]int{0, 1}), object(300, [2]int{0, 2}, [2]int{100, 3}), object(20, [2]int{0, 6}), object(10, [2]int{0, 2}), object(10, [2]int{0, 2})}
	read := func(file []byte, size int64, keep int, limit int64) (got [][]byte, ok bool, err error) {
		src := bytes.NewReader(file)
		ok, err = wholeObjects(src, 0, src.Size(), size, 1, keep, limit, func(b []byte) { got = append(got, slices.Clone(b)) })
		return got, ok, err
	}
	for _, c := range []struct {
		name string
		file []byte
		keep int
		want [][]byte
	}{
		{"all", file, 1 << 20, want},
		{"cut in the last packet's header", file[:4*size+5], 1 << 20, want[:3]},
		{"cut in a fragment", file[:size+size/2], 1 << 20, want[:1]},
		{"the first byte of each", file, 1, [][]byte{{1}, {2}, {6}, {2}, {2}}},
		{"the rest of one missing", testFragPacket(size, frag(0, 30, 90, 4), frag(0, 20, 20, 6)), 1 << 20, want[2:3]},
	} {
		if got, ok, err := read(c.file, size, c.keep, 1<<20); err != nil || !ok || !slices.EqualFunc(got, c.want, bytes.Equal) {
			t.Errorf("%s: %d objects %x, %v, %v; want %d", c.name, len(got), got, ok, err, len(c.want))
		}
	}
	// An object put together over the allocation limit is refused, as a packet over it is.
	if _, _, err := read(file, size, 1<<20, 299); !errors.Is(err, waxerr.ErrSizeTooLarge) {
		t.Errorf("err = %v, want the 300-byte object refused under a limit of 299", err)
	}
	if got, ok, err := read(file, size, 1, 299); !ok || err != nil || len(got) != 5 {
		t.Errorf("the first byte of each, under that limit: %d objects, %v, %v", len(got), ok, err)
	}
	if _, ok, err := read(file, 0, 1, 1<<20); ok || err != nil {
		t.Errorf("packets of no one size: %v, %v; want unknown", ok, err)
	}
	// A whole packet that cannot be read, its first payload's replicated data running past it, leaves
	// the objects unknown.
	bad := make([]byte, size)
	copy(bad, []byte{0x82, 0, 0, 0x01, 0x43, 0, 0, 0, 0, 0, 0, 0x42, 0x01, 0, 0, 0, 0x80})
	if _, ok, err := read(slices.Concat(file, bad), size, 1, 1<<20); ok || err != nil {
		t.Errorf("behind a packet that cannot be read: %v, %v; want unknown", ok, err)
	}
}

// WMA Lossless packets state no frame's length, so the frames of a cut file are what the time its
// packets span begins, less the last, which runs on past the cut.
func TestLosslessFrames(t *testing.T) {
	d := &doc{formatTag: waveFormatWMALossless, sampleRate: 44100, extra: make([]byte, 18)}
	for ms, want := range map[int64]int64{0: 0, 46: 0, 92: 1, 93: 1, 138: 2, 371: 7, 372: 7} {
		if got := d.cutLossless(ms); got != want*2048 {
			t.Errorf("%d ms: %d samples, want %d frames of 2048", ms, got, want)
		}
	}
	if got := (&doc{formatTag: waveFormatWMALossless}).cutLossless(500); got != 0 {
		t.Errorf("at no rate: %d samples", got)
	}
}

// A copy-protected stream's packets are ciphertext, whose frames are not counted.
func TestNoCountOfCiphertext(t *testing.T) {
	d := &doc{formatTag: 0x0161, sampleRate: 44100, extra: make([]byte, 10)}
	if d.counter() == nil {
		t.Fatal("setup: the stream's frames are not counted")
	}
	if d.encrypted = true; d.counter() != nil {
		t.Error("an encrypted stream's frames are counted")
	}
}

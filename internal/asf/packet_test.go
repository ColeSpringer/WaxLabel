package asf

import (
	"bytes"
	"encoding/binary"
	"slices"
	"testing"
)

// testPayload is one payload a test packet carries: its stream number, presentation time in ms,
// whether it is compressed, and its body length.
type testPayload struct {
	stream     byte
	at         uint32
	compressed bool
	data       int
}

// testPacket builds a data packet with error correction data, byte padding, and payloads whose
// media object number is a byte, offset a dword and replicated data length a byte: one payload
// alone, or several, each with a word length.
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
				body = append(body, byte(p.data))
				body = append(body, make([]byte, p.data)...)
			}
		} else {
			b = binary.LittleEndian.AppendUint32(b, 0)
			b = append(b, 8)
			b = binary.LittleEndian.AppendUint32(b, 1000) // media object size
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

func TestReadPacket(t *testing.T) {
	for _, c := range []struct {
		name      string
		b         []byte
		send, dur int64
		want      []payload
		first     int64 // stream 1's first presentation time, -1 for none
	}{
		{"one payload", testPacket(1114, 371, testPayload{1, 4160, false, 40}), 1114, 371,
			[]payload{{1, 4160}}, 4160},
		{"several", testPacket(743, 139, testPayload{1, 3843, false, 20}, testPayload{1, 3889, false, 20}, testPayload{1, 3935, false, 20}),
			743, 139, []payload{{1, 3843}, {1, 3889}, {1, 3935}}, 3843},
		{"compressed", testPacket(0, 92, testPayload{1, 3000, true, 10}, testPayload{1, 3046, true, 10}), 0, 92,
			[]payload{{1, 3000}, {1, 3046}}, 3000},
		{"compressed alone", testPacket(0, 92, testPayload{2, 3000, true, 10}), 0, 92, []payload{{2, 3000}}, -1},
		{"another stream's", testPacket(5, 40, testPayload{2, 3005, false, 30}, testPayload{1, 3010, false, 30}), 5, 40,
			[]payload{{2, 3005}, {1, 3010}}, 3010},
	} {
		t.Run(c.name, func(t *testing.T) {
			p, ok := readPacket(c.b)
			if !ok || p.send != c.send || p.dur != c.dur || !slices.Equal(p.payloads, c.want) {
				t.Errorf("readPacket = %+v, %v; want send %d dur %d payloads %v", p, ok, c.send, c.dur, c.want)
			}
			if a, ok := p.first(1); ok != (c.first >= 0) || ok && a != c.first {
				t.Errorf("first audio payload at %d, %v; want %d", a, ok, c.first)
			}
		})
	}
	// A packet cut inside its payloads reads none of them.
	whole := testPacket(743, 139, testPayload{1, 3843, false, 20}, testPayload{1, 3889, false, 20})
	for _, n := range []int{5, 14, 20, len(whole) - 30} {
		if _, ok := readPacket(whole[:n]); ok {
			t.Errorf("a packet of %d bytes read", n)
		}
	}
	// Two payloads, the first's replicated data length a dword with its top bit set.
	huge := []byte{0x82, 0, 0, 0x01, 0x43, 0, 0, 0, 0, 0, 0, 0x42, 0x01, 0, 0, 0, 0x80, 0, 0, 0, 0, 0, 0}
	if _, ok := readPacket(huge); ok {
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
			last, _ := readPacket(c.last)
			var prev *packet
			if c.prev != nil {
				p, _ := readPacket(c.prev)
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

// WMA v1 and v2 decode frames of one length, by version and rate; other codecs have none.
func TestFrameLen(t *testing.T) {
	for _, c := range []struct {
		tag  uint16
		rate int
		want int
	}{
		{0x0160, 8000, 512}, {0x0161, 16000, 512},
		{0x0160, 22050, 1024}, {0x0161, 22050, 1024}, {0x0160, 32000, 1024},
		{0x0161, 32000, 2048}, {0x0160, 44100, 2048}, {0x0161, 48000, 2048},
		{0x0162, 44100, 0}, {0x0163, 44100, 0}, {0x000A, 16000, 0},
	} {
		if got := frameLen(c.tag, c.rate); got != c.want {
			t.Errorf("frameLen(%#x, %d) = %d, want %d", c.tag, c.rate, got, c.want)
		}
	}
}

// A cut WMA v1 or v2 file's span rounds to whole frames; the rest keep the millisecond span.
func TestCutSpan(t *testing.T) {
	for _, c := range []struct {
		name    string
		tag     uint16
		rate    int
		ms      int64
		samples uint64
	}{
		{"1345 ms, 28.96 frames", 0x0161, 44100, 1345, 59392},
		{"882 ms, 18.99 frames", 0x0161, 44100, 882, 38912},
		{"696 ms, 14.99 frames", 0x0161, 44100, 696, 30720},
		{"under half a frame", 0x0161, 44100, 23, 0},
		{"WMA v1 at 32 kHz", 0x0160, 32000, 1000, 31744},
		{"WMA Lossless", 0x0163, 44100, 370, 16317},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := &doc{haveAudio: true, formatTag: c.tag, sampleRate: c.rate, channels: 2}
			d.cutSpan(c.ms)
			tr := d.tracks()[0]
			if tr.TotalSamples != c.samples {
				t.Errorf("TotalSamples %d, want %d", tr.TotalSamples, c.samples)
			}
		})
	}
}

package mp3

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"maps"
	"math/rand/v2"
	"os"
	"slices"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/colespringer/waxlabel/internal/bits"
	"github.com/colespringer/waxlabel/internal/core"
	"github.com/colespringer/waxlabel/internal/id3"
	"github.com/colespringer/waxlabel/internal/testfile"
	"github.com/colespringer/waxlabel/waxerr"
)

// sized is [freeHeads.sized] for the frame b opens with, no other frame of b asked.
func (f *mpegInfo) sized(b []byte, ends bool) (mpegInfo, bool) {
	var heads freeHeads
	return heads.sized(f, b, 0, ends)
}

// lameFrame is a 44.1 kHz frame whose Xing header, its fields chosen by flags, counts count frames
// and is followed by the extension encoder writes, stating delay and padding.
func lameFrame(flags byte, count uint32, encoder string, delay, padding int) []byte {
	return lameIn(frame44(), flags, count, encoder, delay, padding)
}

// lameIn writes that header and extension into f, an MPEG-1 Layer III stereo frame, and returns it.
func lameIn(f []byte, flags byte, count uint32, encoder string, delay, padding int) []byte {
	return lameAt(f, 36, flags, count, encoder, delay, padding)
}

// lameAt is lameIn with the header at at, behind the side information of f's kind.
func lameAt(f []byte, at int, flags byte, count uint32, encoder string, delay, padding int) []byte {
	copy(f[at:], "Info")
	f[at+7] = flags
	at += 8
	if flags&1 != 0 {
		binary.BigEndian.PutUint32(f[at:], count)
		at += 4
	}
	if flags&2 != 0 {
		at += 4
	}
	if flags&4 != 0 {
		at += 100
	}
	if flags&8 != 0 {
		at += 4
	}
	copy(f[at:at+9], encoder)
	v := delay<<12 | padding
	f[at+21], f[at+22], f[at+23] = byte(v>>16), byte(v>>8), byte(v)
	return f
}

// headed is a stream of n copies of frame behind a 44.1 kHz Info frame at 128 kbps that counts them
// and the stream's bytes, its own among them, and states delay and padding.
func headed(n int, frame []byte, delay, padding int) []byte {
	h := lameFrame(0x03, uint32(n), "LAME3.100", delay, padding)
	setBytes(h, uint32(len(h)+n*len(frame)))
	return slices.Concat(h, frames(frame, n))
}

// setBytes sets the byte count of the header lameIn wrote into f with flags 0x03, and the music
// length its extension states, so that the extension vouches for the counts.
func setBytes(f []byte, n uint32) {
	binary.BigEndian.PutUint32(f[48:], n)
	binary.BigEndian.PutUint32(f[52+musicLengthOff:], n)
}

// The delay and padding an encoder states behind the Xing header are read wherever the header's
// optional fields put them, and only for the encoder strings ffmpeg trusts.
func TestReadVBRReadsEncoderDelays(t *testing.T) {
	for _, c := range []struct {
		name           string
		flags          byte
		encoder        string
		delay, padding int
		trusted        bool
	}{
		{"every field ahead", 0x0F, "LAME3.100", 576, 1080, true},
		{"frame count alone", 0x01, "LAME3.100", 576, 1080, true},
		{"no optional field", 0x00, "Lavc61.19", 1105, 4095, true},
		{"libavformat", 0x07, "Lavf61.7.", 576, 0, true},
		{"an encoder ffmpeg does not trust", 0x0F, "Gogo3.13 ", 576, 1080, false},
	} {
		frame := lameFrame(c.flags, 100, c.encoder, c.delay, c.padding)
		info, ok := decodeHeader(frame)
		if !ok {
			t.Fatal("setup: the frame header does not decode")
		}
		readVBR(frame, &info)
		wantDelay, wantPadding := c.delay, c.padding
		if !c.trusted {
			wantDelay, wantPadding = 0, 0
		}
		if int(info.encDelay) != wantDelay || int(info.encPadding) != wantPadding || info.extension != c.trusted {
			t.Errorf("%s: delay %d, padding %d, extension %v; want %d, %d, %v", c.name, info.encDelay, info.encPadding, info.extension,
				wantDelay, wantPadding, c.trusted)
		}
	}
	// A frame the extension does not fit in states nothing.
	short := lameFrame(0x0F, 100, "LAME3.100", 576, 1080)[:160]
	info, _ := decodeHeader(short)
	readVBR(short, &info)
	if info.encDelay != 0 || info.encPadding != 0 || info.extension || info.vbrFrames != 100 {
		t.Errorf("cut frame: delay %d, padding %d, extension %v, frames %d; want the frame count alone", info.encDelay, info.encPadding,
			info.extension, info.vbrFrames)
	}
}

// A Xing or Info header's counts are vouched for by the extension LAME and libav write where its music
// length is the header's byte count, or the header states none; a VBRI header's always are. A cut is
// told by the smaller of the byte count and a music length that covers the header's frame.
func TestReadVBRVouchesByTheMusicLength(t *testing.T) {
	withBytes := func(encoder string, music uint32) []byte {
		f := lameFrame(0x03, 100, encoder, 576, 1080)
		binary.BigEndian.PutUint32(f[48:], 4000)
		binary.BigEndian.PutUint32(f[52+musicLengthOff:], music)
		return f
	}
	vbri := frame44()
	copy(vbri[36:], "VBRI")
	binary.BigEndian.PutUint32(vbri[46:], 4000)
	binary.BigEndian.PutUint32(vbri[50:], 100)
	for _, c := range []struct {
		name    string
		frame   []byte
		vouched bool
		reach   int64
	}{
		{"LAME's, its music length the byte count", withBytes("LAME3.100", 4000), true, 4000},
		{"libav's, its music length the byte count", withBytes("Lavc62.11", 4000), true, 4000},
		{"a music length unlike the byte count", withBytes("LAME3.101", 48900), false, 4000},
		{"a music length short of the byte count", withBytes("LAME3.97 ", 3000), false, 3000},
		{"a music length short of its own frame", withBytes("LAME3.97 ", 416), false, 4000},
		{"no music length", withBytes("LAME3.100", 0), false, 4000},
		{"no byte count", lameFrame(0x01, 100, "LAME3.100", 576, 1080), true, 0},
		{"no extension", withBytes("\x00\x00\x00\x00\x00\x00\x00\x00\x00", 4000), false, 4000},
		{"an extension ffmpeg does not trust", withBytes("Gogo3.13 ", 4000), false, 4000},
		{"a music length short of the byte count, in an extension ffmpeg does not trust", withBytes("Gogo3.13 ", 3000), false, 4000},
		{"the music length cut off", withBytes("LAME3.100", 4000)[:52+musicLengthOff+3], false, 4000},
		{"VBRI", vbri, true, 4000},
	} {
		info, ok := decodeHeader(c.frame)
		if !ok {
			t.Fatalf("%s: setup: the frame header does not decode", c.name)
		}
		readVBR(c.frame, &info)
		if !info.vbrHeader || info.vbrFrames != 100 || info.vouched != c.vouched {
			t.Errorf("%s: header %v counting %d frames, vouched %v; want 100, vouched %v", c.name, info.vbrHeader, info.vbrFrames, info.vouched, c.vouched)
		}
		if got := info.reach(); got != c.reach {
			t.Errorf("%s: reach %d, want %d", c.name, got, c.reach)
		}
	}
}

// sumOf is the sum of streams of MPEG-1 Layer III at 44.1 kHz that hold frames, of bytes, whose
// headers trim trim samples off them.
func sumOf(frames uint64, bytes int64, trim uint64, rate, tags int) streams {
	return streams{frames: frames, bytes: bytes, encoded: frames * 1152, samples: frames*1152 - trim, rate: rate, tags: tags}
}

// A stream whose header carries the extension loses what ffmpeg and mpg123 skip: the delay and the
// decoder's 529 samples at the head, and the padding past those 529 at the tail. One holding fewer
// frames than its header counts, cut short, loses the head's and what it still holds of that tail.
// Without the extension nothing comes off, and a trim that would leave nothing is not believed.
func TestStreamsAddTrimsAsDecodersDo(t *testing.T) {
	f, _ := decodeHeader(frame44())
	for _, c := range []struct {
		name string
		s    stream
		trim uint64
	}{
		{"no padding", stream{frames: 100, counted: 100, delay: 576, extension: true}, 576 + 529},
		{"padding of 528", stream{frames: 100, counted: 100, delay: 576, padding: 528, extension: true}, 576 + 529},
		{"padding of 529", stream{frames: 100, counted: 100, delay: 576, padding: 529, extension: true}, 576 + 529},
		{"padding of 530", stream{frames: 100, counted: 100, delay: 576, padding: 530, extension: true}, 576 + 530},
		{"padding of 1260", stream{frames: 100, counted: 100, delay: 576, padding: 1260, extension: true}, 576 + 1260},
		{"no delay or padding", stream{frames: 100, counted: 100, extension: true}, 529},
		{"no count", stream{frames: 100, delay: 576, padding: 1260, extension: true}, 576 + 1260},
		{"no extension", stream{frames: 100, counted: 100}, 0},
		{"cut short", stream{frames: 50, counted: 100, delay: 576, padding: 1260, extension: true}, 576 + 529},
		{"cut short, no extension", stream{frames: 50, counted: 100}, 0},
		{"cut inside the padding", stream{frames: 99, counted: 100, delay: 576, padding: 2604, extension: true}, 576 + 529 + 2604 - 529 - 1152},
		{"cut short of the padding", stream{frames: 98, counted: 100, delay: 576, padding: 2604, extension: true}, 576 + 529},
		{"a trim past the frames", stream{frames: 1, counted: 1, delay: 576, padding: 1260, extension: true}, 0},
		{"a head trim past the frames", stream{frames: 1, counted: 100, delay: 700, extension: true}, 0},
		{"a trim that leaves one sample", stream{frames: 1, counted: 1, padding: 1151, extension: true}, 1151},
		{"a trim that leaves none", stream{frames: 1, counted: 1, padding: 1152, extension: true}, 0},
	} {
		var sum streams
		if sum.add(c.s, f, 44100); sum.encoded-sum.samples != c.trim || sum.encoded != c.s.frames*1152 || sum.frames != c.s.frames {
			t.Errorf("%s: %d frames, trim %d; want %d, %d", c.name, sum.frames, sum.encoded-sum.samples, c.s.frames, c.trim)
		}
	}
}

// A VBR header is read from the frame that holds it: one too short for the fields its flags
// promise states no delay, whatever the next frame holds where they would lie.
func TestParseMPEGReadsTheHeaderInsideItsFrame(t *testing.T) {
	short := frameOf(104, 0x10) // 32 kbps
	copy(short[36:], "Info")
	short[43] = 0x0F // frame count, byte count, seek table and quality: 120 bytes the frame lacks
	binary.BigEndian.PutUint32(short[44:], 7)
	next := frameOf(104, 0x10)
	// Where the extension would lie, 156 bytes into the window: an encoder name and delays.
	const ext = 36 + 8 + 4 + 4 + 100 + 4 - 104
	copy(next[ext:], "LAME3.100")
	next[ext+21], next[ext+22], next[ext+23] = 0x24, 0x04, 0x38
	_, info, ok := parseMPEG(slices.Concat(short, next, frames(frameOf(104, 0x10), 3)), true)
	if !ok || info.vbrFrames != 7 || info.encDelay != 0 || info.encPadding != 0 {
		t.Errorf("ok %v, frames %d, delay %d, padding %d; want the frame count and no delays", ok, info.vbrFrames, info.encDelay, info.encPadding)
	}
}

// A VBR header lies behind the side information of a Layer III frame. A Layer I or II frame holds
// audio there, so what spells a header in one is not read.
func TestReadVBRReadsLayerIIIOnly(t *testing.T) {
	for layer, second := range map[int]byte{3: 0xFB, 2: 0xFD, 1: 0xFF} {
		for _, tag := range []string{"Xing", "Info", "VBRI"} {
			frame := lameFrame(0x03, 100, "LAME3.100", 576, 1080)
			frame[1] = second
			copy(frame[36:], tag)
			info, ok := decodeHeader(frame)
			if !ok || info.layer != layer {
				t.Fatalf("setup: Layer %d header decodes as Layer %d (ok %v)", layer, info.layer, ok)
			}
			readVBR(frame, &info)
			if found := info.vbrHeader || info.vbrFrames != 0 || info.encDelay != 0; found != (layer == 3) {
				t.Errorf("Layer %d, %s: header %v, frames %d, delay %d; want one read in Layer III only", layer, tag, info.vbrHeader,
					info.vbrFrames, info.encDelay)
			}
		}
	}
}

// Walked frames take the place of a frame count the header does not state: the header's own frame
// is no audio, and the delay and padding it states are trimmed as with a count.
func TestBuildTrackWalkedBehindAHeader(t *testing.T) {
	data := slices.Concat(lameFrame(0x00, 0, "LAME3.100", 576, 1080), frames(frame192(), 100))
	info, _ := headOf(data)
	if !info.vbrHeader {
		t.Fatal("setup: the header went unread")
	}
	sum, err := walkMPEGFrames(context.Background(), core.BytesSource(data), info, [][2]int64{{0, int64(len(data))}}, testLimits)
	if err != nil {
		t.Fatal(err)
	}
	tr := buildTrack(info, sum)
	if tr.TotalSamples != 100*1152-576-1080 {
		t.Errorf("TotalSamples %d, want %d", tr.TotalSamples, 100*1152-576-1080)
	}
	if tr.Bitrate != 192000 {
		t.Errorf("bitrate %d, want the audio frames' 192000", tr.Bitrate)
	}
}

// The played length is the frames' samples less the encoder's delay and padding, stream by stream;
// figures that would leave nothing of their stream are not believed. The bitrate stays the average
// over the frames as encoded.
func TestBuildTrackTrimsEncoderDelays(t *testing.T) {
	info, _ := decodeHeader(frame44())
	info.vbrFrames = 100
	var plain, trimmed, short streams
	plain.add(info.stated(100*417), info, 44100)
	untrimmed := buildTrack(info, plain)
	info.encDelay, info.encPadding, info.extension = 576, 1080, true
	trimmed.add(info.stated(100*417), info, 44100)
	tr := buildTrack(info, trimmed)
	if tr.TotalSamples != 100*1152-576-1080 || tr.Duration != core.SamplesToDuration(tr.TotalSamples, 44100) {
		t.Errorf("TotalSamples %d, duration %v; want %d samples", tr.TotalSamples, tr.Duration, 100*1152-576-1080)
	}
	if tr.Bitrate != untrimmed.Bitrate || tr.Bitrate == 0 {
		t.Errorf("bitrate %d, want the untrimmed stream's %d", tr.Bitrate, untrimmed.Bitrate)
	}
	info.vbrFrames, info.encDelay, info.encPadding = 1, 4095, 4095
	short.add(info.stated(417), info, 44100)
	if got := buildTrack(info, short).TotalSamples; got != 1152 {
		t.Errorf("TotalSamples = %d, want the untrimmed 1152", got)
	}
	if got, want := buildTrack(info, short.plus(trimmed)).TotalSamples, uint64(1152+100*1152-576-1080); got != want {
		t.Errorf("that stream and a trimmed one: TotalSamples %d, want %d", got, want)
	}
}

// Counted frames give a stream its length, and their bytes its average bitrate.
func TestBuildTrackFromWalkedFrames(t *testing.T) {
	info, _ := decodeHeader(frame44())
	run := sumOf(20, 10*417+10*626, 0, 0, 0)
	tr := buildTrack(info, run)
	if tr.TotalSamples != 20*1152 || tr.Duration != core.SamplesToDuration(20*1152, 44100) {
		t.Errorf("TotalSamples %d, duration %v; want 20 frames' worth", tr.TotalSamples, tr.Duration)
	}
	if want := core.AverageBitrate(run.bytes, tr.Duration.Seconds()); tr.Bitrate != want {
		t.Errorf("bitrate = %d, want the frames' average %d", tr.Bitrate, want)
	}
	// Frames a walk found to share a bitrate report it.
	if tr := buildTrack(info, sumOf(20, 20*417, 0, 128000, 0)); tr.TotalSamples != 20*1152 || tr.Bitrate != 128000 {
		t.Errorf("frames of one bitrate: %d samples at %d bps, want %d at 128000", tr.TotalSamples, tr.Bitrate, 20*1152)
	}
	var vast streams
	vast.add(stream{frames: 1<<60 + 1, bytes: 1 << 62}, info, 44100)
	if tr := buildTrack(info, vast); tr.TotalSamples != 0 || tr.Duration != 0 {
		t.Errorf("more frames than a sample count holds: %d samples, %v; want no length", tr.TotalSamples, tr.Duration)
	}
}

// Sums share a bitrate only where both hold it, or one holds no frame; their tags add up. A stream
// counted into a sum brings the bitrate its frames share the same way, whatever measured it.
func TestStreamsPlus(t *testing.T) {
	f, _ := decodeHeader(frame44())
	walked, other, stated := streams{frames: 3, rate: 128000, tags: 1}, streams{frames: 2, rate: 192000}, streams{frames: 5, tags: 2}
	for _, c := range []struct {
		name string
		a, b streams
		rate int
	}{
		{"one bitrate twice", walked, walked, 128000},
		{"two bitrates", walked, other, 0},
		{"frames a header counted, of no one bitrate", stated, walked, 0},
		{"nothing, then frames", streams{tags: 2}, walked, 128000},
		{"frames, then nothing", walked, streams{}, 128000},
	} {
		if got := c.a.plus(c.b); got.rate != c.rate || got.frames != c.a.frames+c.b.frames || got.tags != c.a.tags+c.b.tags {
			t.Errorf("%s: %+v, want bitrate %d and the frames and tags of both", c.name, got, c.rate)
		}
	}
	var sum streams
	for i, c := range []struct {
		s    stream
		rate int
	}{
		{stream{}, 0},
		{stream{frames: 3, bytes: 3 * 417, rate: 128000}, 128000},
		{stream{delay: 576}, 128000}, // a header no frame follows
		{stream{frames: 2, bytes: 2 * 417, rate: 128000, delay: 576, padding: 1080, extension: true}, 128000},
		{stream{frames: 4, bytes: 4 * 626, rate: 192000}, 0},
		{stream{frames: 1, bytes: 417, rate: 128000}, 0},
	} {
		if sum.add(c.s, f, 44100); sum.rate != c.rate {
			t.Errorf("stream %d counted in: bitrate %d, want %d", i, sum.rate, c.rate)
		}
	}
	if want := sumOf(10, 6*417+4*626, 1656, 0, 0); sum != want {
		t.Errorf("the streams counted in: %+v, want %+v", sum, want)
	}
}

// A stream an Info header counts reports the bitrate of the frame behind the header's, which fronts
// a stream of one bitrate, whatever bitrate its own frame is of; one a Xing or VBRI header counts
// reports its frames' bytes over their length.
func TestBuildTrackReportsAHeadedStreamsFrames(t *testing.T) {
	stream := headed(100, frame192(), 576, 1080) // an Info frame at 128 kbps over frames at 192
	for tag, want := range map[string]int{"Info": 192000, "Xing": 626 * 8 * 44100 / 1152} {
		data := slices.Clone(stream)
		copy(data[36:], tag)
		info, _ := headOf(data)
		var sum streams
		sum.add(info.stated(100*626), info, 44100)
		if tr := buildTrack(info, sum); tr.TotalSamples != 100*1152-576-1080 || tr.Bitrate != want {
			t.Errorf("%s: %d samples at %d bps, want %d at %d", tag, tr.TotalSamples, tr.Bitrate, 100*1152-576-1080, want)
		}
	}
	// A VBRI header fronts a stream of any bitrates too.
	vbri := slices.Concat(frame44(), frames(frame192(), 100))
	copy(vbri[36:], "VBRI")
	binary.BigEndian.PutUint32(vbri[46:], uint32(len(vbri)))
	binary.BigEndian.PutUint32(vbri[50:], 100)
	if info, _ := headOf(vbri); !info.vbrHeader || info.stated(100*626).rate != 0 {
		t.Errorf("VBRI: header %v, a stream of one bitrate %d; want a header that states none", info.vbrHeader, info.stated(100*626).rate)
	}
	// Free-format frames behind the header are of the bitrate their length gives.
	info, _ := headOf(freeHeaded(100, free500(), 576, 1080))
	var sum streams
	sum.add(info.stated(100*500), info, 44100)
	if tr := buildTrack(info, sum); tr.TotalSamples != 100*1152-576-1080 || tr.Bitrate != rate500 {
		t.Errorf("free-format: %d samples at %d bps, want %d at %d", tr.TotalSamples, tr.Bitrate, 100*1152-576-1080, rate500)
	}
}

// With no frame counted a track reports the first frame's bitrate and no length: none for a
// free-format frame no length is found for.
func TestBuildTrackOfNoFrames(t *testing.T) {
	info, _ := decodeHeader(frame44())
	free, _ := headOf(frames(free500(), 3)) // free-format, the length found
	lone, _ := decodeHeader(free500())      // free-format, no length found
	for name, c := range map[string]struct {
		info mpegInfo
		rate int
	}{"128 kbps": {info, 128000}, "free-format": {free, rate500}, "free-format of no length found": {lone, 0}} {
		if tr := buildTrack(c.info, streams{}); tr.Bitrate != c.rate || tr.TotalSamples != 0 || tr.Duration != 0 {
			t.Errorf("%s: bitrate %d, %d samples, %v; want %d and no length", name, tr.Bitrate, tr.TotalSamples, tr.Duration, c.rate)
		}
	}
}

// A decoded header stays seven 16-byte words where an int is eight bytes: every decode hands it on
// whole, so a word more is paid for at each header of a stream.
func TestDecodedHeaderStaysSevenWords(t *testing.T) {
	if size := unsafe.Sizeof(mpegInfo{}); unsafe.Sizeof(int(0)) == 8 && size > 112 {
		t.Errorf("a decoded header takes %d bytes, want at most 112", size)
	}
}

// Every version and layer keeps the name it had.
func TestCodecNames(t *testing.T) {
	for header, want := range map[byte]string{0xFB: "MPEG-1 Layer 3", 0xFD: "MPEG-1 Layer 2", 0xFF: "MPEG-1 Layer 1",
		0xF3: "MPEG-2 Layer 3", 0xF5: "MPEG-2 Layer 2", 0xE3: "MPEG-2.5 Layer 3", 0xE7: "MPEG-2.5 Layer 1"} {
		if info, ok := decodeHeader([]byte{0xFF, header, 0x90, 0x00}); !ok || info.codec != want {
			t.Errorf("header FF %02X: codec %q (ok %v), want %q", header, info.codec, ok, want)
		}
	}
}

// frame192 is an MPEG-1 Layer III frame at 192 kbps and 44.1 kHz.
func frame192() []byte { return frameOf(626, 0xB0) }

// tagOf is an ID3v2.4 tag holding body, and wrongTag one whose header declares off more bytes than
// it holds, or fewer.
func tagOf(body []byte) []byte { return wrongTag(body, 0) }

// privOf is an ID3v2.4 PRIV frame holding body, behind a one-byte owner.
func privOf(body []byte) []byte {
	return testfile.ID3Frame(4, "PRIV", slices.Concat([]byte("o\x00"), body))
}

func wrongTag(body []byte, off int) []byte {
	n := len(body) + off
	return slices.Concat([]byte{'I', 'D', '3', 4, 0, 0, byte(n >> 21 & 0x7F), byte(n >> 14 & 0x7F), byte(n >> 7 & 0x7F), byte(n & 0x7F)}, body)
}

// The walk counts the whole frames of the stream in the ranges it is given, across the 64 KiB it
// reads at a time, and goes on past bytes that are no frame of it at the next frame another confirms.
// Frames that state no bitrate count by the length found for them, a header alone by none.
func TestWalkMPEGFrames(t *testing.T) {
	f, _ := decodeHeader(frame44())
	mixed := slices.Concat(frames(frame44(), 300), frames(frame192(), 300), frames(frame44(), 7))
	lone := slices.Concat(frame44()[:4], junkOf(40)) // a header no frame follows
	spelled, middle := free500(), free500()
	copy(spelled[200:], spelled[:4])
	copy(middle[250:], middle[:4]) // with the frame's own header and the next one's, three at one distance
	// without is n free-format frames of size bytes, the sync of one taken out.
	without := func(n, size, damaged int) []byte {
		b := frames(frameOf(size, 0x00), n)
		b[damaged*size] = 0
		return b
	}
	plain := frames(frame44(), 6)
	plain[417] = 0 // the second header damaged
	damaged := without(12, 500, 4)
	walk := func(ctx context.Context, data []byte, limit int64, ranges ...[2]int64) (uint64, error) {
		if ranges == nil {
			ranges = [][2]int64{{0, int64(len(data))}}
		}
		run, err := walkMPEGFrames(ctx, core.BytesSource(data), f, ranges, bits.Limits{MaxAllocBytes: limit})
		return run.frames, err
	}
	for _, c := range []struct {
		name   string
		data   []byte
		ranges [][2]int64 // nil for the whole of data
		frames uint64
	}{
		{"mixed bitrates across reads", mixed, nil, 607},
		{"from an offset", slices.Concat(junkOf(13), mixed), [][2]int64{{13, 13 + int64(len(mixed))}}, 607},
		{"junk between frames", slices.Concat(frames(frame44(), 3), junkOf(50), frames(frame44(), 3)), nil, 6},
		{"a tag between frames", slices.Concat(frames(frame44(), 3), id3v2Tag(70000), frames(frame192(), 2)), nil, 5},
		{"a header in the junk that no frame follows", slices.Concat(frames(frame44(), 3), lone, frames(frame44(), 2)), nil, 5},
		{"one frame after the junk, ending the stream", slices.Concat(frames(frame44(), 3), junkOf(50), frame44()), nil, 4},
		{"frames opening where a read of junk ends", slices.Concat(frame44(), junkOf(walkBuffer-417), frames(frame44(), 3)), nil, 4},
		{"a stream of another kind after the frames", slices.Concat(frames(frame44(), 3), frames(frame48(), 3)), nil, 6},
		{"two frames of another kind after the frames", slices.Concat(frames(frame44(), 3), frames(frame48(), 2)), nil, 3},
		{"a cut last frame", slices.Concat(frames(frame44(), 3), frame44()[:200]), nil, 3},
		{"a free-format frame no other follows", slices.Concat(frames(frame44(), 2), frameOf(417, 0x00)), nil, 2},
		{"a free-format header in the junk", slices.Concat(frames(frame44(), 2), free500(), junkOf(50), frames(frame44(), 2)), nil, 4},
		{"free-format frames behind the frames", slices.Concat(frames(frame44(), 2), frames(free500(), 3)), nil, 5},
		{"two free-format frames that end the range", slices.Concat(frames(frame44(), 2), frames(free500(), 2)), nil, 4},
		{"two free-format frames, then junk", slices.Concat(frames(frame44(), 2), frames(free500(), 2), junkOf(50)), nil, 2},
		{"free-format frames alone", frames(free500(), 3), nil, 3},
		{"free-format frames that pad", slices.Concat(free500(), freePadded(), free500(), freePadded(), freePadded(), free500()), nil, 6},
		{"free-format frames across reads", frames(free500(), 300), nil, 300},
		{"free-format frames of two lengths", slices.Concat(frames(free500(), 5), frames(free600(), 5)), nil, 10},
		{"junk between free-format frames", slices.Concat(frames(free500(), 3), junkOf(50), frames(free500(), 3)), nil, 6},
		{"a cut last free-format frame", slices.Concat(frames(free500(), 3), free500()[:200]), nil, 3},
		{"frames behind the free-format ones", slices.Concat(frames(free500(), 3), frames(frame44(), 2)), nil, 5},
		{"a header a free-format frame's body spells", slices.Concat(spelled, frames(free500(), 3)), nil, 4},
		{"a header spelled at the middle of a free-format frame", slices.Concat(frames(free500(), 2), middle, frames(free500(), 4)), nil, 7},
		{"a header spelled at the middle of the first free-format frame", slices.Concat(middle, frames(free500(), 5)), nil, 6},
		{"the longest free-format frame of the stream", frames(frameOf(2089, 0x00), 40), nil, 40},
		{"free-format frames a byte longer than that", frames(frameOf(2090, 0x00), 40), nil, 0},
		{"two ranges of free-format frames around a tag", slices.Concat(frames(free500(), 3), frames(frame44(), 1), frames(free500(), 2)),
			[][2]int64{{0, 1500}, {1917, 2917}}, 5},
		// A damaged header costs its own frame alone, wherever in the stream: the frames around it
		// are of the stream's length, not run together and not counted two at a time.
		{"a free-format frame whose header is damaged", damaged, nil, 11},
		{"the second free-format header damaged", without(12, 500, 1), nil, 11},
		{"the third free-format header damaged", without(12, 500, 2), nil, 11},
		{"the fourth free-format header damaged", without(12, 500, 3), nil, 11},
		{"the second damaged, behind the frames", slices.Concat(frames(frame44(), 3), without(12, 500, 1)), nil, 14},
		{"the third damaged, behind the frames", slices.Concat(frames(frame44(), 3), without(12, 500, 2)), nil, 14},
		{"the third damaged, behind the frames and junk", slices.Concat(frames(frame44(), 3), junkOf(50), without(12, 500, 2)), nil, 14},
		{"the third damaged, behind free-format frames of another length", slices.Concat(frames(free600(), 5), without(12, 500, 2)), nil, 16},
		// Two frames of 2000 bytes run past the longest length tried.
		{"the second damaged, frames of 2000 bytes", without(8, 2000, 1), nil, 7},
		{"the third damaged, frames of 2000 bytes", without(8, 2000, 2), nil, 7},
		{"the third damaged, frames of 2000 bytes behind the frames", slices.Concat(frames(frame44(), 3), without(8, 2000, 2)), nil, 10},
		{"the third damaged, frames of 800 bytes", without(8, 800, 2), nil, 7},
		// Nor does it where frames state their bitrate and a frame behind bytes that are no frame
		// opens the stream again.
		{"the second damaged behind junk, frames at 128 kbps", slices.Concat(frames(frame44(), 3), junkOf(50), plain), nil, 8},
		{"junk as long as a free-format frame among them", slices.Concat(frames(free500(), 3), junkOf(500), frames(free500(), 3)), nil, 6},
		{"junk as long as two free-format frames among them", slices.Concat(frames(free500(), 3), junkOf(1000), frames(free500(), 4)), nil, 7},
		{"frames twice as long behind the free-format ones", slices.Concat(frames(free500(), 4), frames(frameOf(1000, 0x00), 4)), nil, 8},
		{"frames half as long behind the free-format ones", slices.Concat(frames(frameOf(1000, 0x00), 4), frames(free500(), 4)), nil, 8},
		{"two ranges around a tag", slices.Concat(frames(frame44(), 3), frames(frame192(), 1), frames(frame44(), 2)),
			[][2]int64{{0, 3 * 417}, {3*417 + 626, 5*417 + 626}}, 5},
		{"a second range opening with a lone header", slices.Concat(frames(frame44(), 3), lone, frames(frame44(), 2)),
			[][2]int64{{0, 3 * 417}, {3 * 417, 5*417 + 44}}, 5},
		{"ranges out of file order, junk in each", bytes.Repeat(slices.Concat(frames(frame44(), 3), junkOf(50), frames(frame44(), 3)), 2),
			[][2]int64{{6*417 + 50, 12*417 + 100}, {0, 6*417 + 50}}, 12},
	} {
		if n, err := walk(context.Background(), c.data, 1<<20, c.ranges...); err != nil || n != c.frames {
			t.Errorf("%s: %d frames, err %v; want %d", c.name, n, err, c.frames)
		}
	}

	// The bytes counted are the frames' own, not the junk walked past.
	junked := slices.Concat(frames(frame44(), 3), junkOf(70000), frames(frame192(), 2))
	want := sumOf(5, 3*417+2*626, 0, 0, 0)
	want.gap = 70000
	if run, _ := walkMPEGFrames(context.Background(), core.BytesSource(junked), f, [][2]int64{{0, int64(len(junked))}}, testLimits); run != want {
		t.Errorf("run past junk = %+v, want %+v", run, want)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := walk(ctx, mixed, 1<<20); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled walk: err = %v, want context.Canceled", err)
	}
	// A range the source ends inside is walked as far as the source goes.
	short := frames(frame44(), 5)
	if run, err := walkMPEGFrames(context.Background(), core.BytesSource(short), f, [][2]int64{{0, int64(len(short)) + 5000}}, testLimits); err != nil || run.frames != 5 {
		t.Errorf("a range past the end of the source: %+v, err %v; want the 5 frames it holds", run, err)
	}
	// The walk reads into one buffer: a long stream costs no allocation per read.
	long := &span{ReaderAtSized: core.BytesSource(frames(frame44(), 2000))}
	if allocs := testing.AllocsPerRun(5, func() {
		if _, err := walkMPEGFrames(context.Background(), long, f, [][2]int64{{0, 2000 * 417}}, testLimits); err != nil {
			t.Fatal(err)
		}
	}); allocs > 6 {
		t.Errorf("%v allocations for a 13-read walk, want the buffer and little else", allocs)
	}
	// Holding the bytes a VBR header may lie in at each frame costs no read more.
	if long.reads != 6*13 {
		t.Errorf("%d reads in 6 walks of %d bytes, want 13 each", long.reads, 2000*417)
	}
	// A read stays inside the allocation limit.
	if _, err := walk(context.Background(), mixed, 1024); !errors.Is(err, waxerr.ErrSizeTooLarge) {
		t.Errorf("walk under a 1 KiB limit: err = %v, want ErrSizeTooLarge", err)
	}
}

// The walk counts stream by stream. A frame that holds a VBR header is no audio and opens a stream,
// whose delay and padding come off its own frames. An ID3 tag outside a frame, where a frame or a tag
// ends or among bytes that are neither, is stepped over when the size it declares lands on a frame
// another confirms or that ends the range, on another tag or on the end of the range, so what its
// body holds is no frame; a size that lands elsewhere is not believed, and the frames behind it are
// found as behind any other bytes. The frames' bitrate is noted where they share one, and the tags
// stepped over that a frame follows.
func TestWalkMPEGFramesByStream(t *testing.T) {
	f, _ := decodeHeader(frame44())
	head := lameFrame(0x0F, 3, "LAME3.100", 576, 1080)
	other := lameFrame(0x0F, 2, "Lavc61.19", 1105, 700)
	// Frames a tag holds inside a frame of its own, which are none of the stream's, and frames lying
	// raw in its body, which are the stream's where they run on to where its size lands.
	inTag, inPriv := frames(frame44(), 4), privOf(frames(frame44(), 4))
	// Info frames that state no bitrate, of the length of the frames each fronts.
	freeHead := lameIn(free500(), 0x0F, 3, "LAME3.100", 576, 1080)
	freeOther := lameIn(free600(), 0x0F, 4, "LAME3.100", 1105, 700)
	// damaged is five of frame, the second header damaged.
	damaged := func(frame []byte) []byte {
		b := frames(frame, 5)
		b[len(frame)] = 0
		return b
	}
	for _, c := range []struct {
		name string
		data []byte
		want streams
	}{
		{"a free-format header's frame is no audio", slices.Concat(freeHead, frames(free500(), 3)), sumOf(3, 1500, 1656, rate500, 0)},
		{"a free-format headed stream behind a headed one", slices.Concat(head, frames(frame44(), 3), freeHead, frames(free500(), 4)),
			sumOf(7, 3*417+2000, 2*1656, 0, 0)},
		{"a headed stream behind a free-format headed one", slices.Concat(freeHead, frames(free500(), 3), other, frames(frame44(), 2)),
			sumOf(5, 1500+2*417, 1656+1805, 0, 0)},
		{"free-format headed streams of two lengths", slices.Concat(freeHead, frames(free500(), 3), freeOther, frames(free600(), 4)),
			sumOf(7, 1500+2400, 1656+1805, 0, 0)},
		{"free-format headed streams of one length", slices.Concat(freeHead, frames(free500(), 3), freeHead, frames(free500(), 4)),
			sumOf(7, 3500, 2*1656, rate500, 0)},
		{"a free-format headerless stream of another length behind a headed one", slices.Concat(freeHead, frames(free500(), 3), frames(free600(), 4)),
			sumOf(7, 1500+2400, 1656, 0, 0)},
		{"a free-format header no frame follows", slices.Concat(frames(free500(), 3), freeHead), sumOf(3, 1500, 0, rate500, 0)},
		{"a free-format header frame of another length than its frames", slices.Concat(freeHead[:200], frames(frameOf(60, 0x00), 9)),
			sumOf(9, 540, 0, 8*60*44100/1152, 0)},
		{"free-format frames past a tag", slices.Concat(frames(frame44(), 3), id3v2Tag(40), frames(free500(), 3)), sumOf(6, 3*417+1500, 0, 0, 1)},
		{"a tag between free-format frames", slices.Concat(frames(free500(), 3), tagOf(inPriv), frames(free500(), 3)), sumOf(6, 3000, 0, rate500, 1)},
		{"a tag whose frame spells free-format frames", slices.Concat(frames(free500(), 3), tagOf(privOf(frames(free500(), 4))), id3v1Tag(), frames(free500(), 2)),
			sumOf(5, 2500, 0, rate500, 2)},
		{"free-format frames lying raw in a tag", slices.Concat(frames(free500(), 3), tagOf(frames(free500(), 4)), id3v1Tag(), frames(free500(), 2)),
			sumOf(9, 4500, 0, rate500, 2)},
		{"a tag ahead of one free-format frame that ends the range", slices.Concat(frames(free500(), 3), tagOf(inPriv), free500()), sumOf(4, 2000, 0, rate500, 1)},
		// A header follows the frame ahead of the tag at twice its length, and a third at that distance.
		{"a tag as long as the free-format frames around it", slices.Concat(frames(free500(), 3), tagOf(make([]byte, 490)), frames(free500(), 3)), sumOf(6, 3000, 0, rate500, 1)},
		// Bytes that are no frame, whole frames long, are none of the frame ahead of them.
		{"junk as long as the free-format frames around it", slices.Concat(frames(free500(), 3), junkOf(500), frames(free500(), 3)), sumOf(6, 3000, 0, rate500, 0)},
		{"junk twice as long as the free-format frames around it", slices.Concat(frames(free500(), 3), junkOf(1000), frames(free500(), 4)), sumOf(7, 3500, 0, rate500, 0)},
		{"a free-format frame whose header is damaged", func() []byte {
			b := frames(free500(), 12)
			b[4*500] = 0
			return b
		}(), sumOf(11, 5500, 0, rate500, 0)},
		{"a free-format header frame behind a damaged header", slices.Concat(frames(free500(), 3), junkOf(500), freeHead, frames(free500(), 3)), sumOf(6, 3000, 1656, rate500, 0)},
		{"an ID3v1 tag as long as the free-format frames around it", slices.Concat(frames(frameOf(128, 0x00), 5), id3v1Tag(), frames(frameOf(128, 0x00), 5)),
			sumOf(10, 1280, 0, 8*128*44100/1152, 1)},
		{"a free-format headed stream past a tag longer than a read", slices.Concat(head, frames(frame44(), 3), tagOf(privOf(frames(free500(), 400))), freeOther,
			frames(free600(), 4)), sumOf(7, 3*417+2400, 1656+1805, 0, 1)},
		{"a tag whose size overstates ahead of free-format frames", slices.Concat(frames(free500(), 3), wrongTag(make([]byte, 90), 1100), frames(free500(), 5)),
			sumOf(8, 4000, 0, rate500, 0)},
		{"free-format frames that pad behind a header", slices.Concat(freeHead, free500(), freePadded(), freePadded(), free500()), sumOf(4, 2002, 1656, rate500, 0)},
		{"a header's frame is no audio", slices.Concat(head, frames(frame44(), 3)), sumOf(3, 3*417, 1656, 128000, 0)},
		{"a headed stream after a headerless one", slices.Concat(frames(frame44(), 3), head, frames(frame192(), 3)), sumOf(6, 3*417+3*626, 1656, 0, 0)},
		{"a headed stream cut short", slices.Concat(head, frames(frame44(), 2)), sumOf(2, 2*417, 576+529, 128000, 0)},
		{"two headed streams", slices.Concat(head, frames(frame44(), 3), other, frames(frame44(), 2)), sumOf(5, 5*417, 1656+1805, 128000, 0)},
		{"a header past junk", slices.Concat(frames(frame44(), 3), junkOf(50), head, frames(frame44(), 3)), sumOf(6, 6*417, 1656, 128000, 0)},
		// The first read ends 67 bytes into the header's frame, short of the delays.
		{"a header across two reads", slices.Concat(frames(frame44(), 157), head, frames(frame44(), 3)), sumOf(160, 160*417, 1656, 128000, 0)},
		{"a header past a tag", slices.Concat(head, frames(frame44(), 3), id3v1Tag(), id3v2Tag(40), other, frames(frame44(), 2)), sumOf(5, 5*417, 1656+1805, 128000, 2)},
		{"a delay and padding that would leave nothing", slices.Concat(lameFrame(0x00, 0, "LAME3.100", 4095, 4095), frame44(), head, frames(frame44(), 3)),
			sumOf(4, 4*417, 1656, 128000, 0)},
		{"a header no frame follows", slices.Concat(frames(frame44(), 3), head), sumOf(3, 3*417, 0, 128000, 0)},
		{"a header the range cuts", slices.Concat(frames(frame44(), 3), head[:200]), sumOf(3, 3*417, 0, 128000, 0)},
		{"a tag's body", slices.Concat(frames(frame44(), 3), tagOf(inPriv), frames(frame44(), 2)), sumOf(5, 5*417, 0, 128000, 1)},
		{"frames lying raw in a tag's body", slices.Concat(frames(frame44(), 3), tagOf(inTag), frames(frame44(), 2)), sumOf(9, 9*417, 0, 128000, 1)},
		{"tags one after another", slices.Concat(frames(frame44(), 3), tagOf(inPriv), id3v1Tag(), tagOf(inPriv), frames(frame44(), 2)), sumOf(5, 5*417, 0, 128000, 3)},
		{"tags one after another, frames lying raw in them", slices.Concat(frames(frame44(), 3), tagOf(inTag), id3v1Tag(), tagOf(inTag), frames(frame44(), 2)),
			sumOf(13, 13*417, 0, 128000, 3)},
		{"a tag that runs to the end", slices.Concat(frames(frame44(), 3), tagOf(inPriv)), sumOf(3, 3*417, 0, 128000, 0)},
		{"a tag that runs to the end, frames lying raw in it", slices.Concat(frames(frame44(), 3), tagOf(inTag)), sumOf(7, 7*417, 0, 128000, 1)},
		{"a tag ahead of one frame that ends the range", slices.Concat(frames(frame44(), 3), tagOf(inPriv), frame44()), sumOf(4, 4*417, 0, 128000, 1)},
		{"a tag ahead of one frame that ends the range, frames lying raw in it", slices.Concat(frames(frame44(), 3), tagOf(inTag), frame44()),
			sumOf(8, 8*417, 0, 128000, 1)},
		{"a tag longer than a read", slices.Concat(frames(frame44(), 3), tagOf(privOf(frames(frame44(), 400))), frames(frame44(), 2)), sumOf(5, 5*417, 0, 128000, 1)},
		{"a tag longer than a read, frames lying raw in it", slices.Concat(frames(frame44(), 3), tagOf(frames(frame44(), 400)), frames(frame44(), 2)),
			sumOf(405, 405*417, 0, 128000, 1)},
		// The frames behind a damaged second header bear out the first, so the tag lands on a frame.
		{"a tag ahead of frames whose second header is damaged", slices.Concat(frames(frame44(), 3), tagOf(inPriv), damaged(frame44())),
			sumOf(7, 7*417, 0, 128000, 1)},
		{"a tag longer than a read ahead of frames at 320 kbps whose second header is damaged", slices.Concat(frames(frame44(), 3),
			tagOf(privOf(frames(frame44(), 400))), damaged(frameOf(1044, 0xE0))), sumOf(7, 3*417+4*1044, 0, 0, 1)},
		// Its frames and padding end where a header frame opens, whatever the size lands on.
		{"a tag whose size overstates", slices.Concat(frames(frame44(), 3), wrongTag(make([]byte, 90), 1000), head, frames(frame44(), 5)), sumOf(8, 8*417, 1656, 128000, 1)},
		{"a tag whose size overstates past a read", slices.Concat(frames(frame44(), 3), wrongTag(make([]byte, 90), 100000), frames(frame44(), 300)),
			sumOf(303, 303*417, 0, 128000, 0)},
		{"a tag whose size understates", slices.Concat(frames(frame44(), 3), wrongTag(make([]byte, 90), -60), head, frames(frame44(), 5)), sumOf(8, 8*417, 1656, 128000, 0)},
		// The search goes on where the tag's frames end, not inside them, so frames lying raw there are found.
		{"a tag whose size lands on a lone header", slices.Concat(frames(frame44(), 3), tagOf(inPriv), frame44()[:4], junkOf(40), frames(frame44(), 2)),
			sumOf(5, 5*417, 0, 128000, 0)},
		{"a tag whose size lands on a lone header, frames lying raw in it", slices.Concat(frames(frame44(), 3), tagOf(inTag), frame44()[:4], junkOf(40),
			frames(frame44(), 2)), sumOf(9, 9*417, 0, 128000, 0)},
		{"a tag whose size runs past the range", slices.Concat(frames(frame44(), 3), wrongTag(inTag, 10)), sumOf(7, 7*417, 0, 128000, 0)},
		{"a tag ahead of a header no frame follows", slices.Concat(frames(frame44(), 3), id3v2Tag(40), head), sumOf(3, 3*417, 0, 128000, 1)},
		{"tags that bytes follow, then frames", slices.Concat(frames(frame44(), 3), id3v2Tag(40), id3v1Tag(), junkOf(50), frames(frame44(), 2)),
			sumOf(5, 5*417, 0, 128000, 0)},
		{"frames of one other bitrate behind a header", slices.Concat(head, frames(frame192(), 4)), sumOf(4, 4*626, 1656, 192000, 0)},
		// A frame a cut left runs over the tag and into the header frame of the file joined behind it:
		// it is no frame, and they open that file.
		{"a cut frame ahead of a tag and a header", slices.Concat(head, frames(frame44(), 2), frame44()[:200], id3v2Tag(40), other, frames(frame44(), 2)),
			sumOf(4, 4*417, 576+529+1805, 128000, 1)},
		{"a cut frame ahead of a header", slices.Concat(head, frames(frame44(), 2), frame44()[:200], other, frames(frame44(), 2)),
			sumOf(4, 4*417, 576+529+1805, 128000, 0)},
		{"a frame cut behind its header, ahead of a tag", slices.Concat(head, frames(frame44(), 2), frame44()[:4], id3v2Tag(40), other, frames(frame44(), 2)),
			sumOf(4, 4*417, 576+529+1805, 128000, 1)},
		{"a frame a byte short, ahead of a header", slices.Concat(head, frames(frame44(), 2), frame44()[:416], other, frames(frame44(), 2)),
			sumOf(4, 4*417, 576+529+1805, 128000, 0)},
		{"a cut frame ahead of a tag longer than it, before a headerless stream", slices.Concat(frames(frame44(), 3), frame44()[:200], tagOf(privOf(junkOf(3000))), frames(frame192(), 3)),
			sumOf(6, 3*417+3*626, 0, 0, 1)},
		{"a cut frame of another bitrate ahead of a header", slices.Concat(frames(frame44(), 3), frame192()[:200], other, frames(frame44(), 2)),
			sumOf(5, 5*417, 1805, 128000, 0)},
		{"a cut header frame ahead of a header", slices.Concat(frames(frame44(), 3), head[:200], other, frames(frame44(), 2)), sumOf(5, 5*417, 1805, 128000, 0)},
		{"a cut frame ahead of a header frame alone", slices.Concat(frames(frame44(), 3), frame44()[:200], other), sumOf(3, 3*417, 0, 128000, 0)},
		{"a cut frame ahead of a header whose second frame is damaged", slices.Concat(frames(frame44(), 3), frame44()[:200], other, damaged(frame44())[417:]),
			sumOf(6, 6*417, 1805, 128000, 0)},
		{"a cut free-format frame ahead of a tag and a header", slices.Concat(freeHead, frames(free500(), 3), free500()[:200], id3v2Tag(40), other, frames(frame44(), 2)),
			sumOf(5, 1500+2*417, 1656+1805, 0, 1)},
		// The first read ends inside the cut frame, and where its length does.
		{"a cut frame ahead of a header across two reads", slices.Concat(frames(frame44(), 157), frame44()[:60], other, frames(frame44(), 2)),
			sumOf(159, 159*417, 1805, 128000, 0)},
		{"a cut frame ahead of a header, its length ending with a read", slices.Concat(frames(frameOf(1044, 0xE0), 44), frame192(), frames(frame44(), 44),
			frame192()[:200], other, frames(frame44(), 2)), sumOf(91, 44*1044+626+46*417, 1805, 0, 0)},
		// A tag whose frames end short of its size, frames running on from there by their lengths to where
		// it lands, that of one cut ahead of another tag among them; and running on no further than that one.
		{"a cut frame among those a tag's frames lead to", slices.Concat(frames(frame44(), 3), wrongTag(privOf(nil), 5*417), frames(frame44(), 2),
			frame44()[:99], id3v2Tag(308), frames(frame44(), 5)), sumOf(10, 10*417, 0, 128000, 2)},
		{"a cut frame among those a tag's frames lead to, bytes of no frame behind it", slices.Concat(frames(frame44(), 3), wrongTag(privOf(nil), 5*417+10),
			frames(frame44(), 2), frame44()[:99], id3v2Tag(308), frame44(), junkOf(10), frames(frame44(), 4)), sumOf(6, 6*417, 0, 128000, 1)},
		{"a header alone in junk, its length running over an APE tag to a sync byte", slices.Concat(frames(frame44(), 3), junkOf(1),
			frame44()[:4], junkOf(40), apeTag(60), junkOf(417-4-40-124), []byte{0xFF}, junkOf(20), frames(frame44(), 4)), sumOf(7, 7*417, 0, 128000, 0)},
		{"a cut frame found in junk, its length ending with a read at a frame of the next file", slices.Concat(frames(frame44(), 3), junkOf(walkBuffer-4*417-10),
			frame44()[:159], id3v2Tag(40), frames(frameOf(208, 0x50), 9)), sumOf(12, 3*417+9*208, 0, 0, 1)},
		// Bytes lost from inside a frame leave it counted, as players play it: a plain frame inside it
		// opens no file, nor does a header no frame follows or a tag nothing stands behind.
		{"a torn frame", slices.Concat(frames(frame44(), 3), frame44()[:200], frame44()[300:], frames(frame44(), 3)), sumOf(6, 6*417, 0, 128000, 0)},
		{"a frame ahead of junk, a header spelled in it", slices.Concat(frames(frame44(), 3), frame44()[:200], other[:150], junkOf(117), frames(frame44(), 3)),
			sumOf(7, 7*417, 0, 128000, 0)},
		{"a frame ahead of junk, a tag spelled in it", slices.Concat(frames(frame44(), 3), frame44()[:200], id3v2Tag(40), junkOf(217), frames(frame44(), 3)),
			sumOf(7, 7*417, 0, 128000, 0)},
		{"a tag behind a tag whose size is wrong", slices.Concat(frames(frame44(), 3), id3v2Tag(40), wrongTag(make([]byte, 90), 1000), frames(frame44(), 5)),
			sumOf(8, 8*417, 0, 128000, 0)},
		{"true tags behind a tag whose size is wrong", slices.Concat(frames(frame44(), 3), wrongTag(make([]byte, 90), 1000), id3v1Tag(), tagOf(inPriv), frames(frame44(), 2)),
			sumOf(5, 5*417, 0, 128000, 2)},
		{"true tags behind a tag whose size is wrong, frames lying raw in them", slices.Concat(frames(frame44(), 3), wrongTag(make([]byte, 90), 1000), id3v1Tag(),
			tagOf(inTag), frames(frame44(), 2)), sumOf(9, 9*417, 0, 128000, 2)},
		{"a tag behind bytes that are no frame", slices.Concat(frames(frame44(), 3), junkOf(50), tagOf(inPriv), frames(frame44(), 2)), sumOf(5, 5*417, 0, 128000, 1)},
		{"a tag behind bytes that are no frame, frames lying raw in it", slices.Concat(frames(frame44(), 3), junkOf(50), tagOf(inTag), frames(frame44(), 2)),
			sumOf(9, 9*417, 0, 128000, 1)},
		// The first read ends two bytes into the tag, and one byte into the ID3v1 tag.
		{"a tag behind bytes that are no frame, across two reads", slices.Concat(frames(frame44(), 3), junkOf(walkBuffer-3*417-2), tagOf(inPriv), frames(frame44(), 2)),
			sumOf(5, 5*417, 0, 128000, 1)},
		{"a tag behind bytes that are no frame, across two reads, frames lying raw in it", slices.Concat(frames(frame44(), 3), junkOf(walkBuffer-3*417-2),
			tagOf(inTag), frames(frame44(), 2)), sumOf(9, 9*417, 0, 128000, 1)},
		{"an ID3v1 tag behind bytes that are no frame, across two reads", slices.Concat(frames(frame44(), 3), junkOf(walkBuffer-3*417-1), id3v1Tag(), tagOf(inPriv), frames(frame44(), 2)),
			sumOf(5, 5*417, 0, 128000, 2)},
		{"an ID3v1 tag behind bytes that are no frame, across two reads, frames lying raw in the tag behind it", slices.Concat(frames(frame44(), 3),
			junkOf(walkBuffer-3*417-1), id3v1Tag(), tagOf(inTag), frames(frame44(), 2)), sumOf(9, 9*417, 0, 128000, 2)},
	} {
		ranges := [][2]int64{{0, int64(len(c.data))}}
		src := &span{ReaderAtSized: core.BytesSource(c.data)}
		got, err := walkMPEGFrames(context.Background(), src, f, ranges, testLimits)
		c.want.gap = walkInMemory(c.data, f, ranges).gap // told there by the frames and tags on both sides
		if err != nil || got != c.want {
			t.Errorf("%s: %+v (err %v), want %+v", c.name, got, err, c.want)
		}
		if held := walkInMemory(c.data, f, ranges); held != c.want {
			t.Errorf("%s, held whole: %+v, want %+v", c.name, held, c.want)
		}
		// Where a tag lands is looked at without giving up the bytes held, so a wrong size costs
		// no second read of them.
		if bound := int64(len(c.data) + 4*(maxFrameLen+4)); src.n > bound {
			t.Errorf("%s: read %d bytes of %d, want at most %d", c.name, src.n, len(c.data), bound)
		}
	}
	// A tag where a range opens is stepped over too, and frames lying raw in it run on there as well.
	for body, want := range map[string]uint64{string(inPriv): 5, string(inTag): 9} {
		tagged := slices.Concat(frames(frame44(), 3), tagOf([]byte(body)), frames(frame44(), 2))
		if got, err := walkMPEGFrames(context.Background(), core.BytesSource(tagged), f, [][2]int64{{0, 3 * 417}, {3 * 417, int64(len(tagged))}}, testLimits); err != nil ||
			got != sumOf(want, int64(want)*417, 0, 128000, 1) {
			t.Errorf("a tag opening a range, %d frames to count: %+v (err %v), want them past one tag", want, got, err)
		}
	}
	// A read that fails where a tag lands is the walk's failure.
	far := slices.Concat(frames(frame44(), 3), tagOf(make([]byte, 100000)), frames(frame44(), 2))
	src := &testfile.Faulty{Src: core.BytesSource(far), Fails: testfile.From(int64(len(far) - 2*417))}
	if _, err := walkMPEGFrames(context.Background(), src, f, [][2]int64{{0, int64(len(far))}}, testLimits); !errors.Is(err, syscall.EIO) {
		t.Errorf("a failed read behind a tag: err = %v, want the read's own failure", err)
	}
}

// xingFrameOf is the start of a frame of the bitrate rate states whose Xing header states nothing.
func xingFrameOf(rate byte) []byte {
	f := frameOf(100, rate)
	copy(f[36:], "Xing")
	return f
}

// However many tags declare sizes that nothing bears out, and wherever those land, the walk reads
// little more than half again the bytes it walks: looking where a tag lands, and apart from that
// reading what it holds, are each paid for out of a quarter of the bytes walked.
func TestWalkMPEGFramesReadsAreBoundedByTheBytesWalked(t *testing.T) {
	low, high := frameOf(96, 0x14), frameOf(144, 0x34) // 32 and 48 kbps at 48 kHz
	f, _ := decodeHeader(low)
	for name, tag := range map[string][]byte{
		"sizes that land far ahead":        wrongTag(nil, 200001), // an odd size lands on no frame or tag here
		"sizes that land in the next read": wrongTag(nil, 60001),
		"empty tags one after another":     slices.Concat(tagOf(nil), tagOf(nil), tagOf(nil), tagOf(nil)),
	} {
		const units = 100000
		data := slices.Concat(low, high, low, high, bytes.Repeat(slices.Concat(low, low, tag), units), frames(low, 4000))
		src := &span{ReaderAtSized: core.BytesSource(data)}
		got, err := walkMPEGFrames(context.Background(), src, f, [][2]int64{{0, int64(len(data))}}, testLimits)
		if err != nil || got.frames != 4+2*units+4000 {
			t.Errorf("%s: %d frames (err %v), want %d", name, got.frames, err, 4+2*units+4000)
		}
		if bound := int64(len(data))*3/2 + 4*walkBuffer; src.n > bound {
			t.Errorf("%s: read %d bytes of %d in %d reads, want at most %d", name, src.n, len(data), src.reads, bound)
		}
	}
	// Frames that junk follows, each looked into for a file that opens there: bodies that spell tags of
	// sizes landing far, header frames no frame follows, and nothing.
	spelling := func(size int, rate byte, body []byte) []byte {
		b := frameOf(size, rate)
		for at := 4; at+len(body) <= size && len(body) > 0; at += len(body) {
			copy(b[at:], body)
		}
		return slices.Concat(frameOf(size, rate), b, []byte{0xA5}) // the first bears the second out
	}
	for name, unit := range map[string][]byte{
		"tags that land far spelled in frames":  spelling(1044, 0xE0, wrongTag(nil, 200001)),
		"tags that land near spelled in frames": spelling(1044, 0xE0, wrongTag(nil, 60002)),
		"header frames spelled in frames":       spelling(1044, 0xE0, lameFrame(0x0F, 3, "LAME3.100", 0, 0)[:60]),
		"long header frames spelled in frames":  spelling(1044, 0xE0, xingFrameOf(0xE0)[:48]),
		"free-format headers spelled in frames": spelling(417, 0x90, []byte{0xFF, 0xFB, 0x00, 0x00}),
		"frames alone":                          spelling(417, 0x90, nil),
	} {
		g, _ := decodeHeader(unit)
		const units = 10000
		data := bytes.Repeat(unit, units)
		src := &span{ReaderAtSized: core.BytesSource(data)}
		got, err := walkMPEGFrames(context.Background(), src, g, [][2]int64{{0, int64(len(data))}}, testLimits)
		if err != nil || got.frames != 2*units {
			t.Errorf("%s: %d frames (err %v), want %d", name, got.frames, err, 2*units)
		}
		if bound := int64(len(data))*8/5 + 4*walkBuffer; src.n > bound {
			t.Errorf("%s: read %d bytes of %d in %d reads, want at most %d", name, src.n, len(data), src.reads, bound)
		}
	}
	// Tags in cut frames, every size of which lands on the end, where the frames each cut opens and those
	// each tag opens run on to alike: following the ones and counting the others is two passes at most.
	group := make([]byte, 939)
	for at, rate := range map[int]byte{0: 0x90, 105: 0x90, 417: 0xA0, 522: 0x90} {
		copy(group[at:], []byte{0xFF, 0xFB, rate, 0})
	}
	runs := bytes.Repeat(group, 2000)
	for at := 95; at < len(runs); at += len(group) {
		copy(runs[at:], wrongTag(nil, len(runs)-at-10))
	}
	src := &span{ReaderAtSized: core.BytesSource(runs)}
	g, _ := decodeHeader(runs)
	if _, err := walkMPEGFrames(context.Background(), src, g, [][2]int64{{0, int64(len(runs))}}, testLimits); err != nil {
		t.Fatal(err)
	}
	if bound := int64(len(runs))*5/2 + 4*walkBuffer; src.n > bound {
		t.Errorf("tags in cut frames that all land on the end: read %d bytes of %d in %d reads, want at most %d", src.n, len(runs), src.reads, bound)
	}
	// Only bytes walked pay: not those ahead of a walk that starts deep in a file, as one that takes
	// over from the headers does, nor those between its ranges.
	const lead = 16 << 20
	dense := slices.Concat(bytes.Repeat(slices.Concat(low, low, wrongTag(nil, 70001)), 5000), frames(low, 1000))
	data := slices.Concat(frames(low, 4), make([]byte, lead-4*len(low)), dense)
	for name, ranges := range map[string][][2]int64{
		"a walk that starts deep in a file": {{lead, int64(len(data))}},
		"a range far behind the one before": {{0, int64(4 * len(low))}, {lead, int64(len(data))}},
	} {
		src := &span{ReaderAtSized: core.BytesSource(data)}
		got, err := walkMPEGFrames(context.Background(), src, f, ranges, testLimits)
		if want := uint64(4*(len(ranges)-1) + 2*5000 + 1000); err != nil || got.frames != want {
			t.Errorf("%s: %d frames (err %v), want %d", name, got.frames, err, want)
		}
		if bound := int64(len(dense))*3/2 + 4*walkBuffer; src.n > bound {
			t.Errorf("%s: read %d bytes to walk %d in %d reads, want at most %d", name, src.n, len(dense), src.reads, bound)
		}
	}
}

// Tags whose sizes hold are stepped over however many there are, though each ends outside the bytes
// held: the look where one lands is paid for out of the bytes walked, in every range so far. Frames
// lying raw in each, which run on to where its size lands, are counted.
func TestWalkMPEGFramesStepsOverEveryTrueTag(t *testing.T) {
	f, _ := decodeHeader(frame44())
	const units = 60
	for _, c := range []struct {
		name string
		body []byte
		raw  uint64 // the frames counted in each tag
	}{
		// A tag longer than a read, whose frame spells frames: searched, it would count as 170 of them.
		{"frames in a frame of each tag", privOf(frames(frame44(), 170)), 0},
		{"frames lying raw in each tag", frames(frame44(), 170), 170},
	} {
		unit := slices.Concat(frames(frame44(), 2), tagOf(c.body))
		data := slices.Concat(bytes.Repeat(unit, units), frames(frame44(), 2))
		half, end := int64(units/2*len(unit)), int64(len(data))
		n := uint64(2*units+2) + units*c.raw
		want := sumOf(n, int64(n)*417, 0, 128000, units)
		for name, ranges := range map[string][][2]int64{"one range": {{0, end}}, "two ranges": {{0, half}, {half, end}}} {
			if got, err := walkMPEGFrames(context.Background(), core.BytesSource(data), f, ranges, testLimits); err != nil || got != want {
				t.Errorf("%s, %s: %+v (err %v), want %+v", c.name, name, got, err, want)
			}
		}
	}
}

// A tag whose frames and padding run on past what the walk may read outside its buffer is as long as
// it declares where its size lands on a frame, as where it is looked at first: it counts as a tag
// stepped over, and frames inside a frame of it are none of the stream's. So it is behind the tags a
// joint opens with, an ID3v1 tag, a small ID3v2 tag or both, whose reading of it spends nothing that
// look needs. With its padding read within that share, it is read the same.
func TestWalkMPEGFramesBelievesALandingPastItsShare(t *testing.T) {
	f, _ := decodeHeader(frame44())
	priv := privOf(frames(frame44(), 4))
	for _, c := range []struct {
		name string
		tag  []byte
	}{
		{"a frame of 4 frames and 300 KB of padding", tagOf(slices.Concat(priv, make([]byte, 300<<10)))},
		{"a title and 300 KB of padding", tagOf(slices.Concat(testfile.TextFrame(4, "TIT2", "T"), make([]byte, 300<<10)))},
		{"a frame of 4 frames and 60 KB of padding", tagOf(slices.Concat(priv, make([]byte, 60<<10)))},
	} {
		for _, opening := range []struct {
			name string
			tags []byte
			n    int
		}{
			{"alone", nil, 0},
			{"behind an ID3v1 tag", id3v1Tag(), 1},
			{"behind a small ID3v2 tag", id3v2Tag(30), 1},
			{"behind both", slices.Concat(id3v1Tag(), id3v2Tag(30)), 2},
		} {
			for _, ahead := range []int{20, 100, 1000} {
				data := slices.Concat(frames(frame44(), ahead), opening.tags, c.tag, frames(frame44(), 10))
				got, err := walkMPEGFrames(context.Background(), core.BytesSource(data), f, [][2]int64{{0, int64(len(data))}}, testLimits)
				n := uint64(ahead + 10)
				if want := sumOf(n, int64(n)*417, 0, 128000, 1+opening.n); err != nil || got != want {
					t.Errorf("%s, %s, %d frames ahead: %+v (err %v), want %+v", c.name, opening.name, ahead, got, err, want)
				}
			}
		}
	}
}

// A tag that opens just short of the end of the walk's buffer and runs on past it costs the walk the
// read of its bytes past the buffer, of the frame where its size lands and of the buffer from there,
// as one stepped over by its size alone did: however many frames it holds, they are not read one by
// one.
func TestWalkMPEGFramesReadsATagPastItsBufferAtOnce(t *testing.T) {
	f, _ := decodeHeader(frame44())
	var many [][]byte
	for range 40 {
		many = append(many, testfile.TextFrame(4, "TXXX", "x"))
	}
	for name, tag := range map[string][]byte{
		"a tag of 40 frames":                         testfile.ID3v2(4, many...),
		"a tag of a title and 2000 bytes of padding": testfile.ID3v2(4, testfile.TextFrame(4, "TIT2", "Title"), make([]byte, 2000)),
	} {
		data := slices.Concat(frames(frame44(), 156), tag, frames(frame44(), 10)) // the tag opens 484 bytes short of 64 KiB
		src := &span{ReaderAtSized: core.BytesSource(data)}
		got, err := walkMPEGFrames(context.Background(), src, f, [][2]int64{{0, int64(len(data))}}, testLimits)
		if want := sumOf(166, 166*417, 0, 128000, 1); err != nil || got != want {
			t.Errorf("%s: %+v (err %v), want %+v", name, got, err, want)
		}
		if src.reads > 4 {
			t.Errorf("%s: %d reads, want 4: the buffer, the tag's bytes past it, the frame where it lands and the buffer from there", name, src.reads)
		}
	}
}

// walkInMemory is the walk over bytes held whole, without its buffer, its skip to the next byte that
// may open a frame or a tag, its list of free-format headers, its bound on what looking outside the
// buffer may read, or its going back where frames that open where a tag's frames end do not run on to
// where its size lands: the tags are passed by [id3.PassJoint] over the bytes, which follows such
// frames ahead. Its test of a frame, one a frame follows, that ends the range or that the frames
// behind a damaged header bear out, is the walk's own: it checks how the walk passes tags, not that
// test.
func walkInMemory(data []byte, f mpegInfo, ranges [][2]int64) (sum streams) {
	var cur stream
	rate := f.sampleRate
	frameAt := func(pos, end int64, from mpegInfo) (mpegInfo, int64) {
		if pos+4 > end {
			return mpegInfo{}, 0
		}
		h, ok := from.sized(data[pos:end], true)
		if !ok {
			return mpegInfo{}, 0
		}
		n := int64(frameLength(h))
		readVBR(data[pos:min(pos+n, end)], &h)
		return h, n
	}
	last := f
	// borne is whether a frame follows h, the frame at pos, or headers behind a damaged one bear
	// its free-format length out.
	borne := func(pos, end int64, h mpegInfo) bool { return new(freeHeads).borne(data[pos:end], 0, h, true) }
	// other is the frame at pos where it opens a stream of another kind.
	other := func(pos, end int64) (mpegInfo, bool) {
		g, ok := opensOther(data[pos:end], last)
		if ok {
			readVBR(data[pos:pos+int64(frameLength(g))], &g)
		}
		return g, ok
	}
	// opens is whether a frame of the stream opens at at that another bears out, or a stream of
	// another kind, and whether that frame holds a VBR header.
	opens := func(at, end int64) (frame, header bool) {
		if h, n := frameAt(at, end, last); n > 0 {
			_, next := frameAt(at+n, end, h)
			on := at+n == end || next > 0 || borne(at, end, h)
			return on, on && h.vbrHeader
		}
		g, ok := other(at, end)
		return ok, ok && g.vbrHeader
	}
	// pass is where PassJoint passes the tags at pos to, no tag passed where none opens there. trust
	// takes frames that open where a tag's frames end to run on to where its size lands.
	pass := func(pos, end int64, trust bool) id3.JointPass {
		if !id3.OpensJoint(data[pos:end]) {
			return id3.JointPass{At: pos, From: pos}
		}
		p, _ := id3.PassJoint(core.BytesSource(data), pos, end, testLimits, heldJoint{
			opens: func(at int64) (bool, bool, error) {
				frame, header := opens(at, end)
				return frame, header, nil
			},
			runs: func(at, to int64) (bool, error) {
				for h := last; !trust && at < to; {
					var n int64
					if h, n = frameAt(at, end, h); n == 0 {
						return false, nil
					}
					at += n
				}
				return trust || at == to, nil
			},
		})
		return p
	}
	// pastTag is where the walk goes on past the tags at pos, and how many it steps over; where it
	// steps over none, where the search goes on, pos where no tag opens there.
	pastTag := func(pos, end int64) (int64, int, bool) {
		p := pass(pos, end, false)
		if p.Tags > 0 && (p.On || p.At == end || p.Stopped) {
			return p.At, p.Tags, true
		}
		return p.From, 0, false
	}
	// before is the walk ahead of the frame counted last, from at to end.
	var before struct {
		at, end int64
		sum     streams
		cur     stream
	}
	// may is whether a frame at at refers to no data ahead of it, as a file's first does.
	may := func(at, end int64) bool {
		h, ok := decodeHeader(data[at:end])
		return ok && opensPlain(data[at:end], h)
	}
	// inside is where a file opens inside that frame: at a tag the stream, or one of another kind, goes
	// on past, frames that open where a tag's frames end taken on trust as the walk takes them, at a
	// header frame, at the APE tag of the file before, at a frame of the stream that may be a file's
	// first or at any of another kind; 0 for nowhere. With a frame of audio at its end an ID3v1 tag's
	// magic alone is one where the tag ends inside, or at the end ahead of a frame that may be the first.
	inside := func(end int64, audio bool) int64 {
		// Else none of them opens without its magic, or such a frame ahead of one of another bitrate.
		shows := !audio
		for at := before.at + 1; at < min(before.end, end) && !shows; at++ {
			shows = data[before.at+2]>>4 != data[before.end+2]>>4 && may(at, end) ||
				slices.ContainsFunc([]string{"ID3", "TAG", "Xing", "Info", "VBRI"}, func(m string) bool {
					return bytes.HasPrefix(data[at:end], []byte(m))
				})
		}
		for at := before.at + 1; at < min(before.end, end) && shows; at++ {
			on, header := opens(at, end)
			_, known := id3.JoinedTagSize(data[at:end])
			p := pass(at, end, true)
			tag := p.Tags > 0 && p.On && (known || !audio || at+128 < before.end || at+128 == before.end && may(before.end, end))
			if bytes.HasPrefix(data[at:end], []byte("APETAGEX")) {
				to := min(at+32, end) // behind the footer, where this is one
				behind, _ := opens(to, end)
				_, v1or2 := id3.JoinedTagSize(data[to:end])
				tag = !audio || behind || v1or2 || at+32 == end
			}
			plain := false
			if h, ok := decodeHeader(data[at:end]); ok && on && !header {
				plain = !sameStream(last, h) || may(at, end)
			}
			if tag || plain || on && header {
				return at
			}
		}
		return 0
	}
	confirmed, passed := true, 0
	// known are the frames counted and the tags stepped over, as they lie in the ranges put one behind
	// another: the bytes between them, up to the last frame, are the gap.
	type part struct {
		from, to int64
		frame    bool
	}
	known, base := []part{{}}, int64(0)
	for _, r := range ranges {
		before.end = -1
		add := func(from, to int64, frame bool) {
			known = append(known, part{base + from - r[0], base + to - r[0], frame})
		}
		for pos := r[0]; pos+4 <= r[1]; {
			h, n := frameAt(pos, r[1], last)
			if _, next := frameAt(pos+n, r[1], h); n > 0 && !confirmed && pos+n != r[1] && next == 0 && !borne(pos, r[1], h) {
				n = 0
			}
			if pos == before.end {
				if at := inside(r[1], n > 0 && !h.vbrHeader); at > 0 {
					sum, cur, pos, before.end = before.sum, stream{}, at, -1
					sum.add(before.cur, last, rate)
					known = known[:len(known)-1]
					continue
				}
			}
			if n == 0 {
				if to, tags, stepped := pastTag(pos, r[1]); stepped {
					add(pos, to, false)
					pos, confirmed, passed = to, true, passed+tags
					continue
				} else if to > pos {
					pos, confirmed, passed = to, false, 0
					for !known[len(known)-1].frame && len(known) > 1 {
						known = known[:len(known)-1]
					}
					continue
				}
				if g, ok := other(pos, r[1]); ok {
					sum.add(cur, last, rate)
					cur, last, sum.kinds = stream{}, g, sum.kinds+1
					h, n = g, int64(frameLength(g))
				}
			}
			if n > 0 && pos+n <= r[1] {
				before.at, before.end, before.sum, before.cur = pos, pos+n, sum, cur
				add(pos, pos+n, true)
			}
			switch {
			case n == 0:
				if bytes.HasPrefix(data[pos:r[1]], []byte("APETAGEX")) {
					sum.add(cur, last, rate)
					cur = stream{}
				}
				pos, confirmed, passed = pos+1, false, 0
				for !known[len(known)-1].frame && len(known) > 1 { // tags no frame follows count for nothing
					known = known[:len(known)-1]
				}
			case pos+n > r[1]:
				pos = r[1]
			case h.vbrHeader:
				sum.add(cur, last, rate)
				cur = h.opening()
				sum.tags, passed = sum.tags+passed, 0
				pos, confirmed, last = pos+n, true, h
			default:
				if passed > 0 || !confirmed && cur.frames > 0 && may(pos, r[1]) {
					sum.add(cur, last, rate)
					cur = stream{}
				}
				if cur.frames == 0 {
					cur.rate = h.bitrate()
				} else if cur.rate != h.bitrate() {
					cur.rate = 0
				}
				cur.frames, cur.bytes = cur.frames+1, cur.bytes+n
				sum.tags, passed = sum.tags+passed, 0
				pos, confirmed, last = pos+n, true, h
			}
		}
		confirmed, base = false, base+r[1]-r[0]
	}
	between := int64(0)
	for i, k := range known[1:] {
		between += k.from - known[i].to
		if k.frame {
			sum.gap, between = sum.gap+between, 0
		}
	}
	sum.add(cur, last, rate)
	return sum
}

// heldJoint is a stream as walkInMemory sees it past the tags between joined streams ([id3.JointStream]).
type heldJoint struct {
	opens func(at int64) (frame, header bool, err error)
	runs  func(at, to int64) (bool, error)
}

func (s heldJoint) Opens(at int64) (bool, bool, error) { return s.opens(at) }
func (s heldJoint) Runs(at, to int64) (bool, error)    { return s.runs(at, to) }

// Streams of frames, headed and not, cut, torn or whole, some of frames that state no bitrate, of
// several lengths and padded, with a damaged header or one a body spells, or a tag's magic, tags of
// true and false sizes, frames held in a
// frame of a tag or lying raw in it, overstating by whole frames or not, junk dense with sync bytes
// and headers nothing follows, free-format ones among them, longer than the walk's buffer and cut into
// ranges anywhere, count the same read 64 KiB at a time as held whole.
func TestWalkMPEGFramesMatchesAnInMemoryWalk(t *testing.T) {
	f, _ := decodeHeader(frame44())
	rng := rand.New(rand.NewPCG(1, 2))
	for i := range 80 {
		if i == 40 {
			rng = rand.New(rand.NewPCG(8, 2))
		}
		data := frames(frame44(), 1+rng.IntN(3))
		for len(data) < 150<<10 {
			switch rng.IntN(28) {
			case 22:
				data = append(data, frames(frame48(), 1+rng.IntN(12))...)
			case 23:
				data = append(data, frames(frame24(), 1+rng.IntN(12))...)
			case 24:
				h := lameAt(frame24(), 21, 0x03, 9, "LAME3.100", rng.IntN(4096), rng.IntN(4096))
				data = slices.Concat(data, id3v2Tag(rng.IntN(60)), h, frames(frame24(), rng.IntN(20)))
			case 25: // a cut frame ahead of a stream of another kind, or its own, its frames shorter or not
				cut := [...][]byte{frame44(), frameOf(1044, 0xE0)}[rng.IntN(2)]
				next := [...][]byte{frame44(), frameOf(208, 0x50), frame48(), frame24()}[rng.IntN(4)]
				tag := [...][]byte{nil, id3v2Tag(rng.IntN(600)), id3v1Tag(), apeTag(rng.IntN(600)), append([]byte("TAG\x13"), make([]byte, 124)...)}[rng.IntN(5)]
				var head []byte
				if rng.IntN(2) == 0 {
					head = lameFrame(0x0F, 9, "LAME3.100", rng.IntN(4096), rng.IntN(4096))
				}
				at := 1 + rng.IntN(len(cut)-1)
				if n := len(tag) + len(head) + rng.IntN(3)*len(next); rng.IntN(2) == 0 && n < len(cut) {
					at = max(len(cut)-n, 1) // whose length runs just to a frame of it
				}
				run := frames
				if rng.IntN(2) == 0 {
					run = encoded
				}
				data = slices.Concat(data, run(cut, 2), run(cut, 2)[len(cut):][:at], tag, head, run(next, 4+rng.IntN(5)))
			case 26: // a stream that lost bytes, of one bitrate or of two
				run := slices.Concat(encoded(frame44(), 2+rng.IntN(4)), encoded(frameOf(208, 0x50), 9)[208:], encoded(frame44(), 5)[417:])
				from := rng.IntN(len(run))
				data = slices.Concat(data, run[:from], run[min(from+rng.IntN(900), len(run)):])
			case 27: // short frames, one of which spells an ID3v1 tag's magic
				short := encoded(frameKind([4]byte{0xFF, 0xFB, 0x10, 0xC0}, 104), 4+rng.IntN(9))
				copy(short[6+rng.IntN(len(short)-9):], "TAG")
				data = append(data, short...)
			case 18:
				data = append(data, tagOf(frames(frame44(), rng.IntN(10)))...)
			case 19:
				data = append(data, wrongTag(frames(frame44(), 1+rng.IntN(9)), 417*rng.IntN(4)+[]int{0, 7}[rng.IntN(2)])...)
			case 20:
				data = append(data, wrongTag(make([]byte, 90), 417*(1+rng.IntN(5)))...)
			case 21:
				data = append(data, tagOf(frames(frame192(), rng.IntN(150)))...)
			case 16:
				frame := [...][]byte{frame44(), frameOf(1044, 0xE0)}[rng.IntN(2)] // 128 or 320 kbps
				run := frames(frame, 2+rng.IntN(8))
				run[len(frame)*rng.IntN(len(run)/len(frame))] = 0
				data = append(data, run...)
			case 17:
				size := 100 + rng.IntN(1500)
				run := frames(frameOf(size, 0x00), 2+rng.IntN(12))
				copy(run[rng.IntN(len(run)-4):], []byte{0xFF, 0xFB, byte(rng.IntN(2)) << 1, 0x00})
				data = append(data, run...)
			case 10:
				for range 1 + rng.IntN(40) {
					if rng.IntN(3) == 0 {
						data = append(data, freePadded()...)
					} else {
						data = append(data, free500()...)
					}
				}
			case 11:
				size := 100 + rng.IntN(2500)
				data = append(data, frames(frameOf(size, 0x00), 1+rng.IntN(12))...)
			case 12:
				size := 300 + rng.IntN(600)
				data = append(data, lameIn(frameOf(size, 0x00), 0x0F, 9, "LAME3.100", rng.IntN(4096), rng.IntN(4096))...)
				data = append(data, frames(frameOf(size, 0x00), rng.IntN(9))...)
			case 13:
				data = append(data, bytes.Repeat([]byte{0xFF, 0xFB, 0x00, 0x00}, rng.IntN(2000))...)
			case 14:
				for range rng.IntN(200) {
					data = append(data, 0xFF, 0xFB, byte(rng.IntN(2))<<1, 0x00)
					data = append(data, make([]byte, rng.IntN(40))...)
				}
			case 15:
				data = append(data, tagOf(privOf(frames(free500(), rng.IntN(150))))...)
			case 0:
				data = append(data, frames(frame44(), 1+rng.IntN(40))...)
			case 1:
				data = append(data, frames(frame192(), 1+rng.IntN(40))...)
			case 2:
				data = append(data, junkOf(rng.IntN(9000))...)
			case 3:
				data = append(data, bytes.Repeat([]byte{0xFF, 0xFB, 0x90, 0x00}, rng.IntN(2000))...)
			case 4:
				data = append(data, bytes.Repeat([]byte{0xFF}, rng.IntN(300))...)
			case 5:
				data = append(data, lameFrame(0x0F, 9, "LAME3.100", rng.IntN(4096), rng.IntN(4096))...)
			case 6:
				data = append(data, tagOf(privOf(frames(frame192(), rng.IntN(150))))...)
			case 7:
				data = append(data, wrongTag(privOf(frames(frame44(), 1+rng.IntN(9))), rng.IntN(3000)-1500)...)
			case 8:
				data = append(data, id3v1Tag()...)
			default:
				data = append(data, frame48()[:rng.IntN(384)]...)
			}
		}
		cut := int64(rng.IntN(len(data)))
		for _, ranges := range [][][2]int64{{{0, int64(len(data))}}, {{0, cut}, {cut + int64(rng.IntN(50)), int64(len(data))}}} {
			ranges[len(ranges)-1][0] = min(ranges[len(ranges)-1][0], int64(len(data)))
			got, err := walkMPEGFrames(context.Background(), core.BytesSource(data), f, ranges, testLimits)
			if want := walkInMemory(data, f, ranges); err != nil || got != want {
				t.Fatalf("ranges %v of %d bytes: %+v (err %v), want %+v", ranges, len(data), got, err, want)
			}
		}
	}
}

// A joined file's streams are measured by their headers as far as each header's byte count leads to
// the next stream or to the end of the audio, past the tags between, which are counted, with a few
// reads a stream; the first stream it does not lead from, and those after, are left to measure.
func TestHopStreams(t *testing.T) {
	a, b, c := headed(300, frame44(), 576, 1080), headed(200, frame192(), 1105, 700), headed(250, frame44(), 576, 0)
	sa, sb, sc := sumOf(300, 300*417, 1656, 128000, 0), sumOf(200, 200*626, 1805, 192000, 0),
		sumOf(250, 250*417, 576+529, 128000, 0) // a padding under the decoder's 529 samples
	// Streams of frames that state no bitrate, behind Info frames of their own length.
	fa, fb := freeHeaded(300, free500(), 576, 1080), freeHeaded(200, free600(), 1105, 700)
	sfa, sfb := sumOf(300, 300*500, 1656, rate500, 0), sumOf(200, 200*600, 1805, 8*600*44100/1152, 0)
	long := freeHeaded(300, frameOf(2000, 0x00), 576, 1080) // a frame and the header behind it are more than a probe reads first
	slong := sumOf(300, 300*2000, 1656, 8*2000*44100/1152, 0)
	shortFree := freeHeaded(300, free500(), 576, 1080)
	setBytes(shortFree, 299*500-1) // too small for its frames, though it ends on none
	noCount := slices.Concat(lameFrame(0x02, 0, "LAME3.100", 576, 1080), frames(frame44(), 5))
	binary.BigEndian.PutUint32(noCount[44:], uint32(len(noCount))) // the byte count, with no frame count ahead of it
	noBytes := slices.Concat(lameFrame(0x01, 5, "LAME3.100", 576, 1080), frames(frame44(), 5))
	short := headed(40, frame44(), 576, 1080)
	setBytes(short, uint32(len(short)-1))
	tiny := headed(2, frame44(), 0, 0)
	small := headed(300, frame44(), 576, 1080)
	setBytes(small, 281*417) // ends 20 frames short of the stream, on a frame
	restated := headed(200, frame192(), 1105, 700)
	binary.BigEndian.PutUint32(restated[52+musicLengthOff:], 48900) // the music length of the stream it was cut from
	type row struct {
		name string
		data []byte
		end  int // where the audio ends, 0 for the end of data
		want streams
		tags int   // the ID3 tags between the streams measured, and ahead of the one left
		from int64 // where the stream left opens
	}
	rows := []row{
		{"two streams", slices.Concat(a, b), 0, sa.plus(sb), 0, -1},
		{"three streams", slices.Concat(a, b, c), 0, sa.plus(sb).plus(sc), 0, -1},
		{"tags between", slices.Concat(a, id3v1Tag(), id3v2Tag(40), b, id3v2Tag(10), c), 0, sa.plus(sb).plus(sc), 3, -1},
		{"tags that run to the end", slices.Concat(a, b, id3v2Tag(40)), 0, sa.plus(sb), 0, -1},
		{"junk past the end of the audio", slices.Concat(a, b, junkOf(500)), len(a) + len(b), sa.plus(sb), 0, -1},
		{"junk after the last stream", slices.Concat(a, b, junkOf(500)), 0, sa, 0, int64(len(a))},
		// A plain frame where a count ends opens no file: it may be the stream's own.
		{"a headerless stream after", slices.Concat(a, frames(frame44(), 50)), 0, streams{}, 0, 0},
		{"a headerless stream after, behind tags", slices.Concat(a, id3v1Tag(), id3v2Tag(40), frames(frame44(), 50)), 0, sa, 2, int64(len(a) + 128 + 50)},
		{"a headerless stream between", slices.Concat(a, frames(frame44(), 50), b), 0, streams{}, 0, 0},
		{"a headerless stream between, behind a tag", slices.Concat(a, id3v2Tag(40), frames(frame44(), 50), b), 0, sa, 1, int64(len(a) + 50)},
		{"a headerless stream after two", slices.Concat(a, b, frames(frame44(), 50)), 0, sa, 0, int64(len(a))},
		{"a header without a frame count", slices.Concat(a, b, noCount, c), 0, sa.plus(sb), 0, int64(len(a) + len(b))},
		{"a header without a byte count", slices.Concat(a, noBytes), 0, sa, 0, int64(len(a))},
		{"a byte count past the end by less than a frame", slices.Concat(a, b[:len(b)-100]), 0, sa, 0, int64(len(a))},
		{"a byte count past the end", slices.Concat(a, b[:len(b)-1000]), 0, sa, 0, int64(len(a))},
		{"a byte count that ends inside a frame", slices.Concat(a, short, c), 0, sa, 0, int64(len(a))},
		// The tag's frames and padding end where a header frame opens, whatever its size lands on.
		{"a tag whose size overstates", slices.Concat(a, wrongTag(make([]byte, 90), 1000), b), 0, sa.plus(sb), 1, -1},
		{"a tag whose size overstates, between later streams", slices.Concat(a, id3v2Tag(10), b, wrongTag(make([]byte, 90), 1000), c), 0, sa.plus(sb).plus(sc), 2, -1},
		// Where its frames end, no frame opens.
		{"a tag of bytes no frame holds whose size overstates", slices.Concat(a, wrongTag(junkOf(90), 1000), b), 0, streams{}, 0, 0},
		{"a tag of bytes no frame holds whose size overstates, between later streams", slices.Concat(a, id3v2Tag(10), b, wrongTag(junkOf(90), 1000), c), 0,
			sa, 1, int64(len(a) + 20)},
		{"a tag no stream follows", slices.Concat(a, id3v2Tag(40), junkOf(500)), 0, streams{}, 0, 0},
		{"more streams than are hopped", bytes.Repeat(tiny, maxHops+5), 0, sumOf(2*maxHops, 2*maxHops*417, maxHops*529, 128000, 0), 0,
			int64(maxHops * len(tiny))},
		{"a byte count too small for its frames", slices.Concat(small, b), 0, streams{}, 0, 0},
		{"a byte count too small for its frames, in a later stream", slices.Concat(a, small, b), 0, sa, 0, int64(len(a))},
		{"a header not vouched for", slices.Concat(restated, a), 0, streams{}, 0, 0},
		{"a header not vouched for, in a later stream", slices.Concat(a, restated, c), 0, sa, 0, int64(len(a))},
		{"a tag that declares more than the audio holds", slices.Concat(a, wrongTag(make([]byte, 90), 10<<20), b), 0, sa.plus(sb), 1, -1},
		{"a tag of bytes no frame holds that declares more than the audio holds", slices.Concat(a, wrongTag(junkOf(90), 10<<20), b), 0, streams{}, 0, 0},
	}
	freeRows := []row{
		{"a free-format stream after", slices.Concat(a, fa), 0, sa.plus(sfa), 0, -1},
		{"a free-format stream between", slices.Concat(a, id3v2Tag(40), fa, id3v1Tag(), b), 0, sa.plus(sfa).plus(sb), 2, -1},
		{"free-format streams of two lengths", slices.Concat(fa, fb, fa), 0, sfa.plus(sfb).plus(sfa), 0, -1},
		{"a free-format stream of long frames after", slices.Concat(a, long, b), 0, sa.plus(slong).plus(sb), 0, -1},
		{"a headerless free-format stream after", slices.Concat(a, frames(free500(), 50)), 0, streams{}, 0, 0},
		{"a headerless free-format stream after, behind tags", slices.Concat(fa, id3v1Tag(), id3v2Tag(40), frames(free600(), 50)), 0, sfa, 2, int64(len(fa) + 128 + 50)},
		{"a free-format byte count too small for its frames", slices.Concat(a, shortFree, b), 0, sa, 0, int64(len(a))},
	}
	// Where a count ends at a tag the bytes its header is read with do not hold, the bytes read are
	// those measured: the window its frames are read in, and the frames read where they end and where
	// its size lands, each once.
	joints := map[string]int64{
		"a tag whose size overstates":                                                5137,
		"a tag whose size overstates, between later streams":                         8278,
		"a tag of bytes no frame holds whose size overstates":                        8150,
		"a tag of bytes no frame holds whose size overstates, between later streams": 11291,
		"a tag that declares more than the audio holds":                              68549,
		"a tag of bytes no frame holds that declares more than the audio holds":      68549,
	}
	// Where the stream left is for a count that runs past the end by its shortest frame or more, as a
	// cut leaves it, that is how far.
	pasts := map[string]int64{"a byte count past the end": 1000}
	for n, c := range slices.Concat(rows, freeRows) {
		f, ok := headOf(c.data)
		if !ok {
			t.Fatalf("%s: no first frame", c.name)
		}
		end := int64(len(c.data))
		if c.end > 0 {
			end = int64(c.end)
		}
		src := &span{ReaderAtSized: core.BytesSource(c.data)}
		want := c.want
		want.tags = c.tags
		got, from, past, err := hopStreams(context.Background(), src, f, 0, end, testLimits)
		if err != nil || got != want || from != c.from || past != pasts[c.name] {
			t.Errorf("%s: %+v, frames left from %d, %d bytes past the end (err %v); want %+v, from %d, %d past", c.name, got, from, past, err, want,
				c.from, pasts[c.name])
		}
		// A stream that opens with a free-format frame costs one more read, of the bytes that show its
		// length, where the first shows too few.
		bound := int64(3 * (core.MaxLeadingTags*128 + maxFrameLen + 4))
		if n >= len(rows) {
			bound += 3 * int64(freeSpan(f))
		}
		if read, ok := joints[c.name]; ok {
			bound = read
		}
		if len(c.data) < 1<<20 && src.n > bound || src.hi > end {
			t.Errorf("%s: read %d bytes up to offset %d; want at most %d, none past %d", c.name, src.n, src.hi, bound, end)
		}
	}
	joined := slices.Concat(a, id3v2Tag(40), b)
	f, _ := headOf(joined)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	src := &span{ReaderAtSized: core.BytesSource(joined)}
	if _, _, _, err := hopStreams(ctx, src, f, 0, int64(len(joined)), testLimits); !errors.Is(err, context.Canceled) || src.n != 0 {
		t.Errorf("cancelled: err %v after %d bytes read; want the context's error before any read", err, src.n)
	}
	for name, fails := range map[string]func(off, n int64) bool{
		"the tag headers after a byte count": testfile.Covering(int64(len(a) + 5)),
		"the frame a byte count leads to":    testfile.Covering(int64(len(a) + 50 + 1000)),
	} {
		faulty := &testfile.Faulty{Src: core.BytesSource(joined), Fails: fails}
		if _, _, _, err := hopStreams(context.Background(), faulty, f, 0, int64(len(joined)), testLimits); !errors.Is(err, syscall.EIO) {
			t.Errorf("%s failing: err = %v, want the read's own failure", name, err)
		}
	}
}

// run is frames of the given sizes under one header, the padding bit set in each that is longer
// than length.
func run(header [4]byte, length int, sizes ...int) []byte {
	var out []byte
	for _, n := range sizes {
		f := make([]byte, n)
		copy(f, header[:])
		if n > length {
			f[2] |= 2
		}
		out = append(out, f...)
	}
	return out
}

// The headers of four streams that state no bitrate: MPEG-1 Layer III and Layer I at 44.1 kHz,
// MPEG-2 Layer III at 22.05 kHz and MPEG-2.5 Layer III at 8 kHz.
var (
	freeL3  = [4]byte{0xFF, 0xFB, 0x00, 0x00}
	freeL1  = [4]byte{0xFF, 0xFF, 0x00, 0x00}
	freeM2  = [4]byte{0xFF, 0xF3, 0x00, 0x00}
	freeM25 = [4]byte{0xFF, 0xE3, 0x08, 0x00}
)

// foundLength is the length [freeHeads.length] finds for the free-format frame b opens with, none
// where b opens with none, whether that frame can open a stream or not ([freeLength]).
func foundLength(b []byte, ends bool) int {
	h, ok := decodeHeader(b)
	if !ok || h.frameBitrate > 0 {
		return 0
	}
	n, _, _ := new(freeHeads).length(b, 0, h, ends, true)
	return n
}

// The length the free-format frames of a stream share is the distance from a header to the next
// one of the stream that states no bitrate either, less the first one's padding slot, where a third
// follows at that length and the second's slot, or where the second frame ends its range. A header
// a body spells is passed over wherever it stands, and no length past the frame 640 kbps gives the
// stream is tried. One damaged header, the second or the third, costs the length nothing where
// the frames behind it bear it out.
func TestFreeLength(t *testing.T) {
	spelled := run(freeL3, 653, 653, 653, 653)
	copy(spelled[200:], freeL3[:])
	spelledTwice := slices.Clone(spelled)
	copy(spelledTwice[400:], freeL3[:])
	other := run(freeL3, 653, 653, 653, 653, 653, 653)
	other[2*653+2] = 0x04 // the third frame at 48 kHz
	stated := run(freeL3, 653, 653, 653, 653, 653, 653)
	stated[2*653+2] = 0x90 // the third frame at 128 kbps
	// spell is a stream of n frames of size bytes, one of whose bodies spells a header of the stream
	// at, its padding bit set or not.
	spell := func(n, size, at int, pad byte) []byte {
		b := run(freeL3, size, slices.Repeat([]int{size}, n)...)
		copy(b[at:], []byte{0xFF, 0xFB, pad, 0x00})
		return b
	}
	// without is a stream of n frames, all of size bytes but one a slot longer, the header of
	// which, or of another, is no header.
	without := func(header [4]byte, n, size, padded, damaged int) []byte {
		sizes := slices.Repeat([]int{size}, n)
		if padded >= 0 {
			sizes[padded] += slotOf(header)
		}
		b, at := run(header, size, sizes...), 0
		for _, n := range sizes[:damaged] {
			at += n
		}
		b[at] = 0
		return b
	}
	for _, c := range []struct {
		name string
		data []byte
		ends bool
		want int
	}{
		{"unpadded", run(freeL3, 653, 653, 653, 653), false, 653},
		{"the second frame padded", run(freeL3, 653, 653, 654, 653), false, 653},
		{"the first frame padded", run(freeL3, 653, 654, 653, 653), false, 653},
		{"both padded", run(freeL3, 653, 654, 654, 653), false, 653},
		{"Layer I, the first frame padded by its 4-byte slot", run(freeL1, 400, 404, 400, 400), false, 400},
		{"Layer I, the second frame padded", run(freeL1, 400, 400, 404, 400), false, 400},
		{"MPEG-2", run(freeM2, 326, 326, 327, 326), false, 326},
		{"MPEG-2.5", run(freeM25, 1000, 1001, 1000, 1000), false, 1000},
		{"a 5760-byte frame at 8 kHz", run(freeM25, 5760, 5760, 5760, 5760), false, 5760},
		{"the same, padded", run(freeM25, 5760, 5761, 5761, 5760), false, 5760},
		{"a byte longer", run(freeM25, 5761, 5761, 5761, 5761), false, 0},
		{"the frame 640 kbps gives at 44.1 kHz", run(freeL3, 2089, 2089, 2089, 2089), false, 2089},
		{"a byte longer than that", run(freeL3, 2090, 2090, 2090, 2090), false, 0},
		{"the frame 640 kbps gives Layer I at 44.1 kHz", run(freeL1, 696, 696, 700, 696), false, 696},
		{"a slot longer than that", run(freeL1, 700, 700, 700, 700), false, 0},
		{"two frames ending the range", run(freeL3, 653, 653, 653), true, 653},
		{"two frames ending the range, the second padded", run(freeL3, 653, 653, 654), true, 653},
		{"two frames that bytes may follow", run(freeL3, 653, 653, 653), false, 0},
		{"two frames and bytes that are no header", slices.Concat(run(freeL3, 653, 653, 653), junkOf(9)), true, 0},
		{"a header spelled in the body", spelled, false, 653},
		// Three headers at one distance, the spelled one among them: no fourth follows them, nor the
		// fourth and fifth a damaged one would leave.
		{"a header spelled at a third of the first frame, padded", spell(8, 653, 217, 2), false, 653},
		{"a header spelled at a third of the first frame", spell(8, 654, 218, 0), false, 654},
		{"a header spelled at two thirds of the first frame, padded", spell(8, 653, 435, 2), false, 653},
		{"a header spelled at two thirds of the first frame", spell(8, 654, 436, 0), false, 654},
		{"a header spelled at the middle of the first frame, padded", spell(8, 653, 326, 2), false, 653},
		{"a header spelled at the middle of the first frame", spell(8, 654, 327, 0), false, 654},
		{"a header spelled at the middle of the second frame", spell(8, 653, 653+326, 0), false, 653},
		{"a header spelled at the middle of the second frame, padded", spell(8, 653, 653+326, 2), false, 653},
		{"a header spelled at the middle of the first of three frames ending the range", spell(3, 653, 326, 2), true, 653},
		// Two spelled headers one after the other at one distance are frames to any reader.
		{"two headers spelled in the body at one distance", spelledTwice, false, 200},
		{"a header frame of another length", slices.Concat(run(freeL3, 200, 200), run(freeL3, 60, 60, 60, 60, 60)), false, 0},
		{"a lone frame ending the range", run(freeL3, 653, 653), true, 0},
		{"a third frame of another sample rate and none behind it", other[:3*653], false, 0},
		{"a third frame that states a bitrate and none behind it", stated[:3*653], false, 0},
		// A header that is none of the stream's free-format ones is passed as a damaged one is, where
		// the frame behind it bears the length out.
		{"a third frame of another sample rate, a fourth and a fifth of the stream's", other, false, 653},
		{"a third frame that states a bitrate, a fourth and a fifth of the stream's", stated, false, 653},
		{"a third frame of another sample rate, a fourth of the stream's", other[:4*653], false, 0},
		{"the third header damaged", without(freeL3, 5, 653, -1, 2), false, 653},
		{"the third header damaged, its frame padded", without(freeL3, 5, 653, 2, 2), false, 653},
		{"the third header damaged, the second frame padded", without(freeL3, 5, 653, 1, 2), false, 653},
		{"the second header damaged", without(freeL3, 6, 653, -1, 1), false, 653},
		{"the second header damaged, its frame padded", without(freeL3, 6, 653, 1, 1), false, 653},
		{"the second header damaged, the third frame padded", without(freeL3, 6, 653, 2, 1), false, 653},
		{"the second header damaged, the first frame padded", without(freeL3, 6, 653, 0, 1), false, 653},
		{"the third header damaged, Layer I, its frame padded", without(freeL1, 5, 400, 2, 2), false, 400},
		{"the second header damaged, Layer I, its frame padded", without(freeL1, 6, 400, 1, 1), false, 400},
		// Two of the longest frames run past the longest length tried, and are passed alike.
		{"the third header damaged, frames of 2000 bytes", without(freeL3, 5, 2000, -1, 2), false, 2000},
		{"the second header damaged, frames of 2000 bytes", without(freeL3, 6, 2000, -1, 1), false, 2000},
		{"the second header damaged, frames of 5760 bytes at 8 kHz", without(freeM25, 6, 5760, -1, 1), false, 5760},
		{"the second header damaged, frames a byte longer", without(freeM25, 6, 5761, -1, 1), false, 0},
		{"the third header damaged and no fourth frame", without(freeL3, 3, 653, -1, 2), false, 0},
		{"the third header damaged and no fifth frame", without(freeL3, 4, 653, -1, 2), false, 0},
		{"the third header damaged, the fourth frame ending the range", without(freeL3, 4, 653, -1, 2), true, 653},
		{"the second header damaged and no fourth frame", without(freeL3, 3, 653, -1, 1), false, 0},
		{"the second header damaged and no sixth frame", without(freeL3, 5, 2000, -1, 1), false, 0},
		{"the second header damaged, the fifth frame ending the range", without(freeL3, 5, 2000, -1, 1), true, 2000},
		// Two frames of twice the length would run past the longest tried, so nothing else ends there.
		// Under it, the same headers are two frames' and one the second's body spells.
		{"the second header damaged, the fourth frame ending the range", without(freeL3, 4, 2000, -1, 1), true, 2000},
		{"two frames ending the range, a header spelled at the middle of the second", spell(2, 1306, 1306+653, 0), true, 1306},
		{"padded headers with nothing between them", bytes.Repeat([]byte{0xFF, 0xFB, 0x02, 0x00}, 4), false, 0},
		{"a frame that states its bitrate", frames(frame44(), 3), false, 0},
		{"no frame", junkOf(2000), true, 0},
	} {
		if got := foundLength(c.data, c.ends); got != c.want {
			t.Errorf("%s: length %d, want %d", c.name, got, c.want)
		}
	}
	// Layer II at 8 kHz would run to 11520 bytes: no longer frame than Layer III's longest is tried.
	for header, want := range map[[4]byte]int{freeL3: 2089, freeL1: 696, freeM2: 2089, freeM25: 5760, {0xFF, 0xE5, 0x08, 0x00}: 5760} {
		h, _ := decodeHeader(header[:])
		if got := maxFreeLen(h); got != want || freeSpan(h) != 5*(want+slot(h.layer))+4 {
			t.Errorf("header % x: lengths up to %d over a span of %d, want %d and six headers of them", header, got, freeSpan(h), want)
		}
	}
}

// A free-format frame opens a stream of the length found for it only where it can open one
// ([opensWith]): of Layer III, long enough for its side information, its CRC checking where it
// states one. Layer I frames, as UTF-16 strings led by a byte-order mark spell them, 4-byte Layer III
// frames and a protected frame whose CRC fails open none, wherever a stream is opened: alone, as the
// first frame a parse reads, or behind a frame that hands on no length.
func TestFreeFormatFrameOpensAStreamOnlyAsLAMEWritesOne(t *testing.T) {
	crc, err := os.ReadFile("../../testdata/freeformat-crc.mp3")
	if err != nil {
		t.Fatal(err)
	}
	badCRC := slices.Clone(crc)
	badCRC[5] ^= 1
	for _, c := range []struct {
		name string
		data []byte
		want int
	}{
		{"Layer III", run(freeL3, 653, 653, 654, 653, 653), 653},
		{"protected, its CRC checking", crc, 653},
		{"protected, its CRC failing", badCRC, 0},
		{"Layer I", run(freeL1, 400, 400, 404, 400, 400), 0},
		{"UTF-16 strings led by a byte-order mark", bytes.Repeat(slices.Concat([]byte{0xFF, 0xFE, 0x0A, 0x00}, make([]byte, 56)), 5), 0},
		{"Layer III frames of 4 bytes", lattice(400), 0},
	} {
		h, _ := decodeHeader(c.data)
		if got := freeLength(c.data, false); got != c.want {
			t.Errorf("%s: freeLength %d, want %d", c.name, got, c.want)
		}
		if got, ok := h.sized(c.data, false); !ok || got.freeLen != c.want {
			t.Errorf("%s: sized to %d, want %d", c.name, got.freeLen, c.want)
		}
		if _, info, ok := parseMPEG(c.data, false); !ok || info.freeLen != c.want {
			t.Errorf("%s: the parse reads a length of %d, want %d", c.name, info.freeLen, c.want)
		}
	}
}

// One list of a buffer's free-format headers finds the length a stream was built of at every frame
// of it that five more of the stream follow, whatever one header among them is damaged or one body
// spells, whether its frames ask in file order or not and whether the list serves one stream or
// several. Asked at any header, it gives what a list made for that asking alone gives, and it lists
// the headers of its stream a scan of the bytes finds, no more, in buffers thick with lattices and
// headers at random distances.
func TestFreeHeadsFindTheLengthStreamsAreBuiltOf(t *testing.T) {
	rng := rand.New(rand.NewPCG(3, 4))
	headers := [][4]byte{freeL3, freeL1, freeM25}
	type frame struct {
		at, length int
		h          mpegInfo
	}
	for round := range 32 {
		var b []byte
		var built []frame // the frames five more of their stream follow, one header among them sound or not
		for len(b) < 24<<10 {
			header := headers[rng.IntN(len(headers))]
			h, _ := decodeHeader(header[:])
			switch rng.IntN(8) {
			case 0: // a lattice
				b = append(b, bytes.Repeat(header[:], rng.IntN(300))...)
				continue
			case 1: // headers at random distances
				for range rng.IntN(60) {
					b = append(b, run(header, 4+rng.IntN(90), 4+rng.IntN(90))...)
				}
				continue
			case 2:
				b = append(b, bytes.Repeat([]byte{0xFF}, rng.IntN(200))...)
				continue
			case 3:
				b = append(b, frames(frame44(), rng.IntN(4))...)
				continue
			}
			size, n := 16+rng.IntN(maxFreeLen(h)-15), 1+rng.IntN(12)
			opens := []int{len(b)}
			for range n {
				b = append(b, run(header, size, size+slot(h.layer)*rng.IntN(2))...)
				opens = append(opens, len(b))
			}
			damaged := -1
			switch k := rng.IntN(n); rng.IntN(3) {
			case 0:
				if k > 0 {
					damaged, b[opens[k]] = k, 0
				}
			case 1: // a header of the stream, padded or not, in the body of frame k, at random or by a third or a half of it
				length := opens[k+1] - opens[k]
				at := 4 + rng.IntN(length-7)
				if rng.IntN(2) == 0 {
					parts := [...]int{2, 3, 3}[rng.IntN(3)]
					at = min(max(length*(1+rng.IntN(parts-1))/parts+rng.IntN(3)-1, 4), length-4)
				}
				copy(b[opens[k]+at:], []byte{header[0], header[1], header[2] | byte(rng.IntN(2))<<1, header[3]})
			}
			for k := 0; k+5 < n; k++ {
				if k != damaged {
					g, _ := decodeHeader(b[opens[k]:])
					built = append(built, frame{opens[k], size, g})
				}
			}
			b = append(b, junkOf(rng.IntN(3000))...)
		}
		ends := round%2 == 0
		if round%4 >= 2 {
			rng.Shuffle(len(built), func(i, j int) { built[i], built[j] = built[j], built[i] })
		}
		lists := map[[4]byte]*freeHeads{}
		var one freeHeads
		for _, f := range built {
			key := f.h.header
			key[2] &^= 2
			if lists[key] == nil {
				lists[key] = new(freeHeads)
			}
			for _, l := range []*freeHeads{lists[key], &one} {
				if n, _, _ := l.length(b, f.at, f.h, ends, true); n != f.length {
					t.Fatalf("round %d, the frame at %d of %d bytes, of a stream of %d-byte frames: length %d", round, f.at, len(b), f.length, n)
				}
			}
		}
		// Every header asked, in file order or not, with a list kept and with one made for the asking.
		var at []int
		for i := 0; i+4 <= len(b); i++ {
			if h, ok := decodeHeader(b[i:]); ok && h.frameBitrate == 0 {
				at = append(at, i)
			}
		}
		if round%4 >= 2 {
			rng.Shuffle(len(at), func(i, j int) { at[i], at[j] = at[j], at[i] })
		}
		bridge := round%3 > 0
		for _, i := range at {
			h, _ := decodeHeader(b[i:])
			n, from, sure := one.length(b, i, h, ends, bridge)
			if m, mFrom, mSure := new(freeHeads).length(b, i, h, ends, bridge); n != m || from != mFrom || sure != mSure {
				t.Fatalf("round %d, the header at %d: %d, %d, %v with a list kept, %d, %d, %v with one made for it", round, i, n, from, sure, m, mFrom, mSure)
			}
		}
		for _, l := range slices.Concat(slices.Collect(maps.Values(lists)), []*freeHeads{&one}) {
			var want []int
			for i := 0; i < l.to && i+4 <= len(b); i++ {
				if h, ok := decodeHeader(b[i:]); ok && h.frameBitrate == 0 && sameStreamBits(b[i:], l.key[:]) {
					want = append(want, i)
				}
			}
			if !slices.Equal(l.at, want) {
				t.Fatalf("round %d, the list of headers % x to %d: %d listed, a scan finds %d", round, l.key, l.to, len(l.at), len(want))
			}
		}
	}
}

// irregular is n bytes thick with free-format headers of one stream at 8 kHz, whose frames run to
// 5760 bytes, no three of which bear a length out, with or without a damaged header among them:
// none stands as far behind the next as that one behind the first, nor twice or half as far. They
// lie in runs of 11664 bytes, 113 to a run, each at four times the first number that makes no such
// three with two before it, with two runs' length of fill between runs, more than a length is
// looked for over.
func irregular(n int, fill byte) []byte {
	const run = 11664 / 4
	var at []int
	var taken [run]bool
	for c := range run {
		free := true
		for _, b := range at {
			// The first of three whose second is b and third c, the gaps as 1 to 1, 1 to 2 and 2 to 1.
			for _, a := range []int{2*b - c, b - 2*(c-b)} {
				free = free && (a < 0 || !taken[a])
			}
			if a := b - (c-b)/2; (c-b)%2 == 0 && a >= 0 && taken[a] {
				free = false
			}
		}
		if free {
			at, taken[c] = append(at, c), true
		}
	}
	b := bytes.Repeat([]byte{fill}, n)
	for from := 0; from+4*run <= n; from += 3 * 4 * run {
		for _, c := range at {
			copy(b[from+4*c:], freeM25[:])
		}
	}
	return b
}

// lattice is n bytes of free-format headers at 44.1 kHz, one behind the other.
func lattice(n int) []byte { return bytes.Repeat(freeL3[:], n/4) }

// A buffer dense with free-format headers is listed once however many of its frames ask their
// length, and each header tried costs a constant: a lattice of headers, each a frame of four bytes
// to the next, and headers no three of which agree, where every one tries all those within two of
// the longest frames behind it, the 5760 bytes of 8 kHz, among sync bytes that are none.
//
// Measured over 2 MiB: the lattice in about 36 ms and the headers that do not agree in about 31 ms.
// With the list made anew at each asking, quadratic, 512 KiB of the lattice took 64 s, four times
// what 256 KiB took, and the 2 MiB of headers that do not agree 51 s. The bounds are about 100
// times the times measured.
func TestFreeHeadsListABufferOnce(t *testing.T) {
	for _, c := range []struct {
		name   string
		data   []byte
		frames bool // each header is a frame
		bound  time.Duration
	}{
		{"a lattice of headers", lattice(2 << 20), true, 4 * time.Second},
		{"headers no three of which agree", irregular(2<<20, 0xFF), false, 3 * time.Second},
	} {
		start := time.Now()
		var heads freeHeads
		asked, found := 0, 0
		for i := 0; i+4 <= len(c.data); i++ {
			j := bytes.IndexByte(c.data[i:len(c.data)-3], 0xFF)
			if j < 0 {
				break
			}
			i += j
			h, ok := decodeHeader(c.data[i:])
			if !ok || h.frameBitrate > 0 {
				continue
			}
			asked++
			if n, _, _ := heads.length(c.data, i, h, false, true); n > 0 {
				found++
			}
		}
		took := time.Since(start)
		want := 0
		if c.frames {
			want = asked - 2 // the last two have no third behind them
		}
		if asked < 5000 || found != want {
			t.Errorf("%s: %d of %d headers found a length, want %d", c.name, found, asked, want)
		}
		if took > c.bound {
			t.Errorf("%s: %d headers in %d bytes asked in %v, want under %v", c.name, asked, len(c.data), took, c.bound)
		}
	}
}

// The walk stays linear among such headers: it lists each read once, and reads again only where
// the bytes held end short of what shows a length, so a read past the first holds all but at most
// [freeSpan] bytes it has not read before.
//
// Measured over 2 MiB: the lattice, every header a frame of the stream, in about 103 ms. With the
// list made anew at each asking it took 24.5 s; the bound is about 70 times the time measured and
// 3.5 times under that.
// Reading again at every such header, it read 33.8 GB. The headers that do not agree took about
// 2.7 ms, and 12 ms with the list made anew: among them a read of 64 KiB bounds what an asking
// costs, so their time is pinned over one buffer ([TestFreeHeadsListABufferOnce]) and here only
// what is read.
func TestWalkMPEGFramesStaysLinearAmongFreeFormatHeaders(t *testing.T) {
	for _, c := range []struct {
		name   string
		data   []byte
		length int // the length handed on with the stream's first frame
		frames uint64
		bound  time.Duration // 0 for none
	}{
		// Frames of 4 bytes open no stream ([opensWith]), so their length is handed on, as a frame
		// that opens one hands its own on: the walk's cost lies in the headers. They are mono, so the
		// headers behind each read as side information within the standard's limits, and each frame
		// asks the list ([opensFree]).
		{"a lattice of headers", bytes.Repeat([]byte{0xFF, 0xFB, 0x00, 0xC0}, (2<<20)/4), 4, 2 << 18, 7 * time.Second},
		// A byte more than the headers lie in, so no two of them end the range as frames.
		{"headers no three of which agree", append(irregular(2<<20, 0x00), 0), 0, 0, 0},
	} {
		f, _ := decodeHeader(c.data)
		f.freeLen = c.length
		src := &span{ReaderAtSized: core.BytesSource(c.data)}
		start := time.Now()
		sum, err := walkMPEGFrames(context.Background(), src, f, [][2]int64{{0, int64(len(c.data))}}, testLimits)
		took := time.Since(start)
		if err != nil || sum.frames != c.frames {
			t.Errorf("%s: %d frames (err %v), want %d", c.name, sum.frames, err, c.frames)
		}
		if bound := walkBuffer + int64(len(c.data))*walkBuffer/int64(walkBuffer-freeSpan(f)); src.n > bound {
			t.Errorf("%s: read %d bytes of %d in %d reads, want at most %d", c.name, src.n, len(c.data), src.reads, bound)
		}
		if c.bound > 0 && took > c.bound {
			t.Errorf("%s: %d bytes walked in %v, want under %v", c.name, len(c.data), took, c.bound)
		}
	}
}

// slotOf is the padding slot of the layer header states.
func slotOf(header [4]byte) int {
	h, _ := decodeHeader(header[:])
	return slot(h.layer)
}

// A header read as a frame of a stream is one of its version, layer and sample rate. One that
// states no bitrate takes the length found for it where none is handed on. A shorter one found
// than the stream's frame before it hands on is a shorter stream's that opens there where more
// headers than three bear it out, or where the length handed on leads to no frame and does not end
// the range: three headers alone may be two frames' and one a body spells. A longer one found is a
// stream of longer frames opening there, unless the stream goes on at the length handed on, right
// behind the frame or behind the header the longer one rests on: then the bytes between are no
// frame, and the frame keeps the stream's length. With none found it keeps it too, as a stream's
// last frame has no other. Where the length handed on leads to a frame, the header behind this one
// is sound, so no length is taken from a header two frames on.
func TestSizedTakesTheLengthOfItsStream(t *testing.T) {
	carried, _ := decodeHeader(free500())
	carried.freeLen = 500
	twice := carried
	twice.freeLen = 1000
	other := carried
	other.freeLen = 700
	// A body that spells a header of the stream at its middle, in the first of five frames and in
	// a lone one.
	spelled, lone := frames(free500(), 5), free500()
	copy(spelled[250:], free500()[:4])
	copy(lone[250:], free500()[:4])
	fourth := frames(free500(), 6)
	fourth[1500] = 0 // the fourth header damaged
	none, _ := decodeHeader(free500())
	stated, _ := decodeHeader(frame44())
	for _, c := range []struct {
		name string
		f    mpegInfo
		b    []byte
		ends bool
		ok   bool
		n    int // the frame's length, 0 for none found
	}{
		{"a frame that states its bitrate", carried, frame44(), false, true, 417},
		{"a frame of another sample rate", carried, frame48(), false, false, 0},
		{"no header", carried, junkOf(600), false, false, 0},
		{"the length handed on, a frame behind it", carried, frames(free500(), 2), false, true, 500},
		{"the length handed on, a frame that states its bitrate behind it", carried, slices.Concat(free500(), frame44()), false, true, 500},
		{"the length handed on with its padding slot", carried, slices.Concat(freePadded(), free500()), false, true, 501},
		{"the length handed on, ending the range", carried, free500(), true, true, 500},
		{"the length handed on, nothing behind the frame", carried, slices.Concat(free500(), junkOf(700)), true, true, 500},
		{"the length handed on, a tag as long as the frame behind it", carried, slices.Concat(free500(), tagOf(make([]byte, 490)), frames(free500(), 3)), false, true, 500},
		{"the length handed on, an ID3v1 tag behind it", carried, slices.Concat(free500(), id3v1Tag(), frames(free500(), 3)), false, true, 500},
		{"the length handed on, bytes as long as the frame behind it that are no tag", carried, slices.Concat(free500(), junkOf(500), frames(free500(), 3)), false, true, 500},
		{"the length handed on, bytes two frames long behind it", carried, slices.Concat(free500(), junkOf(1000), frames(free500(), 4)), false, true, 500},
		{"the length handed on, bytes three frames long behind it", carried, slices.Concat(free500(), junkOf(1500), frames(free500(), 4)), false, true, 500},
		{"the length handed on, a frame behind it and a damaged one behind that", carried, slices.Concat(frames(free500(), 2), junkOf(500), frames(free500(), 3)), false, true, 500},
		{"a longer length, frames of it behind a frame of the one handed on", carried, slices.Concat(free500(), frames(frameOf(1000, 0x00), 4)), false, true, 500},
		{"a longer length, the frame the first of its stream", carried, frames(frameOf(1000, 0x00), 4), false, true, 1000},
		{"a longer frame ahead of frames half its length, its own length handed on", twice, slices.Concat(frameOf(1000, 0x00), frames(free500(), 4)), false, true, 1000},
		{"none handed on, a damaged header behind the frame", none, slices.Concat(free500(), junkOf(500), frames(free500(), 4)), false, true, 500},
		{"none handed on, a damaged header behind the next frame", none, slices.Concat(frames(free500(), 2), junkOf(500), frames(free500(), 3)), false, true, 500},
		{"the length handed on, the header behind it unseen", carried, free500()[:300], false, true, 500},
		{"another length where the one handed on leads to no frame", carried, frames(free600(), 3), false, true, 600},
		{"a shorter length found, the one handed on leading to a frame too", twice, frames(free500(), 4), false, true, 500},
		{"a shorter length found, three frames ending the range", twice, frames(free500(), 3), true, true, 500},
		{"a shorter length found, the fourth header damaged", twice, fourth, false, true, 500},
		{"a shorter length two frames ending the range show, the one handed on ending it too", twice, frames(free500(), 2), true, true, 1000},
		{"a shorter length three headers show, the one handed on leading to no frame", other, slices.Concat(frames(free500(), 3), junkOf(600)), false, true, 500},
		{"the length handed on, a header spelled at the middle of the frame", carried, spelled, false, true, 500},
		{"the length handed on, a header spelled at the middle of the frame ending the range", carried, lone, true, true, 500},
		{"a longer length found, the one handed on leading to a frame", carried, slices.Concat(free500(), frame44(), frames(free500(), 3)), false, true, 500},
		{"a length found with none handed on", none, frames(free600(), 3), false, true, 600},
		{"a length found behind a frame that states its bitrate", stated, frames(free600(), 3), false, true, 600},
		{"two frames ending the range, none handed on", none, frames(free600(), 2), true, true, 600},
		{"none handed on and none found", none, slices.Concat(free600(), junkOf(700)), true, true, 0},
	} {
		h, ok := c.f.sized(c.b, c.ends)
		if ok != c.ok || frameLength(h) != c.n {
			t.Errorf("%s: a frame %v of %d bytes, want %v of %d", c.name, ok, frameLength(h), c.ok, c.n)
		}
		// The header alone is a frame of the stream as soon, with the length handed on unasked.
		if g, agrees := c.f.frame(c.b); agrees != c.ok || agrees && g.frameBitrate == 0 && g.freeLen != c.f.freeLen {
			t.Errorf("%s: the header a frame of the stream %v, handed %d; want %v, %d", c.name, agrees, g.freeLen, c.ok, c.f.freeLen)
		}
	}
}

// A stream's first frame tells the length of its free-format frames and the bitrate that gives
// them: its own length where it states no bitrate itself, which a header's frame need not share
// with the frames it fronts, else that of the frames behind it.
func TestReadHeadSizesAFreeFormatStream(t *testing.T) {
	const rate60 = 8 * 60 * 44100 / 1152
	lone := freeXingFrame(200)
	copy(lone[36:], "Info")
	for _, c := range []struct {
		name   string
		data   []byte
		ends   bool
		length int  // the free-format length it hands on
		own    int  // of the first frame
		header bool // the first frame holds a VBR header
		next   int  // the bitrate of the frame behind it
	}{
		{"an Info frame of its frames' length", freeHeaded(5, free500(), 576, 1080), false, 500, 500, true, rate500},
		{"frames with no header", frames(free500(), 5), false, 500, 500, false, rate500},
		{"frames that pad", slices.Concat(free500(), freePadded(), free500(), free500()), false, 500, 500, false, rate500},
		{"a first frame that pads", slices.Concat(freePadded(), free500(), free500()), false, 500, 501, false, rate500},
		{"two frames to the end of the range", frames(free500(), 2), true, 500, 500, false, rate500},
		{"two frames with more to come", frames(free500(), 2), false, 0, 0, false, 0},
		{"an Info frame of another length than its frames", slices.Concat(lone, frames(frameOf(60, 0x00), 5)), false, 0, 0, true, 0},
		// 240 bytes are four of its frames, so a header stands where it ends and a third that far on.
		{"a Xing frame four times as long as its frames", slices.Concat(freeXingFrame(240), frames(frameOf(60, 0x00), 9)), false, 240, 240, true, rate60},
		{"an Info frame that states its bitrate over free-format frames", slices.Concat(lameFrame(0x03, 5, "LAME3.100", 0, 0), frames(frameOf(60, 0x00), 5)),
			false, 60, 417, true, rate60},
		{"the same with one frame behind it and more to come", slices.Concat(lameFrame(0x03, 5, "LAME3.100", 0, 0), frames(frameOf(60, 0x00), 2)),
			false, 0, 417, true, 0},
		{"a frame that states its bitrate", frames(frame44(), 5), false, 0, 417, false, 128000},
	} {
		_, f, ok := parseMPEG(c.data, c.ends)
		if !ok || f.freeLen != c.length || frameLength(f) != c.own || f.vbrHeader != c.header || f.nextBitrate != c.next {
			t.Errorf("%s: frames of %d bytes, the first %d, header %v, next %d bps (found %v); want %d, %d, %v, %d", c.name,
				f.freeLen, frameLength(f), f.vbrHeader, f.nextBitrate, ok, c.length, c.own, c.header, c.next)
		}
	}
}

// The ranges past their first bytes are the rest of the range those end in, and the ranges after it.
func TestRangesFrom(t *testing.T) {
	ranges := [][2]int64{{10, 20}, {30, 30}, {40, 60}}
	for n, want := range map[int64][][2]int64{
		0:  {{10, 20}, {30, 30}, {40, 60}},
		4:  {{14, 20}, {30, 30}, {40, 60}},
		10: {{40, 60}},
		25: {{55, 60}},
		30: nil,
		99: nil,
	} {
		if got := rangesFrom(ranges, n); !slices.Equal(got, want) {
			t.Errorf("past %d bytes: %v, want %v", n, got, want)
		}
	}
	if !slices.Equal(ranges, [][2]int64{{10, 20}, {30, 30}, {40, 60}}) {
		t.Errorf("the ranges given were changed: %v", ranges)
	}
}

// TestFrameSamples: an MPEG audio frame decodes to the samples its version and layer give; bytes
// that open with no valid header give none.
func TestFrameSamples(t *testing.T) {
	for _, c := range []struct {
		name string
		head []byte
		want int
		ok   bool
	}{
		{"MPEG-1 Layer III", []byte{0xFF, 0xFB, 0x90, 0x64}, 1152, true},
		{"MPEG-2 Layer III", []byte{0xFF, 0xF3, 0x90, 0x64}, 576, true},
		{"MPEG-2.5 Layer III", []byte{0xFF, 0xE3, 0x90, 0x64}, 576, true},
		{"MPEG-1 Layer II", []byte{0xFF, 0xFD, 0x90, 0x64}, 1152, true},
		{"MPEG-1 Layer I", []byte{0xFF, 0xFF, 0x90, 0x64}, 384, true},
		{"no sync", []byte{0x00, 0xFB, 0x90, 0x64}, 0, false},
		{"a reserved rate", []byte{0xFF, 0xFB, 0x9C, 0x64}, 0, false},
		{"short", []byte{0xFF, 0xFB, 0x90}, 0, false},
	} {
		if got, ok := FrameSamples(c.head); got != c.want || ok != c.ok {
			t.Errorf("%s: FrameSamples = %d, %v, want %d, %v", c.name, got, ok, c.want, c.ok)
		}
	}
}

package mp3

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"math"
	"math/rand/v2"
	"slices"
	"syscall"
	"testing"

	"github.com/colespringer/waxlabel/internal/core"
	"github.com/colespringer/waxlabel/internal/id3"
	"github.com/colespringer/waxlabel/internal/testfile"
	"github.com/colespringer/waxlabel/waxerr"
)

// lameFrame is a 44.1 kHz frame whose Xing header, its fields chosen by flags, counts count frames
// and is followed by the extension encoder writes, stating delay and padding.
func lameFrame(flags byte, count uint32, encoder string, delay, padding int) []byte {
	f := frame44()
	copy(f[36:], "Info")
	f[43] = flags
	at := 44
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
	binary.BigEndian.PutUint32(h[48:], uint32(len(h)+n*len(frame)))
	return slices.Concat(h, frames(frame, n))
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
		if info.encDelay != wantDelay || info.encPadding != wantPadding {
			t.Errorf("%s: delay %d, padding %d; want %d, %d", c.name, info.encDelay, info.encPadding, wantDelay, wantPadding)
		}
	}
	// A frame the extension does not fit in states nothing.
	short := lameFrame(0x0F, 100, "LAME3.100", 576, 1080)[:160]
	info, _ := decodeHeader(short)
	readVBR(short, &info)
	if info.encDelay != 0 || info.encPadding != 0 || info.vbrFrames != 100 {
		t.Errorf("cut frame: delay %d, padding %d, frames %d; want the frame count alone", info.encDelay, info.encPadding, info.vbrFrames)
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
	_, info, ok := parseMPEG(slices.Concat(short, next, frames(frameOf(104, 0x10), 3)))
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
	_, info, _ := parseMPEG(data)
	if !info.vbrHeader {
		t.Fatal("setup: the header went unread")
	}
	sum, err := walkMPEGFrames(context.Background(), core.BytesSource(data), info, [][2]int64{{0, int64(len(data))}}, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	tr := buildTrack(info, sum, 0, false)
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
	plain.add(info.stated(100*417), 1152)
	untrimmed := buildTrack(info, plain, 0, false)
	info.encDelay, info.encPadding = 576, 1080
	trimmed.add(info.stated(100*417), 1152)
	tr := buildTrack(info, trimmed, 0, false)
	if tr.TotalSamples != 100*1152-576-1080 || tr.Duration != core.SamplesToDuration(tr.TotalSamples, 44100) {
		t.Errorf("TotalSamples %d, duration %v; want %d samples", tr.TotalSamples, tr.Duration, 100*1152-576-1080)
	}
	if tr.Bitrate != untrimmed.Bitrate || tr.Bitrate == 0 {
		t.Errorf("bitrate %d, want the untrimmed stream's %d", tr.Bitrate, untrimmed.Bitrate)
	}
	info.vbrFrames, info.encDelay, info.encPadding = 1, 4095, 4095
	short.add(info.stated(417), 1152)
	if got := buildTrack(info, short, 0, false).TotalSamples; got != 1152 {
		t.Errorf("TotalSamples = %d, want the untrimmed 1152", got)
	}
	if got, want := buildTrack(info, short.plus(trimmed), 0, false).TotalSamples, uint64(1152+100*1152-576-1080); got != want {
		t.Errorf("that stream and a trimmed one: TotalSamples %d, want %d", got, want)
	}
}

// Counted frames give a stream its length, and their bytes its average bitrate, whatever its bytes
// would estimate.
func TestBuildTrackFromWalkedFrames(t *testing.T) {
	info, _ := decodeHeader(frame44())
	run := streams{frames: 20, bytes: 10*417 + 10*626}
	tr := buildTrack(info, run, run.bytes+1<<20, false)
	if tr.TotalSamples != 20*1152 || tr.Duration != core.SamplesToDuration(20*1152, 44100) {
		t.Errorf("TotalSamples %d, duration %v; want 20 frames' worth", tr.TotalSamples, tr.Duration)
	}
	if want := core.AverageBitrate(run.bytes, tr.Duration.Seconds()); tr.Bitrate != want {
		t.Errorf("bitrate = %d, want the frames' average %d", tr.Bitrate, want)
	}
	// Frames a walk found to share a bitrate report it, as an estimate of them does.
	if tr := buildTrack(info, streams{frames: 20, bytes: 20 * 417, rate: 128000}, 0, false); tr.TotalSamples != 20*1152 || tr.Bitrate != 128000 {
		t.Errorf("frames of one bitrate: %d samples at %d bps, want %d at 128000", tr.TotalSamples, tr.Bitrate, 20*1152)
	}
	if tr := buildTrack(info, streams{frames: 1<<60 + 1, bytes: 1 << 62}, 0, false); tr.TotalSamples != 0 || tr.Duration != 0 {
		t.Errorf("more frames than a sample count holds: %d samples, %v; want no length", tr.TotalSamples, tr.Duration)
	}
}

// Sums share a bitrate only where both hold it, or one holds no frame; their tags add up.
func TestStreamsPlus(t *testing.T) {
	walked, other, stated := streams{frames: 3, rate: 128000, tags: 1}, streams{frames: 2, rate: 192000}, streams{frames: 5, tags: 2}
	for _, c := range []struct {
		name string
		a, b streams
		rate int
	}{
		{"one bitrate twice", walked, walked, 128000},
		{"two bitrates", walked, other, 0},
		{"frames a header counted", stated, walked, 0},
		{"nothing, then frames", streams{tags: 2}, walked, 128000},
		{"frames, then nothing", walked, streams{}, 128000},
	} {
		if got := c.a.plus(c.b); got.rate != c.rate || got.frames != c.a.frames+c.b.frames || got.tags != c.a.tags+c.b.tags {
			t.Errorf("%s: %+v, want bitrate %d and the frames and tags of both", c.name, got, c.rate)
		}
	}
}

// With no frame counted the bytes of the whole frames at the frame's constant bitrate give the
// length: the nearest whole number of frames of the length they average, or of their unpadded length
// where no frame is padded.
func TestBuildTrackEstimatesAConstantBitrate(t *testing.T) {
	info, _ := decodeHeader(frame44())
	mpeg2, _ := decodeHeader([]byte{0xFF, 0xF3, 0x40, 0xC0})  // MPEG-2 Layer III, 32 kbps, 22.05 kHz, mono: 104.49 bytes
	layer1, _ := decodeHeader([]byte{0xFF, 0xFF, 0x10, 0x00}) // MPEG-1 Layer I, 32 kbps, 44.1 kHz: 34.83 bytes in 4-byte slots
	for _, c := range []struct {
		name   string
		info   mpegInfo
		whole  int64
		padded bool
		frames uint64
	}{
		{"never padded", info, 1000 * 417, false, 1000},
		{"never padded, counted at the length a padded frame averages", info, 1000 * 417, true, 998},
		{"padded as an encoder pads", info, 1000*417 + 959, true, 1000},
		{"MPEG-2, never padded", mpeg2, 1000 * 104, false, 1000},
		{"MPEG-2, padded", mpeg2, 1000*104 + 490, true, 1000},
		{"Layer I, never padded", layer1, 1000 * 32, false, 1000},
		{"Layer I, padded", layer1, 1000*32 + 707*4, true, 1000},
		{"no whole frame", info, 0, false, 0},
		{"more bytes than a sample count holds", info, math.MaxInt64, true, 0},
	} {
		tr := buildTrack(c.info, streams{}, c.whole, c.padded)
		samples := c.frames * uint64(c.info.samplesPerFrame)
		if tr.Bitrate != c.info.frameBitrate || tr.TotalSamples != samples || tr.Duration != core.SamplesToDuration(samples, c.info.sampleRate) {
			t.Errorf("%s: bitrate %d, %d samples, %v; want %d, %d frames' %d samples", c.name, tr.Bitrate, tr.TotalSamples, tr.Duration,
				c.info.frameBitrate, c.frames, samples)
		}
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

func TestMixedAndPadded(t *testing.T) {
	f, _ := decodeHeader(frame44())
	padded := frameOf(418, 0x92)
	for _, c := range []struct {
		name          string
		window        []byte
		mixed, padded bool
	}{
		{"one bitrate", frames(frame44(), 20), false, false},
		{"a padded frame of the same bitrate", slices.Concat(frame44(), padded, frame44()), false, true},
		{"a second bitrate", slices.Concat(frames(frame44(), 5), frame192(), frame44()), true, false},
		{"a padded frame past a second bitrate", slices.Concat(frame44(), frame192(), padded), true, true},
		{"a second bitrate behind junk", slices.Concat(frames(frame44(), 5), junkOf(9), frame192()), false, false},
		{"a padded frame behind junk", slices.Concat(frames(frame44(), 5), junkOf(9), padded), false, false},
		{"a last frame the window cuts", slices.Concat(frames(frame44(), 5), frame192()[:3]), false, false},
	} {
		if mixed, padded := mixedAndPadded(c.window, f); mixed != c.mixed || padded != c.padded {
			t.Errorf("%s: mixed %v, padded %v; want %v, %v", c.name, mixed, padded, c.mixed, c.padded)
		}
	}
}

// tagOf is an ID3v2.4 tag holding body, and wrongTag one whose header declares off more bytes than
// it holds, or fewer.
func tagOf(body []byte) []byte { return wrongTag(body, 0) }

func wrongTag(body []byte, off int) []byte {
	n := len(body) + off
	return slices.Concat([]byte{'I', 'D', '3', 4, 0, 0, byte(n >> 21 & 0x7F), byte(n >> 14 & 0x7F), byte(n >> 7 & 0x7F), byte(n & 0x7F)}, body)
}

// The walk counts the whole frames of the stream in the ranges it is given, across the 64 KiB it
// reads at a time, and goes on past bytes that are no frame of it at the next frame another confirms.
func TestWalkMPEGFrames(t *testing.T) {
	f, _ := decodeHeader(frame44())
	mixed := slices.Concat(frames(frame44(), 300), frames(frame192(), 300), frames(frame44(), 7))
	lone := slices.Concat(frame44()[:4], junkOf(40)) // a header no frame follows
	walk := func(ctx context.Context, data []byte, limit int64, ranges ...[2]int64) (uint64, error) {
		if ranges == nil {
			ranges = [][2]int64{{0, int64(len(data))}}
		}
		run, err := walkMPEGFrames(ctx, core.BytesSource(data), f, ranges, limit)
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
		{"another stream after the frames", slices.Concat(frames(frame44(), 3), frames(frame48(), 3)), nil, 3},
		{"a cut last frame", slices.Concat(frames(frame44(), 3), frame44()[:200]), nil, 3},
		{"a free-format frame", slices.Concat(frames(frame44(), 2), frameOf(417, 0x00)), nil, 2},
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
	if run, _ := walkMPEGFrames(context.Background(), core.BytesSource(junked), f, [][2]int64{{0, int64(len(junked))}}, 1<<20); run != (streams{frames: 5, bytes: 3*417 + 2*626}) {
		t.Errorf("run past junk = %+v, want 5 frames of %d bytes", run, 3*417+2*626)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := walk(ctx, mixed, 1<<20); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled walk: err = %v, want context.Canceled", err)
	}
	// A range the source ends inside is walked as far as the source goes.
	short := frames(frame44(), 5)
	if run, err := walkMPEGFrames(context.Background(), core.BytesSource(short), f, [][2]int64{{0, int64(len(short)) + 5000}}, 1<<20); err != nil || run.frames != 5 {
		t.Errorf("a range past the end of the source: %+v, err %v; want the 5 frames it holds", run, err)
	}
	// The walk reads into one buffer: a long stream costs no allocation per read.
	long := &span{ReaderAtSized: core.BytesSource(frames(frame44(), 2000))}
	if allocs := testing.AllocsPerRun(5, func() {
		if _, err := walkMPEGFrames(context.Background(), long, f, [][2]int64{{0, 2000 * 417}}, 1<<20); err != nil {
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
	inTag := frames(frame44(), 4) // frames a tag's body holds, which are none of the stream's
	for _, c := range []struct {
		name string
		data []byte
		want streams
	}{
		{"a header's frame is no audio", slices.Concat(head, frames(frame44(), 3)), streams{3, 3 * 417, 1656, 128000, 0}},
		{"a headed stream after a headerless one", slices.Concat(frames(frame44(), 3), head, frames(frame192(), 2)), streams{5, 3*417 + 2*626, 1656, 0, 0}},
		{"two headed streams", slices.Concat(head, frames(frame44(), 3), other, frames(frame44(), 2)), streams{5, 5 * 417, 1656 + 1805, 128000, 0}},
		{"a header past junk", slices.Concat(frames(frame44(), 3), junkOf(50), head, frames(frame44(), 3)), streams{6, 6 * 417, 1656, 128000, 0}},
		// The first read ends 67 bytes into the header's frame, short of the delays.
		{"a header across two reads", slices.Concat(frames(frame44(), 157), head, frames(frame44(), 3)), streams{160, 160 * 417, 1656, 128000, 0}},
		{"a header past a tag", slices.Concat(head, frames(frame44(), 3), id3v1Tag(), id3v2Tag(40), other, frames(frame44(), 2)), streams{5, 5 * 417, 1656 + 1805, 128000, 2}},
		{"a delay and padding that would leave nothing", slices.Concat(lameFrame(0x00, 0, "LAME3.100", 4095, 4095), frame44(), head, frames(frame44(), 3)),
			streams{4, 4 * 417, 1656, 128000, 0}},
		{"a header no frame follows", slices.Concat(frames(frame44(), 3), head), streams{3, 3 * 417, 0, 128000, 0}},
		{"a header the range cuts", slices.Concat(frames(frame44(), 3), head[:200]), streams{3, 3 * 417, 0, 128000, 0}},
		{"a tag's body", slices.Concat(frames(frame44(), 3), tagOf(inTag), frames(frame44(), 2)), streams{5, 5 * 417, 0, 128000, 1}},
		{"tags one after another", slices.Concat(frames(frame44(), 3), tagOf(inTag), id3v1Tag(), tagOf(inTag), frames(frame44(), 2)), streams{5, 5 * 417, 0, 128000, 3}},
		{"a tag that runs to the end", slices.Concat(frames(frame44(), 3), tagOf(inTag)), streams{3, 3 * 417, 0, 128000, 0}},
		{"a tag ahead of one frame that ends the range", slices.Concat(frames(frame44(), 3), tagOf(inTag), frame44()), streams{4, 4 * 417, 0, 128000, 1}},
		{"a tag longer than a read", slices.Concat(frames(frame44(), 3), tagOf(frames(frame44(), 400)), frames(frame44(), 2)), streams{5, 5 * 417, 0, 128000, 1}},
		{"a tag whose size overstates", slices.Concat(frames(frame44(), 3), wrongTag(make([]byte, 90), 1000), head, frames(frame44(), 5)), streams{8, 8 * 417, 1656, 128000, 0}},
		{"a tag whose size overstates past a read", slices.Concat(frames(frame44(), 3), wrongTag(make([]byte, 90), 100000), frames(frame44(), 300)),
			streams{303, 303 * 417, 0, 128000, 0}},
		{"a tag whose size understates", slices.Concat(frames(frame44(), 3), wrongTag(make([]byte, 90), -60), head, frames(frame44(), 5)), streams{8, 8 * 417, 1656, 128000, 0}},
		{"a tag whose size lands on a lone header", slices.Concat(frames(frame44(), 3), tagOf(inTag), frame44()[:4], junkOf(40), frames(frame44(), 2)),
			streams{9, 9 * 417, 0, 128000, 0}},
		{"a tag whose size runs past the range", slices.Concat(frames(frame44(), 3), wrongTag(inTag, 10)), streams{7, 7 * 417, 0, 128000, 0}},
		{"a tag ahead of a header no frame follows", slices.Concat(frames(frame44(), 3), id3v2Tag(40), head), streams{3, 3 * 417, 0, 128000, 1}},
		{"tags that bytes follow, then frames", slices.Concat(frames(frame44(), 3), id3v2Tag(40), id3v1Tag(), junkOf(50), frames(frame44(), 2)),
			streams{5, 5 * 417, 0, 128000, 0}},
		{"frames of one other bitrate behind a header", slices.Concat(head, frames(frame192(), 4)), streams{4, 4 * 626, 1656, 192000, 0}},
		{"a tag behind a tag whose size is wrong", slices.Concat(frames(frame44(), 3), id3v2Tag(40), wrongTag(make([]byte, 90), 1000), frames(frame44(), 5)),
			streams{8, 8 * 417, 0, 128000, 0}},
		{"true tags behind a tag whose size is wrong", slices.Concat(frames(frame44(), 3), wrongTag(make([]byte, 90), 1000), id3v1Tag(), tagOf(inTag), frames(frame44(), 2)),
			streams{5, 5 * 417, 0, 128000, 2}},
		{"a tag behind bytes that are no frame", slices.Concat(frames(frame44(), 3), junkOf(50), tagOf(inTag), frames(frame44(), 2)), streams{5, 5 * 417, 0, 128000, 1}},
		// The first read ends two bytes into the tag, and one byte into the ID3v1 tag.
		{"a tag behind bytes that are no frame, across two reads", slices.Concat(frames(frame44(), 3), junkOf(walkBuffer-3*417-2), tagOf(inTag), frames(frame44(), 2)),
			streams{5, 5 * 417, 0, 128000, 1}},
		{"an ID3v1 tag behind bytes that are no frame, across two reads", slices.Concat(frames(frame44(), 3), junkOf(walkBuffer-3*417-1), id3v1Tag(), tagOf(inTag), frames(frame44(), 2)),
			streams{5, 5 * 417, 0, 128000, 2}},
	} {
		ranges := [][2]int64{{0, int64(len(c.data))}}
		src := &span{ReaderAtSized: core.BytesSource(c.data)}
		got, err := walkMPEGFrames(context.Background(), src, f, ranges, 1<<20)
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
	// A tag where a range opens is stepped over too.
	tagged := slices.Concat(frames(frame44(), 3), tagOf(inTag), frames(frame44(), 2))
	if got, err := walkMPEGFrames(context.Background(), core.BytesSource(tagged), f, [][2]int64{{0, 3 * 417}, {3 * 417, int64(len(tagged))}}, 1<<20); err != nil ||
		got != (streams{5, 5 * 417, 0, 128000, 1}) {
		t.Errorf("a tag opening a range: %+v (err %v), want 5 frames past one tag", got, err)
	}
	// A read that fails where a tag lands is the walk's failure.
	far := slices.Concat(frames(frame44(), 3), tagOf(make([]byte, 100000)), frames(frame44(), 2))
	src := &testfile.Faulty{Src: core.BytesSource(far), Fails: testfile.From(int64(len(far) - 2*417))}
	if _, err := walkMPEGFrames(context.Background(), src, f, [][2]int64{{0, int64(len(far))}}, 1<<20); !errors.Is(err, syscall.EIO) {
		t.Errorf("a failed read behind a tag: err = %v, want the read's own failure", err)
	}
}

// However many tags declare sizes that nothing bears out, and wherever those land, the walk reads
// little more than the bytes it walks: looking where a tag lands is paid for out of the bytes walked.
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
		got, err := walkMPEGFrames(context.Background(), src, f, [][2]int64{{0, int64(len(data))}}, 1<<20)
		if err != nil || got.frames != 4+2*units+4000 {
			t.Errorf("%s: %d frames (err %v), want %d", name, got.frames, err, 4+2*units+4000)
		}
		if bound := int64(len(data))*5/4 + 2*walkBuffer; src.n > bound {
			t.Errorf("%s: read %d bytes of %d in %d reads, want at most %d", name, src.n, len(data), src.reads, bound)
		}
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
		got, err := walkMPEGFrames(context.Background(), src, f, ranges, 1<<20)
		if want := uint64(4*(len(ranges)-1) + 2*5000 + 1000); err != nil || got.frames != want {
			t.Errorf("%s: %d frames (err %v), want %d", name, got.frames, err, want)
		}
		if bound := int64(len(dense))*5/4 + 2*walkBuffer; src.n > bound {
			t.Errorf("%s: read %d bytes to walk %d in %d reads, want at most %d", name, src.n, len(dense), src.reads, bound)
		}
	}
}

// Tags whose sizes hold are stepped over however many there are, though each ends outside the bytes
// held: the look where one lands is paid for out of the bytes walked, in every range so far.
func TestWalkMPEGFramesStepsOverEveryTrueTag(t *testing.T) {
	f, _ := decodeHeader(frame44())
	const units = 60
	// A tag longer than a read, whose body spells frames: searched, it would count as 170 of them.
	unit := slices.Concat(frames(frame44(), 2), tagOf(frames(frame44(), 170)))
	data := slices.Concat(bytes.Repeat(unit, units), frames(frame44(), 2))
	half, end := int64(units/2*len(unit)), int64(len(data))
	want := streams{frames: 2*units + 2, bytes: (2*units + 2) * 417, rate: 128000, tags: units}
	for name, ranges := range map[string][][2]int64{"one range": {{0, end}}, "two ranges": {{0, half}, {half, end}}} {
		if got, err := walkMPEGFrames(context.Background(), core.BytesSource(data), f, ranges, 1<<20); err != nil || got != want {
			t.Errorf("%s: %+v (err %v), want %+v", name, got, err, want)
		}
	}
}

// A stream whose first frame states no bitrate is not estimated: its frames are left to count.
func TestHeaderlessLeavesAFreeFormatStreamToCount(t *testing.T) {
	data := frames(frameOf(417, 0x00), 300)
	h, _ := decodeHeader(data)
	if s, ok, err := headerless(context.Background(), core.BytesSource(data), h, 0, int64(len(data)), 1<<20); err != nil || ok || s != (stream{}) {
		t.Errorf("a free-format first frame: %+v, estimated %v (err %v); want its frames left to count", s, ok, err)
	}
}

// A byte count leads to the next stream only when it can hold the frames stated with it, all but
// one of them. Behind an Info header, which fronts a stream of one bitrate, they are of the bitrate
// of the frame behind the header's, and of the length an estimate counts such a stream by: the one
// they average where the stream's first frames show it to pad, else the unpadded one. Behind a Xing
// or VBRI header they are of the shortest length the stream can hold. A header whose frame, or the
// one behind it, states no bitrate gives no length to hold the count to.
func TestByteCountHoldsItsFrames(t *testing.T) {
	head := func(tag string, frame []byte, count, size uint32) mpegInfo {
		data := slices.Concat(xingFrame(count, size), frame, frame)
		copy(data[36:], tag)
		_, f, _ := parseMPEG(data)
		return f
	}
	padded := frameOf(418, 0x92)
	const hour = 3600 * 44100 / 1152 // frames
	// An Info frame and n frames of the 417.96 bytes that 128 kbps at 44.1 kHz averages.
	averaging := func(n int) uint32 { return uint32(417 + int64(n)*144*128000/44100) }
	free := func(head, frame []byte) mpegInfo {
		copy(head[36:], "Info")
		binary.BigEndian.PutUint32(head[44:], 300)
		binary.BigEndian.PutUint32(head[48:], uint32(len(head)+300*len(frame)))
		_, f, _ := parseMPEG(slices.Concat(head, frame, frame))
		return f
	}
	// Its first padded frame lies past the bytes a hop reads where a stream opens.
	late := slices.Concat(xingFrame(hour, averaging(hour-20)), frames(frame44(), 7), padded)
	copy(late[36:], "Info")
	_, lateInfo, _ := parseMPEG(late)
	for _, c := range []struct {
		name string
		f    mpegInfo
		ok   bool
	}{
		{"an Info header over an hour of frames that pad", head("Info", padded, hour, averaging(hour)), true},
		{"the same, a frame short", head("Info", padded, hour, averaging(hour-1)), true},
		{"the same, two frames short", head("Info", padded, hour, averaging(hour-2)), false},
		{"the same, 20 frames short", head("Info", padded, hour, averaging(hour-20)), false},
		{"an hour of frames that never pad, 20 frames short of what padded ones would hold", head("Info", frame44(), hour, averaging(hour-20)), true},
		{"the same of frames that pad only past where a stream's head is read", lateInfo, true},
		{"a Xing header over frames that pad, a byte short of the shortest", head("Xing", padded, 300, 299*104-1), false},
		{"the same, holding the shortest", head("Xing", padded, 300, 299*104), true},
		{"a free-format Info frame over frames shorter than any bitrate gives", free(freeXingFrame(200), frameOf(60, 0x00)), true},
		{"an Info frame over free-format frames shorter than any bitrate gives", free(xingFrame(0, 0), frameOf(60, 0x00)), true},
		{"an Info header over its stream", head("Info", frame44(), 300, 301*417), true},
		{"an Info header a frame short", head("Info", frame44(), 300, 299*417), true},
		{"an Info header a byte shorter", head("Info", frame44(), 300, 299*417-1), false},
		{"an Info header 20 frames short", head("Info", frame44(), 300, 281*417), false},
		{"an Info frame of a lower bitrate than its frames", head("Info", frame192(), 300, 417+300*626), true},
		{"the same, short at its frames' length", head("Info", frame192(), 300, 299*626-1), false},
		{"a Xing header 20 frames short of frames at its own bitrate", head("Xing", frame44(), 300, 281*417), true},
		{"a Xing header too short for the lowest bitrate", head("Xing", frame44(), 300, 299*104-1), false},
		{"a VBRI header 20 frames short", func() mpegInfo {
			data := slices.Concat(frame44(), frame44(), frame44())
			copy(data[36:], "VBRI")
			binary.BigEndian.PutUint32(data[46:], 281*417)
			binary.BigEndian.PutUint32(data[50:], 300)
			_, f, _ := parseMPEG(data)
			return f
		}(), true},
	} {
		if !c.f.vbrHeader || c.f.vbrFrames == 0 {
			t.Fatalf("setup, %s: header %v counting %d frames", c.name, c.f.vbrHeader, c.f.vbrFrames)
		}
		if got := c.f.countHolds(); got != c.ok {
			t.Errorf("%s: holds %v, want %v", c.name, got, c.ok)
		}
	}
}

// walkInMemory is the walk's rule over bytes held whole, without its buffer, its skip to the next
// byte that may open a frame or a tag or its bound on what looking where tags land may read.
func walkInMemory(data []byte, f mpegInfo, ranges [][2]int64) (sum streams) {
	var cur stream
	frameAt := func(pos, end int64) (mpegInfo, int64) {
		if pos+4 > end {
			return mpegInfo{}, 0
		}
		h, ok := decodeHeader(data[pos:])
		if !ok || !sameStream(f, h) {
			return mpegInfo{}, 0
		}
		n := int64(frameLength(h))
		readVBR(data[pos:min(pos+n, end)], &h)
		return h, n
	}
	// pastTag is where the tag at pos ends when its size is borne out, else pos.
	pastTag := func(pos, end int64) int64 {
		size, ok := id3.JoinedTagSize(data[pos:end])
		to := pos + size
		if !ok || to > end {
			return pos
		}
		if to == end {
			return to
		}
		if _, ok := id3.JoinedTagSize(data[to:end]); ok {
			return to
		}
		if _, n := frameAt(to, end); n == 0 {
			return pos
		} else if _, next := frameAt(to+n, end); to+n != end && next == 0 {
			return pos
		}
		return to
	}
	confirmed, passed := true, 0
	var rates []int
	for _, r := range ranges {
		for pos := r[0]; pos+4 <= r[1]; {
			h, n := frameAt(pos, r[1])
			if _, next := frameAt(pos+n, r[1]); n > 0 && !confirmed && pos+n != r[1] && next == 0 {
				n = 0
			}
			if to := pastTag(pos, r[1]); n == 0 && to > pos {
				pos, confirmed, passed = to, true, passed+1
				continue
			}
			switch {
			case n == 0:
				pos, confirmed, passed = pos+1, false, 0
			case pos+n > r[1]:
				pos = r[1]
			case h.vbrHeader:
				sum.add(cur, f.samplesPerFrame)
				cur = stream{delay: h.encDelay, padding: h.encPadding}
				sum.tags, passed = sum.tags+passed, 0
				pos, confirmed = pos+n, true
			default:
				rates = append(rates, h.frameBitrate)
				cur.frames, cur.bytes = cur.frames+1, cur.bytes+n
				sum.tags, passed = sum.tags+passed, 0
				pos, confirmed = pos+n, true
			}
		}
		confirmed = false
	}
	sum.add(cur, f.samplesPerFrame)
	if len(slices.Compact(slices.Sorted(slices.Values(rates)))) == 1 {
		sum.rate = rates[0]
	}
	return sum
}

// Streams of frames, headed and not, tags of true and false sizes, junk dense with sync bytes and
// headers nothing follows, longer than the walk's buffer and cut into ranges anywhere, count the same
// read 64 KiB at a time as held whole.
func TestWalkMPEGFramesMatchesAnInMemoryWalk(t *testing.T) {
	f, _ := decodeHeader(frame44())
	rng := rand.New(rand.NewPCG(1, 2))
	for range 60 {
		data := frames(frame44(), 1+rng.IntN(3))
		for len(data) < 150<<10 {
			switch rng.IntN(10) {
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
				data = append(data, tagOf(frames(frame192(), rng.IntN(150)))...)
			case 7:
				data = append(data, wrongTag(frames(frame44(), 1+rng.IntN(9)), rng.IntN(3000)-1500)...)
			case 8:
				data = append(data, id3v1Tag()...)
			default:
				data = append(data, frame48()[:rng.IntN(384)]...)
			}
		}
		cut := int64(rng.IntN(len(data)))
		for _, ranges := range [][][2]int64{{{0, int64(len(data))}}, {{0, cut}, {cut + int64(rng.IntN(50)), int64(len(data))}}} {
			ranges[len(ranges)-1][0] = min(ranges[len(ranges)-1][0], int64(len(data)))
			got, err := walkMPEGFrames(context.Background(), core.BytesSource(data), f, ranges, 1<<20)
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
	sa, sb, sc := streams{frames: 300, bytes: 300 * 417, trim: 1656}, streams{frames: 200, bytes: 200 * 626, trim: 1805}, streams{frames: 250, bytes: 250 * 417, trim: 576}
	noCount := slices.Concat(lameFrame(0x02, 0, "LAME3.100", 576, 1080), frames(frame44(), 5))
	binary.BigEndian.PutUint32(noCount[44:], uint32(len(noCount))) // the byte count, with no frame count ahead of it
	noBytes := slices.Concat(lameFrame(0x01, 5, "LAME3.100", 576, 1080), frames(frame44(), 5))
	short := headed(40, frame44(), 576, 1080)
	binary.BigEndian.PutUint32(short[48:], uint32(len(short)-1))
	tiny := headed(2, frame44(), 0, 0)
	small := headed(300, frame44(), 576, 1080)
	binary.BigEndian.PutUint32(small[48:], 281*417) // ends 20 frames short of the stream, on a frame
	for _, c := range []struct {
		name string
		data []byte
		end  int // where the audio ends, 0 for the end of data
		want streams
		tags int   // the ID3 tags between the streams measured, and ahead of the one left
		from int64 // where the stream left opens
		bare bool  // it has no header
	}{
		{"two streams", slices.Concat(a, b), 0, sa.plus(sb), 0, -1, false},
		{"three streams", slices.Concat(a, b, c), 0, sa.plus(sb).plus(sc), 0, -1, false},
		{"tags between", slices.Concat(a, id3v1Tag(), id3v2Tag(40), b, id3v2Tag(10), c), 0, sa.plus(sb).plus(sc), 3, -1, false},
		{"tags that run to the end", slices.Concat(a, b, id3v2Tag(40)), 0, sa.plus(sb), 0, -1, false},
		{"junk past the end of the audio", slices.Concat(a, b, junkOf(500)), len(a) + len(b), sa.plus(sb), 0, -1, false},
		{"junk after the last stream", slices.Concat(a, b, junkOf(500)), 0, sa, 0, int64(len(a)), false},
		{"a headerless stream after", slices.Concat(a, frames(frame44(), 50)), 0, sa, 0, int64(len(a)), true},
		{"a headerless stream after, behind tags", slices.Concat(a, id3v1Tag(), id3v2Tag(40), frames(frame44(), 50)), 0, sa, 2, int64(len(a) + 128 + 50), true},
		{"a headerless stream between", slices.Concat(a, frames(frame44(), 50), b), 0, sa, 0, int64(len(a)), true},
		{"a header without a frame count", slices.Concat(a, b, noCount, c), 0, sa.plus(sb), 0, int64(len(a) + len(b)), false},
		{"a header without a byte count", slices.Concat(a, noBytes), 0, sa, 0, int64(len(a)), false},
		{"a byte count past the end", slices.Concat(a, b[:len(b)-100]), 0, sa, 0, int64(len(a)), false},
		{"a byte count that ends inside a frame", slices.Concat(a, short, c), 0, sa, 0, int64(len(a)), false},
		{"a tag whose size overstates", slices.Concat(a, wrongTag(make([]byte, 90), 1000), b), 0, streams{}, 0, 0, false},
		{"a tag whose size overstates, between later streams", slices.Concat(a, id3v2Tag(10), b, wrongTag(make([]byte, 90), 1000), c), 0, sa, 1, int64(len(a) + 20), false},
		{"a tag no stream follows", slices.Concat(a, id3v2Tag(40), junkOf(500)), 0, streams{}, 0, 0, false},
		{"more streams than are hopped", bytes.Repeat(tiny, maxHops+5), 0, streams{frames: 2 * maxHops, bytes: 2 * maxHops * 417}, 0, int64(maxHops * len(tiny)), false},
		{"a byte count too small for its frames", slices.Concat(small, b), 0, streams{}, 0, 0, false},
		{"a byte count too small for its frames, in a later stream", slices.Concat(a, small, b), 0, sa, 0, int64(len(a)), false},
		{"a tag that declares more than the audio holds", slices.Concat(a, wrongTag(make([]byte, 90), 10<<20), b), 0, streams{}, 0, 0, false},
	} {
		_, f, ok := parseMPEG(c.data[:min(len(c.data), scanWindow)])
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
		got, rest, from, err := hopStreams(context.Background(), src, f, 0, end, 1<<20)
		if err != nil || got != want || from != c.from {
			t.Errorf("%s: %+v, frames left from %d (err %v); want %+v, from %d", c.name, got, from, err, want, c.from)
		}
		if from >= 0 && (!bytes.Equal(rest.header[:], c.data[from:from+4]) || rest.vbrHeader == c.bare) {
			t.Errorf("%s: the stream left opens with %x, headed %v; want its frame %x, headed %v", c.name, rest.header, rest.vbrHeader,
				c.data[from:from+4], !c.bare)
		}
		if bound := int64(3 * (core.MaxLeadingTags*128 + maxFrameLen + 4)); len(c.data) < 1<<20 && src.n > bound || src.hi > end {
			t.Errorf("%s: read %d bytes up to offset %d; want at most %d, none past %d", c.name, src.n, src.hi, bound, end)
		}
	}
	joined := slices.Concat(a, id3v2Tag(40), b)
	_, f, _ := parseMPEG(joined)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	src := &span{ReaderAtSized: core.BytesSource(joined)}
	if _, _, _, err := hopStreams(ctx, src, f, 0, int64(len(joined)), 1<<20); !errors.Is(err, context.Canceled) || src.n != 0 {
		t.Errorf("cancelled: err %v after %d bytes read; want the context's error before any read", err, src.n)
	}
	for name, fails := range map[string]func(off, n int64) bool{
		"the tag headers after a byte count": testfile.Covering(int64(len(a) + 5)),
		"the frame a byte count leads to":    testfile.Covering(int64(len(a) + 50 + 1000)),
	} {
		faulty := &testfile.Faulty{Src: core.BytesSource(joined), Fails: fails}
		if _, _, _, err := hopStreams(context.Background(), faulty, f, 0, int64(len(joined)), 1<<20); !errors.Is(err, syscall.EIO) {
			t.Errorf("%s failing: err = %v, want the read's own failure", name, err)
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

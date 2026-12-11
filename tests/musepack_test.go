package waxlabel_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	wl "github.com/colespringer/waxlabel"
	"github.com/colespringer/waxlabel/internal/testfile"
	"github.com/colespringer/waxlabel/tag"
	"github.com/colespringer/waxlabel/waxerr"
)

// Musepack synthesis. ffmpeg has no Musepack encoder, so both stream versions are
// built here; ffprobe's mpc7 and mpc8 decoders still read them back, which makes
// the differential test possible.

// mpcSV8 builds an SV8 file: the MPCK magic, an SH stream header, an audio packet of 509 silent
// frames ([testfile.MPCAudio]), and a stream-end packet.
func mpcSV8(samples, silence uint64, rateIndex, channels int) []byte {
	sh := []byte{0, 0, 0, 0, 8} // CRC, then stream version
	sh = append(sh, testfile.MPCVarlen(samples)...)
	sh = append(sh, testfile.MPCVarlen(silence)...)
	sh = append(sh, byte(rateIndex<<5)|20)         // rate index + max used bands
	sh = append(sh, byte((channels-1)<<4)|7, 0x00) // channels, mid/side, 2^14 frames a packet
	out := append([]byte("MPCK"), testfile.MPCPacket("SH", sh)...)
	out = append(out, testfile.MPCAudio(64)...)
	return append(out, testfile.MPCPacket("SE", nil)...)
}

// mpcSV7 builds an SV7 file: the fixed 24-byte header, then 512 bytes holding the frames it counts,
// as [mpcSV7Silent] packs them, up to 145.
func mpcSV7(frames uint32, rateIndex int) []byte {
	b := make([]byte, 24)
	copy(b[0:3], "MP+")
	b[3] = 0x07
	binary.LittleEndian.PutUint32(b[4:8], frames)
	b[10] = byte(rateIndex)
	stream := sv7Frames(b, int(frames), func(int) int { return 8 }, func(int, int) uint32 { return 0 })
	return append(stream, make([]byte, 24+512-len(stream))...)
}

// gapless marks the SV7 stream b opens with true-gapless, its last frame holding last samples: the
// top bit of the header's fifth 32-bit word and the 11 bits behind it.
func gapless(b []byte, last int) []byte {
	b = slices.Clone(b)
	binary.LittleEndian.PutUint32(b[20:24], 1<<31|uint32(last)<<20)
	return b
}

// sv7Frames packs SV7 frames, each its length in bits, 20 bits wide, then body bits from bit(i, k),
// into 32-bit little-endian words from their high bit, behind header, its first 24 bytes, and the
// encoder's version, which opens the word behind them, as SV7 streams are. The last frame is followed,
// as an encoder writes it, by its sample count, 11 bits, then, where the header marks the stream
// true-gapless and that count (0 for a whole frame) and the 481 samples of the decoder's delay pass a
// frame, the frame that drains the delay, one more of length(frames), then zero bits to the end of the
// word.
func sv7Frames(header []byte, frames int, length func(i int) int, bit func(i, k int) uint32) []byte {
	out := slices.Clone(header[:24])
	var word uint32
	used := 0
	put := func(v uint32, n int) {
		for i := n - 1; i >= 0; i-- {
			word = word<<1 | v>>i&1
			if used++; used == 32 {
				out, word, used = binary.LittleEndian.AppendUint32(out, word), 0, 0
			}
		}
	}
	put(0x71, 8)
	for i := range frames {
		n := length(i)
		put(uint32(n), 20)
		for k := range n {
			put(bit(i, k), 1)
		}
	}
	gapless := binary.LittleEndian.Uint32(header[20:24])>>31 == 1
	last := binary.LittleEndian.Uint32(header[20:24]) >> 20 & 0x7FF
	put(last, 11)
	if gapless && (last == 0 || last+481 > 1152) {
		n := length(frames)
		put(uint32(n), 20)
		for k := range n {
			put(bit(frames, k), 1)
		}
	}
	if used > 0 {
		out = binary.LittleEndian.AppendUint32(out, word<<(32-used))
	}
	return out
}

// mpcSV7Stream builds an SV7 file of frames frames behind a header counting them ([sv7Frames]), frame
// lengths and bits differing with seed.
func mpcSV7Stream(frames, seed int) []byte { return sv7Stream(mpcSV7(uint32(frames), 0), frames, seed) }

// sv7Stream is [mpcSV7Stream] behind header.
func sv7Stream(header []byte, frames, seed int) []byte {
	return sv7Frames(header, frames, func(i int) int { return 2000 + (i*37+seed*101)%1500 },
		func(i, k int) uint32 { return uint32((k*k + i*7 + seed) >> 2 & 1) })
}

// mpcSV7Silent builds an SV7 file of frames frames that ffmpeg decodes to silence, each 8 bits coding
// no samples behind its length, its header counting count.
func mpcSV7Silent(frames int, count uint32) []byte {
	return sv7Frames(mpcSV7(count, 0), frames, func(int) int { return 8 }, func(int, int) uint32 { return 0 })
}

// An SV7 stream whose header counts 0 frames states no length, as ffmpeg's demuxer has it ("Container
// reports no frames"), reading every frame to the stream's end: it reads as long as the frames walked
// would be counted, no audio missing, and its digest can be taken. An edit and a strip go ahead and
// keep every byte of the stream, their output reading back with the same digest, plain and behind a
// stray leading tag. The same stream counting its 40 frames reads as long, by its count: the frames
// less the reference decoder's synthesis delay, or less what its last frame lacks where the header
// marks it true-gapless.
func TestMusepackSV7CountingNoFramesReadsItsFrames(t *testing.T) {
	countless := func(b []byte) []byte {
		b = slices.Clone(b)
		copy(b[4:8], make([]byte, 4))
		return b
	}
	plain, gapped, drained := mpcSV7Stream(40, 1), sv7Stream(gapless(mpcSV7(40, 0), 100), 40, 1), sv7Stream(gapless(mpcSV7(40, 0), 700), 40, 1)
	whole := sv7Stream(gapless(mpcSV7(40, 0), 0), 40, 1)
	for _, c := range []struct {
		name         string
		lead, stream []byte
		samples      uint64
	}{
		{"plain", nil, countless(plain), 40*1152 - 481},
		{"behind a stray tag", testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "Tag Title")), countless(plain), 40*1152 - 481},
		{"counting its frames", nil, plain, 40*1152 - 481},
		{"true-gapless", nil, countless(gapped), 39*1152 + 100},
		{"true-gapless, counting its frames", nil, gapped, 39*1152 + 100},
		// The frame behind the last frame's count, which drains the decoder's delay, is none of them.
		{"true-gapless, a frame draining the delay", nil, countless(drained), 39*1152 + 700},
		{"true-gapless, a frame draining the delay, counting its frames", nil, drained, 39*1152 + 700},
		// A count of 0 is a whole last frame; the high bits of the draining frame's length behind it
		// are no frame.
		{"true-gapless, a whole last frame, a frame draining the delay", nil, countless(whole), 40 * 1152},
		{"true-gapless, a whole last frame, a frame draining the delay, behind a stray tag",
			testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "Tag Title")), countless(whole), 40 * 1152},
		{"true-gapless, a whole last frame, a frame draining the delay, counting its frames", nil, whole, 40 * 1152},
	} {
		t.Run(c.name, func(t *testing.T) {
			src := slices.Concat(c.lead, c.stream)
			doc := mustParseBytes(t, src)
			if tr := doc.Properties().First(); tr.TotalSamples != c.samples || hasWarning(doc, wl.WarnNoAudioFrames) {
				t.Fatalf("%d samples, warnings %v; want %d samples and no missing audio", tr.TotalSamples, warningCodes(doc), c.samples)
			}
			digest := essenceOf(t, src)
			edit, err := doc.Edit().Set(tag.Album, "Edited").Prepare(wl.WithVerifyEssence())
			if err != nil {
				t.Fatal(err)
			}
			out := applyToBytes(t, src, edit)
			if !bytes.Contains(out, c.stream) || !essenceOf(t, out).Equal(digest) || mustParseBytes(t, out).Fields().Album != "Edited" {
				t.Errorf("the edit wrote %d bytes; want the stream's every byte, its digest and the album", len(out))
			}
			strip, err := doc.Edit().Prepare(wl.WithLegacyPolicy(wl.LegacyStrip), wl.WithVerifyEssence())
			if err != nil {
				t.Fatal(err)
			}
			if out := applyToBytes(t, src, strip); !bytes.Equal(out, c.stream) || !essenceOf(t, out).Equal(digest) {
				t.Errorf("the strip wrote %d bytes; want the stream's %d, its digest", len(out), len(c.stream))
			}
		})
	}
}

// sv7MPC is mppenc 1.16's encode of a second of a 440 Hz stereo sine at 44.1 kHz: 39 frames, the last
// of 324 samples (true-gapless), 6724 bytes.
//
//	ffmpeg -f lavfi -i sine=f=440:r=44100:d=1 -ac 2 s1.wav && mppenc --silent s1.wav sv7.mpc
const sv7MPC = "../testdata/sv7.mpc"

// An SV7 stream cut short reads the frames it holds whole less the reference decoder's 481-sample
// synthesis delay, the trim of a stream not true-gapless, and warns once; the whole stream reads its
// count less what its last frame lacks, with no warning. Each count is libmpcdec's, mpcdec r475 on
// the cut copy (`head -c N sv7.mpc > cut.mpc && mpcdec cut.mpc cut.wav`, the WAV's data samples).
func TestMusepackSV7CutReadsItsWholeFrames(t *testing.T) {
	data := readFixture(t, sv7MPC)
	for _, c := range []struct {
		at      int
		tagged  bool
		samples uint64
		frames  int // the frames the warning names, -1 for none
	}{
		{200, false, 0, 0},
		{1000, false, 671, 1},
		{5000, false, 32927, 29},
		{6000, false, 40991, 36},
		{6000, true, 40991, 36},
		{6723, false, 43295, 38},
		{len(data), false, 44100, -1},
		{len(data), true, 44100, -1},
	} {
		t.Run(fmt.Sprintf("%d bytes, tagged %v", c.at, c.tagged), func(t *testing.T) {
			src := data[:c.at]
			if c.tagged {
				src = append(slices.Clone(src), apeTagText(map[string]string{"Title": "T"})...)
			}
			doc := mustParseBytes(t, src)
			if got := doc.Properties().First().TotalSamples; got != c.samples {
				t.Errorf("TotalSamples %d, want the %d mpcdec decodes", got, c.samples)
			}
			w, _ := docWarning(doc, wl.WarnTruncatedAudio)
			want := fmt.Sprintf("the Musepack SV7 header counts 39 frames, but the stream holds %d", c.frames)
			if n := countWarnings(doc, wl.WarnTruncatedAudio); c.frames < 0 && n > 0 || c.frames >= 0 && (n != 1 || !strings.HasPrefix(w.Message, want)) {
				t.Errorf("warnings %v, want truncated-audio beginning %q, or none for -1 (%d)", doc.Warnings(), want, c.frames)
			}
			if hasWarning(doc, wl.WarnNoAudioFrames) {
				t.Errorf("warnings %v, want the stream read as audio", doc.Warnings())
			}
		})
	}
}

// An SV7 stream mppenc 1.16 wrote to a pipe, from an input of unknown length, counts a placeholder,
// 10000 hours of frames for a WAV declaring no length or 24 for raw input, with a whole last frame,
// the true count behind its last frame: it reads its frames less the synthesis delay alone, as
// libmpcdec plays it, and is no cut. mpcdec r475 decodes 35231 samples, 31 frames less 481, of
//
//	ffmpeg -f lavfi -i sine=f=440:r=44100:d=0.8 -ac 2 -c:a pcm_s16le -f wav pipe:1 > u.wav
//	mppenc --silent u.wav - | cat > p.mpc
func TestMusepackSV7PlaceholderCountReadsItsFrames(t *testing.T) {
	for _, c := range []struct {
		name      string
		rateIndex int
		count     uint32
	}{
		{"44.1 kHz, a WAV", 0, 1378125000},
		{"48 kHz, a WAV", 1, 1500000000},
		{"32 kHz, a WAV", 3, 1000000000},
		{"44.1 kHz, raw input", 0, 3307500},
	} {
		t.Run(c.name, func(t *testing.T) {
			b := sv7Stream(gapless(mpcSV7(40, c.rateIndex), 486), 40, 1)
			binary.LittleEndian.PutUint32(b[4:8], c.count)
			binary.LittleEndian.PutUint32(b[20:24], 0xC8080000)
			doc := mustParseBytes(t, b)
			if got := doc.Properties().First().TotalSamples; got != 40*1152-481 || len(doc.Warnings()) > 0 {
				t.Errorf("TotalSamples %d, warnings %v; want %d and none", got, doc.Warnings(), 40*1152-481)
			}
		})
	}
}

// A counted SV7 stream ending in a long silent tail, each frame 14 bits behind its length, reads every
// frame it counts: such a frame read as a last frame's count of 0 and a frame draining the delay may
// end where the stream does, hundreds of frames short of its end, but a counted stream ends at its
// count.
func TestMusepackSV7SilentTailReadsItsCount(t *testing.T) {
	for frames := 900; frames < 904; frames++ {
		header := mpcSV7(0, 0)
		binary.LittleEndian.PutUint32(header[4:8], uint32(frames))
		b := sv7Frames(header, frames, func(int) int { return 14 }, func(int, int) uint32 { return 0 })
		if got := mustParseBytes(t, b).Properties().First().TotalSamples; got != uint64(frames)*1152-481 {
			t.Errorf("%d frames: TotalSamples %d, want %d", frames, got, frames*1152-481)
		}
	}
}

// The SV8 encodes are mpcenc r475's (1.30.1) of tones ffmpeg makes:
//
//	ffmpeg -f lavfi -i "aevalsrc='0.4*sin(2*PI*(220+440*t)*t)*(0.6+0.4*sin(2*PI*2*t))+0.03*(random(0)-0.5)|0.3*sin(2*PI*330*t)*(1+0.5*sin(2*PI*3*t))+0.2*sin(2*PI*1760*t)*gt(t,1)+0.03*(random(1)-0.5)':s=44100:d=2" st.wav
//	mpcenc --quality 3 --pns 1 st.wav sv8-stereo.mpc
//	ffmpeg -f lavfi -i "aevalsrc='0.4*sin(2*PI*(220+440*t)*t)*(0.6+0.4*sin(2*PI*2*t))+0.1*sin(2*PI*2500*t)*lt(t,1)':s=48000:d=2" mo.wav
//	mpcenc --quality 6 --num_frames 2 mo.wav sv8-mono.mpc
//	ffmpeg -f lavfi -i "aevalsrc='0.4*sin(2*PI*440*t)|0.4*sin(2*PI*550*t)':s=44100:d=1" -f wav - | mpcenc --quality 2 - - | cat > sv8-pipe.mpc
//	ffmpeg -f lavfi -i "aevalsrc='0.4*sin(2*PI*440*t)*lt(t,1)|0.4*sin(2*PI*550*t)*lt(t,1)':s=44100:d=2" -f wav - | mpcenc --quality 3 - - | cat > sv8-silent-tail.mpc
//
// sv8-stereo.mpc holds 77 frames in audio packets of 64, sv8-mono.mpc 84 in packets of 16,
// sv8-pipe.mpc 39 in one packet, and sv8-silent-tail.mpc 77 in packets of 64, a second of tone then
// a second of digital silence, each silent frame one bit: the first packet ends in 25 of them, the
// second, 2 bytes, holds 13.
const (
	sv8Stereo     = "../testdata/sv8-stereo.mpc"
	sv8Mono       = "../testdata/sv8-mono.mpc"
	sv8Pipe       = "../testdata/sv8-pipe.mpc"
	sv8SilentTail = "../testdata/sv8-silent-tail.mpc"
)

// An SV8 stream cut short reads the frames the reference decoder plays of it: 2^block_pwr for each
// audio packet ahead of the last one present, then that one's from its key frame up to the first
// that ends past the byte behind the end of the file, less the 481-sample synthesis delay, up to the
// header's count; and warns once. Each count is libmpcdec's, mpcdec r475 on the cut copy
// (`head -c N sv8-stereo.mpc > cut.mpc && mpcdec cut.mpc cut.wav`, the WAV's data samples).
func TestMusepackSV8CutReadsTheFramesItHolds(t *testing.T) {
	for _, c := range []struct {
		path    string
		at      int
		samples uint64
	}{
		{sv8Stereo, 47, 0},        // inside the first audio packet's header
		{sv8Stereo, 49, 671},      // that header whole and no payload: a key frame of no bands, four zero bits
		{sv8Stereo, 1200, 0},      // inside the first frame
		{sv8Stereo, 8000, 36383},  // inside the first packet, 32 frames
		{sv8Stereo, 15828, 72095}, // two bytes short of its end
		{sv8Stereo, 15829, 73247}, // one byte short: its last frame ends inside the byte past the end
		{sv8Stereo, 15830, 73247}, // at its end
		{sv8Stereo, 15832, 73247}, // inside the second packet's header
		{sv8Stereo, 17000, 77855}, // inside the second packet, 68 frames
		{sv8Stereo, 19001, 88200}, // one byte short of its end: every frame
		{sv8Stereo, 19008, 88200}, // behind the seek table, short of the stream-end packet
		{sv8Mono, 3000, 9887},     // inside the first packet of 16 frames
		{sv8Mono, 13000, 66335},   // inside the fifth
		{sv8Mono, 17000, 95135},   // inside the last
		// At the end of the first packet, its silent frames all played; a byte short of the second's
		// end, 5 silent frames in the byte held; at its end, ahead of the stray byte mpcenc writes.
		{sv8SilentTail, 9207, 73247},
		{sv8SilentTail, 9211, 79007},
		{sv8SilentTail, 9212, 88223},
	} {
		t.Run(fmt.Sprintf("%s at %d", c.path, c.at), func(t *testing.T) {
			data := readFixture(t, c.path)
			// What each header counts, sv8-silent-tail.mpc's mpcenc's placeholder.
			counted := map[string]uint64{sv8Stereo: 88200, sv8Mono: 96000, sv8SilentTail: 2757067776}[c.path]
			doc := mustParseBytes(t, data[:c.at])
			if got := doc.Properties().First().TotalSamples; got != c.samples {
				t.Errorf("TotalSamples %d, want the %d mpcdec decodes", got, c.samples)
			}
			want := "the Musepack SV8 stream ends without its stream-end packet"
			if c.samples < counted {
				want = fmt.Sprintf("the Musepack SV8 header counts %d samples, but the stream holds %d", counted, c.samples)
			}
			w, _ := docWarning(doc, wl.WarnTruncatedAudio)
			if countWarnings(doc, wl.WarnTruncatedAudio) != 1 || !strings.HasPrefix(w.Message, want) {
				t.Errorf("warnings %v, want one truncated-audio beginning %q", doc.Warnings(), want)
			}
			if hasWarning(doc, wl.WarnNoAudioFrames) {
				t.Errorf("warnings %v, want the stream read as audio", doc.Warnings())
			}
		})
	}
}

// A whole SV8 stream reads its header's count with no warning, its audio packets walked or not:
// mpcenc's seek offset points at the seek table behind them, and with that offset unset, as mpcenc
// writing to a pipe leaves it, the walk counts frames that reach the count.
func TestMusepackSV8WholeReadsItsHeaderCount(t *testing.T) {
	for _, c := range []struct {
		path    string
		samples uint64
	}{
		{sv8Stereo, 88200},
		{sv8Mono, 96000},
		{chaptersMPC, 20000},
	} {
		data := readFixture(t, c.path)
		at := bytes.Index(data, []byte("SO\x08"))
		if at < 0 {
			t.Fatalf("%s: no seek offset packet", c.path)
		}
		unset := slices.Clone(data)
		clear(unset[at+3 : at+8])
		for name, b := range map[string][]byte{"as encoded": data, "seek offset unset": unset} {
			doc := mustParseBytes(t, b)
			if got := doc.Properties().First().TotalSamples; got != c.samples || len(doc.Warnings()) > 0 {
				t.Errorf("%s, %s: TotalSamples %d, warnings %v; want %d and none", c.path, name, got, doc.Warnings(), c.samples)
			}
		}
	}
}

// An SV8 stream mpcenc wrote to a pipe, from an input of unknown length, counts mpcenc's placeholder,
// 2757067776 samples at 44.1 kHz, and its seek offset is unset; mpcenc, unable to seek back, writes a
// stray zero byte ahead of its seek table, where the reference decoder stops, and the true header
// behind its stream-end packet. It reads the frames it holds less the synthesis delay, as mpcdec r475
// decodes it, with no warning, as a FLAC stream stating no total does: every frame of a packet, the
// one-bit frames of digital silence its last bits hold too.
func TestMusepackSV8PipeWrittenReadsItsFrames(t *testing.T) {
	for _, c := range []struct {
		path   string
		frames uint64
	}{
		{sv8Pipe, 39},
		{sv8SilentTail, 77},
	} {
		doc := mustParseFile(t, c.path)
		if got := doc.Properties().First().TotalSamples; got != c.frames*1152-481 || len(doc.Warnings()) > 0 {
			t.Errorf("%s: TotalSamples %d, warnings %v; want %d and none", c.path, got, doc.Warnings(), c.frames*1152-481)
		}
	}
}

// An SV8 stream header declaring 32 bands, past the 31 the frames' band count codes, or more than
// two channels, which a frame holds no more of, is refused, as the reference decoder refuses it.
func TestMusepackSV8HeaderRefusesWhatItsFramesCannotCode(t *testing.T) {
	bands := mpcSV8(44100, 0, 0, 2)
	// The magic, the SH key and size, CRC and version, then the sample and silence counts.
	bands[4+3+5+len(testfile.MPCVarlen(44100))+len(testfile.MPCVarlen(0))] |= 0x1F
	for _, c := range []struct {
		name string
		data []byte
		want error
	}{
		{"32 bands", bands, waxerr.ErrInvalidData},
		{"three channels", mpcSV8(44100, 0, 0, 3), waxerr.ErrUnsupportedFormat},
	} {
		if _, err := wl.Parse(context.Background(), wl.BytesSource(c.data)); !errors.Is(err, c.want) {
			t.Errorf("%s: err = %v, want %v", c.name, err, c.want)
		}
	}
}

func TestMusepackParseBothVersions(t *testing.T) {
	for _, c := range []struct {
		name    string
		data    []byte
		rate    int
		chans   int
		samples uint64
		profile string
	}{
		{"SV8", mpcSV8(44100, 0, 0, 2), 44100, 2, 44100, "Musepack SV8"},
		{"SV8 mono 48k", mpcSV8(24000, 0, 1, 1), 48000, 1, 24000, "Musepack SV8"},
		{"SV8 minus beginning silence", mpcSV8(44100, 100, 0, 2), 44100, 2, 44000, "Musepack SV8"},
		// SV7 counts frames of 1152 samples, which the reference decoder plays less its 481-sample
		// synthesis delay, or less what the last frame lacks where the header marks the stream
		// true-gapless: a count of 0 is a whole frame, and so is one past it, which it refuses.
		{"SV7", mpcSV7(100, 0), 44100, 2, 100*1152 - 481, "Musepack SV7"},
		{"SV7 37800 Hz", mpcSV7(50, 2), 37800, 2, 50*1152 - 481, "Musepack SV7"},
		{"SV7 true-gapless", gapless(mpcSV7(100, 0), 700), 44100, 2, 99*1152 + 700, "Musepack SV7"},
		{"SV7 true-gapless, a whole last frame", gapless(mpcSV7(100, 0), 1152), 44100, 2, 100 * 1152, "Musepack SV7"},
		{"SV7 true-gapless, a last frame of 0", gapless(mpcSV7(100, 0), 0), 44100, 2, 100 * 1152, "Musepack SV7"},
		{"SV7 true-gapless, a last frame past 1152", gapless(mpcSV7(100, 0), 1500), 44100, 2, 100 * 1152, "Musepack SV7"},
	} {
		t.Run(c.name, func(t *testing.T) {
			doc := mustParseBytes(t, c.data)
			if doc.Format() != wl.FormatMusepack {
				t.Fatalf("format = %v, want Musepack", doc.Format())
			}
			tr := doc.Properties().First()
			if tr.SampleRate != c.rate || tr.Channels != c.chans || tr.TotalSamples != c.samples {
				t.Errorf("track = %+v, want %d Hz, %d ch, %d samples", tr, c.rate, c.chans, c.samples)
			}
			// The stream version is the profile detail; the canonical name is shared.
			if tr.Codec != "Musepack" || tr.CodecProfile != c.profile {
				t.Errorf("codec = %q profile = %q, want Musepack and %q", tr.Codec, tr.CodecProfile, c.profile)
			}
			if tr.Duration <= 0 {
				t.Errorf("duration = %v, want > 0", tr.Duration)
			}
		})
	}
}

func TestMusepackRoundTrip(t *testing.T) {
	for _, src := range [][]byte{mpcSV8(44100, 0, 0, 2), mpcSV7(100, 0)} {
		before := essenceOf(t, src)
		plan, err := mustParseBytes(t, src).Edit().
			Set(tag.Title, "Musepack Title").
			Set(tag.Artist, "First", "Second").
			Prepare()
		if err != nil {
			t.Fatalf("prepare: %v", err)
		}
		out := applyToBytes(t, src, plan)
		if after := essenceOf(t, out); !before.Equal(after) {
			t.Error("audio essence changed across a tag edit")
		}
		got := mustParseBytes(t, out)
		if got.Fields().Title != "Musepack Title" {
			t.Errorf("title = %q", got.Fields().Title)
		}
		if a := got.Fields().Artists; !slices.Equal(a, []string{"First", "Second"}) {
			t.Errorf("artists = %v", a)
		}

		// And back out: clearing every key drops the tag rather than leaving an empty one.
		ed := got.Edit()
		for _, k := range got.Tags().Keys() {
			ed = ed.Clear(k)
		}
		plan2, err := ed.Prepare()
		if err != nil {
			t.Fatal(err)
		}
		out2 := applyToBytes(t, out, plan2)
		if !bytes.Equal(out2, src) {
			t.Error("clearing every key should restore the original bytes")
		}
	}
}

// stray front tag some SV7 encoders wrote: it routes through detection, is preserved verbatim,
// stays legacy (never authoritative), and a strip removes it.
func TestMusepackLeadingID3Preserved(t *testing.T) {
	front := testfile.ID3v2(4, testfile.TextFrame(4, "TIT2", "Legacy Title"))
	src := append(slices.Clone(front), mpcSV7(100, 0)...)

	doc := mustParseBytes(t, src)
	if doc.Format() != wl.FormatMusepack {
		t.Fatalf("format = %v, want Musepack found past the leading ID3v2", doc.Format())
	}
	if !hasWarning(doc, wl.WarnStrayLeadingID3) {
		t.Error("expected the stray-leading-ID3 warning")
	}
	if _, ok := doc.Get(tag.Title); ok {
		t.Error("the leading ID3v2 must not be promoted into the canonical set")
	}
	legacy := false
	for _, f := range doc.Families() {
		if f.Key == tag.Title && f.Legacy {
			legacy = true
		}
	}
	if !legacy {
		t.Error("the leading ID3v2 title should surface as a legacy family value")
	}

	plan, err := doc.Edit().Set(tag.Album, "Native").Prepare()
	if err != nil {
		t.Fatal(err)
	}
	out := applyToBytes(t, src, plan)
	if !bytes.HasPrefix(out, front) {
		t.Error("the leading ID3v2 was not preserved through an edit")
	}

	plan2, err := mustParseBytes(t, out).Edit().Set(tag.Album, "Stripped").Prepare(wl.WithLegacyPolicy(wl.LegacyStrip))
	if err != nil {
		t.Fatal(err)
	}
	out2 := applyToBytes(t, out, plan2)
	if bytes.HasPrefix(out2, front) {
		t.Error("--legacy strip should have dropped the leading ID3v2")
	}
	re := mustParseBytes(t, out2)
	if re.Fields().Album != "Stripped" {
		t.Errorf("album after strip = %q", re.Fields().Album)
	}
	if hasWarning(re, wl.WarnStrayLeadingID3) {
		t.Error("the stray-leading-ID3 warning should be gone after the strip")
	}
}

func TestMusepackCoverRoundTrip(t *testing.T) {
	src := mpcSV8(44100, 0, 0, 2)
	plan, err := mustParseBytes(t, src).Edit().
		AddPicture(wl.Picture{Type: wl.PicFrontCover, Data: testfile.PNG()}).Prepare()
	if err != nil {
		t.Fatal(err)
	}
	out := applyToBytes(t, src, plan)
	pics := mustParseBytes(t, out).Pictures()
	if len(pics) != 1 || !bytes.Equal(pics[0].Data, testfile.PNG()) {
		t.Fatalf("pictures = %+v, want one front cover with the original bytes", pics)
	}
}

func TestMusepackMalformedRejected(t *testing.T) {
	for _, c := range []struct {
		name string
		data []byte
	}{
		{"SV7 truncated header", []byte("MP+\x07\x01\x00")},
		{"SV8 with no SH packet", append([]byte("MPCK"), testfile.MPCPacket("AP", make([]byte, 8))...)},
	} {
		t.Run(c.name, func(t *testing.T) {
			if _, err := wl.Parse(context.Background(), wl.BytesSource(c.data)); !errors.Is(err, waxerr.ErrInvalidData) {
				t.Errorf("err = %v, want ErrInvalidData", err)
			}
		})
	}
}

func TestMusepackUnsupportedSV7VersionRefused(t *testing.T) {
	data := mpcSV7(100, 0)
	data[3] = 0x05
	// Sniff rejects the unknown version too, so this reads as an unidentifiable file
	// rather than a Musepack one; either way it must not be misparsed as SV7.
	if _, err := wl.Parse(context.Background(), wl.BytesSource(data)); err == nil {
		t.Error("an unknown SV7 stream version should not parse")
	}
}

// independent read-back proof. ffmpeg cannot encode Musepack, but its mpc7 and mpc8 decoders read
// both the stream and the APEv2 trailer, so ffprobe is still the oracle.
func TestMusepackDifferentialFFprobeReadsOurTags(t *testing.T) {
	requireTool(t, "ffprobe")
	for _, c := range []struct {
		name   string
		demux  string
		data   []byte
		expect time.Duration
	}{
		{"sv7", "mpc", mpcSV7(100, 0), 0},
		{"sv8", "mpc8", mpcSV8(44100, 0, 0, 2), 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			path := writeTempFile(t, "x.mpc", c.data)
			plan, err := mustParseFile(t, path).Edit().
				Set(tag.Title, "Differential Title").
				Set(tag.Key("CUSTOM_TAG"), "custom-value").
				Prepare()
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := plan.Execute(context.Background(), wl.SaveBack()); err != nil {
				t.Fatal(err)
			}
			// The demuxer is named explicitly: ffmpeg's probe scores the SV7 demuxer above
			// the SV8 one for a .mpc name, so an SV8 file needs to be routed by hand.
			out, err := exec.Command("ffprobe", "-hide_banner", "-loglevel", "error",
				"-f", c.demux, "-show_entries", "format_tags", "-of", "json", path).Output()
			if err != nil {
				t.Fatalf("ffprobe: %v", err)
			}
			var probe struct {
				Format struct {
					Tags map[string]string `json:"tags"`
				} `json:"format"`
			}
			if err := json.Unmarshal(out, &probe); err != nil {
				t.Fatalf("parse ffprobe json: %v\n%s", err, out)
			}
			for k, want := range map[string]string{"title": "Differential Title", "CUSTOM_TAG": "custom-value"} {
				if got := lookupCI(probe.Format.Tags, k); got != want {
					t.Errorf("ffprobe tag %q = %q, want %q (all: %v)", k, got, want, probe.Format.Tags)
				}
			}
		})
	}
}

package waxlabel_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"os/exec"
	"slices"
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

// mpcSV8 builds an SV8 file: the MPCK magic, an SH stream header, a stub audio
// packet, and a stream-end packet.
func mpcSV8(samples, silence uint64, rateIndex, channels int) []byte {
	sh := []byte{0, 0, 0, 0, 8} // CRC, then stream version
	sh = append(sh, testfile.MPCVarlen(samples)...)
	sh = append(sh, testfile.MPCVarlen(silence)...)
	sh = append(sh, byte(rateIndex<<5)|20)       // rate index + max used bands
	sh = append(sh, byte((channels-1)<<4), 0x00) // channels, mid/side, block frames
	out := append([]byte("MPCK"), testfile.MPCPacket("SH", sh)...)
	out = append(out, testfile.MPCPacket("AP", make([]byte, 64))...)
	return append(out, testfile.MPCPacket("SE", nil)...)
}

// mpcSV7 builds an SV7 file: the fixed 24-byte header plus stub frames.
func mpcSV7(frames uint32, rateIndex int) []byte {
	b := make([]byte, 24)
	copy(b[0:3], "MP+")
	b[3] = 0x07
	binary.LittleEndian.PutUint32(b[4:8], frames)
	b[10] = byte(rateIndex)
	return append(b, make([]byte, 512)...)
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

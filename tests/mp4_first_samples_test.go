package waxlabel_test

import (
	"bytes"
	"context"
	"math"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	wl "github.com/colespringer/waxlabel"
	"github.com/colespringer/waxlabel/internal/testfile"
)

// mp4Lens is the lengths of the samples.
func mp4Lens(samples [][]byte) []int {
	sizes := make([]int, len(samples))
	for i, s := range samples {
		sizes[i] = len(s)
	}
	return sizes
}

// mp4ImplicitAAC is AAC moov first in one chunk of the frames, each stated as ticks units of an
// mdhd at mediaRate, its sample entry stating entryRate and entryChannels over the config asc; its
// udta holds the items.
func mp4ImplicitAAC(entryRate, entryChannels, mediaRate, ticks int, asc []byte, frames [][]byte, items ...[]byte) []byte {
	entry := testfile.MP4Stsd(testfile.MP4StsdEntry("mp4a", entryChannels, 16, entryRate, testfile.MP4EsdsShort(asc)))
	trak := func(at int) []byte {
		return testfile.MP4SoundTrack(entry, testfile.MP4MdhdOf(0, uint32(mediaRate), uint64(ticks*len(frames))), nil,
			[][2]int{{len(frames), ticks}}, at, mp4Lens(frames))
	}
	var udta []byte
	if len(items) > 0 {
		udta = testfile.MP4Atom("udta", testfile.MP4Meta(testfile.MP4HdlrMdir(), testfile.MP4Ilst(items...)))
	}
	return testfile.MP4MoovFirst(1000, trak, udta, concat(frames...))
}

// mp4FillFragments writes the samples, in order, over the payloads of the file's top-level mdats.
func mp4FillFragments(t *testing.T, data []byte, samples [][]byte) []byte {
	t.Helper()
	out, payload := slices.Clone(data), concat(samples...)
	for _, at := range mp4TopLevel(t, out, "mdat") {
		size := int(out[at])<<24 | int(out[at+1])<<16 | int(out[at+2])<<8 | int(out[at+3])
		payload = payload[copy(out[at+8:at+size], payload):]
	}
	if len(payload) > 0 {
		t.Fatalf("%d bytes of samples left over", len(payload))
	}
	return out
}

// An AAC track whose config leaves SBR to the frames, over a core of 24 kHz or less, reads what its
// first frames play: MP4Box writes ADTS HE-AAC with the core rate in both the sample entry and the
// config, as m4a-mp4box-hev1.m4a and hev2 hold it, where ffmpeg's copy states the played rate in
// the entry and 2048 ticks a sample; MP4Box's :sbr option declares SBR and leaves parametric
// stereo to the frames. The essence digest folds the sample entry, so it stays where it was. An
// iTunSMPB item on such a track states its figures at the rate it plays.
func TestMP4ImplicitHEAACReadsItsFrames(t *testing.T) {
	v1 := adtsBlocks(t, "../testdata/heaac_v1.aac", 20) // SBR over a 22.05 kHz stereo core
	v2 := adtsBlocks(t, "../testdata/heaac_v2.aac", 20) // SBR and parametric stereo over a 24 kHz mono core
	frag := func(rate, channels int, asc string, frames [][]byte) []byte {
		entry := testfile.MP4Stsd(testfile.MP4StsdEntry("mp4a", channels, 16, rate, testfile.MP4EsdsShort(mp4ASC(t, asc))))
		data := mp4FragFile(entry, testfile.MP4MdhdOf(0, uint32(rate), 0), nil, 0, 0,
			mp4Frag(slices.Repeat([]int{1024}, len(frames)), mp4Lens(frames)))
		return mp4FillFragments(t, data, frames)
	}
	for _, c := range []struct {
		name           string
		data           []byte
		rate, channels int
		profile        string
		samples        uint64
		digest         string
	}{
		{"MP4Box, SBR over a 22.05 kHz core", mp4ImplicitAAC(22050, 2, 22050, 1024, mp4ASC(t, "1390"), v1), 44100, 2, "HE-AAC", 40960,
			"6e105b9f17182d889fb9629136e9a57f666a933c5336b9547eb050caeda853a1"},
		{"MP4Box, parametric stereo over a 24 kHz mono core", mp4ImplicitAAC(24000, 1, 24000, 1024, mp4ASC(t, "1308"), v2), 48000, 2, "HE-AAC v2", 40960,
			"d163fd2637d8c97c36ad484418a1ebc9196a0d9440f4650be9e54c64e45fde01"},
		{"MP4Box's SBR declared, parametric stereo left to the frames", mp4ImplicitAAC(24000, 1, 24000, 1024, mp4ASC(t, "130856e598"), v2), 48000, 2, "HE-AAC v2",
			40960, ""},
		{"ffmpeg's copy states the played rate", mp4ImplicitAAC(44100, 2, 44100, 2048, mp4ASC(t, "1390"), v1), 44100, 2, "HE-AAC", 40960, ""},
		{"ffmpeg's copy of parametric stereo", mp4ImplicitAAC(48000, 2, 48000, 2048, mp4ASC(t, "1308"), v2), 48000, 2, "HE-AAC v2", 40960, ""},
		{"fragments", frag(22050, 2, "1390", v1), 44100, 2, "HE-AAC", 40960, ""},
		{"iTunSMPB at the played rate", mp4ImplicitAAC(22050, 2, 22050, 1024, mp4ASC(t, "1390"), v1, mp4SMPBItem(mp4SMPB(2112, 847, 38001))),
			44100, 2, "HE-AAC", 38001, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			tr := mustParseBytes(t, c.data).Properties().First()
			if tr.SampleRate != c.rate || tr.Channels != c.channels || tr.CodecProfile != c.profile || tr.TotalSamples != c.samples {
				t.Errorf("%d Hz / %d ch / %q, %d samples; want %d/%d/%q, %d", tr.SampleRate, tr.Channels, tr.CodecProfile, tr.TotalSamples,
					c.rate, c.channels, c.profile, c.samples)
			}
			if tr.Duration != mp4SamplesDuration(c.samples, c.rate) {
				t.Errorf("duration %v, want %v", tr.Duration, mp4SamplesDuration(c.samples, c.rate))
			}
			if c.digest == "" {
				return
			}
			if got, want := essenceOf(t, c.data).String(), "sha256/mp4-samples-v4:"+c.digest; got != want {
				t.Errorf("digest = %s, want %s", got, want)
			}
		})
	}
}

// mp4SampleReads counts the bytes a parse reads of its source, and the reads that start inside one
// range of it.
type mp4SampleReads struct {
	wl.ReaderAtSized
	from, to     int64
	bytes, reads int64
}

func (s *mp4SampleReads) ReadAt(p []byte, off int64) (int, error) {
	s.bytes += int64(len(p))
	if off >= s.from && off < s.to {
		s.reads++
	}
	return s.ReaderAtSized.ReadAt(p, off)
}

// An AAC-LC track over a 44.1 kHz core leaves nothing its config does not state to its frames, so
// reading it starts no read inside its samples, and reads the 2422 bytes it read before its first
// samples were kept.
func TestMP4LCReadsNoSampleBytes(t *testing.T) {
	data, chunkAt, sizes := mp4Faststart()
	src := &mp4SampleReads{ReaderAtSized: wl.BytesSource(data), from: int64(chunkAt), to: int64(chunkAt + mp4Sum(sizes))}
	doc, err := wl.Parse(context.Background(), src)
	if err != nil {
		t.Fatal(err)
	}
	if tr := doc.Properties().First(); tr.SampleRate != 44100 || tr.CodecProfile != "AAC LC" {
		t.Errorf("%d Hz %q, want 44100 AAC LC", tr.SampleRate, tr.CodecProfile)
	}
	if src.reads != 0 || src.bytes != 2422 {
		t.Errorf("%d reads inside the samples, %d bytes read; want none, 2422", src.reads, src.bytes)
	}
}

// mp4OpusFile is mono Opus moov first, of a dOps with the pre-skip, in one chunk of samples of 100
// bytes opening with the TOC byte, timed by the durations, with the edit list when given.
func mp4OpusFile(edts []byte, preSkip int, toc byte, durations []int) []byte {
	entry := testfile.MP4Stsd(testfile.MP4StsdEntry("Opus", 1, 16, 48000, testfile.MP4DOps(1, preSkip, 48000)))
	stts := make([][2]int, len(durations))
	for i, d := range durations {
		stts[i] = [2]int{1, d}
	}
	packet := append([]byte{toc}, make([]byte, 99)...)
	sizes := slices.Repeat([]int{len(packet)}, len(durations))
	trak := func(at int) []byte {
		return testfile.MP4SoundTrack(entry, testfile.MP4MdhdOf(0, 48000, uint64(mp4Sum(durations))), edts, stts, at, sizes)
	}
	return testfile.MP4MoovFirst(48000, trak, nil, bytes.Repeat(packet, len(durations)))
}

// An Opus track's pre-skip comes off once: what its samples still hold of it, the pre-skip less what
// the first samples' durations already leave out of their packets, taken until a sample states its
// whole packet, as GStreamer's mp4mux states its first sample 312 short; with an edit that plays
// media, the edit's media time where that is larger. ffmpeg's HLS fMP4 has an edit from media time
// 0 and whole samples, GStreamer's progressive file one from media time 0 and its first sample
// short.
func TestMP4OpusPreSkipComesOffOnce(t *testing.T) {
	const celt20, celt40 = 0xF8, 0xF9 // TOCs of one and two 20 ms CELT frames
	full := slices.Repeat([]int{960}, 50)
	gst := append([]int{648}, full[1:]...)
	gstFrag := mp4FillFragments(t, mp4FragFile(testfile.MP4Stsd(testfile.MP4StsdEntry("Opus", 2, 16, 48000, testfile.MP4DOps(2, 312, 48000))),
		testfile.MP4MdhdOf(0, 48000, 0), nil, 0, 0, mp4Frag(gst, slices.Repeat([]int{100}, 50))),
		slices.Repeat([][]byte{append([]byte{celt20}, make([]byte, 99)...)}, 50))
	for _, c := range []struct {
		name    string
		data    []byte
		samples uint64
	}{
		{"no edit list, a whole first sample", mp4OpusFile(nil, 312, celt20, full), 48000 - 312},
		{"GStreamer's first sample 312 short", mp4OpusFile(nil, 312, celt20, gst), 47688},
		{"GStreamer's fragments", gstFrag, 47688},
		{"a 3840 pre-skip over four short samples", mp4OpusFile(nil, 3840, celt40, append([]int{960, 960, 960, 960}, slices.Repeat([]int{1920}, 21)...)),
			4*960 + 21*1920},
		{"a pre-skip past the short samples", mp4OpusFile(nil, 3840, celt40, append([]int{960, 1920}, slices.Repeat([]int{960}, 20)...)),
			960 + 1920 + 20*960 - (3840 - 960)},
		{"an edit from media time 0", mp4OpusFile(testfile.MP4Edts([2]int64{0, 0}), 312, celt20, full), 48000 - 312},
		{"GStreamer's edit from media time 0, its first sample 312 short", mp4OpusFile(testfile.MP4Edts([2]int64{47688, 0}), 312, celt20, gst), 47688},
		{"ffmpeg's edit at the pre-skip", mp4OpusFile(testfile.MP4Edts([2]int64{47688, 312}), 312, celt20, full), 48000 - 312},
		{"an edit past the pre-skip", mp4OpusFile(testfile.MP4Edts([2]int64{0, 624}), 312, celt20, full), 48000 - 624},
	} {
		t.Run(c.name, func(t *testing.T) {
			if tr := mustParseBytes(t, c.data).Properties().First(); tr.TotalSamples != c.samples || tr.Duration != mp4SamplesDuration(c.samples, 48000) {
				t.Errorf("%d samples, %v; want %d", tr.TotalSamples, tr.Duration, c.samples)
			}
		})
	}
}

// ffmpeg's HLS fMP4 of Opus, whose edit list starts at media time 0, reads the source's samples, the
// pre-skip off; ffmpeg's own decode of the segment plays the pre-skip. An AAC-LC track at 22.05 kHz,
// whose frames carry no SBR, reads its core rate.
func TestDifferentialMP4FirstSamples(t *testing.T) {
	requireTool(t, "ffmpeg")
	requireTool(t, "ffprobe")
	dir := t.TempDir()
	cmd := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", "sine=f=440:r=48000:d=1.2585", "-ac", "2",
		"-c:a", "libopus", "-b:a", "32k", "-f", "hls", "-hls_segment_type", "fmp4", "-hls_flags", "single_file", "hls.m3u8")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg HLS: %v: %s", err, out)
	}
	source := uint64(math.Round(1.2585 * 48000))
	if tr := mustParseFile(t, filepath.Join(dir, "hls.m4s")).Properties().First(); tr.TotalSamples != source {
		t.Errorf("HLS Opus: %d samples, want the source's %d", tr.TotalSamples, source)
	}

	lc := ffmpegEncode(t, filepath.Join(dir, "lc22.m4a"), "-f", "lavfi", "-i", "sine=f=440:r=22050:d=1", "-ac", "2", "-c:a", "aac", "-b:a", "48k")
	if tr := mustParseFile(t, lc).Properties().First(); tr.SampleRate != 22050 || tr.Channels != 2 || tr.CodecProfile != "AAC LC" || tr.TotalSamples != 22050 {
		t.Errorf("LC at 22.05 kHz: %d Hz / %d ch / %q, %d samples; want 22050/2/AAC LC, the source's 22050", tr.SampleRate, tr.Channels,
			tr.CodecProfile, tr.TotalSamples)
	}
}

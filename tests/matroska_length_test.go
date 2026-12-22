package waxlabel_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	wl "github.com/colespringer/waxlabel"
	"github.com/colespringer/waxlabel/internal/core"
	"github.com/colespringer/waxlabel/internal/testfile"
)

// mkvPacket is a frame of size bytes that opens with head.
func mkvPacket(size int, head ...byte) []byte {
	return append(slices.Clone(head), make([]byte, size-len(head))...)
}

// Opus packets of 20 ms CELT frames: one, two, and a counted run of three.
var (
	opus20  = mkvPacket(40, 0xF8)
	opus40  = mkvPacket(60, 0xF9)
	opus60  = mkvPacket(300, 0xFB, 0x03)
	mp3Head = []byte{0xFF, 0xFB, 0x90, 0x64} // MPEG-1 Layer III, 128 kbps, 44.1 kHz
)

// mkvNs is n samples at rate in nanoseconds, as a muxer rounds them for CodecDelay or DiscardPadding.
func mkvNs(n, rate int) int64 { return int64(math.Round(float64(n) * 1e9 / float64(rate))) }

// E-AC-3 and DTS frames from ffmpeg's encoders at 48 kHz: an independent syncframe of six blocks,
// 1536 samples, and a DTS core frame of 16 PCM blocks, 512 samples.
var (
	eac3Head = []byte{0x0B, 0x77, 0x01, 0x7F, 0x34, 0x87}
	dtsHead  = []byte{0x7F, 0xFE, 0x80, 0x01, 0xFC, 0x3C, 0x75, 0xB0, 0xB6}
)

// mkvFrames is n copies of frame.
func mkvFrames(n int, frame []byte) [][]byte {
	out := make([][]byte, n)
	for i := range out {
		out[i] = frame
	}
	return out
}

// mkvTrack is the first track of a parse of data.
func mkvTrack(t *testing.T, data []byte) wl.AudioTrack {
	t.Helper()
	return mustParseBytes(t, data).Properties().First()
}

// vorbisPrivate is a Vorbis CodecPrivate: short blocks of 256 samples and long of 2048, mode 0 short
// and mode 1 long.
func vorbisPrivate() []byte {
	comment := slices.Concat([]byte("\x03vorbis"), testfile.VorbisComments("x"), []byte{1})
	return testfile.XiphPrivate(testfile.VorbisID(0xB8), comment, testfile.VorbisSetup(64, false, true))
}

// In a file whose tracks are all audio a track's length is its frames' samples, every lacing
// counted, less its CodecDelay and every DiscardPadding, whatever Info Duration states: Opus by TOC,
// Vorbis by mode, FLAC by frame header, MPEG audio by layer, AAC by its config, AC-3 by syncframe,
// PCM by bytes.
func TestMatroskaLengthIsItsFramesSamples(t *testing.T) {
	private := func(b []byte) []byte { return testfile.El(testfile.IDCodecPrivate, b) }
	delay := func(n, rate int) []byte { return testfile.Uint(testfile.IDCodecDelay, uint64(mkvNs(n, rate))) }
	padded := func(n, rate int, body []byte) []byte {
		return testfile.BlockGroup(body, testfile.Int(testfile.IDDiscardPadding, mkvNs(n, rate)))
	}
	aac := func(n int) [][]byte { return mkvFrames(n, mkvPacket(200, 0x21)) }
	mp3 := mkvPacket(417, mp3Head...)
	for _, c := range []struct {
		name     string
		track    []byte
		clusters [][]byte
		rate     int
		want     uint64
	}{
		{
			"Opus, every lacing, its CodecDelay and padding off",
			testfile.AudioTrack(1, "A_OPUS", 48000, 2, 0, private(testfile.OpusHead(312)), delay(312, 48000)),
			[][]byte{
				testfile.Cluster(0, testfile.SimpleBlock(1, 0, testfile.NoLacing, opus20),
					testfile.SimpleBlock(1, 20, testfile.XiphLacing, opus60, opus20, opus40)),
				testfile.Cluster(140, testfile.SimpleBlock(1, 0, testfile.EBMLLacing, opus60, opus20, opus40, opus20),
					testfile.SimpleBlock(1, 160, testfile.FixedLacing, opus40, opus40)),
				testfile.Cluster(380, padded(648, 48000, testfile.BlockBody(1, 0, testfile.NoLacing, opus20))),
			},
			48000, 19*960 - 312 - 648,
		},
		{
			"Opus with no CodecDelay, its pre-skip off",
			testfile.AudioTrack(1, "A_OPUS", 48000, 2, 0, private(testfile.OpusHead(312))),
			[][]byte{testfile.Cluster(0, testfile.SimpleBlock(1, 0, testfile.XiphLacing, opus20, opus20, opus40))},
			48000, 4*960 - 312,
		},
		{
			// Long, long, short, short, long: 0, 1024, 576, 128 and 576 samples.
			"Vorbis by its modes",
			testfile.AudioTrack(1, "A_VORBIS", 44100, 2, 0, private(vorbisPrivate())),
			[][]byte{
				testfile.Cluster(0, testfile.SimpleBlock(1, 0, testfile.NoLacing, mkvPacket(30, 0x02)),
					testfile.SimpleBlock(1, 23, testfile.XiphLacing, mkvPacket(300, 0x02), mkvPacket(20, 0x00), mkvPacket(20, 0x00))),
				testfile.Cluster(60, testfile.SimpleBlock(1, 0, testfile.NoLacing, mkvPacket(30, 0x02))),
			},
			44100, 1024 + 576 + 128 + 576,
		},
		{
			"Vorbis, padding off its last packet",
			testfile.AudioTrack(1, "A_VORBIS", 44100, 2, 0, private(vorbisPrivate())),
			[][]byte{testfile.Cluster(0, testfile.SimpleBlock(1, 0, testfile.XiphLacing, mkvPacket(30, 0x02), mkvPacket(30, 0x02)),
				padded(500, 44100, testfile.BlockBody(1, 46, testfile.NoLacing, mkvPacket(20, 0x00))))},
			44100, 1024 + 576 - 500,
		},
		{
			// ffmpeg's muxer writes Vorbis copied from Ogg so; its decoder, too, leaves the padding.
			"Vorbis, padding over its last packet left on",
			testfile.AudioTrack(1, "A_VORBIS", 44100, 2, 0, private(vorbisPrivate())),
			[][]byte{testfile.Cluster(0, testfile.SimpleBlock(1, 0, testfile.XiphLacing, mkvPacket(30, 0x02), mkvPacket(30, 0x02)),
				padded(600, 44100, testfile.BlockBody(1, 46, testfile.NoLacing, mkvPacket(20, 0x00))))},
			44100, 1024 + 576,
		},
		{
			"FLAC by its frame headers",
			testfile.AudioTrack(1, "A_FLAC", 44100, 2, 16, private(testfile.FLACPrivate())),
			[][]byte{
				testfile.Cluster(0, testfile.SimpleBlock(1, 0, testfile.NoLacing, testfile.FLACFrame(0, 4096)),
					testfile.SimpleBlock(1, 93, testfile.NoLacing, testfile.FLACFrame(1, 4096))),
				testfile.Cluster(186, testfile.SimpleBlock(1, 0, testfile.NoLacing, testfile.FLACFrame(2, 4096)),
					testfile.SimpleBlock(1, 93, testfile.NoLacing, testfile.FLACFrame(3, 1000))),
			},
			44100, 3*4096 + 1000,
		},
		{
			"MP3, its CodecDelay and padding off",
			testfile.AudioTrack(1, "A_MPEG/L3", 44100, 2, 0, delay(1105, 44100)),
			[][]byte{
				testfile.Cluster(0, testfile.SimpleBlock(1, 0, testfile.XiphLacing, mkvFrames(8, mp3)...)),
				testfile.Cluster(209, testfile.SimpleBlock(1, 0, testfile.NoLacing, mp3),
					padded(1037, 44100, testfile.BlockBody(1, 26, testfile.NoLacing, mp3))),
			},
			44100, 10*1152 - 1105 - 1037,
		},
		{
			"MP2 by its layer",
			testfile.AudioTrack(1, "A_MPEG/L2", 48000, 2, 0),
			[][]byte{testfile.Cluster(0, testfile.SimpleBlock(1, 0, testfile.FixedLacing, mkvFrames(4, mkvPacket(480, 0xFF, 0xFD, 0x94, 0x04))...))},
			48000, 4 * 1152,
		},
		{
			"AAC LC, its CodecDelay off",
			testfile.AudioTrack(1, "A_AAC", 44100, 2, 0, private([]byte{0x12, 0x10}), delay(1024, 44100)),
			[][]byte{testfile.Cluster(0, testfile.SimpleBlock(1, 0, testfile.EBMLLacing, aac(6)...)),
				testfile.Cluster(139, testfile.SimpleBlock(1, 0, testfile.NoLacing, aac(1)[0]))},
			44100, 7*1024 - 1024,
		},
		{
			"AAC of 960-sample frames",
			testfile.AudioTrack(1, "A_AAC", 48000, 2, 0, private([]byte{0x11, 0x94})),
			[][]byte{testfile.Cluster(0, testfile.SimpleBlock(1, 0, testfile.XiphLacing, aac(5)...))},
			48000, 5 * 960,
		},
		{
			"HE-AAC, played at twice its core rate",
			testfile.El(testfile.IDTrackEntry, testfile.Uint(testfile.IDTrackNumber, 1), testfile.Uint(testfile.IDTrackType, testfile.TrackAudio),
				testfile.El(testfile.IDCodecID, []byte("A_AAC")), private([]byte{0x2B, 0x92, 0x08, 0x00}),
				testfile.El(testfile.IDAudio, testfile.Float(testfile.IDSampFreq, 22050), testfile.Uint(testfile.IDChannels, 2),
					testfile.Float(testfile.IDOutSampFreq, 44100))),
			[][]byte{testfile.Cluster(0, testfile.SimpleBlock(1, 0, testfile.XiphLacing, aac(5)...))},
			44100, 5 * 2048,
		},
		{
			"HE-AAC its config alone doubles",
			testfile.AudioTrack(1, "A_AAC", 22050, 2, 0, private([]byte{0x2B, 0x92, 0x08, 0x00})),
			[][]byte{testfile.Cluster(0, testfile.SimpleBlock(1, 0, testfile.XiphLacing, aac(5)...))},
			44100, 5 * 2048,
		},
		{
			"AC-3 by its syncframes",
			testfile.AudioTrack(1, "A_AC3", 48000, 2, 0),
			[][]byte{testfile.Cluster(0, testfile.SimpleBlock(1, 0, testfile.FixedLacing, mkvFrames(5, mkvPacket(768, 0x0B, 0x77))...))},
			48000, 5 * 1536,
		},
		{
			"PCM by its bytes",
			testfile.AudioTrack(1, "A_PCM/INT/LIT", 44100, 2, 16),
			[][]byte{testfile.Cluster(0, testfile.SimpleBlock(1, 0, testfile.NoLacing, make([]byte, 4000)),
				testfile.SimpleBlock(1, 22, testfile.NoLacing, make([]byte, 1000)))},
			44100, 1250,
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			tr := mkvTrack(t, testfile.AudioFile(0, 12345, [][]byte{c.track}, c.clusters...))
			if tr.SampleRate != c.rate || tr.TotalSamples != c.want || tr.Duration != core.SamplesToDuration(c.want, c.rate) {
				t.Errorf("%d Hz, %d samples, %v; want %d Hz, %d samples, %v", tr.SampleRate, tr.TotalSamples, tr.Duration,
					c.rate, c.want, core.SamplesToDuration(c.want, c.rate))
			}
		})
	}
}

// The tracks of a file that holds more than one audio track are each measured by their own frames,
// and a block of another track is not theirs.
func TestMatroskaTracksAreMeasuredApart(t *testing.T) {
	opus := testfile.AudioTrack(1, "A_OPUS", 48000, 2, 0, testfile.El(testfile.IDCodecPrivate, testfile.OpusHead(0)))
	ac3 := testfile.AudioTrack(2, "A_AC3", 48000, 2, 0)
	sync := mkvPacket(768, 0x0B, 0x77)
	data := testfile.AudioFile(0, 0, [][]byte{opus, ac3},
		testfile.Cluster(0, testfile.SimpleBlock(1, 0, testfile.NoLacing, opus20), testfile.SimpleBlock(2, 0, testfile.NoLacing, sync),
			testfile.SimpleBlock(1, 20, testfile.NoLacing, opus40), testfile.SimpleBlock(2, 32, testfile.NoLacing, sync)),
		testfile.Cluster(64, testfile.SimpleBlock(2, 0, testfile.NoLacing, sync)))
	tracks := mustParseBytes(t, data).Properties().Tracks
	if len(tracks) != 2 || tracks[0].TotalSamples != 3*960 || tracks[1].TotalSamples != 3*1536 {
		t.Errorf("tracks %+v; want Opus 2880 samples, AC-3 4608", tracks)
	}
}

// A packet that opens with no frame, as the first of a DVD or TV recording ffmpeg copies from its
// middle, the rest of a frame, plays nothing, as decoders drop it: the track is its other frames.
func TestMatroskaPacketOfNoFramePlaysNothing(t *testing.T) {
	for _, c := range []struct {
		name, codec string
		head        []byte
		samples     uint64
	}{
		{"MP2", "A_MPEG/L2", []byte{0xFF, 0xFD, 0xA4, 0x00}, 1152},
		{"MP3", "A_MPEG/L3", []byte{0xFF, 0xFB, 0x94, 0x00}, 1152},
		{"AC-3", "A_AC3", []byte{0x0B, 0x77}, 1536},
		{"AC-3, its bytes swapped", "A_AC3", []byte{0x77, 0x0B}, 1536},
		{"E-AC-3", "A_EAC3", eac3Head, 1536},
		{"DTS", "A_DTS", dtsHead, 512},
	} {
		var blocks []byte
		for i := range 20 {
			frame := mkvPacket(1884, c.head...) // as long as the DTS one says it is
			if i == 0 || i == 7 {
				frame = mkvPacket(957, 0x11, 0x22, 0x33)
			}
			blocks = append(blocks, testfile.SimpleBlock(1, int16(i*32), testfile.NoLacing, frame)...)
		}
		if tr := mkvTrack(t, testfile.AudioFile(0, 640, [][]byte{testfile.AudioTrack(1, c.codec, 48000, 2, 0)}, testfile.Cluster(0, blocks))); tr.TotalSamples != 18*c.samples {
			t.Errorf("%s: %d samples, want %d", c.name, tr.TotalSamples, 18*c.samples)
		}
	}
	// The last DTS frame of such a copy, cut short of its core's end.
	data := testfile.AudioFile(0, 640, [][]byte{testfile.AudioTrack(1, "A_DTS", 48000, 2, 0)}, testfile.Cluster(0,
		testfile.SimpleBlock(1, 0, testfile.NoLacing, mkvPacket(1884, dtsHead...)), testfile.SimpleBlock(1, 11, testfile.NoLacing, mkvPacket(173, dtsHead...))))
	if tr := mkvTrack(t, data); tr.TotalSamples != 512 {
		t.Errorf("DTS, its last frame cut: %d samples, want 512", tr.TotalSamples)
	}
}

// E-AC-3 counts each block's samples from the independent syncframe it opens with, the dependent
// substream behind it adding none, and DTS from its core header, the extension substream behind it
// adding none. A block that opens with a dependent substream, a DTS core at a rate unlike the
// track's, or DTS Express, which has no core, does not measure: the track is timed as one whose
// frames are not counted.
func TestMatroskaEAC3AndDTSCountTheirFrames(t *testing.T) {
	build := func(codec string, rate float64, frame []byte) []byte {
		track := testfile.AudioTrack(1, codec, rate, 2, 0)
		return testfile.AudioFile(0, 999, [][]byte{track},
			testfile.Cluster(0, testfile.SimpleBlock(1, 0, testfile.XiphLacing, mkvFrames(4, frame)...),
				testfile.SimpleBlock(1, 100, testfile.NoLacing, frame)),
			testfile.Cluster(150, testfile.SimpleBlock(1, 0, testfile.NoLacing, frame)))
	}
	dependent := []byte{0x0B, 0x77, 0x41, 0x7F, 0x34, 0x87}
	extension := []byte{0x64, 0x58, 0x20, 0x25}
	for _, c := range []struct {
		name, codec string
		rate        float64
		frame       []byte
		want        uint64
	}{
		{"E-AC-3", "A_EAC3", 48000, mkvPacket(768, eac3Head...), 6 * 1536},
		{"E-AC-3 with a dependent substream", "A_EAC3", 48000, slices.Concat(mkvPacket(768, eac3Head...), mkvPacket(256, dependent...)), 6 * 1536},
		{"DTS", "A_DTS", 48000, mkvPacket(1884, dtsHead...), 6 * 512},
		{"DTS-HD with an extension substream", "A_DTS", 48000, slices.Concat(mkvPacket(1884, dtsHead...), mkvPacket(2000, extension...)), 6 * 512},
	} {
		if tr := mkvTrack(t, build(c.codec, c.rate, c.frame)); tr.TotalSamples != c.want {
			t.Errorf("%s: %d samples, want %d", c.name, tr.TotalSamples, c.want)
		}
	}
	for _, c := range []struct {
		name, codec string
		rate        float64
		frame       []byte
	}{
		{"E-AC-3 opening with a dependent substream", "A_EAC3", 48000, mkvPacket(256, dependent...)},
		{"a DTS core at 48 kHz in a 96 kHz track", "A_DTS", 96000, mkvPacket(1884, dtsHead...)},
		{"DTS Express", "A_DTS/EXPRESS", 48000, mkvPacket(1006, extension...)},
	} {
		got, want := mkvTrack(t, build(c.codec, c.rate, c.frame)), mkvTrack(t, build("A_TRUEHD", c.rate, c.frame))
		if got.TotalSamples != want.TotalSamples || got.Duration != want.Duration {
			t.Errorf("%s: %d samples, %v; want %d, %v, as uncounted", c.name, got.TotalSamples, got.Duration, want.TotalSamples, want.Duration)
		}
	}
}

// A subtitle track beside the audio is no video: every block is still walked, and the audio reads
// its frames.
func TestMatroskaSubtitleTrackLeavesTheWalkExact(t *testing.T) {
	subs := testfile.El(testfile.IDTrackEntry, testfile.Uint(testfile.IDTrackNumber, 2), testfile.Uint(testfile.IDTrackType, 17),
		testfile.El(testfile.IDCodecID, []byte("S_TEXT/UTF8")))
	opus := testfile.AudioTrack(1, "A_OPUS", 48000, 2, 0, testfile.El(testfile.IDCodecPrivate, testfile.OpusHead(312)))
	data := testfile.AudioFile(0, 999, [][]byte{opus, subs},
		testfile.Cluster(0, testfile.SimpleBlock(1, 0, testfile.NoLacing, opus40), testfile.SimpleBlock(2, 0, testfile.NoLacing, []byte("la la"))),
		testfile.Cluster(500, testfile.SimpleBlock(1, 0, testfile.NoLacing, opus20)))
	if tr := mkvTrack(t, data); tr.TotalSamples != 3*960-312 {
		t.Errorf("%d samples, %v; want the frames' %d", tr.TotalSamples, tr.Duration, 3*960-312)
	}
}

// Older mkvmerge stripped the bytes every MP3, AC-3, E-AC-3 and DTS frame opens with into the
// track's ContentCompSettings (header removal, its default then); the frames measure as they did
// whole.
func TestMatroskaHeaderRemovalMeasuresAsWithout(t *testing.T) {
	for _, c := range []struct {
		name, codec string
		rate        int
		frame       []byte
		stripped    int
		want        uint64
	}{
		{"MP3, two bytes", "A_MPEG/L3", 44100, mkvPacket(417, mp3Head...), 2, 6 * 1152},
		{"MP3, three bytes", "A_MPEG/L3", 44100, mkvPacket(417, mp3Head...), 3, 6 * 1152},
		{"MP3 at 22.05 kHz, two bytes", "A_MPEG/L3", 22050, mkvPacket(208, 0xFF, 0xF3, 0x90, 0x64), 2, 6 * 576},
		{"AC-3, its sync word", "A_AC3", 48000, mkvPacket(768, 0x0B, 0x77), 2, 6 * 1536},
		{"E-AC-3, its sync word", "A_EAC3", 48000, mkvPacket(768, eac3Head...), 2, 6 * 1536},
		{"DTS, its sync word", "A_DTS", 48000, mkvPacket(1884, dtsHead...), 4, 6 * 512},
	} {
		t.Run(c.name, func(t *testing.T) {
			build := func(encodings []byte, frame []byte) []byte {
				track := testfile.AudioTrack(1, c.codec, float64(c.rate), 2, 0, encodings)
				return testfile.AudioFile(0, 999, [][]byte{track},
					testfile.Cluster(0, testfile.SimpleBlock(1, 0, testfile.XiphLacing, mkvFrames(4, frame)...),
						testfile.SimpleBlock(1, 100, testfile.NoLacing, frame)),
					testfile.Cluster(150, testfile.SimpleBlock(1, 0, testfile.NoLacing, frame)))
			}
			whole := mkvTrack(t, build(nil, c.frame))
			stripped := mkvTrack(t, build(testfile.HeaderRemoval(c.frame[:c.stripped]), c.frame[c.stripped:]))
			if whole.TotalSamples != c.want || stripped.TotalSamples != c.want || stripped.Duration != whole.Duration {
				t.Errorf("whole %d samples, %v; stripped %d, %v; want %d both", whole.TotalSamples, whole.Duration,
					stripped.TotalSamples, stripped.Duration, c.want)
			}
		})
	}
}

// opusFile is an all-audio Opus file of six 20 ms blocks, two clusters of three, its last a
// BlockGroup with 648 samples of DiscardPadding, and CodecDelay 312: 120 ms less 13.5 and 6.5. Its
// last 18 bytes are the DiscardPadding element.
func opusFile(unknown bool) []byte {
	track := testfile.AudioTrack(1, "A_OPUS", 48000, 2, 0, testfile.El(testfile.IDCodecPrivate, testfile.OpusHead(312)),
		testfile.Uint(testfile.IDCodecDelay, 6500000))
	clusters := [][]byte{
		slices.Concat(testfile.Uint(testfile.IDTimestamp, 0), testfile.SimpleBlock(1, 0, testfile.NoLacing, opus20),
			testfile.SimpleBlock(1, 20, testfile.NoLacing, opus20), testfile.SimpleBlock(1, 40, testfile.NoLacing, opus20)),
		slices.Concat(testfile.Uint(testfile.IDTimestamp, 60), testfile.SimpleBlock(1, 0, testfile.NoLacing, opus20),
			testfile.SimpleBlock(1, 20, testfile.NoLacing, opus20),
			testfile.BlockGroup(testfile.BlockBody(1, 40, testfile.NoLacing, mkvPacket(400, 0xF8)), testfile.Int(testfile.IDDiscardPadding, 13500000))),
	}
	tracks := testfile.El(testfile.IDTracks, track)
	if unknown {
		return slices.Concat(testfile.EBMLHeader("webm"), testfile.ElUnknown(testfile.IDSegment, tracks,
			testfile.ElUnknown(testfile.IDCluster, clusters[0]), testfile.ElUnknown(testfile.IDCluster, clusters[1])))
	}
	return slices.Concat(testfile.EBMLHeader("webm"), testfile.El(testfile.IDSegment,
		testfile.El(testfile.IDInfo, testfile.Uint(testfile.IDTimestampScale, 1000000), testfile.Float(testfile.IDDuration, 126)),
		tracks, testfile.El(testfile.IDCluster, clusters[0]), testfile.El(testfile.IDCluster, clusters[1])))
}

// A file with no Duration, as ffmpeg writes WebM to a pipe with every size unknown, reads its
// frames, and so does one whose Duration ffmpeg stated; the average bitrate is the clusters' bytes
// over that length.
func TestMatroskaWithoutDurationReadsItsFrames(t *testing.T) {
	const want = 6*960 - 312 - 648
	for _, unknown := range []bool{false, true} {
		data := opusFile(unknown)
		doc := mustParseBytes(t, data)
		tr := doc.Properties().First()
		clusters := int64(len(data) - bytes.Index(data, testfile.IDBytes(testfile.IDCluster)))
		if tr.TotalSamples != want || tr.Duration != 100*time.Millisecond || tr.Bitrate != core.AverageBitrate(clusters, 0.1) {
			t.Errorf("unknown sizes %v: %d samples, %v, %d bps; want %d, 100 ms, %d", unknown, tr.TotalSamples, tr.Duration, tr.Bitrate,
				want, core.AverageBitrate(clusters, 0.1))
		}
		if hasWarning(doc, wl.WarnTruncatedAudio) {
			t.Errorf("unknown sizes %v: warnings %v; want no truncated-audio for a whole file", unknown, doc.Warnings())
		}
	}
}

// A block the end of a file cuts adds nothing, a BlockGroup cut behind its Block among them, as
// ffmpeg drops it, and the file reads truncated: one whose Segment states its size, and one written
// with every size unknown, as a pipe or live stream is, whose last block states what is missing.
func TestMatroskaCutBlockAddsNothing(t *testing.T) {
	for _, unknown := range []bool{false, true} {
		data := opusFile(unknown)
		for _, c := range []struct {
			short int
			want  uint64
		}{{1, 5*960 - 312}, {18, 5*960 - 312}, {19, 5*960 - 312}, {200, 5*960 - 312}, {390, 5*960 - 312}} {
			doc := mustParseBytes(t, data[:len(data)-c.short])
			subject := "the Segment"
			if unknown {
				subject = "the last block"
			}
			var msgs []string
			for _, w := range doc.Warnings() {
				if w.Code == wl.WarnTruncatedAudio {
					msgs = append(msgs, w.Message)
				}
			}
			stated := subject + " declares " + strconv.Itoa(c.short) + " more byte(s) than the file holds; file may be truncated"
			if tr := doc.Properties().First(); tr.TotalSamples != c.want || len(msgs) != 1 || msgs[0] != stated {
				t.Errorf("unknown sizes %v, cut %d bytes short: %d samples, truncation %q; want %d, %q",
					unknown, c.short, tr.TotalSamples, msgs, c.want, stated)
			}
		}
	}
}

// Where no block times a track, the length is Info Duration.
func TestMatroskaInfoDurationWhereNoBlockTimesTheTrack(t *testing.T) {
	track := testfile.AudioTrack(1, "A_OPUS", 48000, 2, 0, testfile.El(testfile.IDCodecPrivate, testfile.OpusHead(312)))
	tr := mkvTrack(t, testfile.AudioFile(0, 500, [][]byte{track}))
	if tr.Duration != 500*time.Millisecond || tr.TotalSamples != 24000 {
		t.Errorf("%d samples, %v; want Info Duration's 500 ms, 24000 samples", tr.TotalSamples, tr.Duration)
	}
}

// mkvACM is a track of the codec a WAVEFORMATEX names by its format tag, of 44.1 kHz stereo in packets of
// align bytes, with the codec's own extra bytes behind it.
func mkvACM(tag, align int, extra []byte, children ...[]byte) []byte {
	w := binary.LittleEndian.AppendUint16(nil, uint16(tag))
	w = binary.LittleEndian.AppendUint16(w, 2)
	w = binary.LittleEndian.AppendUint32(w, 44100)
	w = binary.LittleEndian.AppendUint32(w, 16000)
	w = binary.LittleEndian.AppendUint16(w, uint16(align))
	w = binary.LittleEndian.AppendUint16(w, 16)
	w = binary.LittleEndian.AppendUint16(w, uint16(len(extra)))
	return testfile.AudioTrack(1, "A_MS/ACM", 44100, 2, 16, append(children, testfile.El(testfile.IDCodecPrivate, w, extra))...)
}

// A WMA track, as ffmpeg copies one out of a WMV, is counted by its frames as a WMA file is: WMA v2 under
// the bit reservoir by the frames each packet's first byte counts, less the two the decoder skips. It is
// named as the format tag its CodecPrivate states says, in a WAVEFORMATEXTENSIBLE too. A CodecDelay, as
// ffmpeg's encoder states one, is among what the decoder skips. A codec no one counts, or one whose
// packets cannot be read, runs to the end of its last block.
func TestMatroskaWMACountsItsFrames(t *testing.T) {
	reservoir := []byte{0, 0, 0, 0, 2, 0, 0, 0, 0, 0}
	extensible := slices.Concat([]byte{16, 0, 3, 0, 0, 0, 0x61, 0x01, 0, 0, 0, 0, 0x10, 0, 0x80, 0, 0, 0xAA, 0, 0x38, 0x9B, 0x71}, reservoir)
	packet := func(frames byte) []byte { return append([]byte{0x30 | frames}, make([]byte, 399)...) }
	blocks := slices.Concat(testfile.SimpleBlock(1, 0, testfile.NoLacing, packet(7)), testfile.SimpleBlock(1, 300, testfile.XiphLacing, packet(5), packet(6)),
		testfile.SimpleBlock(1, 700, testfile.NoLacing, packet(4)))
	zlib := testfile.ZlibFrames()
	for _, c := range []struct {
		name, codec string
		track       []byte
		samples     uint64
	}{
		{"WMA v2", "WMA v2", mkvACM(0x0161, 400, reservoir), (7 + 5 + 6 + 4 - 2) * 2048},
		{"WMA v2, a frame a packet", "WMA v2", mkvACM(0x0161, 400, make([]byte, 10)), (4 - 1) * 2048},
		{"WMA v2 of a delay", "WMA v2", mkvACM(0x0161, 400, make([]byte, 10), testfile.Uint(testfile.IDCodecDelay, 46439909)), (4 - 1) * 2048},
		{"WMA v2 in a WAVEFORMATEXTENSIBLE", "WMA v2", mkvACM(0xFFFE, 400, extensible), (7 + 5 + 6 + 4 - 2) * 2048},
		{"WMA v2, its frames compressed", "WMA v2", mkvACM(0x0161, 400, reservoir, zlib), 900 * 441 / 10},
		{"WMA Lossless", "WMA Lossless", mkvACM(0x0163, 400, make([]byte, 18)), 900 * 441 / 10},
		{"no CodecPrivate", "MS/ACM", testfile.AudioTrack(1, "A_MS/ACM", 44100, 2, 16), 900 * 441 / 10},
	} {
		// The last block lasts as the spacing from the one before it, of two packets, gives.
		tr := mkvTrack(t, testfile.AudioFile(0, 0, [][]byte{c.track}, testfile.Cluster(0, blocks)))
		if tr.TotalSamples != c.samples || tr.Codec != c.codec {
			t.Errorf("%s: %s, %d samples; want %s, %d", c.name, tr.Codec, tr.TotalSamples, c.codec, c.samples)
		}
	}
}

// A track of a codec whose frames are not counted (TTA), or whose frames are zlib-compressed or
// encrypted, ends where its last block does: its timestamp plus its BlockDuration, which leaves
// its DiscardPadding out, as ffmpeg writes it, else the track's DefaultDuration a frame less the
// padding; less the track's CodecDelay.
func TestMatroskaUncountedTrackEndsWithItsLastBlock(t *testing.T) {
	flac := testfile.El(testfile.IDCodecPrivate, testfile.FLACPrivate())
	frame := mkvPacket(300, 0xF8, 0x72)
	tta := testfile.AudioTrack(1, "A_TTA1", 48000, 2, 0, testfile.Uint(testfile.IDDefaultDuration, 32000000))
	pad := testfile.Int(testfile.IDDiscardPadding, 10000000)
	for _, c := range []struct {
		name  string
		track []byte
		last  []byte
		rate  int
		want  time.Duration
	}{
		{"TTA by DefaultDuration", tta, testfile.SimpleBlock(1, 100, testfile.XiphLacing, frame, frame), 48000, 1164 * time.Millisecond},
		{"TTA by DefaultDuration, less its padding", tta,
			testfile.BlockGroup(testfile.BlockBody(1, 100, testfile.XiphLacing, frame, frame), pad), 48000, 1154 * time.Millisecond},
		{"TTA by BlockDuration", tta,
			testfile.BlockGroup(testfile.BlockBody(1, 100, testfile.NoLacing, frame), testfile.Uint(testfile.IDBlockDuration, 40), pad), 48000, 1140 * time.Millisecond},
		{"zlib-compressed FLAC by BlockDuration", testfile.AudioTrack(1, "A_FLAC", 44100, 2, 16, flac, testfile.ZlibFrames()),
			testfile.BlockGroup(testfile.BlockBody(1, 100, testfile.NoLacing, frame), testfile.Uint(testfile.IDBlockDuration, 93)), 44100, 1193 * time.Millisecond},
		{"encrypted Opus by DefaultDuration, less its CodecDelay", testfile.AudioTrack(1, "A_OPUS", 48000, 2, 0, testfile.El(testfile.IDCodecPrivate, testfile.OpusHead(312)),
			testfile.Uint(testfile.IDCodecDelay, 6500000), testfile.Uint(testfile.IDDefaultDuration, 20000000), testfile.EncryptedFrames()),
			testfile.SimpleBlock(1, 100, testfile.NoLacing, opus20), 48000, 1113500 * time.Microsecond},
	} {
		t.Run(c.name, func(t *testing.T) {
			tr := mkvTrack(t, testfile.AudioFile(0, 5000, [][]byte{c.track},
				testfile.Cluster(0, testfile.SimpleBlock(1, 0, testfile.NoLacing, frame)),
				testfile.Cluster(1000, testfile.SimpleBlock(1, 0, testfile.NoLacing, frame), c.last)))
			if want := uint64(math.Round(c.want.Seconds() * float64(c.rate))); tr.Duration != c.want || tr.TotalSamples != want {
				t.Errorf("%d samples, %v; want %d, %v", tr.TotalSamples, tr.Duration, want, c.want)
			}
		})
	}
	// Nothing times a last block of TTA that states no DefaultDuration, as ffmpeg writes it: Info
	// Duration stands.
	bare := testfile.AudioTrack(1, "A_TTA1", 48000, 2, 0)
	tr := mkvTrack(t, testfile.AudioFile(0, 1132, [][]byte{bare}, testfile.Cluster(0, testfile.SimpleBlock(1, 0, testfile.NoLacing, frame)),
		testfile.Cluster(1000, testfile.SimpleBlock(1, 100, testfile.NoLacing, frame))))
	if tr.Duration != 1132*time.Millisecond || tr.TotalSamples != 54336 {
		t.Errorf("untimed: %d samples, %v; want Info Duration's 1132 ms, 54336 samples", tr.TotalSamples, tr.Duration)
	}
}

// Info Duration is the longest track's, so where another track shares the file, a last block nothing
// times, as ffmpeg writes WMA's or TTA's, lasts as long as the spacing from the block before it gives:
// in a movie, beside a longer audio track, and up to Info Duration at most.
func TestMatroskaUntimedTrackBesideALongerOne(t *testing.T) {
	tta, opus := testfile.AudioTrack(2, "A_TTA1", 48000, 2, 0), testfile.AudioTrack(3, "A_OPUS", 48000, 2, 0, testfile.El(testfile.IDCodecPrivate, testfile.OpusHead(0)))
	var blocks, pictures, other []byte
	for i := range 10 {
		blocks = append(blocks, testfile.SimpleBlock(2, int16(i*32), testfile.NoLacing, mkvPacket(300, 0xF8, 0x72))...)
	}
	for i := range 50 {
		pictures = append(pictures, testfile.SimpleBlock(1, int16(i*40), testfile.NoLacing, make([]byte, 100))...)
		other = append(other, testfile.SimpleBlock(3, int16(i*20), testfile.NoLacing, opus20)...)
	}
	for name, c := range map[string]struct {
		info   float64
		tracks [][]byte
		blocks []byte
		want   time.Duration
	}{
		"beside a longer video":        {2000, [][]byte{mkvVideo, tta}, slices.Concat(blocks, pictures), 320 * time.Millisecond},
		"beside a longer audio track":  {1000, [][]byte{tta, opus}, slices.Concat(blocks, other), 320 * time.Millisecond},
		"beside a video ending sooner": {300, [][]byte{mkvVideo, tta}, slices.Concat(pictures[:1000], blocks), 300 * time.Millisecond},
		"alone":                        {310, [][]byte{tta}, blocks, 310 * time.Millisecond},
	} {
		doc := mustParseBytes(t, testfile.AudioFile(0, c.info, c.tracks, testfile.Cluster(0, c.blocks)))
		if tr := doc.Properties().First(); tr.Duration != c.want || tr.TotalSamples != uint64(c.want.Milliseconds()*48) {
			t.Errorf("%s: %d samples, %v; want %v", name, tr.TotalSamples, tr.Duration, c.want)
		}
	}
}

// truehdUnit is an access unit of TrueHD at 48 kHz, of one substream, tail its last bytes, opening with
// a major sync where sync.
func truehdUnit(sync bool, tail ...byte) []byte {
	b := make([]byte, 80)
	at := 4
	if sync {
		copy(b[4:], []byte{0xF8, 0x72, 0x6F, 0xBA})
		b[20], at = 1<<4, 32
	}
	b[1], b[at+1] = byte(len(b)/2), byte((len(b)-at-2)/2)
	copy(b[len(b)-len(tail):], tail)
	return b
}

// A TrueHD track is its access units, however many a block holds, less what its last one ends short by,
// and what the last of each stream joined into it does, ahead of the sync the next one opens with.
func TestMatroskaTrueHDCountsItsAccessUnits(t *testing.T) {
	first, next, last := truehdUnit(true), truehdUnit(false), truehdUnit(false, 0xD2, 0x34, 0xE0, 0x0A)
	track := testfile.AudioTrack(2, "A_TRUEHD", 48000, 2, 0)
	for name, c := range map[string]struct {
		blocks []byte
		want   uint64
	}{
		"a unit a block":        {slices.Concat(testfile.SimpleBlock(2, 0, testfile.NoLacing, first), testfile.SimpleBlock(2, 1, testfile.NoLacing, next), testfile.SimpleBlock(2, 2, testfile.NoLacing, last)), 110},
		"several a block":       {testfile.SimpleBlock(2, 0, testfile.NoLacing, slices.Concat(first, next, next, last)), 150},
		"laced":                 {testfile.SimpleBlock(2, 0, testfile.XiphLacing, first, next, next), 120},
		"two joined":            {slices.Concat(testfile.SimpleBlock(2, 0, testfile.NoLacing, first), testfile.SimpleBlock(2, 1, testfile.NoLacing, last), testfile.SimpleBlock(2, 2, testfile.NoLacing, first), testfile.SimpleBlock(2, 3, testfile.NoLacing, last)), 140},
		"two joined in a block": {testfile.SimpleBlock(2, 0, testfile.NoLacing, slices.Concat(first, last, first, next)), 150},
		"marked short midway":   {slices.Concat(testfile.SimpleBlock(2, 0, testfile.NoLacing, first), testfile.SimpleBlock(2, 1, testfile.NoLacing, last), testfile.SimpleBlock(2, 2, testfile.NoLacing, next)), 120},
		"ahead of a sync":       {slices.Concat(testfile.SimpleBlock(2, 0, testfile.NoLacing, next), testfile.SimpleBlock(2, 1, testfile.NoLacing, first)), 40},
		"a unit past its block": {slices.Concat(testfile.SimpleBlock(2, 0, testfile.NoLacing, first), testfile.SimpleBlock(2, 100, testfile.NoLacing, first[:60])), 40},
	} {
		data := testfile.AudioFile(0, 5000, [][]byte{mkvVideo, track}, testfile.Cluster(0, testfile.SimpleBlock(1, 0, testfile.NoLacing, make([]byte, 100)), c.blocks,
			testfile.SimpleBlock(1, 5000, testfile.NoLacing, make([]byte, 100))))
		if tr := mkvTrack(t, data); tr.TotalSamples != c.want {
			t.Errorf("%s: %d samples, want %d", name, tr.TotalSamples, c.want)
		}
	}
}

// AAC whose frames are not the 1024 or 960 samples a config of AAC Main, LC, SSR, LTP or scalable
// states (AAC-LD and AAC-ELD of 480 or 512, xHE-AAC) is not counted, nor timed by its
// DefaultDuration, which mkvmerge states as 1024 samples for AAC-ELD: it reads Info Duration.
func TestMatroskaLowDelayAACIsNotCountedAs1024(t *testing.T) {
	frame := mkvPacket(120, 0x21)
	for _, c := range []struct {
		name    string
		private []byte
	}{
		{"AAC-LD", []byte{0xB9, 0x95, 0x00}},        // object type 23, 48 kHz, stereo, 480-sample frames
		{"AAC-ELD", []byte{0xF8, 0xE6, 0x50, 0x00}}, // object type 39, 48 kHz, stereo, 480-sample frames
		{"xHE-AAC", []byte{0xF9, 0x46, 0x40}},       // object type 42, 48 kHz, stereo
	} {
		// 50 frames of 10 ms, five to a cluster: 500 ms.
		var clusters [][]byte
		for i := range 10 {
			clusters = append(clusters, testfile.Cluster(uint64(50*i), testfile.SimpleBlock(1, 0, testfile.NoLacing, frame),
				testfile.SimpleBlock(1, 10, testfile.NoLacing, frame), testfile.SimpleBlock(1, 20, testfile.NoLacing, frame),
				testfile.SimpleBlock(1, 30, testfile.NoLacing, frame), testfile.SimpleBlock(1, 40, testfile.NoLacing, frame)))
		}
		private := testfile.El(testfile.IDCodecPrivate, c.private)
		for _, v := range []struct {
			how   string
			track []byte
		}{
			{"with a DefaultDuration of 1024 samples", testfile.AudioTrack(1, "A_AAC", 48000, 2, 0, private, testfile.Uint(testfile.IDDefaultDuration, 21333333))},
			{"with no DefaultDuration", testfile.AudioTrack(1, "A_AAC", 48000, 2, 0, private)},
		} {
			tr := mkvTrack(t, testfile.AudioFile(0, 500, [][]byte{v.track}, clusters...))
			if tr.TotalSamples != 24000 || tr.Duration != 500*time.Millisecond {
				t.Errorf("%s %s: %d samples, %v; want 24000, 500 ms", c.name, v.how, tr.TotalSamples, tr.Duration)
			}
		}
	}
}

// Beside a video track an audio track reads as it does alone: its frames' samples, whatever its
// blocks' timestamps say of gaps between them, less its CodecDelay and every DiscardPadding, over a
// BlockDuration that leaves part of the last frame out, which a decoder plays whole. TTA, whose
// frames are not counted, runs from its first block to where its last one's BlockDuration ends it.
func TestMatroskaVideoFileReadsItsAudioAsAlone(t *testing.T) {
	opus := testfile.AudioTrack(2, "A_OPUS", 48000, 2, 0, testfile.El(testfile.IDCodecPrivate, testfile.OpusHead(312)),
		testfile.Uint(testfile.IDCodecDelay, 6500000))
	ac3 := testfile.AudioTrack(2, "A_AC3", 48000, 2, 0, testfile.Uint(testfile.IDCodecDelay, uint64(mkvNs(256, 48000))))
	eac3 := testfile.AudioTrack(2, "A_EAC3", 48000, 2, 0)
	tta := testfile.AudioTrack(2, "A_TTA1", 48000, 2, 0)
	vorbis := testfile.AudioTrack(2, "A_VORBIS", 48000, 2, 0, testfile.El(testfile.IDCodecPrivate, vorbisPrivate()))
	frame, sync, long, short := make([]byte, 2000), mkvPacket(768, 0x0B, 0x77), mkvPacket(30, 0x02), mkvPacket(20, 0x00)
	eac3Frame := mkvPacket(768, eac3Head...)
	block := func(ts int16, frames ...[]byte) []byte {
		return testfile.SimpleBlock(2, ts, testfile.XiphLacing, frames...)
	}
	short16 := func(frame []byte) []byte {
		return testfile.BlockGroup(testfile.BlockBody(2, 480, testfile.NoLacing, frame), testfile.Uint(testfile.IDBlockDuration, 16))
	}
	for _, c := range []struct {
		name          string
		audio         []byte
		first, second []byte
		last          []byte // 480 ms in, behind a gap, or where nil, one alone in the last cluster
		want          uint64
	}{
		{"Opus", opus, block(0, opus20), block(20, opus20),
			testfile.BlockGroup(testfile.BlockBody(2, 480, testfile.NoLacing, opus40), testfile.Int(testfile.IDDiscardPadding, 13500000)),
			4*960 - 312 - 648},
		{"AC-3", ac3, block(0, sync), block(32, sync), short16(sync), 3*1536 - 256},
		{"E-AC-3", eac3, block(0, eac3Frame), block(32, eac3Frame), short16(eac3Frame), 3 * 1536},
		{"TTA, its span", tta, block(0, sync), block(32, sync), short16(sync), 496 * 48},
		{"Vorbis", vorbis, block(0, long), block(3, long), block(480, long), 2 * 1024},
		{"Vorbis laced", vorbis, block(0, long, short), block(12, long, short), nil, 4*576 + 1024},
	} {
		t.Run(c.name, func(t *testing.T) {
			var tail []byte
			if c.last == nil {
				tail = testfile.SimpleBlock(2, 0, testfile.XiphLacing, long, long)
			}
			picture := func(ts int16) []byte { return testfile.SimpleBlock(1, ts, testfile.NoLacing, frame) }
			movie := testfile.AudioFile(0, 2000, [][]byte{mkvVideo, c.audio},
				testfile.Cluster(0, picture(0), c.first, c.second, picture(40), c.last), testfile.Cluster(1000, picture(0), tail, picture(40)))
			alone := testfile.AudioFile(0, 2000, [][]byte{c.audio}, testfile.Cluster(0, c.first, c.second, c.last), testfile.Cluster(1000, tail))
			for name, data := range map[string][]byte{"beside video": movie, "alone": alone} {
				if tr := mkvTrack(t, data); tr.TotalSamples != c.want || tr.Duration != core.SamplesToDuration(c.want, 48000) {
					t.Errorf("%s: %d samples, %v; want %d", name, tr.TotalSamples, tr.Duration, c.want)
				}
			}
		})
	}
}

// mkvVideo is the video track, number 1, of the movies built here.
var mkvVideo = testfile.El(testfile.IDTrackEntry, testfile.Uint(testfile.IDTrackNumber, 1),
	testfile.Uint(testfile.IDTrackType, testfile.TrackVideo), testfile.El(testfile.IDCodecID, []byte("V_VP9")))

// mkvMovie is a movie of mkvVideo and the audio track, number 2, in clusters of a second that each
// open with two video blocks of size bytes. block makes the audio's ith block, at ms[i]
// milliseconds, from its timecode in its cluster.
func mkvMovie(audio []byte, ms []int64, size int, block func(i int, timecode int16) []byte) []byte {
	bodies := make([][]byte, ms[len(ms)-1]/1000+1)
	for c := range bodies {
		bodies[c] = slices.Concat(testfile.SimpleBlock(1, 0, testfile.NoLacing, make([]byte, size)),
			testfile.SimpleBlock(1, 40, testfile.NoLacing, make([]byte, size)))
	}
	for i, at := range ms {
		c := at / 1000
		bodies[c] = append(bodies[c], block(i, int16(at-1000*c))...)
	}
	clusters := make([][]byte, len(bodies))
	for c, b := range bodies {
		clusters[c] = testfile.Cluster(uint64(1000*c), b)
	}
	return testfile.AudioFile(0, 0, [][]byte{mkvVideo, audio}, clusters...)
}

// mkvStamps is n block timestamps in milliseconds as ffmpeg writes them: block i starts i frames of
// frame samples at rate into the stream, less delay samples, rounded, then moved by offset.
func mkvStamps(n, frame, delay, rate int, offset int64) []int64 {
	out := make([]int64, n)
	for i := range out {
		out[i] = int64(math.Round(float64(i*frame-delay)*1000/float64(rate))) + offset
	}
	return out
}

// A movie's audio reads its frames, whatever its blocks' timestamps: less its CodecDelay and every
// DiscardPadding, one in the middle among them. Shapes ffmpeg and mkvmerge write: Opus merged by
// stream copy, as yt-dlp merges, which moves its blocks 7 ms on; AAC from 0 with a CodecDelay of a
// frame; MP3 laced eight frames a block; E-AC-3 moved 5 ms on by the same merge; DTS; Vorbis, whose
// packets vary; PCM; Opus first seen 20 clusters past the video; and movies appended to each other,
// each part's last block padded and a gap ahead of the next.
func TestMatroskaMovieAudioReadsItsFrames(t *testing.T) {
	codecPrivate := func(b []byte) []byte { return testfile.El(testfile.IDCodecPrivate, b) }
	delay := func(n, rate int) []byte { return testfile.Uint(testfile.IDCodecDelay, uint64(mkvNs(n, rate))) }
	opus := testfile.AudioTrack(2, "A_OPUS", 48000, 2, 0, codecPrivate(testfile.OpusHead(312)), testfile.Uint(testfile.IDCodecDelay, 6500000))
	frames := func(frame []byte, lacing testfile.Lacing, n int) func(int, int16) []byte {
		return func(_ int, tc int16) []byte { return testfile.SimpleBlock(2, tc, lacing, mkvFrames(n, frame)...) }
	}
	padded := func(i int, tc int16, last ...int) []byte { // Opus blocks, those at last padded
		if slices.Contains(last, i) {
			return testfile.BlockGroup(testfile.BlockBody(2, tc, testfile.NoLacing, opus20), testfile.Int(testfile.IDDiscardPadding, 13500000))
		}
		return testfile.SimpleBlock(2, tc, testfile.NoLacing, opus20)
	}
	mp3 := mkvPacket(417, mp3Head...)
	joined := slices.Concat(mkvStamps(51, 960, 312, 48000, 14), mkvStamps(51, 960, 0, 48000, 1033), mkvStamps(51, 960, 0, 48000, 2100))
	for _, c := range []struct {
		name  string
		audio []byte
		ms    []int64
		block func(int, int16) []byte
		rate  int
		want  uint64
	}{
		{"Opus from 7 ms, padding off its last block", opus, mkvStamps(51, 960, 312, 48000, 14),
			func(i int, tc int16) []byte { return padded(i, tc, 50) }, 48000, 51*960 - 312 - 648},
		{"Opus joined in three parts", opus, joined,
			func(i int, tc int16) []byte { return padded(i, tc, 50, 101, 152) }, 48000, 3*51*960 - 312 - 3*648},
		{"Opus first seen 20 clusters on", opus, mkvStamps(50, 960, 312, 48000, 20014), frames(opus20, testfile.NoLacing, 1), 48000, 50*960 - 312},
		{"AAC from 0, its CodecDelay off", testfile.AudioTrack(2, "A_AAC", 44100, 2, 0, codecPrivate([]byte{0x12, 0x10}), delay(1024, 44100)),
			mkvStamps(45, 1024, 1024, 44100, 23), frames(mkvPacket(200, 0x21), testfile.NoLacing, 1), 44100, 45*1024 - 1024},
		{"MP3 laced eight frames a block", testfile.AudioTrack(2, "A_MPEG/L3", 44100, 2, 0), mkvStamps(11, 8*1152, 0, 44100, 0),
			func(i int, tc int16) []byte {
				if i == 10 {
					return testfile.SimpleBlock(2, tc, testfile.EBMLLacing, mkvFrames(3, mp3)...)
				}
				return testfile.SimpleBlock(2, tc, testfile.EBMLLacing, mkvFrames(8, mp3)...)
			}, 44100, 83 * 1152},
		{"E-AC-3 from 5 ms, its CodecDelay off", testfile.AudioTrack(2, "A_EAC3", 48000, 2, 0, delay(256, 48000)),
			mkvStamps(40, 1536, 256, 48000, 10), frames(mkvPacket(768, eac3Head...), testfile.NoLacing, 1), 48000, 40*1536 - 256},
		{"DTS", testfile.AudioTrack(2, "A_DTS", 48000, 2, 0), mkvStamps(100, 512, 0, 48000, 0),
			frames(mkvPacket(1884, dtsHead...), testfile.NoLacing, 1), 48000, 100 * 512},
		{"Vorbis, a short packet in five", testfile.AudioTrack(2, "A_VORBIS", 44100, 2, 0, codecPrivate(vorbisPrivate())), mkvStamps(60, 800, 0, 44100, 7),
			func(i int, tc int16) []byte {
				if i%5 == 4 {
					return testfile.SimpleBlock(2, tc, testfile.NoLacing, mkvPacket(20, 0x00))
				}
				return testfile.SimpleBlock(2, tc, testfile.NoLacing, mkvPacket(30, 0x02))
			}, 44100, 59*1024 - 23*448}, // a long packet and a short one play 576 between them
		{"PCM, its last block short", testfile.AudioTrack(2, "A_PCM/INT/LIT", 44100, 2, 16), mkvStamps(44, 1024, 0, 44100, 0),
			func(i int, tc int16) []byte {
				if i == 43 {
					return testfile.SimpleBlock(2, tc, testfile.NoLacing, make([]byte, 4*68))
				}
				return testfile.SimpleBlock(2, tc, testfile.NoLacing, make([]byte, 4*1024))
			}, 44100, 43*1024 + 68},
	} {
		t.Run(c.name, func(t *testing.T) {
			tr := mkvTrack(t, mkvMovie(c.audio, c.ms, 100, c.block))
			if tr.SampleRate != c.rate || tr.TotalSamples != c.want || tr.Duration != core.SamplesToDuration(c.want, c.rate) {
				t.Errorf("%d Hz, %d samples, %v; want %d Hz, %d samples", tr.SampleRate, tr.TotalSamples, tr.Duration, c.rate, c.want)
			}
		})
	}
}

// Tracks behind the clusters, where mkvpropedit moves them once an edit outgrows their place, are as
// if ahead of them: an audio file and a movie read their frames, whatever stands between the
// clusters, and clusters of unknown size, as a live stream's, too.
func TestMatroskaTracksBehindTheClusters(t *testing.T) {
	opus := testfile.AudioTrack(2, "A_OPUS", 48000, 2, 0, testfile.El(testfile.IDCodecPrivate, testfile.OpusHead(312)))
	block := func(ts int16, padding int64) []byte {
		body := testfile.BlockBody(2, ts, testfile.NoLacing, opus40)
		return testfile.BlockGroup(body, testfile.Int(testfile.IDDiscardPadding, padding))
	}
	picture := testfile.SimpleBlock(1, 0, testfile.NoLacing, make([]byte, 500))
	clusters := func(el func(uint64, ...[]byte) []byte) [][]byte {
		var out [][]byte
		for i := range 30 {
			padding := int64(0)
			if i%10 == 9 {
				padding = 1000000 // 48 samples
			}
			out = append(out, el(testfile.IDCluster, testfile.Uint(testfile.IDTimestamp, uint64(100*i)), picture, block(0, padding), picture))
		}
		return out
	}
	const want = 30*2*960 - 3*48 - 312
	info := testfile.El(testfile.IDInfo, testfile.Float(testfile.IDDuration, 2940))
	cues := testfile.El(testfile.IDCues, testfile.El(testfile.IDCuePoint, testfile.Uint(0xB3, 0)))
	audio, movie := testfile.El(testfile.IDTracks, opus), testfile.El(testfile.IDTracks, mkvVideo, opus)
	file := func(parts ...[]byte) []byte {
		return slices.Concat(testfile.EBMLHeader("matroska"), testfile.El(testfile.IDSegment, info, slices.Concat(parts...)))
	}
	sized, live := clusters(testfile.El), clusters(testfile.ElUnknown)
	for name, data := range map[string][]byte{
		"audio, ahead":                   file(audio, slices.Concat(sized...)),
		"audio, behind":                  file(slices.Concat(sized...), audio),
		"movie, behind":                  file(slices.Concat(sized...), movie),
		"movie, behind, Cues between":    file(slices.Concat(sized[:10]...), cues, slices.Concat(sized[10:]...), movie, cues),
		"movie, between":                 file(slices.Concat(sized[:20]...), movie, slices.Concat(sized[20:]...)),
		"movie, behind, of unknown size": file(slices.Concat(live...), movie),
	} {
		if tr := mkvTrack(t, data); tr.TotalSamples != want || tr.Duration != core.SamplesToDuration(want, 48000) {
			t.Errorf("%s: %d samples, %v; want %d", name, tr.TotalSamples, tr.Duration, want)
		}
	}
}

// A movie's walk reads its blocks' headers and the audio, not the pictures it can step over: of 256
// KiB pictures a small part, and nothing twice of smaller ones, read as they come, nor of an audio
// file. A movie with no audio track is not walked.
func TestMatroskaWalkReadsWhatItNeeds(t *testing.T) {
	opus := testfile.AudioTrack(2, "A_OPUS", 48000, 2, 0, testfile.El(testfile.IDCodecPrivate, testfile.OpusHead(312)))
	block := func(_ int, tc int16) []byte { return testfile.SimpleBlock(2, tc, testfile.NoLacing, opus20) }
	alone := make([][]byte, 40)
	for i := range alone {
		alone[i] = testfile.Cluster(uint64(1000*i), bytes.Repeat(testfile.SimpleBlock(2, 0, testfile.NoLacing, make([]byte, 400)), 50))
	}
	for _, c := range []struct {
		name string
		data []byte
		most float64 // of the file
	}{
		{"pictures of 256 KiB", mkvMovie(opus, mkvStamps(20*50, 960, 0, 48000, 0), 256<<10, block), 0.1},
		{"pictures of 32 KiB", mkvMovie(opus, mkvStamps(100*50, 960, 0, 48000, 0), 32<<10, block), 1.1},
		{"pictures of 32 KiB and no audio", testfile.AudioFile(0, 0, [][]byte{mkvVideo}, bytes.Repeat(testfile.Cluster(0,
			testfile.SimpleBlock(1, 0, testfile.NoLacing, make([]byte, 32<<10))), 100)), 0.01},
		{"audio alone", testfile.AudioFile(0, 0, [][]byte{opus}, alone...), 1.1},
		{"Tracks behind a run of clusters, twice over", slices.Concat(testfile.EBMLHeader("matroska"), testfile.El(testfile.IDSegment,
			slices.Concat(alone...), bytes.Repeat(testfile.El(testfile.IDTracks, opus), 50))), 1.1},
	} {
		src := &countingBytes{ReaderAtSized: wl.BytesSource(c.data)}
		if _, err := wl.Parse(context.Background(), src); err != nil {
			t.Fatal(err)
		}
		if most := int64(c.most * float64(len(c.data))); src.bytes > most {
			t.Errorf("%s: %d bytes read of %d, want at most %d", c.name, src.bytes, len(c.data), most)
		}
	}
}

// The walk of a movie takes the same memory however long it is: no allocation for a block, of which a
// film with TrueHD holds eight million.
func TestMatroskaWalkAllocatesNothingForABlock(t *testing.T) {
	track := testfile.AudioTrack(2, "A_TRUEHD", 48000, 2, 0)
	allocs := func(units int) float64 {
		blocks := testfile.SimpleBlock(2, 0, testfile.NoLacing, truehdUnit(true))
		for range units {
			blocks = append(blocks, testfile.SimpleBlock(2, 1, testfile.NoLacing, truehdUnit(false))...)
			blocks = append(blocks, testfile.SimpleBlock(2, 1, testfile.XiphLacing, truehdUnit(false), truehdUnit(true))...)
		}
		data := testfile.AudioFile(0, 0, [][]byte{mkvVideo, track}, testfile.Cluster(0, blocks))
		return testing.AllocsPerRun(3, func() {
			if _, err := wl.Parse(context.Background(), wl.BytesSource(data)); err != nil {
				t.Fatal(err)
			}
		})
	}
	if few, many := allocs(100), allocs(5000); many-few > 100 {
		t.Errorf("%.0f allocations for 200 blocks, %.0f for 10,000", few, many)
	}
}

// A video track of one block, the cover art ffmpeg copies from an MP3 into Matroska, leaves the audio
// reading its frames.
func TestMatroskaCoverArtTrackLeavesTheWalkExact(t *testing.T) {
	cover := testfile.El(testfile.IDTrackEntry, testfile.Uint(testfile.IDTrackNumber, 2), testfile.Uint(testfile.IDTrackType, testfile.TrackVideo),
		testfile.El(testfile.IDCodecID, []byte("V_MJPEG")))
	opus := testfile.AudioTrack(1, "A_OPUS", 48000, 2, 0, testfile.El(testfile.IDCodecPrivate, testfile.OpusHead(312)))
	data := testfile.AudioFile(0, 999, [][]byte{opus, cover},
		testfile.Cluster(0, testfile.SimpleBlock(2, 0, testfile.NoLacing, testfile.JPEG()), testfile.SimpleBlock(1, 0, testfile.NoLacing, opus40)),
		testfile.Cluster(500, testfile.SimpleBlock(1, 0, testfile.NoLacing, opus20)))
	if tr := mkvTrack(t, data); tr.TotalSamples != 3*960-312 {
		t.Errorf("%d samples, %v; want the frames' %d", tr.TotalSamples, tr.Duration, 3*960-312)
	}
}

// A file cut short reads what it holds, never more than its Info Duration: a track no block of which
// the file holds reads nothing, and an untimed last block, as ffmpeg writes TTA, ends where the
// spacing from the block before it puts it, beside video too, that block in the cluster ahead, but
// not past Info Duration.
func TestMatroskaCutFileReadsNoInfoDuration(t *testing.T) {
	frame := mkvPacket(300, 0xF8, 0x72)
	tta := testfile.AudioTrack(2, "A_TTA1", 48000, 2, 0)
	video := testfile.El(testfile.IDTrackEntry, testfile.Uint(testfile.IDTrackNumber, 1), testfile.Uint(testfile.IDTrackType, testfile.TrackVideo),
		testfile.El(testfile.IDCodecID, []byte("V_VP9")))
	blocks := func(withVideo bool) []byte {
		var out []byte
		for i := range 10 {
			if withVideo {
				out = append(out, testfile.SimpleBlock(1, int16(i*32), testfile.NoLacing, make([]byte, 100))...)
			}
			out = append(out, testfile.SimpleBlock(2, int16(i*32), testfile.NoLacing, frame)...)
		}
		return out
	}
	for _, withVideo := range []bool{false, true} {
		tracks := [][]byte{tta}
		if withVideo {
			tracks = [][]byte{video, tta}
		}
		data := testfile.AudioFile(0, 5000, tracks, testfile.Cluster(0, blocks(withVideo)))
		doc := mustParseBytes(t, data[:len(data)-100]) // inside the last block: nine whole, the ninth at 256 ms
		if tr := doc.Properties().First(); tr.Duration != 288*time.Millisecond || tr.TotalSamples != 13824 || !hasWarning(doc, wl.WarnTruncatedAudio) {
			t.Errorf("video %v: %d samples, %v, warnings %v; want 288 ms, 13824 samples, truncated-audio", withVideo, tr.TotalSamples, tr.Duration, doc.Warnings())
		}
	}
	// The last block alone in its cluster, a video block behind it cut: the block before it is in the
	// cluster ahead.
	data := testfile.AudioFile(0, 5000, [][]byte{video, tta}, testfile.Cluster(0, blocks(true)),
		testfile.Cluster(320, testfile.SimpleBlock(2, 0, testfile.NoLacing, frame), testfile.SimpleBlock(1, 0, testfile.NoLacing, make([]byte, 100))))
	if tr := mkvTrack(t, data[:len(data)-50]); tr.Duration != 352*time.Millisecond || tr.TotalSamples != 16896 {
		t.Errorf("alone in its cluster: %d samples, %v; want 352 ms, 16896 samples", tr.TotalSamples, tr.Duration)
	}
	// Cut behind its clusters, in Cues ffmpeg writes there: every block is whole, and the spacing
	// from the block before would run the short last one past the Info Duration that ends it.
	cues := testfile.El(testfile.IDCues, testfile.El(testfile.IDCuePoint, testfile.Uint(0xB3, 0)))
	data = testfile.AudioFile(0, 300, [][]byte{tta}, testfile.Cluster(0, blocks(false)), cues)
	if tr := mkvTrack(t, data[:len(data)-1]); tr.Duration != 300*time.Millisecond || tr.TotalSamples != 14400 {
		t.Errorf("cut behind the clusters: %d samples, %v; want Info Duration's 300 ms, 14400 samples", tr.TotalSamples, tr.Duration)
	}
	// Cut ahead of its first cluster: the file holds no audio.
	data = opusFile(false)
	doc := mustParseBytes(t, data[:bytes.Index(data, testfile.IDBytes(testfile.IDCluster))+3])
	if tr := doc.Properties().First(); tr.Duration != 0 || tr.TotalSamples != 0 || !hasWarning(doc, wl.WarnNoAudioFrames) {
		t.Errorf("cut ahead of the clusters: %d samples, %v, warnings %v; want none, no-audio", tr.TotalSamples, tr.Duration, doc.Warnings())
	}
}

// The block walk reads each byte of the clusters about once, in time linear in their size: 32 MiB
// of SimpleBlocks of a 40-byte Opus packet, about 630,000 of them, in clusters of 1 MiB, then in one
// cluster of unknown size as a live stream writes it. Measured here: about 65 ms, and 110 ms of
// unknown size, reading 1.0 and 1.3 times the file (0.65 s and 0.8 s under the race detector);
// walking each cluster again from its start for every block, quadratic, took 325 s for the clusters
// of 1 MiB. The bound is 10 s.
func TestMatroskaBlockWalkIsLinear(t *testing.T) {
	track := testfile.AudioTrack(1, "A_OPUS", 48000, 2, 0, testfile.El(testfile.IDCodecPrivate, testfile.OpusHead(312)))
	const size, perCluster = 32 << 20, 1 << 20
	block := testfile.SimpleBlock(1, 0, testfile.NoLacing, opus20)
	n := size / len(block)
	body := bytes.Repeat(block, perCluster/len(block))
	var clusters [][]byte
	for at := 0; at < n*len(block); at += len(body) {
		clusters = append(clusters, testfile.Cluster(uint64(at/len(block)*20), body))
	}
	sized := testfile.AudioFile(0, 0, [][]byte{track}, clusters...)
	live := slices.Concat(testfile.EBMLHeader("webm"), testfile.ElUnknown(testfile.IDSegment, testfile.El(testfile.IDTracks, track),
		testfile.ElUnknown(testfile.IDCluster, testfile.Uint(testfile.IDTimestamp, 0), bytes.Repeat(block, n))))
	for name, data := range map[string][]byte{"sized clusters": sized, "one unknown-size cluster": live} {
		src := &countingBytes{ReaderAtSized: wl.BytesSource(data)}
		start := time.Now()
		doc, err := wl.Parse(context.Background(), src)
		took := time.Since(start)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		blocks := uint64(bytes.Count(data, block))
		if tr := doc.Properties().First(); tr.TotalSamples != blocks*960-312 || took > 10*time.Second || src.bytes > 3*int64(len(data)) {
			t.Errorf("%s: %d samples in %s, %d bytes read of %d; want %d within 10 s, each byte read about once",
				name, tr.TotalSamples, took, src.bytes, len(data), blocks*960-312)
		}
	}
}

// countingBytes counts the reads a parse makes of its source and the bytes they take.
type countingBytes struct {
	wl.ReaderAtSized
	reads, bytes int64
}

func (s *countingBytes) ReadAt(p []byte, off int64) (int, error) {
	s.reads++
	s.bytes += int64(len(p))
	return s.ReaderAtSized.ReadAt(p, off)
}

// ffmpeg's Matroska and WebM files read the samples ffmpeg decodes from them: Opus by libopus and
// by ffmpeg's own encoder, Vorbis, FLAC, and WebM written to a pipe, which states no Duration. Of
// its MP3 and AAC files ffmpeg also plays the CodecDelay, which reads off.
func TestDifferentialMatroskaLength(t *testing.T) {
	requireTool(t, "ffmpeg")
	requireTool(t, "ffprobe")
	dir := t.TempDir()
	input := []string{"-f", "lavfi", "-i", "sine=f=440:r=44100:d=0.5", "-ac", "2"}
	for _, c := range []struct {
		name, file string
		args       []string
		delayed    bool
	}{
		{"libopus", "opus.webm", []string{"-c:a", "libopus"}, false},
		{"ffmpeg's Opus", "opus.mka", []string{"-c:a", "opus", "-strict", "-2"}, false},
		{"libvorbis", "vorbis.webm", []string{"-c:a", "libvorbis"}, false},
		{"FLAC", "flac.mka", []string{"-c:a", "flac"}, false},
		{"libmp3lame", "mp3.mka", []string{"-c:a", "libmp3lame"}, true},
		{"AAC", "aac.mka", []string{"-c:a", "aac"}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			path := ffmpegEncode(t, filepath.Join(dir, c.file), append(slices.Clone(input), c.args...)...)
			want := ffmpegDecodedSamples(t, path, 2)
			if c.delayed {
				want -= ffprobeInitialPadding(t, path)
			}
			if got := mustParseFile(t, path).Properties().First().TotalSamples; got != uint64(want) {
				t.Errorf("TotalSamples %d, want %d", got, want)
			}
		})
	}
	// ffmpeg's muxer writes a Vorbis stream's end trim, copied from Ogg, as DiscardPadding over what
	// the last packet holds where the stream is short: there its decoder leaves it on.
	for _, c := range []struct {
		name string
		args []string
	}{
		{"Vorbis copied from Ogg", []string{"-f", "lavfi", "-i", "sine=f=440:r=44100:d=0.5", "-ac", "2"}},
		{"Vorbis copied from Ogg, padding over its last packet", []string{"-f", "lavfi", "-i", "sine=f=440:r=8000:d=0.25", "-ac", "1"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			ogg := ffmpegEncode(t, filepath.Join(dir, "copy.ogg"), append(slices.Clone(c.args), "-c:a", "libvorbis")...)
			path := ffmpegEncode(t, filepath.Join(dir, "copy.mka"), "-i", ogg, "-c", "copy")
			tr := mustParseFile(t, path).Properties().First()
			if want := ffmpegDecodedSamples(t, path, tr.Channels); tr.TotalSamples != uint64(want) {
				t.Errorf("TotalSamples %d, want %d", tr.TotalSamples, want)
			}
		})
	}
	// E-AC-3 and DTS read their frames' samples less the CodecDelay the file states (256 for E-AC-3
	// from ffmpeg 8, none for DTS), which ffmpeg plays.
	for _, c := range []struct{ name, file string }{{"eac3", "eac3.mka"}, {"dca", "dts.mka"}} {
		t.Run(c.name, func(t *testing.T) {
			path := ffmpegEncode(t, filepath.Join(dir, c.file), "-f", "lavfi", "-i", "sine=f=440:r=48000:d=1", "-ac", "2",
				"-c:a", c.name, "-strict", "-2")
			want := ffmpegDecodedSamples(t, path, 2) - ffprobeInitialPadding(t, path)
			if got := mustParseFile(t, path).Properties().First().TotalSamples; got != uint64(want) {
				t.Errorf("TotalSamples %d, want %d", got, want)
			}
		})
	}
	t.Run("libopus to a pipe", func(t *testing.T) {
		piped, err := exec.Command("ffmpeg", slices.Concat([]string{"-hide_banner", "-loglevel", "error"}, input,
			[]string{"-c:a", "libopus", "-f", "webm", "pipe:1"})...).Output()
		if err != nil {
			t.Fatalf("ffmpeg to a pipe: %v", err)
		}
		path := filepath.Join(dir, "pipe.webm")
		if err := os.WriteFile(path, piped, 0o644); err != nil {
			t.Fatal(err)
		}
		doc := mustParseFile(t, path)
		if got, want := doc.Properties().First().TotalSamples, ffmpegDecodedSamples(t, path, 2); got != uint64(want) || hasWarning(doc, wl.WarnTruncatedAudio) {
			t.Errorf("TotalSamples %d, warnings %v; want %d, no truncated-audio", got, doc.Warnings(), want)
		}
	})
}

// An ffmpeg file with a video track reads the samples ffmpeg decodes less the CodecDelay the file
// states where ffmpeg plays it rather than trims it, as it trims Opus's. Among them yt-dlp's merges of
// a VP9 WebM and an audio one by stream copy, and a movie joined to itself by ffmpeg's concat demuxer,
// whose parts' timestamps leave a gap.
func TestDifferentialMatroskaVideoLength(t *testing.T) {
	requireTool(t, "ffmpeg")
	requireTool(t, "ffprobe")
	dir := t.TempDir()
	video := []string{"-f", "lavfi", "-i", "testsrc2=s=64x36:r=10:d=2"}
	check := func(t *testing.T, path string, delayed bool) {
		t.Helper()
		tr := mustParseFile(t, path).Properties().First()
		want := ffmpegDecodedSamples(t, path, tr.Channels)
		if delayed {
			want -= ffprobeInitialPadding(t, path)
		}
		if tr.TotalSamples != uint64(want) {
			t.Errorf("TotalSamples %d, want %d", tr.TotalSamples, want)
		}
	}
	for _, c := range []struct {
		codec   string
		args    []string
		rate    int
		delayed bool
	}{
		{"libopus", []string{"-c:a", "libopus"}, 48000, false},
		{"libvorbis", []string{"-c:a", "libvorbis"}, 48000, false},
		{"flac", []string{"-c:a", "flac"}, 44100, false},
		{"pcm_s16le", []string{"-c:a", "pcm_s16le"}, 44100, false},
		{"libmp3lame", []string{"-c:a", "libmp3lame"}, 44100, true},
		{"aac", []string{"-c:a", "aac", "-b:a", "24k"}, 44100, true},
		{"ac3", []string{"-c:a", "ac3"}, 48000, true},
		{"eac3", []string{"-c:a", "eac3"}, 48000, true},
		{"dca", []string{"-c:a", "dca", "-strict", "-2"}, 48000, true},
	} {
		t.Run(c.codec, func(t *testing.T) {
			t.Parallel()
			check(t, ffmpegEncode(t, filepath.Join(dir, c.codec+".mkv"), slices.Concat(video,
				[]string{"-f", "lavfi", "-i", "sine=f=440:r=" + strconv.Itoa(c.rate) + ":d=2.013", "-c:v", "libx264", "-preset", "ultrafast"}, c.args)...), c.delayed)
		})
	}
	// Beside a longer video, whose length Info Duration is.
	for _, c := range []struct {
		codec string
		rate  int
		args  []string
	}{
		{"truehd", 44100, []string{"-bits_per_raw_sample:a", "24", "-sample_fmt:a", "s32"}},
		{"truehd", 96000, []string{"-bits_per_raw_sample:a", "24", "-sample_fmt:a", "s32"}},
		{"mlp", 44100, []string{"-bits_per_raw_sample:a", "24", "-sample_fmt:a", "s32"}},
		{"alac", 44100, nil},
		{"wavpack", 44100, nil},
		{"wmav1", 44100, nil},
		{"wmav2", 22050, nil},
	} {
		t.Run(fmt.Sprintf("%s at %d Hz, a longer video", c.codec, c.rate), func(t *testing.T) {
			t.Parallel()
			path := ffmpegEncode(t, filepath.Join(dir, fmt.Sprintf("longer-%s-%d.mkv", c.codec, c.rate)), slices.Concat(video,
				[]string{"-f", "lavfi", "-i", "sine=f=440:r=" + strconv.Itoa(c.rate) + ":d=1.513", "-c:v", "libx264", "-preset", "ultrafast", "-c:a", c.codec, "-strict", "-2"}, c.args)...)
			check(t, path, false)
		})
	}
	// Windows' WMA, as a WMV or a WMA file copied to Matroska holds it.
	for _, path := range []string{windowsWMA, proWMA, proTrimWMA} {
		t.Run(filepath.Base(path)+" copied", func(t *testing.T) {
			t.Parallel()
			check(t, ffmpegEncode(t, filepath.Join(dir, filepath.Base(path)+".mkv"), slices.Concat(video,
				[]string{"-i", path, "-c:v", "libx264", "-preset", "ultrafast", "-c:a", "copy"})...), false)
		})
	}
	// Copied from the middle of a DVD's program stream, whose first packet there opens inside a frame.
	for _, codec := range []string{"mp2", "libmp3lame", "ac3", "dca"} {
		t.Run(codec+" copied from a cut VOB", func(t *testing.T) {
			t.Parallel()
			vob := readFixture(t, ffmpegEncode(t, filepath.Join(dir, codec+".vob"), "-f", "lavfi", "-i", "testsrc2=s=64x36:r=25:d=4",
				"-f", "lavfi", "-i", "sine=f=440:r=48000:d=4", "-c:v", "mpeg2video", "-c:a", codec, "-strict", "-2", "-ac", "2", "-f", "vob"))
			cut := filepath.Join(dir, codec+"-cut.vob")
			if err := os.WriteFile(cut, vob[len(vob)/3:], 0o644); err != nil {
				t.Fatal(err)
			}
			check(t, ffmpegEncode(t, filepath.Join(dir, codec+"-cut.mka"), "-i", cut, "-map", "0:a", "-c", "copy"), false)
		})
	}
	t.Run("yt-dlp merges", func(t *testing.T) {
		t.Parallel()
		v := ffmpegEncode(t, filepath.Join(dir, "yt-v.webm"), slices.Concat(video,
			[]string{"-c:v", "libvpx-vp9", "-b:v", "20k", "-deadline", "realtime", "-cpu-used", "8"})...)
		for _, codec := range []string{"libopus", "libvorbis"} {
			a := ffmpegEncode(t, filepath.Join(dir, "yt-"+codec+".webm"), "-f", "lavfi", "-i", "sine=f=440:r=48000:d=2.013", "-c:a", codec)
			check(t, ffmpegEncode(t, filepath.Join(dir, "yt."+codec+".webm"), "-i", v, "-i", a, "-map", "0:v", "-map", "1:a", "-c", "copy"), false)
		}
	})
	t.Run("concat join", func(t *testing.T) {
		t.Parallel()
		part := ffmpegEncode(t, filepath.Join(dir, "part.mkv"), "-f", "lavfi", "-i", "testsrc2=s=64x36:r=10:d=1",
			"-f", "lavfi", "-i", "sine=f=440:r=48000:d=1.013", "-c:v", "libx264", "-preset", "ultrafast", "-c:a", "libopus")
		list := filepath.Join(dir, "parts.txt")
		if err := os.WriteFile(list, []byte("file '"+filepath.Base(part)+"'\nfile '"+filepath.Base(part)+"'\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		check(t, ffmpegEncode(t, filepath.Join(dir, "joined.mkv"), "-f", "concat", "-i", list, "-c", "copy"), false)
	})
}

// ffprobeInitialPadding is the CodecDelay ffmpeg reads from a file's first audio track, in samples.
func ffprobeInitialPadding(t *testing.T, path string) int {
	t.Helper()
	out, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "a:0", "-show_entries", "stream=initial_padding",
		"-of", "csv=p=0", path).Output()
	if err != nil {
		t.Fatalf("ffprobe %s: %v", path, err)
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		t.Fatalf("ffprobe %s: initial padding %q: %v", path, out, err)
	}
	return n
}

package waxlabel_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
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
	"github.com/colespringer/waxlabel/internal/testfile"
	"github.com/colespringer/waxlabel/waxerr"
)

// The fragmented files below are built as ffmpeg 8 lays out one second of a 440 Hz sine, mono, in
// each of its fragmented recipes: frag_keyframe+empty_moov, with delay_moov, a hybrid of a sample
// table and two fragments, -frag_duration 300000 with default_base_moof, MP3, Opus and ismv.

// mp4AACEntry is the stsd ffmpeg writes for mono AAC-LC at 44.1 kHz.
func mp4AACEntry() []byte {
	return testfile.MP4Stsd(testfile.MP4StsdEntry("mp4a", 1, 16, 44100, testfile.MP4EsdsShort([]byte{0x12, 0x08})))
}

// mp4Frames is the durations of n frames of d each, the last of last.
func mp4Frames(n, d, last int) []int {
	return append(slices.Repeat([]int{d}, n-1), last)
}

// mp4Sizes is the sizes of n samples, varied as an encoder's are.
func mp4Sizes(n int) []int {
	sizes := make([]int, n)
	for i := range sizes {
		sizes[i] = 150 + i*37%60
	}
	return sizes
}

// mp4Sum is the sum of a list.
func mp4Sum(list []int) int {
	n := 0
	for _, v := range list {
		n += v
	}
	return n
}

// mp4FragFile is a fragmented file of one sound track whose moov holds the stsd, mdhd and edts,
// empty sample tables and the trex defaults, followed by the fragments.
func mp4FragFile(stsd, mdhd, edts []byte, defaultDuration, defaultSize int, frags ...func(at int) []byte) []byte {
	trak := func(int) []byte { return testfile.MP4SoundTrack(stsd, mdhd, edts, nil, 0, nil) }
	return testfile.MP4MoovFirst(1000, trak, testfile.MP4Mvex(defaultDuration, defaultSize), nil, frags...)
}

// mp4TfhdFFmpeg is the tfhd flags of ffmpeg's frag_keyframe output: the base data offset and the
// default duration, size and sample flags.
const mp4TfhdFFmpeg = testfile.TfhdBaseDataOffset | testfile.TfhdDuration | testfile.TfhdSize | testfile.TfhdSampleFlags

// mp4Frag is one fragment, decoded from 0, of a run that carries each sample's duration and size,
// its tfhd ffmpeg's.
func mp4Frag(durations, sizes []int) func(at int) []byte {
	return func(at int) []byte {
		return testfile.MP4Fragment(at, mp4TfhdFFmpeg, durations[0], sizes[0], testfile.MP4Tfdt(0),
			testfile.MP4Run{Flags: testfile.TrunDataOffset | testfile.TrunDuration | testfile.TrunSize, Durations: durations, Sizes: sizes})
	}
}

// mp4FragAAC is frag-aac.m4a: 45 AAC frames in one fragment, the last 68 samples long.
func mp4FragAAC() []byte {
	return mp4FragFile(mp4AACEntry(), testfile.MP4MdhdOf(0, 44100, 0), nil, 0, 0, mp4Frag(mp4Frames(45, 1024, 68), mp4Sizes(45)))
}

// mp4Frag300 is frag300-aac.m4a: fragments of 13, 13, 13 and 6 frames whose tfhd bases them on the
// moof, the first three timed by the tfhd's default duration.
func mp4Frag300() []byte {
	sizes := mp4Sizes(45)
	var frags []func(int) []byte
	for i := range 3 {
		s := sizes[13*i : 13*i+13]
		frags = append(frags, func(at int) []byte {
			return testfile.MP4Fragment(at, testfile.TfhdDefaultBaseIsMoof|testfile.TfhdDuration|testfile.TfhdSize|testfile.TfhdSampleFlags,
				1024, s[0], testfile.MP4Tfdt(uint64(13*1024*i)), testfile.MP4Run{Flags: testfile.TrunDataOffset | testfile.TrunSize, Sizes: s})
		})
	}
	frags = append(frags, func(at int) []byte {
		return testfile.MP4Fragment(at, testfile.TfhdDefaultBaseIsMoof|testfile.TfhdDuration|testfile.TfhdSize|testfile.TfhdSampleFlags,
			1024, sizes[39], testfile.MP4Tfdt(39*1024), testfile.MP4Run{Flags: testfile.TrunDataOffset | testfile.TrunDuration | testfile.TrunSize,
				Durations: mp4Frames(6, 1024, 68), Sizes: sizes[39:]})
	})
	return mp4FragFile(mp4AACEntry(), testfile.MP4MdhdOf(0, 44100, 0), nil, 0, 0, frags...)
}

// mp4Hybrid is hybrid-aac.m4a: 22 frames in the moov's sample table, then a fragment of 22 timed by
// the tfhd's default and one of a single 68-sample frame its tfhd sizes too.
func mp4Hybrid() []byte {
	sizes := mp4Sizes(45)
	trak := func(at int) []byte {
		return testfile.MP4SoundTrack(mp4AACEntry(), testfile.MP4MdhdOf(0, 44100, 22528), nil, [][2]int{{22, 1024}}, at, sizes[:22])
	}
	return testfile.MP4MoovFirst(1000, trak, testfile.MP4Mvex(0, 0), make([]byte, mp4Sum(sizes[:22])),
		func(at int) []byte {
			return testfile.MP4Fragment(at, mp4TfhdFFmpeg, 1024, sizes[22], testfile.MP4Tfdt(22528), testfile.MP4Run{Flags: testfile.TrunDataOffset | testfile.TrunSize, Sizes: sizes[22:44]})
		},
		func(at int) []byte {
			return testfile.MP4Fragment(at, mp4TfhdFFmpeg, 68, sizes[44], testfile.MP4Tfdt(45056), testfile.MP4Run{Flags: testfile.TrunDataOffset, Count: 1})
		})
}

// mp4Ismv is frag-aac.ismv: a version 1 mdhd of 10 MHz whose duration is all ones, and a tfhd that
// states no base, so the fragment's samples count from its moof; each frame's duration is its share
// of the 10 MHz ticks, 232199 or 232200.
func mp4Ismv() []byte {
	tick := func(samples int) int { return int(math.Round(float64(samples) * 1e7 / 44100)) }
	durations := make([]int, 45)
	for i := range 44 {
		durations[i] = tick((i+1)*1024) - tick(i*1024)
	}
	durations[44] = tick(45124) - tick(44*1024)
	sizes := mp4Sizes(45)
	frag := func(at int) []byte {
		return testfile.MP4Fragment(at, testfile.TfhdSampleFlags, 0, 0, nil,
			testfile.MP4Run{Flags: testfile.TrunDataOffset | testfile.TrunDuration | testfile.TrunSize, Durations: durations, Sizes: sizes})
	}
	return mp4FragFile(mp4AACEntry(), testfile.MP4MdhdOf(1, 10000000, math.MaxUint64), nil, 0, 0, frag)
}

// mp4Faststart is a progressive AAC file as ffmpeg's +faststart writes one: its moov ahead of the
// mdat, an edit list taking off the 1024-sample priming, one chunk of 45 frames.
func mp4Faststart() (data []byte, chunkAt int, sizes []int) {
	sizes = mp4Sizes(45)
	trak := func(at int) []byte {
		chunkAt = at
		return testfile.MP4SoundTrack(mp4AACEntry(), testfile.MP4MdhdOf(0, 44100, 45124), testfile.MP4Edts([2]int64{1000, 1024}),
			[][2]int{{44, 1024}, {1, 68}}, at, sizes)
	}
	return testfile.MP4MoovFirst(1000, trak, nil, make([]byte, mp4Sum(sizes))), chunkAt, sizes
}

// TestMP4LengthIsItsSamples: an MP4's length is the durations of its sound track's samples, in the
// sample table and each movie fragment, less the edit list's media time, or with no edit list an
// Opus track's pre-skip; TotalSamples is that length at the track's rate. Every fragmented file
// read 0 here before, the ismv the all-ones saturation and the hybrid its sample table's half.
func TestMP4LengthIsItsSamples(t *testing.T) {
	faststart, _, _ := mp4Faststart()
	delayed := mp4FragFile(mp4AACEntry(), testfile.MP4MdhdOf(0, 44100, 0), testfile.MP4Edts([2]int64{0, 1024}), 0, 0,
		mp4Frag(mp4Frames(45, 1024, 68), mp4Sizes(45)))
	mp3 := mp4FragFile(testfile.MP4Stsd(testfile.MP4StsdEntry("mp4a", 1, 16, 44100, testfile.MP4EsdsRaw(0x6B, nil, testfile.MP4DescrShort))),
		testfile.MP4MdhdOf(0, 44100, 0), nil, 0, 0, mp4Frag(mp4Frames(40, 1152, 277), mp4Sizes(40)))
	opus := mp4FragFile(testfile.MP4Stsd(testfile.MP4StsdEntry("Opus", 1, 16, 48000, testfile.MP4DOps(1, 312, 48000))),
		testfile.MP4MdhdOf(0, 48000, 0), nil, 0, 0, mp4Frag(mp4Frames(51, 960, 312), mp4Sizes(51)))
	for _, c := range []struct {
		name    string
		data    []byte
		samples uint64
		rate    int
	}{
		{"one fragment", mp4FragAAC(), 45124, 44100},
		{"delay_moov: a segment of 0 caps nothing", delayed, 44100, 44100},
		{"hybrid", mp4Hybrid(), 45124, 44100},
		{"four fragments based on their moofs", mp4Frag300(), 45124, 44100},
		{"MP3", mp3, 45205, 44100},
		{"Opus with no edit list", opus, 48000, 48000},
		{"ismv", mp4Ismv(), 45124, 44100},
		{"faststart", faststart, 44100, 44100},
	} {
		t.Run(c.name, func(t *testing.T) {
			doc := mustParseBytes(t, c.data)
			tr := doc.Properties().First()
			want := time.Duration(float64(c.samples) / float64(c.rate) * float64(time.Second))
			if tr.TotalSamples != c.samples || tr.SampleRate != c.rate || (tr.Duration-want).Abs() > time.Microsecond {
				t.Errorf("%d Hz, %d samples, %v; want %d Hz, %d samples, %v", tr.SampleRate, tr.TotalSamples, tr.Duration, c.rate, c.samples, want)
			}
			if hasWarning(doc, wl.WarnTruncatedAudio) {
				t.Errorf("a whole file warns %v", doc.Warnings())
			}
		})
	}
}

// TestMP4EditListCapsWhereItCutsMoreThanATick: the edit list's segments cap the length where they
// fall short of it by more than one movie tick, as iTunes cuts its padding off; a segment ffmpeg
// rounded to the movie's milliseconds, or one of 0, cuts nothing.
func TestMP4EditListCapsWhereItCutsMoreThanATick(t *testing.T) {
	build := func(movieTimescale uint32, edit [2]int64) []byte {
		sizes := mp4Sizes(45)
		trak := func(at int) []byte {
			return testfile.MP4SoundTrack(mp4AACEntry(), testfile.MP4MdhdOf(0, 44100, 45144), testfile.MP4Edts(edit),
				[][2]int{{44, 1024}, {1, 88}}, at, sizes)
		}
		return testfile.MP4MoovFirst(movieTimescale, trak, nil, make([]byte, mp4Sum(sizes)))
	}
	for _, c := range []struct {
		name    string
		data    []byte
		samples uint64
	}{
		// 44120 samples are 1000.45 ms: the segment falls 20 samples short, under a tick.
		{"a segment rounded to milliseconds", build(1000, [2]int64{1000, 1024}), 44120},
		{"a segment of 0", build(1000, [2]int64{0, 1024}), 44120},
		{"a segment iTunes cut the padding off with", build(44100, [2]int64{41000, 2112}), 41000},
		{"a segment past the samples", build(1000, [2]int64{2000, 1024}), 44120},
	} {
		t.Run(c.name, func(t *testing.T) {
			if tr := mustParseBytes(t, c.data).Properties().First(); tr.TotalSamples != c.samples {
				t.Errorf("%d samples, %v; want %d", tr.TotalSamples, tr.Duration, c.samples)
			}
		})
	}
}

// TestMP4CutFileReadsItsWholeSamples: a file cut short, as an interrupted download leaves one, reads
// the samples whose bytes it holds whole, less the head trim, and warns: cut-faststart.m4a, ffmpeg's
// +faststart AAC cut 27 frames in, reads 26624 where it read its full second; a fragmented file cut
// in a fragment's mdat reads the fragments before and that one's whole samples, and one cut inside a
// moof the fragments before it.
func TestMP4CutFileReadsItsWholeSamples(t *testing.T) {
	faststart, chunkAt, sizes := mp4Faststart()
	at27 := chunkAt + mp4Sum(sizes[:27])
	frag := mp4FragAAC()
	frag300 := mp4Frag300()
	moofs := mp4TopLevel(t, frag300, "moof")
	mdats := mp4TopLevel(t, frag300, "mdat")
	fragSizes := mp4Sizes(45)
	for _, c := range []struct {
		name    string
		data    []byte
		samples uint64
	}{
		{"faststart cut at a sample's end", faststart[:at27], 26624},
		{"faststart cut inside a sample", faststart[:at27+sizes[27]/2], 26624},
		{"one fragment cut in its mdat", frag[:mp4TopLevel(t, frag, "mdat")[0]+8+mp4Sum(fragSizes[:27])+9], 27 * 1024},
		{"two fragments and a third cut in its mdat", frag300[:mdats[2]+8+mp4Sum(fragSizes[26:28])+5], 28 * 1024},
		{"cut inside the fourth moof", frag300[:moofs[3]+40], 39 * 1024},
	} {
		t.Run(c.name, func(t *testing.T) {
			doc := mustParseBytes(t, c.data)
			if tr := doc.Properties().First(); tr.TotalSamples != c.samples {
				t.Errorf("%d samples, %v; want %d", tr.TotalSamples, tr.Duration, c.samples)
			}
			if !hasWarning(doc, wl.WarnTruncatedAudio) || hasWarning(doc, wl.WarnOversizedChunk) {
				t.Errorf("warnings %v; want truncated-audio alone", doc.Warnings())
			}
		})
	}
}

// mp4HugeRun is the hybrid file with its last trun, of no per-sample fields, declaring 2^32-1
// samples of the tfhd's default size, or of size 0, and runs-1 more such truns behind it.
func mp4HugeRun(sizeless bool, runs int) []byte {
	data := mp4Hybrid()
	trun := bytes.LastIndex(data, []byte("trun"))
	binary.BigEndian.PutUint32(data[trun+8:], math.MaxUint32)
	if sizeless {
		tfhd := bytes.LastIndex(data, []byte("tfhd"))
		binary.BigEndian.PutUint32(data[tfhd+24:], 0)
	}
	// The trun ends its traf and moof: the more go in behind it, the boxes and the first run's data
	// offset from the moof grown by them.
	more := bytes.Repeat(slices.Concat(testfile.BE32(16), []byte("trun"), testfile.BE32(0), binary.BigEndian.AppendUint32(nil, math.MaxUint32)), runs-1)
	end := trun - 4 + int(binary.BigEndian.Uint32(data[trun-4:]))
	for _, box := range []string{"traf", "moof"} {
		at := bytes.LastIndex(data[:trun], []byte(box)) - 4
		binary.BigEndian.PutUint32(data[at:], binary.BigEndian.Uint32(data[at:])+uint32(len(more)))
	}
	binary.BigEndian.PutUint32(data[trun+12:], binary.BigEndian.Uint32(data[trun+12:])+uint32(len(more)))
	return slices.Concat(data[:end], more, data[end:])
}

// TestMP4RunOfDefaultSamplesIsCountedAtOnce: a trun that gives its samples no fields of their own
// declares billions in eight bytes; they are counted at once, those of a size held where the file
// holds their bytes. Measured here: 64 such truns parse in 20 to 150 us, 0.1 to 0.35 ms under the
// race detector; a walk sample by sample took 6 to 7 minutes for them. The bound is 30 s.
func TestMP4RunOfDefaultSamplesIsCountedAtOnce(t *testing.T) {
	const runs = 64
	for _, c := range []struct {
		name     string
		sizeless bool
		samples  uint64
	}{
		{"a size the file holds one of", false, 45124},
		{"no size", true, 45056 + runs*math.MaxUint32*68},
	} {
		t.Run(c.name, func(t *testing.T) {
			data := mp4HugeRun(c.sizeless, runs)
			start := time.Now()
			tr := mustParseBytes(t, data).Properties().First()
			if took := time.Since(start); took > 30*time.Second {
				t.Errorf("the parse took %v", took)
			}
			if tr.TotalSamples != c.samples {
				t.Errorf("%d samples, want %d", tr.TotalSamples, c.samples)
			}
		})
	}
}

// mp4BigMoof is frag-aac.m4a with a free box of n bytes behind its traf, inside its moof, the run's
// data offset moved past it.
func mp4BigMoof(n int) []byte {
	data := mp4FragAAC()
	moof := bytes.Index(data, []byte("moof")) - 4
	end := moof + int(binary.BigEndian.Uint32(data[moof:]))
	out := make([]byte, 0, len(data)+n)
	out = append(out, data[:end]...)
	out = append(out, testfile.BE32(n)...)
	out = append(out, "free"...)
	out = append(out[:len(out)+n-8], data[end:]...)
	binary.BigEndian.PutUint32(out[moof:], uint32(end-moof+n))
	trun := bytes.Index(out, []byte("trun"))
	binary.BigEndian.PutUint32(out[trun+12:], binary.BigEndian.Uint32(out[trun+12:])+uint32(n))
	return out
}

// TestMP4MoofIsBoundByTheAllocationLimit: a moof is read whole up to the caller's allocation limit
// and refused past it, whatever its size: ffmpeg's audio-only fragmented output is one moof for the
// whole stream, about 1.24 MB an hour, and one past 64 MiB, a stream of some 54 hours, was refused.
func TestMP4MoofIsBoundByTheAllocationLimit(t *testing.T) {
	if tr := mustParseBytes(t, mp4BigMoof(64<<20+1024)).Properties().First(); tr.TotalSamples != 45124 {
		t.Errorf("a moof past 64 MiB: %d samples, want 45124", tr.TotalSamples)
	}
	_, err := wl.Parse(context.Background(), wl.BytesSource(mp4BigMoof(2<<20)), wl.WithLimits(wl.Limits{MaxAllocBytes: 1 << 20}))
	if !errors.Is(err, waxerr.ErrSizeTooLarge) {
		t.Errorf("a moof past the allocation limit: %v, want ErrSizeTooLarge", err)
	}
}

// mp4ManyFragments is n fragments of four 1024-sample AAC frames each, as ffmpeg's -frag_duration
// 100000 cuts a stream.
func mp4ManyFragments(n int) []byte {
	sizes := mp4Sizes(4)
	frags := make([]func(int) []byte, n)
	for i := range frags {
		frags[i] = func(at int) []byte {
			return testfile.MP4Fragment(at, testfile.TfhdDefaultBaseIsMoof|testfile.TfhdDuration|testfile.TfhdSize|testfile.TfhdSampleFlags,
				1024, sizes[0], testfile.MP4Tfdt(uint64(4096*i)), testfile.MP4Run{Flags: testfile.TrunDataOffset | testfile.TrunSize, Sizes: sizes})
		}
	}
	return mp4FragFile(mp4AACEntry(), testfile.MP4MdhdOf(0, 44100, 0), nil, 0, 0, frags...)
}

// TestMP4ManyFragmentsReadWhole: an hour cut into 100 ms fragments, 36,000 of them, reads every
// fragment under the default element limit. It read 0 s with no warning: the walk counted the
// boxes inside each moof against that limit.
func TestMP4ManyFragmentsReadWhole(t *testing.T) {
	doc := mustParseBytes(t, mp4ManyFragments(36000))
	if tr := doc.Properties().First(); tr.TotalSamples != 36000*4096 || hasWarning(doc, wl.WarnElementCap) {
		t.Errorf("%d samples, warnings %v; want %d, no element-cap", tr.TotalSamples, doc.Warnings(), 36000*4096)
	}
}

// TestMP4EveryFragmentCountsUnderTheElementLimit: the element limit bounds the moofs
// as top-level atoms, so a file read under it counts every fragment; one over it is refused, as
// every MP4 of more atoms. The fragment walk counted each box inside a moof against the limit too
// and read 0 s past it, with no warning.
func TestMP4EveryFragmentCountsUnderTheElementLimit(t *testing.T) {
	data := mp4ManyFragments(300)
	doc, err := wl.Parse(context.Background(), wl.BytesSource(data), wl.WithLimits(wl.Limits{MaxElements: 700}))
	if err != nil {
		t.Fatal(err)
	}
	if tr := doc.Properties().First(); tr.TotalSamples != 300*4096 {
		t.Errorf("%d samples, want %d", tr.TotalSamples, 300*4096)
	}
	if _, err := wl.Parse(context.Background(), wl.BytesSource(data), wl.WithLimits(wl.Limits{MaxElements: 500})); !errors.Is(err, waxerr.ErrSizeTooLarge) {
		t.Errorf("more atoms than the limit: %v, want ErrSizeTooLarge", err)
	}
}

// mp4TopLevel lists where the file's top-level atoms of a name start.
func mp4TopLevel(t *testing.T, data []byte, name string) []int {
	t.Helper()
	var at []int
	for off := 0; off+8 <= len(data); {
		size := int(data[off])<<24 | int(data[off+1])<<16 | int(data[off+2])<<8 | int(data[off+3])
		if string(data[off+4:off+8]) == name {
			at = append(at, off)
		}
		if size < 8 {
			t.Fatalf("atom at %d of size %d", off, size)
		}
		off += size
	}
	return at
}

// TestMP4FixtureLengths: the fixtures, whose edit lists state their lengths, read the lengths they
// read before, now with TotalSamples. mp3.mov's segment, 1021 ms, rounds its 22511 samples up by
// two; it reads the samples.
func TestMP4FixtureLengths(t *testing.T) {
	for _, c := range []struct {
		file     string
		samples  uint64
		duration time.Duration
	}{
		{"sample.m4a", 44100, time.Second},
		{"notags.m4a", 44100, time.Second},
		{"sample_chapters.m4b", 396900, 9 * time.Second},
		{"heaac_v1.m4a", 132300, 3 * time.Second},
		{"heaac_v2.m4a", 144000, 3 * time.Second},
		{"heaac_ds.m4a", 144000, 3 * time.Second},
		{"mp3.mov", 22511, 1020907029},
	} {
		t.Run(c.file, func(t *testing.T) {
			tr := mustParseFile(t, filepath.Join("..", "testdata", c.file)).Properties().First()
			if tr.TotalSamples != c.samples || tr.Duration != c.duration {
				t.Errorf("%d samples, %v; want %d, %v", tr.TotalSamples, tr.Duration, c.samples, c.duration)
			}
		})
	}
}

// ffprobeMediaTiming gives a file's first audio stream's duration as ffprobe states it with the edit
// list ignored, the media's whole samples, and the first packet's timestamp with the edit list
// applied, both in the stream's time base, with that time base's denominator.
func ffprobeMediaTiming(t *testing.T, path string) (media, first, base int64) {
	t.Helper()
	out, err := exec.Command("ffprobe", "-hide_banner", "-loglevel", "error", "-ignore_editlist", "1", "-select_streams", "a:0",
		"-show_entries", "stream=time_base,duration_ts", "-of", "csv=p=0", path).Output()
	if err != nil {
		t.Fatalf("ffprobe %s: %v", path, err)
	}
	tb, ts, _ := strings.Cut(strings.TrimSpace(string(out)), ",")
	_, den, ok := strings.Cut(tb, "/")
	base, err1 := strconv.ParseInt(den, 10, 64)
	media, err2 := strconv.ParseInt(ts, 10, 64)
	if !ok || err1 != nil || err2 != nil {
		t.Fatalf("ffprobe %s: stream %q", path, out)
	}
	out, err = exec.Command("ffprobe", "-hide_banner", "-loglevel", "error", "-select_streams", "a:0", "-read_intervals", "%+#1",
		"-show_entries", "packet=pts", "-of", "csv=p=0", path).Output()
	if err != nil {
		t.Fatalf("ffprobe %s: %v", path, err)
	}
	// A packet's side data follows its field.
	pts, _, _ := strings.Cut(strings.TrimSpace(string(out)), ",")
	if first, err = strconv.ParseInt(pts, 10, 64); err != nil {
		t.Fatalf("ffprobe %s: first packet %q", path, out)
	}
	return media, first, base
}

// An MP4 from each of ffmpeg's recipes reads its media's samples less the media time of its edit
// list, which ffprobe gives as the first packet's negative timestamp, or with none an Opus track's
// pre-skip, ffprobe's initial padding. The samples are the stream's duration with the edit list
// ignored, which ffmpeg 6.1 and 8 both take from the mdhd, or from each trun's durations where the
// file has fragments; packet durations are no witness on 6.1, which gives a fragment's packets
// none of their own (its first N/A, the rest the gap to the next timestamp, so the last frame's
// short duration is lost).
func TestDifferentialMP4Length(t *testing.T) {
	requireTool(t, "ffmpeg")
	requireTool(t, "ffprobe")
	dir := t.TempDir()
	sine := func(rate int) []string {
		return []string{"-f", "lavfi", "-i", "sine=frequency=440:duration=1:sample_rate=" + strconv.Itoa(rate)}
	}
	aac := []string{"-c:a", "aac", "-b:a", "64k"}
	for _, c := range []struct {
		name string
		args []string
		pipe bool
	}{
		{"frag-aac.m4a", slices.Concat(sine(44100), aac, []string{"-movflags", "frag_keyframe+empty_moov"}), false},
		{"frag-aac-delaymoov.mp4", slices.Concat(sine(44100), aac, []string{"-movflags", "frag_keyframe+empty_moov+delay_moov", "-f", "mp4"}), true},
		{"hybrid-aac.m4a", slices.Concat(sine(44100), aac, []string{"-movflags", "frag_keyframe", "-frag_duration", "500000"}), false},
		{"frag-aac.ismv", slices.Concat(sine(44100), aac, []string{"-f", "ismv"}), false},
		{"frag-mp3.mp4", slices.Concat(sine(44100), []string{"-c:a", "libmp3lame", "-b:a", "64k", "-movflags", "frag_keyframe+empty_moov"}), false},
		{"noelst-aac.m4a", slices.Concat(sine(44100), aac, []string{"-use_editlist", "0"}), false},
		{"frag300-aac.m4a", slices.Concat(sine(44100), aac, []string{"-movflags", "frag_keyframe+empty_moov+default_base_moof", "-frag_duration", "300000"}), false},
		{"frag-opus.mp4", slices.Concat(sine(48000), []string{"-c:a", "libopus", "-b:a", "64k", "-movflags", "frag_keyframe+empty_moov"}), false},
		{"aac.m4a", slices.Concat(sine(44100), aac), false},
		{"opus.mp4", slices.Concat(sine(48000), []string{"-c:a", "libopus", "-b:a", "64k"}), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			path := filepath.Join(dir, c.name)
			if c.pipe {
				out, err := exec.Command("ffmpeg", slices.Concat([]string{"-hide_banner", "-loglevel", "error"}, c.args, []string{"pipe:1"})...).Output()
				if err != nil {
					t.Fatalf("ffmpeg to a pipe: %v", err)
				}
				if err := os.WriteFile(path, out, 0o644); err != nil {
					t.Fatal(err)
				}
			} else {
				ffmpegEncode(t, path, c.args...)
			}
			media, first, base := ffprobeMediaTiming(t, path)
			tr := mustParseFile(t, path).Properties().First()
			trim := -min(first, 0)
			if first >= 0 && tr.Codec == "Opus" {
				trim = int64(ffprobeInitialPadding(t, path)) * base / 48000
			}
			want := uint64(math.Round(float64(media-trim) * float64(tr.SampleRate) / float64(base)))
			if tr.TotalSamples != want {
				t.Errorf("TotalSamples %d, want %d (media %d, trim %d, time base 1/%d)", tr.TotalSamples, want, media, trim, base)
			}
		})
	}
}

// ffmpeg's +faststart AAC cut at 60% reads what ffmpeg decodes from it: its whole frames, less the
// priming the edit list takes off.
func TestDifferentialMP4Cut(t *testing.T) {
	requireTool(t, "ffmpeg")
	dir := t.TempDir()
	whole := ffmpegEncode(t, filepath.Join(dir, "fs.m4a"), "-f", "lavfi", "-i", "sine=frequency=440:duration=1:sample_rate=44100",
		"-c:a", "aac", "-b:a", "64k", "-movflags", "+faststart")
	data, err := os.ReadFile(whole)
	if err != nil {
		t.Fatal(err)
	}
	cut := filepath.Join(dir, "cut.m4a")
	if err := os.WriteFile(cut, data[:len(data)*6/10], 0o644); err != nil {
		t.Fatal(err)
	}
	doc := mustParseFile(t, cut)
	if got, want := doc.Properties().First().TotalSamples, ffmpegDecodedSamples(t, cut, 1); got != uint64(want) || !hasWarning(doc, wl.WarnTruncatedAudio) {
		t.Errorf("TotalSamples %d, warnings %v; want %d, truncated-audio", got, doc.Warnings(), want)
	}
}

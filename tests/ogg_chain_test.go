package waxlabel_test

import (
	"encoding/binary"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	wl "github.com/colespringer/waxlabel"
	"github.com/colespringer/waxlabel/internal/testfile"
)

// oggChainPairs are two streams of each mapping, of different serials and lengths.
var oggChainPairs = [][2]string{
	{sampleOgg, notagsOgg},
	{sampleOpus, "../testdata/notags.opus"},
	{sampleOggFLAC, notagsOggFLAC},
}

// oggAudioBytes sums the bodies of a stream's audio pages: those past its header pages, which
// hold granule position 0.
func oggAudioBytes(data []byte) int64 {
	var n int64
	for _, p := range oggPages(data) {
		if p.granule != 0 {
			n += int64(p.len - 27 - int(data[p.off+26]))
		}
	}
	return n
}

// withSerial returns a copy of an Ogg stream with every page given serial.
func withSerial(data []byte, serial uint32) []byte {
	return editPages(data, func(_ int, page []byte) { binary.LittleEndian.PutUint32(page[14:], serial) })
}

// A chained file is as long as its links added up, each measured as it plays alone, its bitrate
// over every link's audio pages; its tags and the rest of its properties are its first link's.
func TestOggChainLengthIsItsLinksAdded(t *testing.T) {
	for _, pair := range oggChainPairs {
		first, second := readFixture(t, pair[0]), readFixture(t, pair[1])
		third := withSerial(first, 0x7E57)
		chains := map[string][][]byte{"two links": {first, second}, "three links": {first, second, third}}
		for name, links := range chains {
			alone := mustParseBytes(t, first).Properties().First()
			var samples uint64
			var audio int64
			for _, l := range links {
				samples += mustParseBytes(t, l).Properties().First().TotalSamples
				audio += oggAudioBytes(l)
			}
			doc := mustParseBytes(t, slices.Concat(links...))
			got := doc.Properties().First()
			dur := time.Duration(float64(samples) / float64(alone.SampleRate) * float64(time.Second))
			if got.TotalSamples != samples || got.Duration != dur {
				t.Errorf("%s, %s: %d samples, %v; want the links' %d, %v", pair[0], name, got.TotalSamples, got.Duration, samples, dur)
			}
			if want := int(float64(audio) * 8 / dur.Seconds()); got.Bitrate != want {
				t.Errorf("%s, %s: bitrate %d, want %d over every link's %d audio bytes", pair[0], name, got.Bitrate, want, audio)
			}
			if got.Codec != alone.Codec || got.SampleRate != alone.SampleRate || got.Channels != alone.Channels || doc.Fields().Title != "Sample Title" {
				t.Errorf("%s, %s: %+v, title %q; want the first link's properties and tags", pair[0], name, got, doc.Fields().Title)
			}
			if !hasWarning(doc, wl.WarnChainedStream) {
				t.Errorf("%s, %s: warnings %v, want chained-stream", pair[0], name, doc.Warnings())
			}
		}
	}
}

// A chain whose last link the file ends inside counts that link as it reads cut alone, its
// STREAMINFO total set aside for FLAC as alone; one cut inside the last link's header pages adds
// nothing for it.
func TestOggChainCutLastLink(t *testing.T) {
	for _, pair := range oggChainPairs {
		// The stream of several audio pages goes last.
		first, second := readFixture(t, pair[1]), readFixture(t, pair[0])
		head := mustParseBytes(t, first).Properties().First().TotalSamples
		cut := second[:len(second)-100]
		cutAlone := mustParseBytes(t, cut).Properties().First().TotalSamples
		if whole := mustParseBytes(t, second).Properties().First().TotalSamples; cutAlone == 0 || cutAlone >= whole {
			t.Fatalf("setup: %s cut reads %d of %d samples", pair[0], cutAlone, whole)
		}
		doc := mustParseBytes(t, slices.Concat(first, cut))
		if got := doc.Properties().First().TotalSamples; got != head+cutAlone || !hasWarning(doc, wl.WarnTruncatedAudio) {
			t.Errorf("%s cut in its last page: %d samples, warnings %v; want %d + %d and truncated-audio", pair[0], got, doc.Warnings(), head, cutAlone)
		}
		inHeaders := slices.Concat(first, second[:oggPages(second)[1].off+10])
		if got := mustParseBytes(t, inHeaders).Properties().First().TotalSamples; got != head {
			t.Errorf("%s cut in its header pages: %d samples, want the first link's %d", pair[0], got, head)
		}
	}
}

// A link at another rate than the first adds its duration, and the samples it stands for are
// counted at the first link's rate.
func TestOggChainLinkAtAnotherRate(t *testing.T) {
	slow := readFixture(t, notagsOgg)
	binary.LittleEndian.PutUint32(slow[27+1+12:], 22050)
	testfile.OggSealPage(slow[:oggPages(slow)[0].len])
	if p := mustParseBytes(t, slow).Properties().First(); p.SampleRate != 22050 || p.Duration != 2*time.Second {
		t.Fatalf("setup: the slowed link reads %d Hz, %v", p.SampleRate, p.Duration)
	}
	fast := readFixture(t, sampleOgg)
	for _, c := range []struct {
		name    string
		data    []byte
		rate    int
		samples uint64
	}{
		{"44.1 kHz then 22.05 kHz", slices.Concat(fast, slow), 44100, 154350},
		{"22.05 kHz then 44.1 kHz", slices.Concat(slow, fast), 22050, 77175},
	} {
		got := mustParseBytes(t, c.data).Properties().First()
		if got.SampleRate != c.rate || got.TotalSamples != c.samples || got.Duration != 3500*time.Millisecond {
			t.Errorf("%s: %d Hz, %d samples, %v; want %d Hz, %d samples, 3.5s", c.name, got.SampleRate, got.TotalSamples, got.Duration, c.rate, c.samples)
		}
	}
}

// A chain ffmpeg's links make up, one at another rate where the codec has one, is as long as the
// links ffmpeg decodes alone, added: their decoded samples for Opus and FLAC; for Vorbis, whose
// decoder leaves the end trim in, the length ffmpeg reads from each link's granule positions.
func TestOggDifferentialChainLength(t *testing.T) {
	requireTool(t, "ffmpeg")
	requireTool(t, "ffprobe")
	for _, c := range []struct {
		ext, codec   string
		rates        [2]int
		measureAlone func(t *testing.T, path string) int
	}{
		{"ogg", "libvorbis", [2]int{44100, 22050}, func(t *testing.T, path string) int { return int(ffprobeStream(t, path).DurationTS) }},
		{"opus", "libopus", [2]int{48000, 24000}, func(t *testing.T, path string) int { return ffmpegDecodedSamples(t, path, 2) }},
		{"oga", "flac", [2]int{44100, 48000}, func(t *testing.T, path string) int { return ffmpegDecodedSamples(t, path, 2) }},
	} {
		t.Run(c.codec, func(t *testing.T) {
			dir := t.TempDir()
			var chain []byte
			var secs float64
			for i, rate := range c.rates {
				path := ffmpegEncode(t, filepath.Join(dir, strconv.Itoa(i)+"."+c.ext),
					"-f", "lavfi", "-i", "sine=frequency=440:duration="+[]string{"1.3", "0.7"}[i], "-ac", "2", "-ar", strconv.Itoa(rate),
					"-c:a", c.codec, "-fflags", "+bitexact", "-serial_offset", strconv.Itoa(i+1))
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				chain = append(chain, data...)
				played := mustParseBytes(t, data).Properties().First().SampleRate
				secs += float64(c.measureAlone(t, path)) / float64(played)
			}
			got := mustParseBytes(t, chain).Properties().First()
			want := uint64(math.Round(secs * float64(got.SampleRate)))
			if got.TotalSamples != want || (got.Duration-time.Duration(secs*float64(time.Second))).Abs() > time.Microsecond {
				t.Errorf("%d samples, %v; want the links' %d, %.6fs", got.TotalSamples, got.Duration, want, secs)
			}
		})
	}
}

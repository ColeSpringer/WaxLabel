package waxlabel_test

import (
	"context"
	"encoding/binary"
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

// atRate returns a Vorbis stream with its identification header set to play at rate.
func atRate(t *testing.T, stream []byte, rate uint32) []byte {
	t.Helper()
	out := slices.Clone(stream)
	binary.LittleEndian.PutUint32(out[27+1+12:], rate)
	testfile.OggSealPage(out[:oggPages(out)[0].len])
	if got := mustParseBytes(t, out).Properties().First().SampleRate; got != int(rate) {
		t.Fatalf("setup: the link reads %d Hz, want %d", got, rate)
	}
	return out
}

// A link at another rate than the first adds its samples counted at the first link's rate,
// rounded up; the file's duration is the sum at that rate.
func TestOggChainLinkAtAnotherRate(t *testing.T) {
	cd := readFixture(t, sampleOgg)                                   // 66150 samples at 44.1 kHz
	dat := atRate(t, withSerial(readFixture(t, notagsOgg), 1), 48000) // 44100 samples
	fm := atRate(t, withSerial(readFixture(t, notagsOgg), 2), 32000)  // 44100 samples
	slow := atRate(t, withSerial(readFixture(t, notagsOgg), 3), 22050)
	for _, c := range []struct {
		name    string
		data    []byte
		rate    int
		samples uint64
	}{
		// 66150 + ceil(44100 x 44100 / 48000) + ceil(44100 x 44100 / 32000)
		{"44.1, 48 and 32 kHz", slices.Concat(cd, dat, fm), 44100, 66150 + 40517 + 60776},
		{"48, 44.1 and 32 kHz", slices.Concat(dat, cd, fm), 48000, 44100 + 72000 + 66150},
		// 44100 + ceil(66150 x 32000 / 44100) + ceil(44100 x 32000 / 48000)
		{"32, 44.1 and 48 kHz", slices.Concat(fm, cd, dat), 32000, 44100 + 48000 + 29400},
		{"44.1 then 22.05 kHz", slices.Concat(cd, slow), 44100, 66150 + 88200},
		{"22.05 then 44.1 kHz", slices.Concat(slow, cd), 22050, 44100 + 33075},
	} {
		got := mustParseBytes(t, c.data).Properties().First()
		if dur := time.Duration(float64(c.samples) / float64(c.rate) * float64(time.Second)); got.SampleRate != c.rate || got.TotalSamples != c.samples || got.Duration != dur {
			t.Errorf("%s: %d Hz, %d samples, %v; want %d Hz, %d samples, %v", c.name, got.SampleRate, got.TotalSamples, got.Duration, c.rate, c.samples, dur)
		}
	}
}

// A chain ffmpeg's links make up, one at another rate where the codec has one, is as long as the
// links ffmpeg decodes alone, added at the first link's rate, rounded up: their decoded samples for
// Opus and FLAC; for Vorbis, whose decoder leaves the end trim in, the length ffmpeg reads from each
// link's granule positions.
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
			var want uint64
			first := 0
			for i, rate := range c.rates {
				path := ffmpegEncode(t, filepath.Join(dir, strconv.Itoa(i)+"."+c.ext),
					"-f", "lavfi", "-i", "sine=frequency=440:duration="+[]string{"1.3", "0.7"}[i], "-ac", "2", "-ar", strconv.Itoa(rate),
					"-c:a", c.codec, "-fflags", "+bitexact", "-serial_offset", strconv.Itoa(i+1))
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				chain = append(chain, data...)
				played := uint64(mustParseBytes(t, data).Properties().First().SampleRate)
				if i == 0 {
					first = int(played)
				}
				want += (uint64(c.measureAlone(t, path))*uint64(first) + played - 1) / played
			}
			got := mustParseBytes(t, chain).Properties().First()
			if dur := time.Duration(float64(want) / float64(first) * float64(time.Second)); got.TotalSamples != want || got.Duration != dur {
				t.Errorf("%d samples, %v; want the links' %d, %v", got.TotalSamples, got.Duration, want, dur)
			}
		})
	}
}

// headersOnly returns stream's header pages, those at position 0, ended as liquidsoap ends a link
// that holds no audio: by a page of no segments at position 1.
func headersOnly(stream []byte) []byte {
	var end int
	var seq uint32
	for _, p := range oggPages(stream) {
		if p.granule != 0 {
			break
		}
		end, seq = p.off+p.len, p.seq
	}
	serial := binary.LittleEndian.Uint32(stream[14:])
	return append(slices.Clone(stream[:end]), testfile.OggEmptyPage(0x04, 1, serial, seq+1)...)
}

// A link whose headers complete and that holds no audio is passed over: the first link that holds
// audio gives the file's tags and properties, and the length is the links' that hold audio. Where
// none does, the file holds no audio. A link whose headers never complete passes nothing over.
func TestOggChainPassesOverLinksHoldingNoAudio(t *testing.T) {
	for _, pair := range oggChainPairs {
		tagged, other := readFixture(t, pair[0]), readFixture(t, pair[1])
		empty := headersOnly(other)
		empty2, empty3 := withSerial(empty, 0x7E58), withSerial(empty, 0x7E59)
		later := withSerial(other, 0x7E57)
		alone := mustParseBytes(t, tagged)
		samples := alone.Properties().First().TotalSamples + mustParseBytes(t, later).Properties().First().TotalSamples
		for name, links := range map[string][][]byte{
			"one empty link":  {empty, tagged, later},
			"two empty links": {empty, empty2, tagged, later},
		} {
			doc := mustParseBytes(t, slices.Concat(links...))
			got, want := doc.Properties().First(), alone.Properties().First()
			if got.TotalSamples != samples || got.Duration != time.Duration(float64(samples)/float64(want.SampleRate)*float64(time.Second)) {
				t.Errorf("%s, %s: %d samples, %v; want the %d of the links holding audio", pair[0], name, got.TotalSamples, got.Duration, samples)
			}
			if got.Codec != want.Codec || got.SampleRate != want.SampleRate || got.Channels != want.Channels || got.OutputGain != want.OutputGain || doc.Fields().Title != "Sample Title" {
				t.Errorf("%s, %s: %+v, title %q; want the first link holding audio's properties and tags", pair[0], name, got, doc.Fields().Title)
			}
			if hasWarning(doc, wl.WarnNoAudioFrames) || !hasWarning(doc, wl.WarnChainedStream) || len(doc.Warnings()) != len(alone.Warnings())+1 {
				t.Errorf("%s, %s: warnings %v, want chained-stream alone beside %v", pair[0], name, doc.Warnings(), alone.Warnings())
			}
		}

		none := mustParseBytes(t, slices.Concat(empty, empty2, empty3))
		if got := none.Properties().First().TotalSamples; got != 0 || !hasWarning(none, wl.WarnNoAudioFrames) || !hasWarning(none, wl.WarnChainedStream) {
			t.Errorf("%s, three empty links: %d samples, warnings %v; want 0, no-audio and chained-stream", pair[0], got, none.Warnings())
		}

		cut := mustParseBytes(t, slices.Concat(empty, tagged[:oggPages(tagged)[1].off+10]))
		emptyAlone := mustParseBytes(t, empty)
		if cut.Fields().Title != "" || cut.Properties().First() != emptyAlone.Properties().First() || !hasWarning(cut, wl.WarnNoAudioFrames) {
			t.Errorf("%s, an empty link then one cut in its headers: %+v, title %q, warnings %v; want the empty link's %+v and no-audio",
				pair[0], cut.Properties().First(), cut.Fields().Title, cut.Warnings(), emptyAlone.Properties().First())
		}
	}
}

// A chained file, as a rip of an Icecast stream is, is read by its page headers, not whole: none of
// its links' audio is hashed to tell the file from a changed one.
func TestOggChainIsNotReadWhole(t *testing.T) {
	for _, pair := range oggChainPairs {
		data := slices.Concat(longOgg(t, pair[0], 20, 60000), withSerial(longOgg(t, pair[1], 20, 60000), 0x7E57))
		src := &countingBytes{ReaderAtSized: wl.BytesSource(data)}
		doc, err := wl.Parse(context.Background(), src)
		if err != nil {
			t.Fatal(err)
		}
		if !hasWarning(doc, wl.WarnChainedStream) || src.bytes > int64(len(data)/20) {
			t.Errorf("%s: %d bytes read of %d, warnings %v; want at most a twentieth, and chained-stream", pair[0], src.bytes, len(data), doc.Warnings())
		}
	}
}

package waxlabel_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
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
	"github.com/colespringer/waxlabel/tag"
)

// Write-side differential: after an edit is saved, an independent tool (ffmpeg/ffprobe) must read
// back the written values and accept the output as a valid FLAC stream.

func TestDifferentialFFprobeReadsOurTags(t *testing.T) {
	requireTool(t, "ffprobe")
	path := copyToTemp(t, sampleFLAC)
	doc := mustParseFile(t, path)
	plan, err := doc.Edit().
		Set(tag.Title, "Differential Title").
		Set(tag.Album, "Differential Album").
		Set(tag.RecordingDate, "2023-05").
		Set(tag.Key("CUSTOM_TAG"), "custom-value").
		Prepare()
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := plan.Execute(context.Background(), wl.SaveBack()); err != nil {
		t.Fatal(err)
	}

	out, err := exec.Command("ffprobe", "-hide_banner", "-loglevel", "error",
		"-show_entries", "format_tags", "-of", "json", path).Output()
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
	tags := probe.Format.Tags

	checks := map[string]string{
		"title":      "Differential Title",
		"album":      "Differential Album",
		"date":       "2023-05",
		"CUSTOM_TAG": "custom-value",
	}
	for k, want := range checks {
		if got := lookupCI(tags, k); got != want {
			t.Errorf("ffprobe tag %q = %q, want %q (all tags: %v)", k, got, want, tags)
		}
	}
}

func TestDifferentialFFmpegAcceptsOurOutput(t *testing.T) {
	requireTool(t, "ffmpeg")
	path := copyToTemp(t, sampleFLAC)
	doc := mustParseFile(t, path)
	plan, err := doc.Edit().Set(tag.Title, "Valid FLAC").AddPicture(wl.Picture{
		Type: wl.PicFrontCover, Data: testfile.PNG(),
	}).Prepare()
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := plan.Execute(context.Background(), wl.SaveBack()); err != nil {
		t.Fatal(err)
	}

	// A stream-copy remux demuxes the metadata and audio in full and fails if
	// anything is malformed.
	remux := path + ".remux.flac"
	cmd := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error",
		"-i", path, "-c", "copy", "-y", remux)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg rejected our output: %v\n%s", err, out)
	}

	// The remuxed file reads back with the title intact.
	if got := mustParseFile(t, remux).Fields().Title; got != "Valid FLAC" {
		t.Errorf("after ffmpeg remux, Title = %q, want Valid FLAC", got)
	}
}

// requireTool skips a differential test, or fails it under WAXLABEL_REQUIRE_FFMPEG, when an
// external CLI (ffprobe/ffmpeg) is absent.
func requireTool(t *testing.T, name string) {
	t.Helper()
	if _, err := exec.LookPath(name); err == nil {
		return
	}
	if os.Getenv("WAXLABEL_REQUIRE_FFMPEG") != "" {
		t.Fatalf("%s not found in PATH, but WAXLABEL_REQUIRE_FFMPEG is set "+
			"(it requires the full ffmpeg suite: ffmpeg and ffprobe)", name)
	}
	t.Skipf("%s not available", name)
}

// ffmpegRequired reports whether a differential leg that cannot run here is a failure rather than a
// skip: the CI differential job sets it, so a broken ffmpeg cannot turn the gate green by skipping.
func ffmpegRequired() bool { return os.Getenv("WAXLABEL_REQUIRE_FFMPEG") != "" }

// ffmpegEncode runs ffmpeg with args and writes path, returning it. An encode ffmpeg cannot do here
// (a codec this build lacks) skips the leg, or fails it under WAXLABEL_REQUIRE_FFMPEG.
func ffmpegEncode(t *testing.T, path string, args ...string) string {
	t.Helper()
	full := append([]string{"-hide_banner", "-loglevel", "error"}, args...)
	if out, err := exec.Command("ffmpeg", append(full, "-y", path)...).CombinedOutput(); err != nil {
		if ffmpegRequired() {
			t.Fatalf("ffmpeg %s: %v\n%s", filepath.Base(path), err, out)
		}
		t.Skipf("ffmpeg cannot encode %s here: %v\n%s", filepath.Base(path), err, out)
	}
	return path
}

// probeStream is what ffprobe makes of a file's first audio stream: every field the differential
// tests compare, from one invocation.
type probeStream struct {
	CodecName     string
	SampleRate    int
	Channels      int
	BitsPerSample int
	// BitsPerRawSample is the width the decoder states, the only one ffprobe gives a codec of no
	// fixed width, such as FLAC.
	BitsPerRawSample int
	BitRate          int
	DurationTS       int64
	Duration         time.Duration
	Profile          string
	TimeBase         string
}

// ffprobeStream is the independent witness for every property this library derives
// rather than copies: a rate a codec configuration declares, a width a fourcc fixes, a
// length a packet count implies.
func ffprobeStream(t *testing.T, path string) probeStream {
	t.Helper()
	out, err := exec.Command("ffprobe", "-hide_banner", "-loglevel", "error",
		"-select_streams", "a:0",
		"-show_entries", "stream=codec_name,sample_rate,channels,profile,bits_per_sample,bits_per_raw_sample,duration_ts,duration,bit_rate,time_base",
		"-of", "json", path).Output()
	if err != nil {
		// ffprobe says why on stderr ("missing mandatory atoms", an unreadable config); without it a
		// failure here is only an exit status.
		if ee, ok := errors.AsType[*exec.ExitError](err); ok {
			t.Fatalf("ffprobe %s: %v\n%s", path, err, ee.Stderr)
		}
		t.Fatalf("ffprobe %s: %v", path, err)
	}
	var probe struct {
		Streams []map[string]any `json:"streams"`
	}
	if err := json.Unmarshal(out, &probe); err != nil {
		t.Fatalf("ffprobe %s: %v\n%s", path, err, out)
	}
	if len(probe.Streams) == 0 {
		t.Fatalf("ffprobe %s: no audio stream\n%s", path, out)
	}
	fields := probe.Streams[0]
	number := func(field string) float64 {
		switch v := fields[field].(type) {
		case nil:
			return 0
		case float64:
			return v
		case string:
			if v == "" || v == "N/A" {
				return 0
			}
			f, err := strconv.ParseFloat(v, 64)
			if err != nil {
				t.Fatalf("ffprobe %s: %s %q: %v", path, field, v, err)
			}
			return f
		default:
			t.Fatalf("ffprobe %s: %s is %T, want a number or string", path, field, v)
			return 0
		}
	}
	profile, _ := fields["profile"].(string)
	timeBase, _ := fields["time_base"].(string)
	codecName, _ := fields["codec_name"].(string)
	p := probeStream{
		CodecName:        codecName,
		SampleRate:       int(number("sample_rate")),
		Channels:         int(number("channels")),
		BitsPerSample:    int(number("bits_per_sample")),
		BitsPerRawSample: int(number("bits_per_raw_sample")),
		BitRate:          int(number("bit_rate")),
		DurationTS:       int64(number("duration_ts")),
		Duration:         time.Duration(number("duration") * float64(time.Second)),
		Profile:          profile,
		TimeBase:         timeBase,
	}
	if p.SampleRate == 0 || p.Channels == 0 {
		t.Fatalf("ffprobe %s: no sample rate or channel count for the audio stream\n%s", path, out)
	}
	return p
}

// probeChapter is one chapter as ffprobe reads it, its times in seconds.
type probeChapter struct {
	Start, End time.Duration
	Title      string
}

// ffprobeChapters lists a file's chapters, with whatever ffprobe logs at error level while
// reading it.
func ffprobeChapters(t *testing.T, path string) (chapters []probeChapter, log string) {
	t.Helper()
	cmd := exec.Command("ffprobe", "-hide_banner", "-loglevel", "error", "-show_chapters", "-of", "json", path)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("ffprobe %s: %v\n%s", path, err, stderr.String())
	}
	var probe struct {
		Chapters []struct {
			StartTime string `json:"start_time"`
			EndTime   string `json:"end_time"`
			Tags      struct {
				Title string `json:"title"`
			} `json:"tags"`
		} `json:"chapters"`
	}
	if err := json.Unmarshal(out, &probe); err != nil {
		t.Fatalf("ffprobe %s: %v\n%s", path, err, out)
	}
	seconds := func(v string) time.Duration {
		f, err := strconv.ParseFloat(v, 64)
		if err != nil {
			t.Fatalf("ffprobe %s: chapter time %q: %v", path, v, err)
		}
		return time.Duration(math.Round(f * float64(time.Second)))
	}
	for _, c := range probe.Chapters {
		chapters = append(chapters, probeChapter{Start: seconds(c.StartTime), End: seconds(c.EndTime), Title: c.Tags.Title})
	}
	return chapters, stderr.String()
}

// ffmpegSine encodes one second of a 1 kHz sine at the given geometry, with codecArgs
// naming the codec and any option it needs, and returns path.
func ffmpegSine(t *testing.T, path string, channels, rate int, codecArgs ...string) string {
	t.Helper()
	args := []string{"-f", "lavfi", "-i", "sine=frequency=1000:duration=1",
		"-ac", strconv.Itoa(channels), "-ar", strconv.Itoa(rate)}
	return ffmpegEncode(t, path, append(args, codecArgs...)...)
}

// ffprobePackets counts the packets of a file's first audio stream, which reads the whole of it.
func ffprobePackets(t *testing.T, path string) int {
	t.Helper()
	out, err := exec.Command("ffprobe", "-hide_banner", "-loglevel", "error", "-select_streams", "a:0",
		"-count_packets", "-show_entries", "stream=nb_read_packets", "-of", "csv=p=0", path).Output()
	if err != nil {
		t.Fatalf("ffprobe %s: %v", path, err)
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		t.Fatalf("ffprobe %s: packet count %q: %v", path, out, err)
	}
	return n
}

// ffmpegDecodedSamples decodes a file's first audio stream and counts the samples per channel
// that come out, the length a player plays. A packet the decoder refuses, as a cut file's last, is no
// failure however few the others: ffmpeg's exit status says no more than that.
func ffmpegDecodedSamples(t *testing.T, path string, channels int) int {
	t.Helper()
	pcm, err := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-max_error_rate", "1", "-i", path,
		"-map", "0:a:0", "-f", "s16le", "-c:a", "pcm_s16le", "-").Output()
	if err != nil {
		t.Fatalf("ffmpeg decode %s: %v", path, err)
	}
	return len(pcm) / 2 / channels
}

// An SV7 stream reads as its frames, whether its header counts them or counts none: ffmpeg decodes 40
// frames of silence whole, 46,080 samples, either way, reading on to the stream's end where the count
// is 0, and the stream reads as those frames less the 481-sample synthesis delay the reference decoder
// takes off and ffmpeg leaves in.
func TestDifferentialSV7FrameCount(t *testing.T) {
	requireTool(t, "ffmpeg")
	for _, count := range []uint32{40, 0} {
		data := mpcSV7Silent(40, count)
		path := filepath.Join(t.TempDir(), "silence.mpc")
		if err := os.WriteFile(path, data, 0o644); err != nil {
			t.Fatal(err)
		}
		if got, decoded := mustParseBytes(t, data).Properties().First().TotalSamples, ffmpegDecodedSamples(t, path, 2); decoded != 40*1152 || got != uint64(decoded)-481 {
			t.Errorf("counting %d frames: %d samples, ffmpeg decodes %d; want its frames less 481", count, got, decoded)
		}
	}
}

// An MP3's length is what ffmpeg decodes: with the Info header libmp3lame writes, the frames less
// the encoder's delay and padding; with no header, the whole frames its bytes hold at a constant
// bitrate, or the frames themselves when the bitrate varies. ffprobe's own duration is no witness for
// the first: ffmpeg 6.1 leaves the delay and padding in it, 8.0 does not.
func TestDifferentialMP3Duration(t *testing.T) {
	requireTool(t, "ffmpeg")
	requireTool(t, "ffprobe")
	for _, c := range []struct {
		name     string
		channels int
		rate     int
		args     []string
	}{
		{"cbr 128k 44.1 kHz", 2, 44100, []string{"-c:a", "libmp3lame", "-b:a", "128k"}},
		{"cbr 8k 8 kHz", 1, 8000, []string{"-c:a", "libmp3lame", "-b:a", "8k"}},
		{"cbr 128k without a header", 2, 44100, []string{"-c:a", "libmp3lame", "-b:a", "128k", "-write_xing", "0"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			path := ffmpegSine(t, filepath.Join(t.TempDir(), "sine.mp3"), c.channels, c.rate, c.args...)
			decoded := ffmpegDecodedSamples(t, path, c.channels)
			if got := mustParseFile(t, path).Properties().First().TotalSamples; got != uint64(decoded) {
				t.Errorf("TotalSamples %d, want the %d ffmpeg decodes", got, decoded)
			}
		})
	}
	t.Run("vbr without a header", func(t *testing.T) {
		// A swept tone makes the encoder vary its frames; the stream is long enough to pass 64 KiB.
		path := ffmpegEncode(t, filepath.Join(t.TempDir(), "sweep.mp3"), "-f", "lavfi", "-i",
			"aevalsrc=sin(2*PI*t*(200+1500*t)):d=8:s=44100", "-ac", "2", "-c:a", "libmp3lame", "-q:a", "2", "-write_xing", "0")
		tr := mustParseFile(t, path).Properties().First()
		if want := uint64(ffprobePackets(t, path)) * 1152; tr.TotalSamples != want {
			t.Errorf("TotalSamples %d, want ffprobe's packet count times 1152 = %d", tr.TotalSamples, want)
		}
	})
}

// A headerless constant-bitrate MP3 cut inside its last frame plays its whole frames, padded or not.
// ffmpeg's decoder (6.1 and 8.0 alike) also plays the cut frame, as a whole frame of samples, once
// the cut leaves its 4-byte header: samples of bytes the file does not hold, so they are not counted.
// The file reads truncated however few of the cut frame's bytes it keeps.
func TestDifferentialMP3CutLastFrame(t *testing.T) {
	requireTool(t, "ffmpeg")
	for _, rate := range []int{44100, 48000} { // 48 kHz frames at 128 kbps are never padded
		t.Run(strconv.Itoa(rate), func(t *testing.T) {
			dir := t.TempDir()
			path := ffmpegEncode(t, filepath.Join(dir, "sine.mp3"), "-f", "lavfi", "-i", "sine=frequency=1000:duration=10",
				"-ac", "2", "-ar", strconv.Itoa(rate), "-c:a", "libmp3lame", "-b:a", "128k", "-write_xing", "0", "-id3v2_version", "0")
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			starts := mpegFrameStarts(data)
			last := starts[len(starts)-1]
			if size := 144*128000/rate + int(data[last+2]>>1&1); last+size != len(data) {
				t.Fatalf("setup: the frames end at %d of %d bytes", last+size, len(data))
			}
			cut := filepath.Join(dir, "cut.mp3")
			for _, keep := range []int{1, 3, 4, 100, len(data) - last - 1} {
				if err := os.WriteFile(cut, data[:last+keep], 0o644); err != nil {
					t.Fatal(err)
				}
				want := ffmpegDecodedSamples(t, cut, 2)
				if keep >= 4 {
					want -= 1152
				}
				doc := mustParseFile(t, cut)
				if got := doc.Properties().First().TotalSamples; got != uint64(want) {
					t.Errorf("%d bytes of the last frame left: %d samples, want the %d of the whole frames ffmpeg decodes", keep, got, want)
				}
				if countWarnings(doc, wl.WarnTruncatedAudio) != 1 {
					t.Errorf("%d bytes of the last frame left: warnings %v; want truncated-audio", keep, doc.Warnings())
				}
			}
		})
	}
}

// A headerless MP3 or an ADTS stream cut inside the header of the frame after its last whole one reads
// the samples ffmpeg decodes, its whole frames.
func TestDifferentialCutInsideTheLastHeader(t *testing.T) {
	requireTool(t, "ffmpeg")
	mp3 := mp3Audio(t)
	mp3 = mp3[mpegFrameStarts(mp3)[1]:] // without its Info frame
	adts := readFixture(t, notagsAAC)
	for _, c := range []struct {
		name, ext string
		stream    []byte
		last      int
		header    int
	}{
		{"MP3", "mp3", mp3, slices.Max(mpegFrameStarts(mp3)), 4},
		{"ADTS", "aac", adts, slices.Max(unitStarts("ADTS", adts)), 7},
	} {
		for k := 1; k < c.header; k++ {
			t.Run(fmt.Sprintf("%s, %d byte(s)", c.name, k), func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "cut."+c.ext)
				if err := os.WriteFile(path, c.stream[:c.last+k], 0o644); err != nil {
					t.Fatal(err)
				}
				doc := mustParseFile(t, path)
				decoded := ffmpegDecodedSamples(t, path, 1)
				if got := doc.Properties().First().TotalSamples; got != uint64(decoded) {
					t.Errorf("TotalSamples %d, want the %d ffmpeg decodes", got, decoded)
				}
				if countWarnings(doc, wl.WarnTruncatedAudio) != 1 || hasWarning(doc, wl.WarnTrailingBytes) {
					t.Errorf("warnings %v; want truncated-audio alone", doc.Warnings())
				}
			})
		}
	}
}

// An MP3 ffmpeg's muxer wrote around frames it did not encode, copied with -c:a copy from a pipe, out
// of MP4 or cut by -ss and -t, or encoded by libshine, carries an Info header that states no delay or
// padding, or the source's delay alone: ffmpeg still skips the decoder's own 529 samples with the
// delay, and the length is what it decodes, with no warning.
func TestDifferentialMP3InfoWithoutPadding(t *testing.T) {
	requireTool(t, "ffmpeg")
	dir := t.TempDir()
	tone := func(rate int) []string {
		return []string{"-f", "lavfi", "-i", fmt.Sprintf("sine=frequency=440:duration=1:sample_rate=%d", rate), "-ac", "1"}
	}
	// piped is a LAME encode at rate and kbps written to a pipe, as a file holds what ffmpeg wrote to it.
	piped := func(t *testing.T, name string, rate int, kbps string) string {
		args := append([]string{"-hide_banner", "-loglevel", "error"}, tone(rate)...)
		out, err := exec.Command("ffmpeg", append(args, "-c:a", "libmp3lame", "-b:a", kbps, "-f", "mp3", "pipe:1")...).Output()
		if err != nil {
			t.Fatalf("ffmpeg to a pipe: %v", err)
		}
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, out, 0o644); err != nil {
			t.Fatal(err)
		}
		return path
	}
	for _, c := range []struct {
		name string
		make func(t *testing.T, path string) string
	}{
		{"a copy of a pipe at 44.1 kHz", func(t *testing.T, path string) string {
			return ffmpegEncode(t, path, "-f", "mp3", "-i", piped(t, "pipe44.mp3", 44100, "64k"), "-c:a", "copy")
		}},
		{"a copy of a pipe at 22.05 kHz", func(t *testing.T, path string) string {
			return ffmpegEncode(t, path, "-f", "mp3", "-i", piped(t, "pipe22.mp3", 22050, "32k"), "-c:a", "copy")
		}},
		{"a cut copy", func(t *testing.T, path string) string {
			lame := ffmpegEncode(t, filepath.Join(dir, "lame.mp3"), append(tone(44100), "-c:a", "libmp3lame", "-b:a", "64k")...)
			return ffmpegEncode(t, path, "-ss", "0.3", "-t", "0.5", "-i", lame, "-c", "copy")
		}},
		{"a copy out of MP4", func(t *testing.T, path string) string {
			mp4 := ffmpegEncode(t, filepath.Join(dir, "lame.mp4"), append(tone(44100), "-c:a", "libmp3lame", "-b:a", "64k")...)
			return ffmpegEncode(t, path, "-i", mp4, "-c:a", "copy")
		}},
		{"libshine", func(t *testing.T, path string) string {
			if out, err := exec.Command("ffmpeg", "-hide_banner", "-encoders").Output(); err != nil || !bytes.Contains(out, []byte(" libshine ")) {
				t.Skip("this ffmpeg has no libshine encoder")
			}
			return ffmpegEncode(t, path, append(tone(44100), "-c:a", "libshine", "-b:a", "64k")...)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			path := c.make(t, filepath.Join(dir, "out.mp3"))
			doc := mustParseFile(t, path)
			if got, want := doc.Properties().First().TotalSamples, ffmpegDecodedSamples(t, path, 1); got != uint64(want) {
				t.Errorf("TotalSamples %d, want the %d ffmpeg decodes", got, want)
			}
			if hasWarning(doc, wl.WarnTruncatedAudio) {
				t.Errorf("warnings %v, want no truncated-audio", doc.Warnings())
			}
		})
	}
}

// A LAME file a download cut short, at a frame or inside one, at one bitrate or several, plays its
// whole frames less the head's trim and what they hold of the padding ffmpeg drops: what ffmpeg
// decodes from those frames alone. ffmpeg plays a cut frame whose header is left as a whole one, of
// bytes the file does not hold, so its decode of the cut file is no witness. The lame command line
// pads up to 2802 samples, past the last frame and the decoder's 529; ffmpeg's libmp3lame pads less,
// so its header is given such a padding, which ffmpeg trims by. The file reads truncated.
func TestDifferentialMP3CutDownload(t *testing.T) {
	requireTool(t, "ffmpeg")
	dir := t.TempDir()
	for _, c := range []struct {
		name    string
		args    []string
		padding int // the padding the header is given; 0 keeps the encoder's
	}{
		{"cbr", []string{"-b:a", "64k"}, 0},
		{"vbr", []string{"-q:a", "5"}, 0},
		{"cbr, padded as the lame command line pads", []string{"-b:a", "64k"}, 2604},
	} {
		path := ffmpegEncode(t, filepath.Join(dir, "lame.mp3"), append([]string{"-f", "lavfi", "-i",
			"sine=frequency=440:duration=1:sample_rate=44100", "-ac", "1", "-c:a", "libmp3lame"}, c.args...)...)
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		at := 0
		if bytes.HasPrefix(data, []byte("ID3")) {
			at = 10 + (int(data[6])<<21 | int(data[7])<<14 | int(data[8])<<7 | int(data[9]))
		}
		if c.padding > 0 {
			setLAMEPadding(t, data[at:], c.padding)
		}
		starts := mpegFrameStarts(data[at:])
		if len(starts) < 40 {
			t.Fatalf("setup: %s holds %d frames", c.name, len(starts))
		}
		for _, frame := range []int{20, len(starts) - 2, len(starts) - 1} {
			whole := filepath.Join(dir, "whole.mp3")
			if err := os.WriteFile(whole, data[:at+starts[frame]], 0o644); err != nil {
				t.Fatal(err)
			}
			want := ffmpegDecodedSamples(t, whole, 1)
			for _, inside := range []int{0, 50} {
				cut := filepath.Join(dir, "cut.mp3")
				if err := os.WriteFile(cut, data[:at+starts[frame]+inside], 0o644); err != nil {
					t.Fatal(err)
				}
				doc := mustParseFile(t, cut)
				if got := doc.Properties().First().TotalSamples; got != uint64(want) {
					t.Errorf("%s cut %d bytes into frame %d: %d samples, want the %d ffmpeg decodes from the whole frames", c.name, inside, frame, got, want)
				}
				if !hasWarning(doc, wl.WarnTruncatedAudio) {
					t.Errorf("%s cut %d bytes into frame %d: warnings %v, want truncated-audio", c.name, inside, frame, doc.Warnings())
				}
			}
		}
	}
}

// A count the encoder's extension does not vouch for plays what ffmpeg decodes from the frames held:
// GStreamer's xingmux counts its own frame and writes no extension, so nothing is trimmed; mp3splt
// counts a piece one or two frames over beside its source's extension and music length, so ffmpeg
// trims the head and, the count past the frames, nothing off the tail.
func TestDifferentialMP3CountNotVouchedFor(t *testing.T) {
	requireTool(t, "ffmpeg")
	dir := t.TempDir()
	path := ffmpegEncode(t, filepath.Join(dir, "lame.mp3"), "-f", "lavfi", "-i", "sine=frequency=440:duration=1:sample_rate=44100",
		"-ac", "2", "-c:a", "libmp3lame", "-b:a", "128k")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	at := bytes.Index(data, []byte("Info"))
	if at < 0 || data[at+7] != 0x0F {
		t.Fatalf("setup: no Info header with every field at %d", at)
	}
	count, ext := at+8, at+8+4+4+100+4 // the frame count, and the extension behind the counts, seek table and quality
	for _, c := range []struct {
		name    string
		tag     string
		over    uint32
		encoder string // the extension's name, none where empty
		music   uint32 // its music length, kept where 0
	}{
		{"xingmux's Info header", "Info", 1, "", 0},
		{"xingmux's Xing header", "Xing", 1, "", 0},
		{"mp3splt's piece, one frame over", "Info", 1, "LAME3.101", 48900},
		{"mp3splt's piece, two frames over", "Info", 2, "LAME3.101", 48900},
	} {
		t.Run(c.name, func(t *testing.T) {
			b := slices.Clone(data)
			copy(b[at:], c.tag)
			binary.BigEndian.PutUint32(b[count:], binary.BigEndian.Uint32(b[count:])+c.over)
			copy(b[ext:ext+9], make([]byte, 9))
			copy(b[ext:ext+9], c.encoder)
			if c.music > 0 {
				binary.BigEndian.PutUint32(b[ext+28:], c.music)
			}
			out := filepath.Join(dir, "restated.mp3")
			if err := os.WriteFile(out, b, 0o644); err != nil {
				t.Fatal(err)
			}
			doc := mustParseFile(t, out)
			if got, want := doc.Properties().First().TotalSamples, ffmpegDecodedSamples(t, out, 2); got != uint64(want) {
				t.Errorf("TotalSamples %d, want the %d ffmpeg decodes", got, want)
			}
			if hasWarning(doc, wl.WarnTruncatedAudio) {
				t.Errorf("warnings %v, want no truncated-audio", doc.Warnings())
			}
		})
	}
}

// A file shaped as LAME 3.97 and earlier wrote one, the header's byte count the whole file's, its
// tags included, reads the samples ffmpeg decodes.
func TestDifferentialMP3WholeFileByteCount(t *testing.T) {
	requireTool(t, "ffmpeg")
	dir := t.TempDir()
	path := ffmpegEncode(t, filepath.Join(dir, "lame.mp3"), "-f", "lavfi", "-i", "sine=frequency=440:duration=1:sample_rate=44100",
		"-ac", "2", "-c:a", "libmp3lame", "-b:a", "128k", "-id3v2_version", "0")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	at := bytes.Index(data, []byte("Info"))
	if at != 36 || data[at+7] != 0x0F {
		t.Fatalf("setup: no Info header with every field opening the file at %d", at)
	}
	ext := at + 8 + 4 + 4 + 100 + 4 // behind the counts, seek table and quality
	stream := slices.Clone(data)
	copy(stream[ext:ext+9], "LAME3.97 ")
	out := filepath.Join(dir, "lame397.mp3")
	if err := os.WriteFile(out, mp3WholeFileCounted(stream, at+12, ext+28, true, true), 0o644); err != nil {
		t.Fatal(err)
	}
	doc := mustParseFile(t, out)
	if got, want := doc.Properties().First().TotalSamples, ffmpegDecodedSamples(t, out, 2); got != uint64(want) {
		t.Errorf("TotalSamples %d, want the %d ffmpeg decodes", got, want)
	}
	if hasWarning(doc, wl.WarnTruncatedAudio) {
		t.Errorf("warnings %v, want no truncated-audio", doc.Warnings())
	}
}

// setLAMEPadding sets the padding the extension behind the Xing or Info header of stream's first
// frame states.
func setLAMEPadding(t *testing.T, stream []byte, padding int) {
	t.Helper()
	at := bytes.Index(stream[:200], []byte("Info"))
	if at < 0 {
		at = bytes.Index(stream[:200], []byte("Xing"))
	}
	if at < 0 {
		t.Fatal("setup: no Xing or Info header")
	}
	flags, ext := stream[at+7], at+8
	for bit, size := range map[byte]int{1: 4, 2: 4, 4: 100, 8: 4} {
		if flags&bit != 0 {
			ext += size
		}
	}
	if name := string(stream[ext : ext+4]); name != "LAME" && name != "Lavc" {
		t.Fatalf("setup: extension %q", name)
	}
	stream[ext+22] = stream[ext+22]&0xF0 | byte(padding>>8)
	stream[ext+23] = byte(padding)
}

// A joined MP3 holds what its parts hold: the samples ffmpeg decodes from each part alone, where it
// trims that part's own delay and padding, added up. ffmpeg's decode of the join is no witness: it
// trims by the first header alone and plays each later one's frame.
func TestDifferentialMP3JoinedDuration(t *testing.T) {
	requireTool(t, "ffmpeg")
	dir := t.TempDir()
	n := 0
	// part encodes seconds of a tone and returns the file and the samples ffmpeg decodes from it.
	part := func(t *testing.T, seconds int, args ...string) ([]byte, int) {
		n++
		path := ffmpegEncode(t, filepath.Join(dir, fmt.Sprintf("part%d.mp3", n)), append([]string{"-f", "lavfi", "-i",
			fmt.Sprintf("aevalsrc=sin(2*PI*t*(200+%d*t)):d=%d:s=44100", 300*n, seconds), "-ac", "2", "-c:a", "libmp3lame"}, args...)...)
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return data, ffmpegDecodedSamples(t, path, 2)
	}
	cbr := []string{"-b:a", "128k"}
	vbr := []string{"-q:a", "2"}
	bare := []string{"-write_xing", "0", "-id3v2_version", "0"}
	for _, c := range []struct {
		name  string
		parts [][]string // each part's encoder arguments
	}{
		{"one bitrate, each part behind its tag", [][]string{cbr, cbr, cbr}},
		{"one bitrate, untagged", [][]string{append(cbr, "-id3v2_version", "0"), append(cbr, "-id3v2_version", "0")}},
		{"mixed bitrates", [][]string{vbr, vbr, append(vbr, "-id3v2_version", "0")}},
		// Below 64 kbps ffmpeg's header frame is of a higher bitrate than the frames it counts.
		{"one low bitrate", [][]string{{"-b:a", "32k"}, {"-b:a", "32k"}, {"-b:a", "32k", "-id3v2_version", "0"}}},
		{"a headerless part after a headed one", [][]string{cbr, append(cbr, bare...)}},
		{"a headerless part between headed ones, mixed bitrates behind it", [][]string{cbr, append(cbr, bare...), vbr}},
		{"a headerless part before a headed one of another bitrate", [][]string{append([]string{"-b:a", "192k"}, bare...), cbr}},
	} {
		t.Run(c.name, func(t *testing.T) {
			var joined []byte
			want := 0
			for i, args := range c.parts {
				data, samples := part(t, 3+i, args...)
				joined, want = append(joined, data...), want+samples
			}
			path := filepath.Join(dir, "joined.mp3")
			if err := os.WriteFile(path, joined, 0o644); err != nil {
				t.Fatal(err)
			}
			if got := mustParseFile(t, path).Properties().First().TotalSamples; got != uint64(want) {
				t.Errorf("TotalSamples %d, want the %d ffmpeg decodes from the parts", got, want)
			}
		})
	}
}

// A chapter whose download broke off, joined with whole ones, adds the whole frames it holds: what
// ffmpeg decodes from it cut at the frame, as its decoder plays a cut frame too. LAME's own streams, of
// one bitrate and of several, each behind ffmpeg's tag, cut a few bytes into a frame, in the middle of
// one and a byte short of its end.
func TestDifferentialMP3CutChapterJoin(t *testing.T) {
	requireTool(t, "ffmpeg")
	dir := t.TempDir()
	for name, args := range map[string][]string{"cbr": {"-b:a", "96k"}, "vbr": {"-q:a", "4"}} {
		path := ffmpegEncode(t, filepath.Join(dir, name+".mp3"), append([]string{"-f", "lavfi", "-i", "anoisesrc=d=12:c=pink:r=44100:s=9",
			"-ac", "2", "-c:a", "libmp3lame"}, args...)...)
		whole := readFixture(t, path)
		at := bytes.Index(whole, []byte{0xFF, 0xFB})
		starts := mpegFrameStarts(whole[at:])
		held := ffmpegDecodedSamples(t, path, 2)
		for _, frame := range []int{40, len(starts) / 2, len(starts) - 2} {
			frames := filepath.Join(dir, "frames.mp3")
			if err := os.WriteFile(frames, whole[:at+starts[frame]], 0o644); err != nil {
				t.Fatal(err)
			}
			cut := ffmpegDecodedSamples(t, frames, 2)
			size := starts[frame+1] - starts[frame]
			for _, inside := range []int{0, 5, size / 2, size - 1} {
				for chapter := range 3 { // the first, the middle one, the last but one of four
					parts := slices.Repeat([][]byte{whole}, 4)
					parts[chapter] = whole[:at+starts[frame]+inside]
					doc := mustParseBytes(t, slices.Concat(parts...))
					if got, want := doc.Properties().First().TotalSamples, uint64(3*held+cut); got != want {
						t.Errorf("%s, chapter %d of 4 cut %d bytes into frame %d: %d samples, want the parts' %d (%+d)", name, chapter+1, inside, frame, got, want, int64(got-want))
					}
				}
			}
		}
	}
}

// So does one that broke off ahead of a chapter with neither tag nor header, as speech services send
// them, whose frames are shorter or of another rate: the frames of it that lie in the cut one count.
func TestDifferentialMP3CutChapterAheadOfFramesAlone(t *testing.T) {
	requireTool(t, "ffmpeg")
	dir := t.TempDir()
	encode := func(name string, rate, channels int, args ...string) ([]byte, uint64) {
		path := ffmpegEncode(t, filepath.Join(dir, name+".mp3"), append([]string{"-f", "lavfi", "-i", fmt.Sprintf("anoisesrc=d=5:c=pink:r=%d:s=11", rate),
			"-ac", strconv.Itoa(channels), "-c:a", "libmp3lame"}, args...)...)
		return readFixture(t, path), core.SamplesAtRate(uint64(ffmpegDecodedSamples(t, path, channels)), rate, 44100)
	}
	alone := []string{"-write_xing", "0", "-id3v2_version", "0"}
	low, lowHeld := encode("low", 44100, 2, append(alone, "-b:a", "64k")...)
	other, otherHeld := encode("other", 24000, 1, append(alone, "-b:a", "64k")...)
	for name, args := range map[string][]string{"cbr": {"-b:a", "320k"}, "vbr": {"-q:a", "0"}} {
		whole, _ := encode(name, 44100, 2, args...)
		at := bytes.Index(whole, []byte{0xFF, 0xFB})
		starts := mpegFrameStarts(whole[at:])
		for _, frame := range []int{40, len(starts) - 2} {
			path := filepath.Join(dir, "frames.mp3")
			if err := os.WriteFile(path, whole[:at+starts[frame]], 0o644); err != nil {
				t.Fatal(err)
			}
			cut := uint64(ffmpegDecodedSamples(t, path, 2))
			size := starts[frame+1] - starts[frame]
			for _, inside := range []int{1, 5, size / 3, size / 2, size - 209, size - 1} {
				for next, c := range map[string]struct {
					data []byte
					held uint64
				}{"64 kbps": {low, lowHeld}, "24 kHz": {other, otherHeld}} {
					doc := mustParseBytes(t, slices.Concat(whole[:at+starts[frame]+inside], c.data))
					if got, want := doc.Properties().First().TotalSamples, cut+c.held; got != want {
						t.Errorf("%s cut %d bytes into frame %d, then %s: %d samples, want the parts' %d (%+d)", name, inside, frame, next, got, want, int64(got-want))
					}
				}
			}
		}
	}
}

// Chapters of several sample rates, joined, hold what ffmpeg decodes from each alone, counted at the
// first one's rate: a chapter another encoder made is no less audio for it. Each is behind ffmpeg's
// tag, with and without an ID3v1 tag at its end, headed and not; one join's first chapter is cut.
func TestDifferentialMP3JoinOfSeveralRates(t *testing.T) {
	requireTool(t, "ffmpeg")
	dir := t.TempDir()
	type part struct {
		data    []byte
		samples uint64 // that ffmpeg decodes, at rate
		rate    int
	}
	encode := func(rate int, args []string) part {
		path := ffmpegEncode(t, filepath.Join(dir, "part.mp3"), append([]string{"-f", "lavfi", "-i", fmt.Sprintf("anoisesrc=d=4:c=pink:r=%d:s=%d", rate, rate),
			"-ac", "1", "-c:a", "libmp3lame", "-b:a", "64k", "-metadata", "title=Chapter"}, args...)...)
		return part{readFixture(t, path), uint64(ffmpegDecodedSamples(t, path, 1)), rate}
	}
	for name, args := range map[string][]string{
		"headed": nil, "headed, with ID3v1 tags": {"-write_id3v1", "1"},
		"headerless": {"-write_xing", "0"}, "headerless, with ID3v1 tags": {"-write_xing", "0", "-write_id3v1", "1"},
	} {
		at := map[int]part{}
		for _, rate := range []int{24000, 44100, 48000} {
			at[rate] = encode(rate, args)
		}
		cut := at[24000]
		cut.data = cut.data[:len(cut.data)*55/100]
		path := filepath.Join(dir, "cut.mp3")
		if err := os.WriteFile(path, cut.data, 0o644); err != nil {
			t.Fatal(err)
		}
		cut.samples = mustParseFile(t, path).Properties().First().TotalSamples
		if decoded := uint64(ffmpegDecodedSamples(t, path, 1)); decoded < cut.samples || decoded > cut.samples+576 {
			t.Errorf("%s: the cut chapter alone reads %d samples, ffmpeg decodes %d, the cut frame among them", name, cut.samples, decoded)
		}
		for _, parts := range [][]part{
			{at[24000], at[44100]}, {at[24000], at[44100], at[48000]}, {at[24000], at[44100], at[24000]}, {at[44100], at[24000]}, {cut, at[44100]},
		} {
			var data []byte
			var want uint64
			rates := make([]int, len(parts))
			for i, p := range parts {
				data, rates[i] = append(data, p.data...), p.rate
				want += core.SamplesAtRate(p.samples, p.rate, parts[0].rate)
			}
			doc := mustParseBytes(t, data)
			tr := doc.Properties().First()
			if tr.TotalSamples != want || tr.SampleRate != rates[0] || !hasWarning(doc, wl.WarnChainedStream) {
				t.Errorf("%s, %v Hz (first %d bytes): %d samples at %d Hz, warnings %v; want the parts' %d at %d (%+d)", name, rates, len(parts[0].data),
					tr.TotalSamples, tr.SampleRate, doc.Warnings(), want, rates[0], int64(tr.TotalSamples-want))
			}
		}
	}
}

// A free-format stream joined behind an ordinary one counts toward the length. ffmpeg decodes no
// free-format stream and only the first stream of such a join, so it witnesses that half, and the
// samples mpg123 decodes from the free-format file, recorded beside it, the other.
func TestDifferentialMP3FreeFormatJoin(t *testing.T) {
	requireTool(t, "ffmpeg")
	path := filepath.Join(t.TempDir(), "joined.mp3")
	if err := os.WriteFile(path, append(readFixture(t, notagsMP3), readFixture(t, freeformatMP3)...), 0o644); err != nil {
		t.Fatal(err)
	}
	want := ffmpegDecodedSamples(t, notagsMP3, 1) + freeformatSamples
	if got := mustParseFile(t, path).Properties().First().TotalSamples; got != uint64(want) {
		t.Errorf("TotalSamples %d, want the %d ffmpeg decodes from notags.mp3 and mpg123 from the free-format file", got, want)
	}
}

// ADTS chapters that each end with an APE and an ID3v1 tag, joined, hold what ffmpeg decodes from the
// join, and so do the join broken off in its last chapter and what a strip leaves of it.
func TestDifferentialAACChaptersWithAPETags(t *testing.T) {
	requireTool(t, "ffmpeg")
	dir := t.TempDir()
	var joined []byte
	for i := range 4 {
		path := ffmpegEncode(t, filepath.Join(dir, fmt.Sprintf("part%d.aac", i)), "-f", "lavfi", "-i",
			fmt.Sprintf("anoisesrc=d=%d.3:c=pink:r=44100:s=%d", 5+i, i+1), "-ac", "2", "-c:a", "aac", "-b:a", "192k")
		joined = slices.Concat(joined, readFixture(t, path), headedAPETag(t, "Title", fmt.Sprint("Part ", i+1)), id3v1Tag())
	}
	strip, err := mustParseBytes(t, joined).Edit().Prepare(wl.WithLegacyPolicy(wl.LegacyStrip))
	if err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{
		"whole": joined, "broken off": joined[:len(joined)-50_000], "stripped": applyToBytes(t, joined, strip),
	} {
		path := filepath.Join(dir, "joined.aac")
		if err := os.WriteFile(path, data, 0o644); err != nil {
			t.Fatal(err)
		}
		if got, want := mustParseFile(t, path).Properties().First().TotalSamples, uint64(ffmpegDecodedSamples(t, path, 2)); got != want || got < 20*44100 {
			t.Errorf("%s: %d samples, want the %d ffmpeg decodes (%+d)", name, got, want, int64(got-want))
		}
	}
}

// ffprobePacketStarts lists where the packets of a file's first audio stream start, in bytes.
func ffprobePacketStarts(t *testing.T, path string) []int {
	t.Helper()
	out, err := exec.Command("ffprobe", "-hide_banner", "-loglevel", "error", "-select_streams", "a:0",
		"-show_entries", "packet=pos", "-of", "csv=p=0", path).Output()
	if err != nil {
		t.Fatalf("ffprobe %s: %v", path, err)
	}
	var starts []int
	for f := range strings.FieldsSeq(string(out)) {
		n, err := strconv.Atoi(f)
		if err != nil {
			t.Fatalf("ffprobe %s: packet position %q: %v", path, f, err)
		}
		starts = append(starts, n)
	}
	return starts
}

// A FLAC ffmpeg writes to a pipe, whose STREAMINFO states no total, reads the samples ffmpeg
// decodes, with no warning. Cut, it and a file ffmpeg finished read what ffmpeg decodes from the cut
// copy, its whole frames, and warn: a cut inside a frame header, at its end, in its body, or just
// short of its CRC-16.
func TestDifferentialFLACPipeAndCut(t *testing.T) {
	requireTool(t, "ffmpeg")
	requireTool(t, "ffprobe")
	dir := t.TempDir()
	pipeArgs := []string{"-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", "sine=frequency=440:duration=3",
		"-ac", "2", "-ar", "44100", "-c:a", "flac", "-f", "flac", "pipe:1"}
	piped, err := exec.Command("ffmpeg", pipeArgs...).Output()
	if err != nil {
		t.Fatalf("ffmpeg to a pipe: %v", err)
	}
	pipePath := filepath.Join(dir, "pipe.flac")
	if err := os.WriteFile(pipePath, piped, 0o644); err != nil {
		t.Fatal(err)
	}
	finished := ffmpegSine(t, filepath.Join(dir, "file.flac"), 2, 44100, "-c:a", "flac")
	doc := mustParseFile(t, pipePath)
	if got, want := doc.Properties().First().TotalSamples, ffmpegDecodedSamples(t, pipePath, 2); got != uint64(want) || hasWarning(doc, wl.WarnTruncatedAudio) {
		t.Errorf("piped: TotalSamples %d, warnings %v; want the %d ffmpeg decodes, no truncated-audio", got, doc.Warnings(), want)
	}
	for _, src := range []string{pipePath, finished} {
		data, err := os.ReadFile(src)
		if err != nil {
			t.Fatal(err)
		}
		starts := ffprobePacketStarts(t, src)
		if len(starts) < 8 {
			t.Fatalf("setup: %s has %d frames", src, len(starts))
		}
		for _, k := range []int{3, len(starts) / 2, len(starts) - 1} {
			next := len(data)
			if k+1 < len(starts) {
				next = starts[k+1]
			}
			for _, at := range []int{starts[k] + 3, starts[k] + 20, (starts[k] + next) / 2, next - 1} {
				cut := filepath.Join(dir, "cut.flac")
				if err := os.WriteFile(cut, data[:at], 0o644); err != nil {
					t.Fatal(err)
				}
				want := ffmpegDecodedSamples(t, cut, 2)
				doc := mustParseFile(t, cut)
				if got := doc.Properties().First().TotalSamples; got != uint64(want) || countWarnings(doc, wl.WarnTruncatedAudio) != 1 {
					t.Errorf("%s cut at %d, in frame %d: TotalSamples %d, warnings %v; want the %d ffmpeg decodes from the cut copy, one truncated-audio",
						filepath.Base(src), at, k, got, doc.Warnings(), want)
				}
			}
		}
	}
}

// A FLAC whose header its encoder never finished, as flac leaves one written to stdout, holding its
// true total and cut between frames, reads what ffmpeg decodes from the cut copy and warns.
func TestDifferentialFLACUnfinishedCut(t *testing.T) {
	requireTool(t, "ffmpeg")
	requireTool(t, "ffprobe")
	data := readFixture(t, sampleFLAC)
	const body = 8 // STREAMINFO's body: fLaC and its block header before it
	clear(data[body+4 : body+7])
	clear(data[body+18 : body+34])
	unfinished := writeTempFile(t, "unfinished.flac", data)
	starts := ffprobePacketStarts(t, unfinished)
	if len(starts) < 8 {
		t.Fatalf("setup: %d frames", len(starts))
	}
	for _, k := range []int{1, len(starts) / 2, len(starts) - 1} {
		cut := writeTempFile(t, "cut.flac", data[:starts[k]])
		want := ffmpegDecodedSamples(t, cut, 2)
		doc := mustParseFile(t, cut)
		if got := doc.Properties().First().TotalSamples; got != uint64(want) || countWarnings(doc, wl.WarnTruncatedAudio) != 1 {
			t.Errorf("cut where frame %d begins: TotalSamples %d, warnings %v; want the %d ffmpeg decodes, one truncated-audio",
				k, got, doc.Warnings(), want)
		}
	}
}

// asfPackets is where an ASF file's data packets start, the size File Properties gives them, and how
// many its Data Object declares.
func asfPackets(t *testing.T, b []byte) (start, size, count int) {
	t.Helper()
	props, _ := hexBytes(guidFilePropsHex)
	data, _ := hexBytes(guidDataHex)
	p, d := bytes.Index(b, props), bytes.Index(b, data)
	if p < 0 || d < 0 || d+50 > len(b) {
		t.Fatal("setup: no File Properties or Data Object")
	}
	size = int(binary.LittleEndian.Uint32(b[p+24+72:]))
	return d + 50, size, (int(binary.LittleEndian.Uint64(b[d+16:])) - 50) / size
}

// A WMA cut short reads the frames ffmpeg decodes from the cut copy, wherever the cut falls: at a
// packet boundary, or inside a packet, whose superframes before the cut are whole. ffmpeg's own
// encodes hold one frame a superframe, also where a video stream shares the packets (ffmpeg's WMV)
// and where ffmpeg's muxer splits each superframe over packets smaller than it; Windows' hold several
// under the bit reservoir, as Windows writes them and as ffmpeg's muxer copies them. A packet of WMA
// Pro or Voice holds one media object, so one cut inside a packet holds what it does at the packet's
// start; ffmpeg's Voice decoder loses a superframe to the part of that packet, so the count wanted is
// the one it decodes there. WMA Lossless is held to its packets ([TestWMAWholeFramesOfACut]).
func TestDifferentialWMACut(t *testing.T) {
	requireTool(t, "ffmpeg")
	dir := t.TempDir()
	wmv := readFixture(t, ffmpegEncode(t, filepath.Join(dir, "video.wmv"),
		"-f", "lavfi", "-i", "testsrc=duration=6:size=320x240:rate=25", "-f", "lavfi", "-i", "sine=frequency=1000:duration=6",
		"-c:v", "wmv2", "-c:a", "wmav2"))
	split := readFixture(t, ffmpegEncode(t, filepath.Join(dir, "split.wma"),
		"-f", "lavfi", "-i", "sine=frequency=1000:duration=3", "-c:a", "wmav2", "-packet_size", "512"))
	copied := readFixture(t, ffmpegEncode(t, filepath.Join(dir, "copied.wma"), "-i", windowsWMA, "-c", "copy"))
	for _, c := range []struct {
		name     string
		data     []byte
		channels int
		single   bool // one media object fills each packet
	}{
		{"sample.wma", readFixture(t, sampleWMA), 2, false},
		{"video.wmv", wmv, 1, false},
		{"split over packets", split, 1, false},
		{"windows-v2.wma", readFixture(t, windowsWMA), 2, false},
		{"windows-v2.wma copied by ffmpeg", copied, 2, false},
		{"wmapro.wma", readFixture(t, proWMA), 2, true},
		{"wmavoice.wma", readFixture(t, voiceWMA), 1, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			start, size, count := asfPackets(t, c.data)
			ins := []int{0, size / 4, size / 2, size * 3 / 4}
			if !c.single {
				ins = append(ins, size-1)
			}
			cut := filepath.Join(t.TempDir(), "cut.wma")
			for i := range min(count, 16) { // every packet of a short file, or 16 spread over a long one
				k := i * count / min(count, 16)
				decoded := 0
				for _, in := range ins {
					at := start + k*size + in
					if at == start {
						continue
					}
					if err := os.WriteFile(cut, c.data[:at], 0o644); err != nil {
						t.Fatal(err)
					}
					if !c.single || in == 0 {
						decoded = ffmpegDecodedSamples(t, cut, c.channels)
					}
					doc := mustParseFile(t, cut)
					if countWarnings(doc, wl.WarnTruncatedAudio) != 1 {
						t.Errorf("cut %d bytes into packet %d: warnings %v, want one truncated-audio", in, k, doc.Warnings())
					}
					if got := doc.Properties().First().TotalSamples; got != uint64(decoded) {
						t.Errorf("cut %d bytes into packet %d: TotalSamples %d, want the %d ffmpeg decodes", in, k, got, decoded)
					}
				}
			}
		})
	}
}

// A WMA or WMV ffmpeg writes reads the samples ffmpeg decodes, in a file, whose play duration is not
// what it plays, as in a pipe, which it cannot seek back in to state that and its Data Object's size;
// the two hash and warn alike: WMA v1 and v2, WMVs whose Simple Index Object, an entry for each second
// of video, is shorter and longer than a packet, and stream copies of Windows' WMA v2 and Pro, and of
// WMA Lossless, whose millisecond span is within 2 ms of what ffmpeg decodes.
func TestDifferentialWMAPipe(t *testing.T) {
	requireTool(t, "ffmpeg")
	dir := t.TempDir()
	for _, c := range []struct {
		name, ext string
		args      []string
		channels  int
		exact     bool
	}{
		{"WMA v2", "wma", []string{"-f", "lavfi", "-i", "sine=frequency=440:duration=3", "-ac", "2", "-c:a", "wmav2"}, 2, true},
		{"WMA v1 at 22.05 kHz", "wma", []string{"-f", "lavfi", "-i", "sine=frequency=440:duration=7.3:sample_rate=22050", "-c:a", "wmav1"}, 1, true},
		{"WMV", "wmv", []string{"-f", "lavfi", "-i", "testsrc=duration=8:size=160x120:rate=25", "-f", "lavfi", "-i", "sine=frequency=330:duration=8",
			"-c:v", "wmv2", "-c:a", "wmav2"}, 1, true},
		{"WMV, its index longer than a packet", "wmv", []string{"-f", "lavfi", "-i", "testsrc=duration=600:size=64x48:rate=5",
			"-f", "lavfi", "-i", "sine=frequency=330:duration=600:sample_rate=22050", "-c:v", "wmv2", "-c:a", "wmav2", "-b:a", "32k"}, 1, true},
		{"WMA v2 by Windows, copied", "wma", []string{"-i", windowsWMA, "-c", "copy"}, 2, true},
		{"WMA Pro, copied", "wma", []string{"-i", proWMA, "-c", "copy"}, 2, true},
		{"WMA Pro of a trimmed end, copied", "wma", []string{"-i", proTrimWMA, "-c", "copy"}, 2, true},
		{"WMA Lossless, copied", "wma", []string{"-i", lossless24WMA, "-c", "copy"}, 2, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			finished := ffmpegEncode(t, filepath.Join(dir, "file."+c.ext), c.args...)
			full := append([]string{"-hide_banner", "-loglevel", "error"}, c.args...)
			out, err := exec.Command("ffmpeg", append(full, "-f", "asf", "pipe:1")...).Output()
			if err != nil {
				t.Fatalf("ffmpeg to a pipe: %v", err)
			}
			pipe := filepath.Join(dir, "pipe."+c.ext)
			if err := os.WriteFile(pipe, out, 0o644); err != nil {
				t.Fatal(err)
			}
			doc, decoded := mustParseFile(t, pipe), ffmpegDecodedSamples(t, pipe, c.channels)
			for path, tr := range map[string]wl.AudioTrack{"pipe": doc.Properties().First(), "file": mustParseFile(t, finished).Properties().First()} {
				if c.exact && tr.TotalSamples != uint64(decoded) {
					t.Errorf("%s: TotalSamples %d, want the %d ffmpeg decodes", path, tr.TotalSamples, decoded)
				}
				if want := time.Duration(decoded) * time.Second / 44100; !c.exact && (tr.Duration <= 0 || (tr.Duration-want).Abs() > 2*time.Millisecond) {
					t.Errorf("%s: Duration %v; want within 2 ms of the %v ffmpeg decodes", path, tr.Duration, want)
				}
			}
			if got, want := warningCodes(doc), warningCodes(mustParseFile(t, finished)); !slices.Equal(got, want) {
				t.Errorf("warnings %v, want the finished file's %v", doc.Warnings(), want)
			}
			if !essenceOf(t, out).Equal(essenceOf(t, readFixture(t, finished))) {
				t.Error("the piped file hashes apart from the finished one")
			}
		})
	}
}

// ffprobeAudio reports the played sample rate, channel count and profile name of a
// file's first audio stream.
func ffprobeAudio(t *testing.T, path string) (rate, channels int, profile string) {
	t.Helper()
	s := ffprobeStream(t, path)
	return s.SampleRate, s.Channels, s.Profile
}

// lookupCI looks up a key case-insensitively (ffmpeg lowercases standard Vorbis
// keys but preserves custom ones).
func lookupCI(m map[string]string, key string) string {
	if v, ok := m[key]; ok {
		return v
	}
	for k, v := range m {
		if equalFold(k, key) {
			return v
		}
	}
	return ""
}

func equalFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		ca, cb := a[i], b[i]
		if 'A' <= ca && ca <= 'Z' {
			ca += 'a' - 'A'
		}
		if 'A' <= cb && cb <= 'Z' {
			cb += 'a' - 'A'
		}
		if ca != cb {
			return false
		}
	}
	return true
}

// ffmpegPCM is the 16-bit samples ffmpeg decodes from a file's first audio stream.
func ffmpegPCM(t *testing.T, path string) []byte {
	t.Helper()
	pcm, err := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-i", path,
		"-map", "0:a:0", "-f", "s16le", "-c:a", "pcm_s16le", "-").Output()
	if err != nil {
		t.Fatalf("ffmpeg decode %s: %v", path, err)
	}
	return pcm
}

// A file whose rewrite holds the bytes ahead of its audio in a GEOB frame of its leading tag plays as
// the clean stream: ffmpeg decodes the same samples, and ffprobe's tags show none of the bytes the
// frame holds. MP3 and ADTS behind a v2.3 tag, the GEOB its last frame, and a v2.4 one, its first;
// FLAC behind a stray v2.4 tag read plain, whose GEOB carries a data-length indicator.
func TestDifferentialKeptBytesInAFrame(t *testing.T) {
	requireTool(t, "ffmpeg")
	requireTool(t, "ffprobe")
	const marker = "kept bytes ahead of the audio "
	kept := bytes.Repeat([]byte(marker), (70<<10)/len(marker)+1)
	mp3, adts, flac := mp3Audio(t), readFixture(t, notagsAAC), readFixture(t, notagsFLAC)
	for _, c := range []struct {
		name     string
		lead     []byte
		stream   []byte
		ext      string
		geob     []byte
		strayTag bool
	}{
		{"MP3, v2.3", testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "Tag Title")), mp3, "mp3", keptFrame(3, kept), false},
		{"MP3, v2.4", testfile.ID3v2(4, testfile.TextFrame(4, "TIT2", "Tag Title")), mp3, "mp3", keptFrame(4, kept), false},
		{"ADTS, v2.3", testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "Tag Title")), adts, "aac", keptFrame(3, kept), false},
		{"ADTS, v2.4", testfile.ID3v2(4, testfile.TextFrame(4, "TIT2", "Tag Title")), adts, "aac", keptFrame(4, kept), false},
		{"FLAC, a stray v2.4 tag read plain", testfile.ID3v2(4, plainFrames()), flac, "flac", keptFramePlain(kept), true},
	} {
		t.Run(c.name, func(t *testing.T) {
			src := slices.Concat(declaring(c.lead, len(kept)+len(c.stream)+1000), kept, c.stream)
			ed := mustParseBytes(t, src).Edit().Set(tag.Album, "Edited")
			plan, err := ed.Prepare(wl.WithVerifyEssence())
			if err != nil {
				t.Fatal(err)
			}
			out := applyToBytes(t, src, plan)
			if !bytes.Contains(out, c.geob) {
				t.Fatal("setup: the rewrite does not hold the bytes ahead of the audio in a GEOB frame")
			}
			dir := t.TempDir()
			written, clean := filepath.Join(dir, "written."+c.ext), filepath.Join(dir, "clean."+c.ext)
			if c.strayTag {
				// The FLAC rewrite also writes the album into the stream's own comments.
				clean = filepath.Join(dir, "clean-edited."+c.ext)
				out := out[bytes.Index(out, []byte("fLaC")):]
				if err := os.WriteFile(clean, out, 0o644); err != nil {
					t.Fatal(err)
				}
			} else if err := os.WriteFile(clean, c.stream, 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(written, out, 0o644); err != nil {
				t.Fatal(err)
			}
			if got, want := ffmpegPCM(t, written), ffmpegPCM(t, clean); len(want) == 0 || !bytes.Equal(got, want) {
				t.Errorf("ffmpeg decodes %d bytes of samples, want the clean stream's %d", len(got), len(want))
			}
			probe, err := exec.Command("ffprobe", "-hide_banner", "-loglevel", "error", "-show_entries",
				"format_tags:stream_tags", "-of", "json", written).Output()
			if err != nil {
				t.Fatalf("ffprobe: %v", err)
			}
			if bytes.Contains(probe, []byte(strings.TrimSpace(marker))) || !bytes.Contains(probe, []byte("Edited")) {
				t.Errorf("ffprobe's tags hold the kept bytes, or not the edit:\n%.2000s", probe)
			}
		})
	}
}

// An ADTS stream that lost bytes, from inside one frame to inside another, holds the frames before the
// torn one and those from the next header its length does not run past, and ffmpeg plays those: all
// of them at most tears, fewer where the torn bytes spell a sync word that leads it past whole ones.
func TestDifferentialADTSTornStream(t *testing.T) {
	requireTool(t, "ffmpeg")
	dir := t.TempDir()
	whole := ffmpegEncode(t, filepath.Join(dir, "whole.aac"), "-f", "lavfi", "-i", "anoisesrc=d=8:c=pink:r=44100:s=7", "-ac", "2", "-c:a", "aac", "-b:a", "96k")
	data := readFixture(t, whole)
	starts := append(unitStarts("ADTS", data), len(data))
	rng := rand.New(rand.NewPCG(3, 5))
	const tears = 12
	same := 0
	for i := range tears {
		first := 5 + rng.IntN(len(starts)-40)
		last := first + 1 + rng.IntN(20)
		inside := func(k int) int { return starts[k] + 8 + rng.IntN(starts[k+1]-starts[k]-8) }
		from, to := inside(first), inside(last)
		path := filepath.Join(dir, fmt.Sprintf("torn%d.aac", i))
		if err := os.WriteFile(path, slices.Concat(data[:from], data[to:]), 0o644); err != nil {
			t.Fatal(err)
		}
		next, _ := slices.BinarySearch(starts, to+starts[first+1]-from) // the header the torn frame's length ends at or before
		want := uint64(first+len(starts)-1-next) * 1024
		doc := mustParseFile(t, path)
		if got := doc.Properties().First().TotalSamples; got != want || !hasWarning(doc, wl.WarnTrailingBytes) {
			t.Errorf("torn from %d (frame %d) to %d (frame %d): %d samples, warnings %v; want %d", from, first, to, last, got, doc.Warnings(), want)
		}
		decoded := uint64(ffmpegDecodedSamples(t, path, 2))
		if decoded > want {
			t.Errorf("torn from frame %d to %d: ffmpeg decodes %d samples, more than the %d read", first, last, decoded, want)
		}
		if decoded == want {
			same++
		}
	}
	if same < tears/2 {
		t.Errorf("ffmpeg decodes what is read at %d of %d tears, want most", same, tears)
	}
}

// A rip that opens with an intro in a format of its own is as long as ffmpeg plays it, at the intro's
// rate.
func TestDifferentialADTSIntroInAnotherFormat(t *testing.T) {
	requireTool(t, "ffmpeg")
	dir := t.TempDir()
	var rip []byte
	for i, src := range [][2]string{{"anoisesrc=d=2:c=pink:r=44100:s=7", "2"}, {"anoisesrc=d=5:c=pink:r=48000:s=9", "1"}} {
		rip = append(rip, readFixture(t, ffmpegEncode(t, filepath.Join(dir, fmt.Sprintf("%d.aac", i)), "-f", "lavfi", "-i", src[0], "-ac", src[1], "-c:a", "aac", "-b:a", "64k"))...)
	}
	path := filepath.Join(dir, "rip.aac")
	if err := os.WriteFile(path, rip, 0o644); err != nil {
		t.Fatal(err)
	}
	got, want := int(mustParseFile(t, path).Properties().First().TotalSamples), ffmpegDecodedSamples(t, path, 2)
	if d := got - want; d < -2 || d > 2 { // the resampler's rounding
		t.Errorf("%d samples, want ffmpeg's %d", got, want)
	}
}

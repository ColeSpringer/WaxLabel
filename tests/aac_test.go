package waxlabel_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	wl "github.com/colespringer/waxlabel"
	"github.com/colespringer/waxlabel/internal/core"
	"github.com/colespringer/waxlabel/internal/testfile"
	"github.com/colespringer/waxlabel/tag"
)

const (
	sampleAAC = "../testdata/sample.aac" // ffmpeg-authored: front ID3v2 + ADTS
	notagsAAC = "../testdata/notags.aac" // bare ADTS, no ID3
	heaacAAC  = "../testdata/heaac_v1.aac"
)

func TestAACParse(t *testing.T) {
	doc := mustParseFile(t, sampleAAC)
	if doc.Format() != wl.FormatAAC {
		t.Fatalf("format = %v, want AAC", doc.Format())
	}
	f := doc.Fields()
	if f.Title != "Sample Title" {
		t.Errorf("title = %q", f.Title)
	}
	if len(f.Artists) != 1 || f.Artists[0] != "Sample Artist" {
		t.Errorf("artists = %v", f.Artists)
	}
	if f.Album != "Sample Album" {
		t.Errorf("album = %q", f.Album)
	}
	if f.RecordingDate != "2021" {
		t.Errorf("date = %q, want 2021", f.RecordingDate)
	}
	if len(f.Genres) != 1 || f.Genres[0] != "Rock" {
		t.Errorf("genre = %v, want [Rock]", f.Genres)
	}
	if f.TrackNumber != 3 || f.TrackTotal != 12 {
		t.Errorf("track = %d/%d, want 3/12", f.TrackNumber, f.TrackTotal)
	}
	tr := doc.Properties().First()
	if tr.SampleRate != 44100 {
		t.Errorf("sample rate = %d, want 44100", tr.SampleRate)
	}
	if tr.Channels != 1 {
		t.Errorf("channels = %d, want 1", tr.Channels)
	}
	if tr.Codec != "AAC" {
		t.Errorf("codec = %q, want AAC", tr.Codec)
	}
	// The AAC object type is preserved as the profile under the canonical "AAC".
	if tr.CodecProfile != "AAC LC" {
		t.Errorf("codec profile = %q, want AAC LC", tr.CodecProfile)
	}
	if tr.Duration <= 0 {
		t.Errorf("duration = %v, want > 0", tr.Duration)
	}
	// ffmpeg stamps an "encoder=Lavf..." (TSSE) frame: the inherited-encoder signal.
	if !hasWarning(doc, wl.WarnInheritedEncoder) {
		t.Errorf("expected inherited-encoder warning, got %v", doc.Warnings())
	}
}

func TestAACParseNoTags(t *testing.T) {
	doc := mustParseFile(t, notagsAAC)
	if doc.Format() != wl.FormatAAC {
		t.Fatalf("format = %v, want AAC", doc.Format())
	}
	if doc.Tags().Len() != 0 {
		t.Errorf("expected no tags, got %d", doc.Tags().Len())
	}
	tr := doc.Properties().First()
	if tr.SampleRate != 44100 {
		t.Errorf("sample rate = %d, want 44100", tr.SampleRate)
	}
	if tr.Channels != 1 {
		t.Errorf("channels = %d, want 1", tr.Channels)
	}
	if tr.Duration <= 0 {
		t.Error("duration should be > 0 even without tags (cheap first-frame estimate)")
	}
}

// ADTS stream is copied verbatim: the essence digest is unchanged across a tag edit, for both a
// tagged file (ID3 region resized) and a bare file (ID3 region created from nothing).
func TestAACEssenceStableAcrossTagEdit(t *testing.T) {
	for _, f := range []string{sampleAAC, notagsAAC} {
		src := readFixture(t, f)
		before := essenceOf(t, src)

		plan, err := mustParseBytes(t, src).Edit().Set(tag.Title, "Edited").Prepare()
		if err != nil {
			t.Fatalf("%s: prepare: %v", f, err)
		}
		out := applyToBytes(t, src, plan)
		if after := essenceOf(t, out); !before.Equal(after) {
			t.Errorf("%s: audio essence changed across a tag edit", f)
		}
		got := mustParseBytes(t, out)
		if got.Fields().Title != "Edited" {
			t.Errorf("%s: title = %q after edit", f, got.Fields().Title)
		}
		if before.ExtentVersion != "aac-adts-v2" {
			t.Errorf("%s: extent version = %q, want aac-adts-v2", f, before.ExtentVersion)
		}
	}
}

// Write-side differential: an independent tool must read the written tags and
// accept the audio. These skip when ffmpeg/ffprobe are absent.

func TestAACDifferentialFFprobeReadsOurTags(t *testing.T) {
	requireTool(t, "ffprobe")
	// The tagged fixture resizes an existing ID3; the bare one gets a fresh ID3v2.
	for _, f := range []string{sampleAAC, notagsAAC} {
		path := copyToTemp(t, f)
		plan, err := mustParseFile(t, path).Edit().
			Set(tag.Title, "Differential Title").
			Set(tag.Album, "Differential Album").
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
			t.Fatalf("%s: ffprobe: %v", f, err)
		}
		var probe struct {
			Format struct {
				Tags map[string]string `json:"tags"`
			} `json:"format"`
		}
		if err := json.Unmarshal(out, &probe); err != nil {
			t.Fatalf("%s: parse ffprobe json: %v\n%s", f, err, out)
		}
		for k, want := range map[string]string{
			"title": "Differential Title", "album": "Differential Album", "CUSTOM_TAG": "custom-value",
		} {
			if got := lookupCI(probe.Format.Tags, k); got != want {
				t.Errorf("%s: ffprobe tag %q = %q, want %q (all: %v)", f, k, got, want, probe.Format.Tags)
			}
		}
	}
}

func TestAACDifferentialFFmpegDecodes(t *testing.T) {
	requireTool(t, "ffmpeg")
	for _, f := range []string{sampleAAC, notagsAAC} {
		path := copyToTemp(t, f)
		plan, err := mustParseFile(t, path).Edit().
			Set(tag.Title, "Valid AAC").
			AddPicture(wl.Picture{Type: wl.PicFrontCover, MIME: "image/png", Data: testfile.PNG()}).
			Prepare()
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := plan.Execute(context.Background(), wl.SaveBack()); err != nil {
			t.Fatal(err)
		}
		// Decoding fails if the ADTS framing is broken, e.g. the new ID3 ran into the
		// first frame.
		cmd := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error",
			"-i", path, "-map", "0:a", "-f", "null", "-")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s: ffmpeg rejected our output: %v\n%s", f, err, out)
		}
		if got := mustParseFile(t, path).Fields().Title; got != "Valid AAC" {
			t.Errorf("%s: title after edit = %q", f, got)
		}
	}
}

// sample.aac cut inside its last frame warns that the frame runs past the end of the file, by the
// bytes it lacks, and reads its whole frames, as it does cut at that frame's start, which warns of
// nothing.
func TestAACCutInsideItsLastFrameWarns(t *testing.T) {
	data := readFixture(t, sampleAAC)
	const streamAt = 165 // behind the ID3v2 tag
	starts := unitStarts("ADTS", data[streamAt:])
	last := streamAt + starts[len(starts)-1]
	frames := uint64(len(starts) - 1)
	for _, c := range []struct {
		name string
		at   int
		past int // bytes the cut frame lacks, 0 for none cut
	}{
		{"inside the last frame", last + 10, len(data) - last - 10},
		{"one byte short of the end", len(data) - 1, 1},
		{"at the last frame's start", last, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			doc := mustParseBytes(t, data[:c.at])
			if got := doc.Properties().First().TotalSamples; got != frames*1024 {
				t.Errorf("TotalSamples %d, want the %d whole frames'", got, frames)
			}
			w, ok := docWarning(doc, wl.WarnTruncatedAudio)
			if want := fmt.Sprintf("the last ADTS frame, by %d byte(s), declares more audio than the file holds", c.past); ok != (c.past > 0) ||
				ok && !strings.HasPrefix(w.Message, want) {
				t.Errorf("truncated-audio warning %q (present %v), want it to begin %q (or none for 0 bytes)", w.Message, ok, want)
			}
		})
	}
}

// ADTS carries no SBR signalling, so the frames themselves are parsed: the fixtures report the
// played geometry ffprobe reports, and the ADTS twin of an MP4 stream reports what the MP4 does.
func TestAACImplicitSBRDetected(t *testing.T) {
	cases := []struct {
		path           string
		rate, channels int
		profile        string
	}{
		{heaacAAC, 44100, 2, "HE-AAC"},
		{"../testdata/heaac_v2.aac", 48000, 2, "HE-AAC v2"},
		{"../testdata/notags.aac", 44100, 1, "AAC LC"},
	}
	for _, c := range cases {
		tr := mustParseFile(t, c.path).Properties().Tracks[0]
		if tr.SampleRate != c.rate || tr.Channels != c.channels || tr.Codec != "AAC" || tr.CodecProfile != c.profile {
			t.Errorf("%s: %d Hz / %d ch %s/%s, want %d/%d AAC/%s", c.path, tr.SampleRate, tr.Channels, tr.Codec, tr.CodecProfile, c.rate, c.channels, c.profile)
		}
		if tr.SampleRate > 0 && tr.TotalSamples > 0 {
			want := core.SamplesToDuration(tr.TotalSamples, tr.SampleRate)
			if d := tr.Duration - want; d < -time.Millisecond || d > time.Millisecond {
				t.Errorf("%s: TotalSamples %d at %d Hz is %v, but Duration is %v", c.path, tr.TotalSamples, tr.SampleRate, want, tr.Duration)
			}
		}
	}
}

// Behind an ID3v2 tag and a gap the SBR probe starts at the first frame, so an HE-AAC stream reads
// the played geometry it reads without them.
func TestAACImplicitSBRDetectedBehindGap(t *testing.T) {
	lead := testfile.ID3v2(4, testfile.TextFrame(4, "TIT2", "x"))
	for _, path := range []string{heaacAAC, "../testdata/heaac_v2.aac"} {
		plain := readFixture(t, path)
		want := mustParseBytes(t, plain).Properties()
		if p := want.First().CodecProfile; !strings.HasPrefix(p, "HE-AAC") {
			t.Fatalf("%s reads profile %q, want an HE-AAC fixture", path, p)
		}
		if got := mustParseBytes(t, slices.Concat(lead, []byte{1, 2, 3}, plain)).Properties(); !reflect.DeepEqual(got, want) {
			t.Errorf("%s behind a tag and a gap: %+v, want the plain stream's %+v", path, got, want)
		}
	}
}

// SBR detection does not change the essence digest: the salt comes from the header alone, so the
// HE-AAC fixtures keep the sums recorded before frame parsing existed.
func TestAACDigestUnchangedBySBRDetection(t *testing.T) {
	for path, want := range map[string]string{
		heaacAAC:                   "sha256/aac-adts-v2:0a36515dc52e76b86865cd32390377203874295adc8f99744146f4c67688a719",
		"../testdata/heaac_v2.aac": "sha256/aac-adts-v2:3b5da3c46f7200e2f01f3137f2086ac3c816c92927739a0b1aa6bff848050ce3",
	} {
		got, err := mustParseFile(t, path).HashAudioEssence(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if got.String() != want {
			t.Errorf("%s digest = %s, want %s", path, got, want)
		}
	}
}

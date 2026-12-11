package waxlabel_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"

	wl "github.com/colespringer/waxlabel"
	"github.com/colespringer/waxlabel/internal/testfile"
	"github.com/colespringer/waxlabel/tag"
	"github.com/colespringer/waxlabel/waxerr"
)

const (
	sampleOgg     = "../testdata/sample.ogg"
	sampleOpus    = "../testdata/sample.opus"
	sampleOggFLAC = "../testdata/sample.oga"
	notagsOgg     = "../testdata/notags.ogg"
	notagsOggFLAC = "../testdata/notags.oga"
)

// oggFixtures is every Ogg mapping WaxLabel writes. The page layer, the comment codec, and the
// rewrite path are shared, so the invariants below run over all three; only cover-art storage
// differs (FLAC uses a native PICTURE block), and that is transparent to these tests.
var oggFixtures = []string{sampleOgg, sampleOpus, sampleOggFLAC}

// pattern returns n deterministic bytes; a stand-in cover payload large enough to push the comment
// header past one page when needed.
func pattern(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i*131 + 7)
	}
	return b
}

// essenceOf parses in-memory bytes and returns the encoded-essence digest.
func essenceOf(t *testing.T, data []byte) wl.AudioDigest {
	t.Helper()
	doc := mustParseBytes(t, data)
	d, err := doc.HashAudioEssence(context.Background(), wl.WithHashSource(wl.BytesSource(data)))
	if err != nil {
		t.Fatalf("hash essence: %v", err)
	}
	return d
}

func TestOggParse(t *testing.T) {
	cases := []struct {
		path    string
		format  wl.Format
		codec   string
		rate    int
		chans   int
		title   string
		hasDate bool
	}{
		{sampleOgg, wl.FormatOggVorbis, "Vorbis", 44100, 2, "Sample Title", true},
		{sampleOpus, wl.FormatOggOpus, "Opus", 48000, 2, "Sample Title", true},
		{sampleOggFLAC, wl.FormatOggFLAC, "FLAC", 44100, 2, "Sample Title", true},
	}
	for _, c := range cases {
		doc := mustParseFile(t, c.path)
		if doc.Format() != c.format {
			t.Errorf("%s: format = %v, want %v", c.path, doc.Format(), c.format)
		}
		tr := doc.Properties().First()
		if tr.Codec != c.codec || tr.SampleRate != c.rate || tr.Channels != c.chans {
			t.Errorf("%s: track = %+v, want codec %s rate %d chans %d", c.path, tr, c.codec, c.rate, c.chans)
		}
		if tr.Duration <= 0 {
			t.Errorf("%s: duration = %v, want > 0", c.path, tr.Duration)
		}
		if doc.Fields().Title != c.title {
			t.Errorf("%s: title = %q, want %q", c.path, doc.Fields().Title, c.title)
		}
		if c.hasDate && doc.Fields().RecordingDate != "2021" {
			t.Errorf("%s: DATE should map to RecordingDate=2021, got %q", c.path, doc.Fields().RecordingDate)
		}
		// ffmpeg-encoded fixtures carry an "encoder=Lavf..." vendor stamp.
		if !hasWarning(doc, wl.WarnInheritedEncoder) {
			t.Errorf("%s: expected inherited-encoder warning", c.path)
		}
		if len(doc.Families()) == 0 {
			t.Errorf("%s: Families() should be non-empty", c.path)
		}
	}
}

// core invariant: editing tags must not disturb the audio packet payloads (the essence), and the
// values must read back.
func TestOggRoundTripPreservesEssence(t *testing.T) {
	for _, f := range oggFixtures {
		src := readFixture(t, f)
		before := essenceOf(t, src)

		plan, err := mustParseBytes(t, src).Edit().
			Set(tag.Title, "Changed Title").
			Set(tag.Artist, "First", "Second").
			Set(tag.Key("CUSTOM_X"), "cval").
			Clear(tag.Genre).
			Prepare()
		if err != nil {
			t.Fatalf("%s: prepare: %v", f, err)
		}
		out := applyToBytes(t, src, plan)

		if after := essenceOf(t, out); !before.Equal(after) {
			t.Errorf("%s: audio essence changed across a tag edit", f)
		}
		got := mustParseBytes(t, out)
		if got.Fields().Title != "Changed Title" {
			t.Errorf("%s: title = %q", f, got.Fields().Title)
		}
		if a := got.Fields().Artists; len(a) != 2 || a[0] != "First" || a[1] != "Second" {
			t.Errorf("%s: artists = %v", f, a)
		}
		if v, ok := got.Get(tag.Key("CUSTOM_X")); !ok || v[0] != "cval" {
			t.Errorf("%s: custom key not round-tripped: %v", f, v)
		}
		if _, ok := got.Get(tag.Genre); ok {
			t.Errorf("%s: GENRE should have been cleared", f)
		}
	}
}

func TestOggNoOpWritesNothing(t *testing.T) {
	for _, f := range oggFixtures {
		path := copyToTemp(t, f)
		doc := mustParseFile(t, path)
		plan, err := doc.Edit().Set(tag.Title, doc.Fields().Title).Prepare() // same value
		if err != nil {
			t.Fatal(err)
		}
		if !plan.IsNoOp() {
			t.Errorf("%s: re-setting the same title should be a no-op", f)
		}
		_, res, err := plan.Execute(context.Background(), wl.SaveBack())
		if err != nil {
			t.Fatal(err)
		}
		if res.Committed {
			t.Errorf("%s: a no-op SaveBack must not write", f)
		}
	}
}

// adds and removes a small cover (one comment page, no renumber) and confirms the picture
// round-trips and the essence is intact.
func TestOggCoverSmall(t *testing.T) {
	for _, f := range oggFixtures {
		src := readFixture(t, f)
		before := essenceOf(t, src)

		plan, err := mustParseBytes(t, src).Edit().
			AddPicture(wl.Picture{Type: wl.PicFrontCover, Data: testfile.PNG()}).Prepare()
		if err != nil {
			t.Fatal(err)
		}
		out := applyToBytes(t, src, plan)
		if after := essenceOf(t, out); !before.Equal(after) {
			t.Errorf("%s: essence changed adding a small cover", f)
		}
		got := mustParseBytes(t, out)
		if len(got.Pictures()) != 1 || got.Pictures()[0].Type != wl.PicFrontCover {
			t.Fatalf("%s: expected one front-cover picture, got %+v", f, got.Pictures())
		}

		// Remove it again.
		plan2, _ := got.Edit().ClearPictures().Prepare()
		out2 := applyToBytes(t, out, plan2)
		if len(mustParseBytes(t, out2).Pictures()) != 0 {
			t.Errorf("%s: ClearPictures should remove the cover", f)
		}
		if after := essenceOf(t, out2); !before.Equal(after) {
			t.Errorf("%s: essence changed removing the cover", f)
		}
	}
}

// adds a cover large enough that the comment header spills onto another page, forcing the
// audio-page renumber path. The audio essence must still be byte-identical and the picture must
// survive.
func TestOggCoverRenumberPreservesEssence(t *testing.T) {
	cover := pattern(70000) // base64 ~93 KiB > one 65025-byte page body
	for _, f := range oggFixtures {
		src := readFixture(t, f)
		before := essenceOf(t, src)

		// pattern() is non-image filler for the renumber path; WithUnrecognizedPictures skips validation.
		plan, err := mustParseBytes(t, src).Edit().
			AddPicture(wl.Picture{Type: wl.PicFrontCover, MIME: "image/png", Data: cover}).
			Prepare(wl.WithUnrecognizedPictures())
		if err != nil {
			t.Fatal(err)
		}
		if !slices.ContainsFunc(plan.Report().Operations, func(op string) bool {
			return strings.Contains(op, "renumber")
		}) {
			t.Fatalf("%s: expected a renumber operation, got %v", f, plan.Report().Operations)
		}
		out := applyToBytes(t, src, plan)
		if after := essenceOf(t, out); !before.Equal(after) {
			t.Errorf("%s: essence changed after a renumbering cover add", f)
		}
		got := mustParseBytes(t, out)
		pics := got.Pictures()
		if len(pics) != 1 || !slices.Equal(pics[0].Data, cover) {
			t.Errorf("%s: cover did not round-trip through the renumber path", f)
		}
		if got.Fields().Title != "Sample Title" {
			t.Errorf("%s: tags disturbed by cover add: title %q", f, got.Fields().Title)
		}
	}
}

// SaveBack with WithVerifyEssence, which re-reads the written file and re-hashes its essence
// (verifyOutput), plus a renumbering cover add: the buffered file write, the renumber loop, and
// output verification are covered end to end.
func TestOggSaveBackVerifyEssence(t *testing.T) {
	for _, f := range oggFixtures {
		path := copyToTemp(t, f)
		plan, err := mustParseFile(t, path).Edit().
			Set(tag.Album, "Verified").
			AddPicture(wl.Picture{Type: wl.PicFrontCover, MIME: "image/png", Data: pattern(70000)}).
			Prepare(wl.WithVerifyEssence(), wl.WithUnrecognizedPictures())
		if err != nil {
			t.Fatalf("%s: prepare: %v", f, err)
		}
		_, res, err := plan.Execute(context.Background(), wl.SaveBack())
		if err != nil {
			t.Fatalf("%s: SaveBack with verify failed: %v", f, err)
		}
		if !res.Committed {
			t.Errorf("%s: expected the write to be committed", f)
		}
		got := mustParseFile(t, path)
		if got.Fields().Album != "Verified" {
			t.Errorf("%s: album = %q", f, got.Fields().Album)
		}
		if len(got.Pictures()) != 1 {
			t.Errorf("%s: pictures = %d, want 1", f, len(got.Pictures()))
		}
	}
}

// Opus R128 stays distinct from ReplayGain: an R128_* tag passes through as its own canonical key
// and is never folded into the ReplayGain keys.
func TestOggOpusR128NotMappedToReplayGain(t *testing.T) {
	src := readFixture(t, sampleOpus)
	plan, err := mustParseBytes(t, src).Edit().Set(tag.Key("R128_TRACK_GAIN"), "-2048").Prepare()
	if err != nil {
		t.Fatal(err)
	}
	got := mustParseBytes(t, applyToBytes(t, src, plan))
	if v, ok := got.Get(tag.Key("R128_TRACK_GAIN")); !ok || v[0] != "-2048" {
		t.Errorf("R128_TRACK_GAIN not preserved as its own key: %v", v)
	}
	if _, ok := got.Get(tag.ReplayGainTrackGain); ok {
		t.Error("R128 gain must not be mapped to REPLAYGAIN_TRACK_GAIN")
	}
}

func TestOggChainedReadBestEffortWriteRefused(t *testing.T) {
	chained := append(slices.Clone(readFixture(t, sampleOgg)), readFixture(t, notagsOgg)...)
	doc := mustParseBytes(t, chained)

	if !slices.ContainsFunc(doc.Warnings(), func(w wl.Warning) bool {
		return w.Code == wl.WarnChainedStream && strings.Contains(w.Message, "its length and bitrate are its links' added up")
	}) {
		t.Errorf("warnings = %v, want chained-stream saying the links are added up", doc.Warnings())
	}
	if doc.Fields().Title != "Sample Title" {
		t.Errorf("best-effort read should still surface the first stream's title, got %q", doc.Fields().Title)
	}
	if _, err := doc.Edit().Set(tag.Title, "nope").Prepare(); !errors.Is(err, waxerr.ErrChainedStream) {
		t.Errorf("writing a chained stream should fail with ErrChainedStream, got %v", err)
	}
	// The later links are measured, not kept as essence, so there is no digest of the file's audio to give.
	if _, err := doc.HashAudioEssence(context.Background(), wl.WithHashSource(wl.BytesSource(chained))); !errors.Is(err, waxerr.ErrChainedStream) ||
		!strings.Contains(err.Error(), "later links count toward its length and bitrate") {
		t.Errorf("hashing a chained stream's essence: err = %v, want ErrChainedStream saying why", err)
	}
	if _, err := doc.HashFile(context.Background(), wl.WithHashSource(wl.BytesSource(chained))); err != nil {
		t.Errorf("the whole-file digest of a chained stream: %v", err)
	}
	// The refusal needs no source: it comes before the bytes are asked for.
	if _, err := doc.HashAudioEssence(context.Background()); !errors.Is(err, waxerr.ErrChainedStream) {
		t.Errorf("hashing a chained stream's essence with no source: err = %v, want ErrChainedStream", err)
	}
	if caps := doc.Capabilities(); !caps.ReadOnly || !errors.Is(caps.ReadOnlyReason(), waxerr.ErrChainedStream) {
		t.Errorf("capabilities: read-only %v, reason %v; want read-only as a chained stream", caps.ReadOnly, caps.ReadOnlyReason())
	}
	if caps := mustParseFile(t, sampleOgg).Capabilities(); caps.ReadOnly || caps.ReadOnlyReason() != nil {
		t.Errorf("a single stream reports read-only (%v)", caps.ReadOnlyReason())
	}
}

func TestOggPreservesTrailingBytes(t *testing.T) {
	junk := []byte("TRAILING-JUNK-PRESERVE-ME")
	for _, f := range oggFixtures {
		src := append(slices.Clone(readFixture(t, f)), junk...)
		before := essenceOf(t, src)

		plan, err := mustParseBytes(t, src).Edit().Set(tag.Title, "Trailer").Prepare()
		if err != nil {
			t.Fatalf("%s: prepare: %v", f, err)
		}
		out := applyToBytes(t, src, plan)

		if !bytes.HasSuffix(out, junk) {
			t.Errorf("%s: trailing bytes were not preserved on rewrite", f)
		}
		if after := essenceOf(t, out); !before.Equal(after) {
			t.Errorf("%s: essence changed with trailing bytes present", f)
		}
		if got := mustParseBytes(t, out); got.Fields().Title != "Trailer" {
			t.Errorf("%s: title = %q", f, got.Fields().Title)
		}
	}
}

func TestOggParseRespectsContextCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := wl.Parse(ctx, wl.BytesSource(readFixture(t, sampleOgg))); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled parse: got %v, want context.Canceled", err)
	}
}

func TestOggExtensionRouting(t *testing.T) {
	// .opus is Opus; .ogg sniffs to Vorbis. Detection is by content, so this also
	// confirms the codec signatures are told apart.
	if got := mustParseFile(t, sampleOpus).Format(); got != wl.FormatOggOpus {
		t.Errorf("sample.opus parsed as %v", got)
	}
	if got := mustParseFile(t, sampleOgg).Format(); got != wl.FormatOggVorbis {
		t.Errorf("sample.ogg parsed as %v", got)
	}
	// .oga is claimed by both Ogg Vorbis and Ogg FLAC, so only the identification
	// packet can tell them apart.
	if got := mustParseFile(t, sampleOggFLAC).Format(); got != wl.FormatOggFLAC {
		t.Errorf("sample.oga parsed as %v", got)
	}
}

// Write-side differential: an independent tool must read back the written tags
// and accept the audio. These skip when ffmpeg/ffprobe are absent.

func TestOggDifferentialFFprobeReadsOurTags(t *testing.T) {
	requireTool(t, "ffprobe")
	for _, f := range oggFixtures {
		path := copyToTemp(t, f)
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

		// Ogg carries tags at the stream level for all three mappings.
		out, err := exec.Command("ffprobe", "-hide_banner", "-loglevel", "error",
			"-show_entries", "stream_tags", "-of", "json", path).Output()
		if err != nil {
			t.Fatalf("%s: ffprobe: %v", f, err)
		}
		var probe struct {
			Streams []struct {
				Tags map[string]string `json:"tags"`
			} `json:"streams"`
		}
		if err := json.Unmarshal(out, &probe); err != nil {
			t.Fatalf("%s: parse ffprobe json: %v\n%s", f, err, out)
		}
		var tags map[string]string
		for _, s := range probe.Streams {
			if len(s.Tags) > 0 {
				tags = s.Tags
				break
			}
		}
		for k, want := range map[string]string{"title": "Differential Title", "CUSTOM_TAG": "custom-value"} {
			if got := lookupCI(tags, k); got != want {
				t.Errorf("%s: ffprobe tag %q = %q, want %q (all: %v)", f, k, got, want, tags)
			}
		}
	}
}

func TestOggDifferentialFFmpegDecodesRenumbered(t *testing.T) {
	requireTool(t, "ffmpeg")
	cover := pattern(70000) // forces the renumber path
	for _, f := range oggFixtures {
		path := copyToTemp(t, f)
		plan, err := mustParseFile(t, path).Edit().
			Set(tag.Title, "Valid Ogg").
			AddPicture(wl.Picture{Type: wl.PicFrontCover, MIME: "image/png", Data: cover}).
			Prepare(wl.WithUnrecognizedPictures())
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := plan.Execute(context.Background(), wl.SaveBack()); err != nil {
			t.Fatal(err)
		}

		// Demux and decode the audio stream: this fails if the pages, lacing, sequence
		// numbers, or CRCs are malformed. The audio-only map keeps ffmpeg's ogg muxer
		// from refusing the attached-picture stream.
		cmd := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error",
			"-i", path, "-map", "0:a", "-f", "null", "-")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s: ffmpeg rejected our renumbered output: %v\n%s", f, err, out)
		}
		if got := mustParseFile(t, path).Fields().Title; got != "Valid Ogg" {
			t.Errorf("%s: title after edit = %q", f, got)
		}
	}
}

// every Ogg codec reports a measured average, so one bitrate number means the same thing across
// formats. Vorbis's bitrate_nominal is the encoder target and reads 96 kbps on a fixture whose
// whole-file rate is 44, so it must not be reported.
func TestOggBitrateIsMeasured(t *testing.T) {
	for _, path := range oggFixtures {
		t.Run(path, func(t *testing.T) {
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			doc := mustParseFile(t, path)
			p := doc.Properties()
			secs := p.Duration().Seconds()
			if secs <= 0 {
				t.Fatalf("fixture duration = %v, want a positive duration", p.Duration())
			}
			whole := int(float64(info.Size()) * 8 / secs)
			got := p.First().Bitrate
			if got <= 0 {
				t.Fatalf("bitrate = %d, want a measured value", got)
			}
			if got > whole {
				t.Errorf("bitrate = %d bps, above the whole-file rate of %d bps; that is an encoder target, not a measurement",
					got, whole)
			}
		})
	}
}

// ffprobe cannot show the header gain, but every decoder applies it, so measure the decoded level.
// A -3.50 dB gain must lower the mean volume by that much.
func TestOggDifferentialFFmpegAppliesOutputGain(t *testing.T) {
	requireTool(t, "ffmpeg")
	meanVolume := func(path string) float64 {
		t.Helper()
		out, err := exec.Command("ffmpeg", "-hide_banner", "-nostats", "-i", path,
			"-af", "volumedetect", "-f", "null", "-").CombinedOutput()
		if err != nil {
			t.Fatalf("ffmpeg volumedetect: %v\n%s", err, out)
		}
		i := bytes.Index(out, []byte("mean_volume:"))
		if i < 0 {
			t.Fatalf("no mean_volume in ffmpeg output:\n%s", out)
		}
		var v float64
		if _, err := fmt.Sscanf(string(out[i+len("mean_volume:"):]), "%g dB", &v); err != nil {
			t.Fatalf("parse mean_volume: %v\n%s", err, out[i:i+40])
		}
		return v
	}

	path := copyToTemp(t, sampleOpus)
	before := meanVolume(path)

	plan, err := mustParseFile(t, path).Edit().SetOutputGain(-896).Prepare()
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := plan.Execute(context.Background(), wl.SaveBack()); err != nil {
		t.Fatal(err)
	}
	after := meanVolume(path)

	if delta := before - after; delta < 3.3 || delta > 3.7 {
		t.Errorf("mean volume moved %.2f dB (%.1f -> %.1f), want the -3.50 dB header gain applied", delta, before, after)
	}
}

// An Ogg comment header holds no more comments than a reader with default limits takes, a cover's
// comment among them.
func TestOggCommentCountLimit(t *testing.T) {
	const limit = 100000
	for _, path := range []string{notagsOgg, "../testdata/notags.opus", notagsOggFLAC} {
		t.Run(path, func(t *testing.T) {
			src := readFixture(t, path)
			doc := mustParseBytes(t, src)
			if n := doc.Tags().Len(); n != 1 {
				t.Fatalf("the fixture holds %d comments, want its one ENCODER", n)
			}

			plan, err := doc.Edit().Set(tag.Comment, numberedValues(limit-1)...).Prepare()
			if err != nil {
				t.Fatalf("%d comments: %v", limit, err)
			}
			if got, _ := mustParseBytes(t, applyToBytes(t, src, plan)).Get(tag.Comment); len(got) != limit-1 {
				t.Errorf("read back %d comments, want %d", len(got), limit-1)
			}

			_, err = doc.Edit().Set(tag.Comment, numberedValues(limit)...).Prepare()
			if !errors.Is(err, waxerr.ErrContentTooLarge) {
				t.Errorf("%d comments: err = %v, want ErrContentTooLarge", limit+1, err)
			}

			// Ogg FLAC keeps a cover in a block of its own; the other two in one more comment.
			_, err = doc.Edit().Set(tag.Comment, numberedValues(limit-1)...).
				AddPicture(wl.Picture{Type: wl.PicFrontCover, Data: testfile.PNG()}).Prepare()
			if wantRefused := path != notagsOggFLAC; errors.Is(err, waxerr.ErrContentTooLarge) != wantRefused || (err != nil) != wantRefused {
				t.Errorf("%d comments and a cover: err = %v, refused want %v", limit, err, wantRefused)
			}
		})
	}
}

// An Ogg FLAC stream holds no more header packets than a reader with default limits takes, the
// identification packet among them: the last picture that fits writes and reads back, one more is
// refused before the write.
func TestOggFLACBlockCountLimit(t *testing.T) {
	const limit = 100000
	src := readFixture(t, notagsOggFLAC) // the identification packet and one comment block
	withPictures := func(n int) *wl.Editor {
		ed := mustParseBytes(t, src).Edit()
		for range n {
			ed.AddPicture(wl.Picture{Type: wl.PicOther, Data: testfile.PNG()})
		}
		return ed
	}
	plan, err := withPictures(limit - 2).Prepare()
	if err != nil {
		t.Fatalf("%d header packets: %v", limit, err)
	}
	if got := len(mustParseBytes(t, applyToBytes(t, src, plan)).Pictures()); got != limit-2 {
		t.Errorf("read back %d pictures, want %d", got, limit-2)
	}
	if _, err := withPictures(limit - 1).Prepare(); !errors.Is(err, waxerr.ErrContentTooLarge) {
		t.Errorf("%d header packets: err = %v, want ErrContentTooLarge", limit+1, err)
	}
}

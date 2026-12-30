package waxlabel_test

import (
	"bytes"
	"path/filepath"
	"slices"
	"testing"
	"time"

	wl "github.com/colespringer/waxlabel"
	"github.com/colespringer/waxlabel/internal/testfile"
	"github.com/colespringer/waxlabel/tag"
)

const (
	mbidA = "b10bbbfc-cf9e-42e0-be17-e2c3e1d2600d"
	mbidB = "83d91898-7763-47d7-b03b-b92132375c47"
)

// idListFormats build a file of each tag family whose artist id is stored as the text v.
func idListFormats(t *testing.T) []ofPairFormat {
	id3 := func(version byte) func(string) []byte {
		return func(v string) []byte {
			return append(testfile.ID3v2(version, txxxFrame(version, "MusicBrainz Artist Id", v)), mp3Audio(t)...)
		}
	}
	return []ofPairFormat{
		{name: "mp3 v2.3", build: id3(3)},
		{name: "mp3 v2.4", build: id3(4)},
		{name: "wav id3", build: func(v string) []byte {
			return testfile.WAV(testfile.WAVFmtPCM(), wavID3(testfile.ID3v2(3, txxxFrame(3, "MusicBrainz Artist Id", v))), testfile.WAVData(400))
		}},
		{name: "flac", build: func(v string) []byte { return flacWithComments("MUSICBRAINZ_ARTISTID=" + v) }},
		{name: "ogg flac", build: func(v string) []byte {
			return testfile.OggFLAC(testfile.CommentBlock("v", "MUSICBRAINZ_ARTISTID="+v))
		}},
		{name: "matroska", build: func(v string) []byte {
			tags := testfile.El(testfile.IDTags, testfile.El(testfile.IDTag, concat(testfile.El(testfile.IDTargets, nil), testfile.SimpleTag("MUSICBRAINZ_ARTISTID", v))))
			return testfile.Matroska("matroska", "", tags)
		}},
		{name: "mp4", build: func(v string) []byte {
			return testfile.MP4Tagged(mp4Freeform("com.apple.iTunes", "MusicBrainz Artist Id", v))
		}},
		{name: "mp4 keys", build: func(v string) []byte {
			return testfile.MP4MdtaFile([]string{"MUSICBRAINZ_ARTISTID"}, []string{v})
		}},
		{name: "musepack", build: func(v string) []byte {
			return append(mpcSV7(100, 0), apeTagText(map[string]string{"MUSICBRAINZ_ARTISTID": v})...)
		}},
		{name: "wma", build: func(v string) []byte {
			return asfFile(asfFileProperties(3*time.Second, 500), asfStreamProperties(0x0161, 2, 44100, 16),
				asfExtContentDescription(asfDescriptor{"MusicBrainz/Artist Id", 0, asfUTF16(v)}))
		}},
	}
}

// wantArtistIDs holds doc to both ids, as values of the key and in the typed view.
func wantArtistIDs(t *testing.T, what string, doc *wl.Document) {
	t.Helper()
	want := []string{mbidA, mbidB}
	if got, _ := doc.Get(tag.MBArtistID); !slices.Equal(got, want) {
		t.Errorf("%s: MUSICBRAINZ_ARTISTID = %q, want %q", what, got, want)
	}
	if got := doc.Fields().MusicBrainz.ArtistID; !slices.Equal(got, want) {
		t.Errorf("%s: MusicBrainz.ArtistID = %q, want %q", what, got, want)
	}
}

// Two artist ids joined in one field, as Picard and beets join them in ID3v2.3 and ffmpeg in
// whatever it writes, read as two on every tag family. Reading them leaves the file alone: a write
// that does not touch them keeps the stored text.
func TestJoinedMusicBrainzIDsReadApart(t *testing.T) {
	for _, f := range idListFormats(t) {
		for _, joined := range []string{mbidA + "/" + mbidB, mbidA + ";" + mbidB, mbidA + "; " + mbidB} {
			what := f.name + " " + joined
			src := f.build(joined)
			doc := mustParseBytes(t, src)
			wantArtistIDs(t, what, doc)
			if f.name == "wma" {
				continue // read-only
			}
			if plan, err := doc.Edit().Prepare(); err != nil || !plan.IsNoOp() {
				t.Errorf("%s: an edit of nothing is not a no-op (err %v)", what, err)
			}
			plan, err := doc.Edit().Set(tag.Album, "New").Prepare()
			if err != nil {
				t.Fatalf("%s: %v", what, err)
			}
			out := applyToBytes(t, src, plan)
			if !bytes.Contains(out, []byte(joined)) {
				t.Errorf("%s: an edit of the album rewrote the stored ids", what)
			}
			wantArtistIDs(t, what+", after an edit of the album", mustParseBytes(t, out))
		}
	}
}

// Ids an edit gives joined in one text are the ids themselves: made again, the edit writes nothing.
func TestJoinedMusicBrainzIDsSet(t *testing.T) {
	joined := mbidA + "/" + mbidB
	for _, f := range idListFormats(t) {
		if f.name == "wma" {
			continue // read-only
		}
		src := f.build(mbidB)
		set := func(doc *wl.Document) *wl.Plan {
			plan, err := doc.Edit().Set(tag.MBArtistID, joined).Prepare()
			if err != nil {
				t.Fatalf("%s: %v", f.name, err)
			}
			return plan
		}
		re := mustParseBytes(t, applyToBytes(t, src, set(mustParseBytes(t, src))))
		wantArtistIDs(t, f.name, re)
		if !set(re).IsNoOp() {
			t.Errorf("%s: the same edit again is not a no-op", f.name)
		}
	}
}

// A copy hands on two ids, in the form the destination keeps them in.
func TestJoinedMusicBrainzIDsCopy(t *testing.T) {
	src := mustParseBytes(t, flacWithComments("MUSICBRAINZ_ARTISTID="+mbidA+";"+mbidB))
	for _, f := range idListFormats(t) {
		if f.name == "wma" {
			continue // read-only
		}
		dst := f.build(mbidB)
		plan, _, err := src.PrepareTransfer(mustParseBytes(t, dst))
		if err != nil {
			t.Fatalf("%s: %v", f.name, err)
		}
		out := applyToBytes(t, dst, plan)
		if bytes.Contains(out, []byte(mbidA+";"+mbidB)) {
			t.Errorf("%s: the copy stored the ids joined", f.name)
		}
		wantArtistIDs(t, f.name, mustParseBytes(t, out))
	}
}

// A legacy APE tag that joins the ids the ID3 tag holds apart says the same.
func TestLegacyJoinedMusicBrainzIDsAgree(t *testing.T) {
	data := append(mp3WithFrames(t, txxxFrame(4, "MusicBrainz Artist Id", mbidA+"\x00"+mbidB)),
		apeTagText(map[string]string{"MUSICBRAINZ_ARTISTID": mbidA + ";" + mbidB})...)
	if findingCodes(mustParseBytes(t, data).Lint())["conflicting-families"] {
		t.Error("joined ids beside the same ids apart lint conflicting-families")
	}
}

// A file has one work: two ids joined under it are reported as two values stored apart are.
func TestJoinedMusicBrainzWorkIDsLint(t *testing.T) {
	for _, comments := range [][]string{
		{"MUSICBRAINZ_WORKID=" + mbidA + ";" + mbidB},
		{"MUSICBRAINZ_WORKID=" + mbidA, "MUSICBRAINZ_WORKID=" + mbidB},
	} {
		if !findingCodes(mustParseBytes(t, flacWithComments(comments...)).Lint())["single-valued-multi"] {
			t.Errorf("%q does not lint single-valued-multi", comments)
		}
	}
}

// Under each ID3v2.3 policy two ids read back as two, so the plan reports nothing lost: the slash
// that joins them is the one a read splits at.
func TestID3MultiValuePoliciesKeepMusicBrainzIDs(t *testing.T) {
	src := append(testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "T")), mp3Audio(t)...)
	for name, pol := range map[string]wl.ID3MultiValuePolicy{"null": wl.ID3MultiNullSep, "repeat": wl.ID3MultiRepeatFrame, "slash": wl.ID3MultiSlash} {
		plan, err := mustParseBytes(t, src).Edit().Set(tag.MBArtistID, mbidA, mbidB).Prepare(wl.WithID3MultiValue(pol))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for _, w := range plan.Report().Warnings {
			if w.Code == wl.WarnValueDropped {
				t.Errorf("%s: warned of a loss: %s", name, w.Message)
			}
		}
		out := applyToBytes(t, src, plan)
		if joined := bytes.Contains(out, []byte(mbidA+" / "+mbidB)); joined != (name == "slash") {
			t.Errorf("%s: stored joined = %v", name, joined)
		}
		wantArtistIDs(t, name, mustParseBytes(t, out))
	}
}

// ffmpeg joins the ids a FLAC holds apart, whatever it writes them into.
func TestDifferentialJoinedMusicBrainzIDs(t *testing.T) {
	requireTool(t, "ffmpeg")
	dir := t.TempDir()
	src := filepath.Join(dir, "src.flac")
	ffmpegSine(t, src, 2, 48000)
	tagged := filepath.Join(dir, "tagged.flac")
	doc := mustParseFile(t, src)
	plan, err := doc.Edit().Set(tag.MBArtistID, mbidA, mbidB).Prepare()
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := plan.Execute(t.Context(), wl.SaveAsFile(tagged)); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"t.opus", "-c:a", "libopus"}, {"t.mp3", "-c:a", "libmp3lame"}, {"t.mka", "-c:a", "copy"}, {"t.ogg", "-c:a", "libvorbis"}} {
		out := ffmpegEncode(t, filepath.Join(dir, args[0]), append([]string{"-i", tagged}, args[1:]...)...)
		wantArtistIDs(t, args[0], mustParseFile(t, out))
	}
}

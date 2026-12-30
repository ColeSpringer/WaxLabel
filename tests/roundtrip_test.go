package waxlabel_test

import (
	"bytes"
	"context"
	"math/rand"
	"os"
	"slices"
	"strconv"
	"testing"

	wl "github.com/colespringer/waxlabel"
	"github.com/colespringer/waxlabel/internal/testfile"
	"github.com/colespringer/waxlabel/tag"
)

// preservation-first contract: for an arbitrary sequence of canonical edits, writing then
// re-parsing yields exactly the edited tag set; edited keys take their new values and every
// untouched key is preserved. It also checks the audio essence is unchanged by any tag-only edit.
func TestPreservationProperty(t *testing.T) {
	ctx := context.Background()
	src, err := os.ReadFile(sampleFLAC)
	if err != nil {
		t.Fatal(err)
	}

	baseDoc, err := wl.Parse(ctx, wl.BytesSource(src))
	if err != nil {
		t.Fatal(err)
	}
	baseEssence, err := baseDoc.HashAudioEssence(ctx, wl.WithHashSource(wl.BytesSource(src)))
	if err != nil {
		t.Fatal(err)
	}

	keys := []tag.Key{
		tag.Title, tag.Artist, tag.Album, tag.Genre, tag.Comment, tag.Description,
		tag.RecordingDate, tag.TrackNumber, tag.Composer, tag.Key("CUSTOM_FIELD"),
	}
	rng := rand.New(rand.NewSource(42))

	randVals := func() []string {
		n := 1 + rng.Intn(3) // always >=1: Vorbis cannot store "present-empty"
		vals := make([]string, n)
		for i := range vals {
			vals[i] = "v" + strconv.Itoa(rng.Intn(1000))
		}
		return vals
	}

	for iter := range 300 {
		var p tag.TagPatch
		for ops := rng.Intn(5); ops >= 0; ops-- {
			k := keys[rng.Intn(len(keys))]
			switch rng.Intn(3) {
			case 0:
				p.Set(k, randVals()...)
			case 1:
				p.Clear(k)
			case 2:
				p.Add(k, randVals()...)
			}
		}

		doc, err := wl.Parse(ctx, wl.BytesSource(src))
		if err != nil {
			t.Fatalf("iter %d parse: %v", iter, err)
		}
		plan, err := doc.Edit().Apply(p).Prepare()
		if err != nil {
			t.Fatalf("iter %d prepare: %v", iter, err)
		}
		var out bytes.Buffer
		if _, _, err := plan.Execute(ctx, wl.WriteTo(&out, wl.BytesSource(src))); err != nil {
			t.Fatalf("iter %d write: %v", iter, err)
		}

		re, err := wl.Parse(ctx, wl.BytesSource(out.Bytes()))
		if err != nil {
			t.Fatalf("iter %d reparse: %v", iter, err)
		}
		want := p.Apply(baseDoc.Tags())
		if !re.Tags().Equal(want) {
			t.Fatalf("iter %d: round-trip tag set mismatch\n got:  %v\n want: %v",
				iter, dumpTags(re.Tags()), dumpTags(want))
		}

		essence, err := re.HashAudioEssence(ctx, wl.WithHashSource(wl.BytesSource(out.Bytes())))
		if err != nil {
			t.Fatalf("iter %d essence: %v", iter, err)
		}
		if !essence.Equal(baseEssence) {
			t.Fatalf("iter %d: tag edit changed audio essence", iter)
		}
	}
}

func dumpTags(ts tag.TagSet) map[string][]string {
	m := map[string][]string{}
	for k, v := range ts.All() {
		m[string(k)] = v
	}
	return m
}

// checks the typed->native->typed identity for the common fields: a Tags struct written and re-read
// projects back to the same values.
func TestTypedRoundTrip(t *testing.T) {
	ctx := context.Background()
	src, _ := os.ReadFile("../testdata/notags.flac")

	in := tag.Tags{
		Title:         "Round Trip",
		Artists:       []string{"Alpha", "Beta"},
		Album:         "Album X",
		Genres:        []string{"Electronic"},
		TrackNumber:   4,
		TrackTotal:    9,
		DiscNumber:    1,
		RecordingDate: "2021-03",
		Comment:       []string{"hello"},
		MusicBrainz:   tag.MusicBrainzIDs{RecordingID: "rec-1", ArtistID: []string{"a-1", "a-2"}},
	}

	doc, err := wl.Parse(ctx, wl.BytesSource(src))
	if err != nil {
		t.Fatal(err)
	}
	plan, err := doc.Edit().SetTags(in).Prepare()
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if _, _, err := plan.Execute(ctx, wl.WriteTo(&out, wl.BytesSource(src))); err != nil {
		t.Fatal(err)
	}

	got := mustParseBytes(t, out.Bytes()).Fields()
	if got.Title != in.Title || got.Album != in.Album || len(got.Comment) != 1 || got.Comment[0] != in.Comment[0] {
		t.Errorf("scalars: got %+v", got)
	}
	if got.TrackNumber != 4 || got.TrackTotal != 9 || got.DiscNumber != 1 {
		t.Errorf("numbering: %d/%d disc %d", got.TrackNumber, got.TrackTotal, got.DiscNumber)
	}
	if got.RecordingDate != "2021-03" {
		t.Errorf("RecordingDate = %q", got.RecordingDate)
	}
	if got.MusicBrainz.RecordingID != "rec-1" {
		t.Errorf("MB recording = %q", got.MusicBrainz.RecordingID)
	}
	if len(got.MusicBrainz.ArtistID) != 2 {
		t.Errorf("MB artist ids = %v", got.MusicBrainz.ArtistID)
	}
}

// The typed fields written back change nothing, and with one changed that one alone: a field holds one
// value where the file may hold several, as a Picard MP3 of a medley two work ids and an APE tag two
// remixers, and a number where the file spells one its own way. A field that says something else sets
// its key whole, and so does one that an earlier edit of its key would leave otherwise.
func TestTypedFieldsWrittenBack(t *testing.T) {
	wv, err := os.ReadFile(notagsWV)
	if err != nil {
		t.Fatal(err)
	}
	for name, src := range map[string][]byte{
		"mp3": slices.Concat(testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "T"), testfile.TextFrame(3, "TRCK", "04/09"),
			txxxFrame(3, "MusicBrainz Work Id", mbidA+"/"+mbidB)), mp3Audio(t)),
		"flac": flacWithComments("TITLE=T", "ALBUMARTIST=A", "ALBUMARTIST=B", "TRACKNUMBER=04", "COMPILATION=true", "PERFORMER=Ann  (guitar)", "MUSICBRAINZ_WORKID="+mbidA, "MUSICBRAINZ_WORKID="+mbidB),
		"wv":   slices.Concat(wv, apeTagText(map[string]string{"Title": "T", "MixArtist": "R1\x00R2"})),
	} {
		doc := mustParseBytes(t, src)
		if plan, err := doc.Edit().SetTags(doc.Fields()).Prepare(); err != nil || !plan.IsNoOp() {
			t.Errorf("%s: the fields written back are no no-op (err %v): %v", name, err, plan.Changes())
		}
		fields := doc.Fields()
		fields.Title = "New"
		plan, err := doc.Edit().SetTags(fields).Prepare()
		if err != nil {
			t.Fatal(err)
		}
		want := doc.Tags()
		want.Set(tag.Title, "New")
		if got := mustParseBytes(t, applyToBytes(t, src, plan)).Tags(); !got.Equal(want) {
			t.Errorf("%s: with the title changed the tags are %v, want %v", name, got, want)
		}
		own := doc.Fields().Title
		for what, ed := range map[string]*wl.Editor{
			"a title set before":     doc.Edit().Set(tag.Title, "Other"),
			"a title cleared before": doc.Edit().Clear(tag.Title),
			"a title added before":   doc.Edit().Add(tag.Title, "Other"),
		} {
			plan, err := ed.SetTags(doc.Fields()).Prepare()
			if err != nil {
				t.Fatal(err)
			}
			if got, _ := mustParseBytes(t, applyToBytes(t, src, plan)).Get(tag.Title); !slices.Equal(got, []string{own}) {
				t.Errorf("%s, %s: TITLE = %q, want the field's %q", name, what, got, own)
			}
		}
	}
	doc := mustParseBytes(t, flacWithComments("ALBUMARTIST=A", "ALBUMARTIST=B"))
	plan, err := doc.Edit().SetTags(tag.Tags{AlbumArtist: "C"}).Prepare()
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := mustParseBytes(t, applyToBytes(t, flacWithComments("ALBUMARTIST=A", "ALBUMARTIST=B"), plan)).Get(tag.AlbumArtist); !slices.Equal(got, []string{"C"}) {
		t.Errorf("another album artist: ALBUMARTIST = %q, want C alone", got)
	}
}

func mustParseBytes(t *testing.T, b []byte) *wl.Document {
	t.Helper()
	doc, err := wl.Parse(context.Background(), wl.BytesSource(b))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	return doc
}

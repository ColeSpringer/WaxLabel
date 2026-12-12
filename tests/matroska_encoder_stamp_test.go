package waxlabel_test

import (
	"bytes"
	"slices"
	"testing"

	wl "github.com/colespringer/waxlabel"
	"github.com/colespringer/waxlabel/internal/testfile"
	"github.com/colespringer/waxlabel/tag"
)

// encoderWarnings returns the messages of doc's inherited-encoder warnings, failing on one not
// keyed ENCODER.
func encoderWarnings(t *testing.T, doc *wl.Document) []string {
	t.Helper()
	var msgs []string
	for _, w := range doc.Warnings() {
		if w.Code != wl.WarnInheritedEncoder {
			continue
		}
		if !slices.Equal(w.Keys, []tag.Key{tag.Encoder}) {
			t.Errorf("inherited-encoder %q keyed %v, want [ENCODER]", w.Message, w.Keys)
		}
		msgs = append(msgs, w.Message)
	}
	return msgs
}

// encoderFamilies returns doc's ENCODER family entries.
func encoderFamilies(doc *wl.Document) []wl.FamilyValue {
	var out []wl.FamilyValue
	for _, f := range doc.Families() {
		if f.Key == tag.Encoder {
			out = append(out, f)
		}
	}
	return out
}

// ffmpeg stamps its muxer at album scope and its encoder at track scope: ENCODER reads the muxer
// stamp alone, with no conflict, and each stamp warns once, the track one naming its scope.
func TestMatroskaTrackStampEchoesTheAlbumStamp(t *testing.T) {
	for _, c := range []struct{ path, track string }{
		{sampleWebM, "Lavc61.19.101 libopus"},
		{chaptersMKA, "Lavc61.19.101 flac"},
	} {
		doc := mustParseFile(t, c.path)
		if got := tagValues(doc, tag.Encoder); !slices.Equal(got, []string{"Lavf61.7.100"}) {
			t.Errorf("%s: ENCODER = %q, want [Lavf61.7.100]", c.path, got)
		}
		if w, ok := docWarning(doc, wl.WarnConflictingFamilies); ok {
			t.Errorf("%s: %s", c.path, w.Message)
		}
		for _, f := range doc.Lint() {
			if f.Code == "single-valued-multi" || f.Code == "conflicting-families" {
				t.Errorf("%s: lint %s (%s)", c.path, f.Code, f.Key)
			}
		}
		fams := encoderFamilies(doc)
		if len(fams) != 2 || fams[0].Scope != wl.ScopeAlbum || fams[1].Scope != wl.ScopeTrack ||
			!slices.Equal(fams[1].Values, []string{c.track}) || !fams[0].Selected || !fams[1].Selected {
			t.Errorf("%s: ENCODER families %+v, want album and track, both selected", c.path, fams)
		}
		want := []string{"inherited encoder stamp: Lavf61.7.100", "inherited encoder stamp in the track tag: " + c.track}
		if got := encoderWarnings(t, doc); !slices.Equal(got, want) {
			t.Errorf("%s: inherited-encoder %q, want %q", c.path, got, want)
		}
	}
}

// Setting ENCODER drops the track stamp with the album one and writes no copy of the new value at
// track scope; clearing it leaves none.
func TestMatroskaEncoderEditReachesTheTrackStamp(t *testing.T) {
	src := readFixture(t, sampleWebM)
	out, _ := saveMatroska(t, src, mustParseBytes(t, src).Edit().Set(tag.Encoder, "X"))
	re := mustParseBytes(t, out)
	if got := tagValues(re, tag.Encoder); !slices.Equal(got, []string{"X"}) {
		t.Errorf("set: ENCODER = %q, want [X]", got)
	}
	if fams := encoderFamilies(re); len(fams) != 1 || fams[0].Scope != wl.ScopeAlbum || !slices.Equal(fams[0].Values, []string{"X"}) {
		t.Errorf("set: ENCODER families %+v, want X at album scope alone", fams)
	}
	if got := encoderWarnings(t, re); len(got) != 0 {
		t.Errorf("set: inherited-encoder %q", got)
	}

	out, _ = saveMatroska(t, src, mustParseBytes(t, src).Edit().Clear(tag.Encoder))
	if fams := encoderFamilies(mustParseBytes(t, out)); len(fams) != 0 {
		t.Errorf("clear: ENCODER families %+v, want none", fams)
	}
}

// An edit of another key keeps both stamps in the file, and ENCODER still reads one value.
func TestMatroskaUnrelatedEditKeepsBothStamps(t *testing.T) {
	src := readFixture(t, sampleWebM)
	out, _ := saveMatroska(t, src, mustParseBytes(t, src).Edit().Set(tag.Album, "New Album"))
	re := mustParseBytes(t, out)
	if got := tagValues(re, tag.Encoder); !slices.Equal(got, []string{"Lavf61.7.100"}) {
		t.Errorf("ENCODER = %q, want [Lavf61.7.100]", got)
	}
	if fams := encoderFamilies(re); len(fams) != 2 || !fams[0].Selected || !fams[1].Selected {
		t.Errorf("ENCODER families %+v, want both stamps, selected", fams)
	}
}

// A stamp beside an encoder name at the other scope reads the name, whichever scope holds it, with
// no conflict; the stamp warns once, naming the scope the tags leave it out of.
func TestMatroskaStampBesideAnEncoderNameReadsTheName(t *testing.T) {
	for _, c := range []struct {
		album, track string
		warns        []string
	}{
		{"Lavf61.7.100", "opusenc 0.2", []string{"inherited encoder stamp in the album tag: Lavf61.7.100"}},
		{"opusenc 0.2", "Lavc61.19.101 libopus", []string{"inherited encoder stamp in the track tag: Lavc61.19.101 libopus"}},
	} {
		doc := mustParseBytes(t, testfile.Matroska("webm", "T", testfile.El(testfile.IDTags, concat(
			testfile.TagGroup(0, testfile.SimpleTag("ENCODER", c.album)),
			testfile.TagGroup(1, testfile.SimpleTag("ENCODER", c.track))))))
		if got := tagValues(doc, tag.Encoder); !slices.Equal(got, []string{"opusenc 0.2"}) {
			t.Errorf("%s/%s: ENCODER = %q, want [opusenc 0.2]", c.album, c.track, got)
		}
		noEncoderConflict(t, c.album+"/"+c.track, doc)
		if got := encoderWarnings(t, doc); !slices.Equal(got, c.warns) {
			t.Errorf("%s/%s: inherited-encoder %q, want %q", c.album, c.track, got, c.warns)
		}
	}
}

// Two encoder names at two scopes still conflict, and the warning carries the key.
func TestMatroskaTwoEncoderNamesConflict(t *testing.T) {
	doc := mustParseBytes(t, testfile.Matroska("matroska", "T", testfile.El(testfile.IDTags, concat(
		testfile.TagGroup(0, testfile.SimpleTag("ENCODER", "LAME3.101")),
		testfile.TagGroup(1, testfile.SimpleTag("ENCODER", "opusenc 0.2"))))))
	if got := tagValues(doc, tag.Encoder); !slices.Equal(got, []string{"LAME3.101", "opusenc 0.2"}) {
		t.Errorf("ENCODER = %q", got)
	}
	w, ok := docWarning(doc, wl.WarnConflictingFamilies)
	if !ok || !slices.Equal(w.Keys, []tag.Key{tag.Encoder}) {
		t.Errorf("conflicting-families %+v (present %v), want keyed ENCODER", w, ok)
	}
}

// noEncoderConflict fails when doc reads ENCODER in conflict, or its two ENCODER family entries,
// album then track, are not both selected.
func noEncoderConflict(t *testing.T, name string, doc *wl.Document) {
	t.Helper()
	if w, ok := docWarning(doc, wl.WarnConflictingFamilies); ok {
		t.Errorf("%s: %s", name, w.Message)
	}
	for _, f := range doc.Lint() {
		if f.Code == "single-valued-multi" || f.Code == "conflicting-families" {
			t.Errorf("%s: lint %s (%s)", name, f.Code, f.Key)
		}
	}
	fams := encoderFamilies(doc)
	if len(fams) != 2 || fams[0].Scope != wl.ScopeAlbum || fams[1].Scope != wl.ScopeTrack || !fams[0].Selected || !fams[1].Selected {
		t.Errorf("%s: ENCODER families %+v, want album and track, both selected", name, fams)
	}
}

// ffmpegCopy is what ffmpeg's -c copy of an encoder-tagged source writes: its own muxer stamp as the
// file-wide ENCODER, and the source's encoder name, with the track's other tags, at track scope.
func ffmpegCopy(docType, name string, track ...[]byte) []byte {
	return testfile.Matroska(docType, "", testfile.El(testfile.IDTags, concat(
		testfile.TagGroup(0, testfile.SimpleTag("ENCODER", "Lavf62.3.100")),
		testfile.TagGroup(1, slices.Concat([][]byte{testfile.SimpleTag("ENCODER", name)}, track, [][]byte{testfile.SimpleTag("DURATION", "00:00:00.548000000")})...))))
}

var ffmpegCopies = []struct {
	docType, name string
	track         [][]byte
}{
	{"matroska", "LAME3.101", nil},
	{"webm", "opusenc from opus-tools 0.2", [][]byte{testfile.SimpleTag("ENCODER_OPTIONS", "--bitrate 24")}},
}

// A -c copy reads the source's encoder name, with no conflict; the muxer stamp warns once, naming
// the album tag.
func TestMatroskaCopyReadsTheSourceEncoder(t *testing.T) {
	for _, c := range ffmpegCopies {
		doc := mustParseBytes(t, ffmpegCopy(c.docType, c.name, c.track...))
		if got := tagValues(doc, tag.Encoder); !slices.Equal(got, []string{c.name}) {
			t.Errorf("%s: ENCODER = %q, want [%s]", c.name, got, c.name)
		}
		noEncoderConflict(t, c.name, doc)
		want := []string{"inherited encoder stamp in the album tag: Lavf62.3.100"}
		if got := encoderWarnings(t, doc); !slices.Equal(got, want) {
			t.Errorf("%s: inherited-encoder %q, want %q", c.name, got, want)
		}
	}
}

// Set, clear and an edit of another key each read back as the edit asks: a set leaves no stamp in
// the file, and the encoder name stays at track scope wherever it stays. A copy sees the one
// encoder name, and leaves it, as it leaves any ENCODER: it describes the file's own audio.
func TestMatroskaCopyEncoderEdits(t *testing.T) {
	for _, c := range ffmpegCopies {
		src := ffmpegCopy(c.docType, c.name, c.track...)

		out, _ := saveMatroska(t, src, mustParseBytes(t, src).Edit().Set(tag.Encoder, "X"))
		re := mustParseBytes(t, out)
		if got := tagValues(re, tag.Encoder); !slices.Equal(got, []string{"X"}) {
			t.Errorf("%s: set: ENCODER = %q, want [X]", c.name, got)
		}
		if fams := encoderFamilies(re); len(fams) != 1 || !slices.Equal(fams[0].Values, []string{"X"}) {
			t.Errorf("%s: set: ENCODER families %+v, want X alone", c.name, fams)
		}
		if bytes.Contains(out, []byte("Lavf")) {
			t.Errorf("%s: set: the stamp is still in the file", c.name)
		}

		out, _ = saveMatroska(t, src, mustParseBytes(t, src).Edit().Clear(tag.Encoder))
		if fams := encoderFamilies(mustParseBytes(t, out)); len(fams) != 0 {
			t.Errorf("%s: clear: ENCODER families %+v, want none", c.name, fams)
		}

		out, _ = saveMatroska(t, src, mustParseBytes(t, src).Edit().Set(tag.Album, "New Album"))
		re = mustParseBytes(t, out)
		if got := tagValues(re, tag.Encoder); !slices.Equal(got, []string{c.name}) {
			t.Errorf("%s: other edit: ENCODER = %q", c.name, got)
		}
		if fams := encoderFamilies(re); len(fams) != 2 || !slices.Equal(fams[0].Values, []string{"Lavf62.3.100"}) || !slices.Equal(fams[1].Values, []string{c.name}) {
			t.Errorf("%s: other edit: ENCODER families %+v, want the stamp at album and the name at track", c.name, fams)
		}

		_, report, err := mustParseBytes(t, src).Transfer().Prepare(mustParseFile(t, notagsFLAC))
		if err != nil {
			t.Fatalf("%s: copy: %v", c.name, err)
		}
		at := slices.IndexFunc(report.Items, func(it wl.TransferItem) bool { return it.Key == tag.Encoder })
		if at < 0 || report.Items[at].Count != 1 || report.Items[at].Disposition != wl.Excluded {
			t.Errorf("%s: copy to FLAC: transfer items %+v, want ENCODER's one value excluded as the file's own", c.name, report.Items)
		}
	}
}

// The lint fix of a -c copy has no tag edit: the stamp strip drops the muxer stamp and says so, the
// encoder name stays at track scope, and a second fix writes nothing.
func TestMatroskaCopyLintFixDropsTheStamp(t *testing.T) {
	for _, c := range ffmpegCopies {
		src := ffmpegCopy(c.docType, c.name, c.track...)
		doc := mustParseBytes(t, src)
		fix := doc.PlanLintFix()
		if fix.Patch.Len() != 0 {
			t.Errorf("%s: lint fix patch %+v, want none", c.name, fix.Patch)
		}
		plan, err := doc.Edit().Apply(fix.Patch).Prepare(fix.Options...)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if plan.IsNoOp() {
			t.Fatalf("%s: the lint fix plans no write", c.name)
		}
		if ops := plan.Report().Operations; !slices.Contains(ops, "ENCODER stamp strip") {
			t.Errorf("%s: operations %q do not name the stamp strip", c.name, ops)
		}
		if other, err := doc.Edit().Set(tag.Album, "Z").Prepare(); err != nil || slices.Contains(other.Report().Operations, "ENCODER stamp strip") {
			t.Errorf("%s: an edit with no strip names one (err %v)", c.name, err)
		}
		out := applyToBytes(t, src, plan)
		re := mustParseBytes(t, out)
		if got := tagValues(re, tag.Encoder); !slices.Equal(got, []string{c.name}) {
			t.Errorf("%s: ENCODER = %q", c.name, got)
		}
		if fams := encoderFamilies(re); len(fams) != 1 || fams[0].Scope != wl.ScopeTrack {
			t.Errorf("%s: ENCODER families %+v, want the name alone at track scope", c.name, fams)
		}
		if bytes.Contains(out, []byte("Lavf")) || len(encoderWarnings(t, re)) != 0 {
			t.Errorf("%s: the stamp is still in the file", c.name)
		}
		fix = re.PlanLintFix()
		if plan, err := re.Edit().Apply(fix.Patch).Prepare(fix.Options...); err != nil || !plan.IsNoOp() || slices.Contains(plan.Report().Operations, "ENCODER stamp strip") {
			t.Errorf("%s: a second fix plans a write or names a strip (err %v)", c.name, err)
		}
	}
}

// The stamp strip with no edit of ENCODER drops ffmpeg's pair of stamps; the Info's MuxingApp and
// WritingApp are no tags and stay.
func TestMatroskaStripEncoderStampDropsBothStamps(t *testing.T) {
	src := readFixture(t, sampleWebM)
	plan, err := mustParseBytes(t, src).Edit().Set(tag.Album, "New Album").Prepare(wl.WithStripEncoderStamp())
	if err != nil {
		t.Fatal(err)
	}
	out := applyToBytes(t, src, plan)
	if fams := encoderFamilies(mustParseBytes(t, out)); len(fams) != 0 {
		t.Errorf("ENCODER families %+v, want none", fams)
	}
	if bytes.Contains(out, []byte("Lavc")) || bytes.Count(out, []byte("Lavf")) != bytes.Count(src, []byte("Lavf"))-1 {
		t.Error("a stamp is still in the file, or the Info lost its muxing or writing app")
	}
}

// MP4's inherited-encoder warning carries its key, as every other format's does.
func TestMP4InheritedEncoderIsKeyed(t *testing.T) {
	if got := encoderWarnings(t, mustParseFile(t, "../testdata/sample.m4a")); len(got) != 1 {
		t.Errorf("inherited-encoder %q, want one", got)
	}
}

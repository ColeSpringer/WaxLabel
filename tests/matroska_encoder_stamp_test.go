package waxlabel_test

import (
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

// A value that is no stamp conflicts with a stamp at the other scope, whichever scope holds it,
// and the warning carries the key.
func TestMatroskaStampBesideAnEncoderNameConflicts(t *testing.T) {
	for _, c := range []struct {
		album, track string
		warns        []string
	}{
		{"Lavf61.7.100", "opusenc 0.2", []string{"inherited encoder stamp: Lavf61.7.100"}},
		{"opusenc 0.2", "Lavc61.19.101 libopus", []string{"inherited encoder stamp: Lavc61.19.101 libopus"}},
	} {
		doc := mustParseBytes(t, testfile.Matroska("webm", "T", testfile.El(testfile.IDTags, concat(
			testfile.TagGroup(0, testfile.SimpleTag("ENCODER", c.album)),
			testfile.TagGroup(1, testfile.SimpleTag("ENCODER", c.track))))))
		if got := tagValues(doc, tag.Encoder); !slices.Equal(got, []string{c.album, c.track}) {
			t.Errorf("%s/%s: ENCODER = %q", c.album, c.track, got)
		}
		w, ok := docWarning(doc, wl.WarnConflictingFamilies)
		if !ok || !slices.Equal(w.Keys, []tag.Key{tag.Encoder}) {
			t.Errorf("%s/%s: conflicting-families %+v (present %v), want keyed ENCODER", c.album, c.track, w, ok)
		}
		if got := encoderWarnings(t, doc); !slices.Equal(got, c.warns) {
			t.Errorf("%s/%s: inherited-encoder %q, want %q", c.album, c.track, got, c.warns)
		}
	}
}

// MP4's inherited-encoder warning carries its key, as every other format's does.
func TestMP4InheritedEncoderIsKeyed(t *testing.T) {
	if got := encoderWarnings(t, mustParseFile(t, "../testdata/sample.m4a")); len(got) != 1 {
		t.Errorf("inherited-encoder %q, want one", got)
	}
}

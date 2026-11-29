package waxlabel_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	wl "github.com/colespringer/waxlabel"
	"github.com/colespringer/waxlabel/internal/core"
)

// The grading-critical chapter capability fields (MaxItems and ChapterLoss) must be equal across
// codecs that share a physical store.
func TestChapterCapabilityConsistency(t *testing.T) {
	chapterCaps := func(f wl.Format) wl.Capability { return wl.CapabilitiesFor(f).Chapters }
	sameGrading := func(group []wl.Format) wl.Capability {
		ref := chapterCaps(group[0])
		for _, f := range group[1:] {
			c := chapterCaps(f)
			if c.MaxItems != ref.MaxItems || c.ChapterLoss != ref.ChapterLoss {
				t.Errorf("%s chapters {MaxItems %d, loss %d} != %s {MaxItems %d, loss %d}",
					f, c.MaxItems, c.ChapterLoss, group[0], ref.MaxItems, ref.ChapterLoss)
			}
		}
		return ref
	}
	// The ID3 CHAP/CTOC store (MP3/AAC/AIFF/WAV) and the VorbisComment CHAPTERxxx store
	// (FLAC/Ogg) must each grade uniformly within the group.
	id3 := sameGrading([]wl.Format{wl.FormatMP3, wl.FormatAAC, wl.FormatAIFF, wl.FormatWAV})
	vorbis := sameGrading([]wl.Format{wl.FormatFLAC, wl.FormatOggVorbis, wl.FormatOggOpus})
	// The two stores differ: ID3 keeps end times (LangFlags), CHAPTERxxx does not
	// (StartTitleOnly), so a uniform ChapterLoss across both would be a bug.
	if id3.ChapterLoss == vorbis.ChapterLoss {
		t.Errorf("ID3 and Vorbis chapter loss should differ, both = %d", id3.ChapterLoss)
	}
}

// assertChapters checks a chapter slice by start and title, the common subset every chaptered
// format stores. step names the write being checked.
func assertChapters(t *testing.T, step string, got, want []wl.Chapter) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s: chapter count = %d, want %d: %+v", step, len(got), len(want), got)
	}
	for i := range want {
		if got[i].Start != want[i].Start || got[i].Title != want[i].Title {
			t.Errorf("%s: chapter %d = {%v %q}, want {%v %q}",
				step, i, got[i].Start, got[i].Title, want[i].Start, want[i].Title)
		}
	}
}

// chapterFixtures maps each format to a clean fixture for the chapter invariant test.
// Every format whose Chapters capability is writable must appear here.
var chapterFixtures = map[wl.Format]string{
	wl.FormatMP3:       "../testdata/notags.mp3",
	wl.FormatAAC:       "../testdata/notags.aac",
	wl.FormatAIFF:      "../testdata/notags.aiff",
	wl.FormatWAV:       "../testdata/notags.wav",
	wl.FormatFLAC:      "../testdata/notags.flac",
	wl.FormatOggVorbis: "../testdata/notags.ogg",
	wl.FormatOggOpus:   "../testdata/notags.opus",
	wl.FormatOggFLAC:   "../testdata/notags.oga",
	wl.FormatMP4:       "../testdata/notags.m4a",
	wl.FormatMatroska:  "../testdata/notags.mka",
}

// Every writable chapter format gets the same structured edit, which catches missing change
// detection and missing write support.
func TestChapterWriteInvariant(t *testing.T) {
	want := []wl.Chapter{
		{Start: 0, Title: "Opening"},
		{Start: 3 * time.Second, Title: "Middle"},
		{Start: 7500 * time.Millisecond, Title: "Closing"},
	}
	for _, f := range wl.Formats() {
		if wl.CapabilitiesFor(f).Chapters.Write < wl.AccessPartial {
			continue
		}
		fixture, ok := chapterFixtures[f]
		if !ok {
			t.Errorf("%s has writable chapters but no fixture in chapterFixtures; add one", f)
			continue
		}
		t.Run(f.String(), func(t *testing.T) {
			src, err := os.ReadFile(fixture)
			if err != nil {
				t.Fatalf("read fixture: %v", err)
			}
			plan, err := mustParseBytes(t, src).Edit().SetChapters(want...).Prepare()
			if err != nil {
				t.Fatalf("Prepare: %v", err)
			}
			if plan.IsNoOp() {
				t.Fatal("structured-only chapter edit produced a no-op plan; the codec's change-detection gate omits chapters")
			}
			chaptered := applyToBytes(t, src, plan)
			assertChapters(t, "after set", mustParseBytes(t, chaptered).Chapters(), want)

			// Clearing must also round-trip to none; that is the clear branch the set-only path
			// does not reach.
			clearPlan, err := mustParseBytes(t, chaptered).Edit().ClearChapters().Prepare()
			if err != nil {
				t.Fatalf("clear Prepare: %v", err)
			}
			if clearPlan.IsNoOp() {
				t.Fatal("ClearChapters on a chaptered file produced a no-op plan")
			}
			assertChapters(t, "after clear", mustParseBytes(t, applyToBytes(t, chaptered, clearPlan)).Chapters(), nil)
		})
	}
}

// Every fixture's chapters pass assertChapterTimes, as those of every input FuzzParse accepts do.
func TestReadChapterTimesAreValid(t *testing.T) {
	paths, err := filepath.Glob("../testdata/*")
	if err != nil || len(paths) == 0 {
		t.Fatalf("glob testdata: %v (%d files)", err, len(paths))
	}
	for _, path := range paths {
		assertChapterTimes(t, filepath.Base(path), mustParseFile(t, path).Chapters())
	}
}

// assertChapterTimes fails t for a chapter of chs, read from what, that no writer stores as given
// ([core.ChapterTimesReason]): the rule an edit's list and Transfer.SetChapters' are held to.
func assertChapterTimes(t *testing.T, what string, chs []wl.Chapter) {
	t.Helper()
	if reason := core.ChapterTimesReason(chs); reason != "" {
		t.Errorf("%s: %s", what, reason)
	}
}

package waxlabel_test

import (
	"bytes"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	wl "github.com/colespringer/waxlabel"
	"github.com/colespringer/waxlabel/internal/id3"
	"github.com/colespringer/waxlabel/internal/testfile"
	"github.com/colespringer/waxlabel/tag"
)

// These tests pin the "preserve and surface" contract for legacy metadata: lint --fix auto-strips a
// legacy container (MP3 ID3v1/APEv2, FLAC leading ID3v2 / trailing ID3v1) only when it is provably,
// fully redundant with the canonical set.

// apeTagBinaryItem builds a footer-only APEv2 tag carrying a single binary (NonText) item; content
// Pairs() skips and a legacy strip cannot prove redundant.
func apeTagBinaryItem(key string, value []byte) []byte {
	return apeTagItems(apeItem{key, value, true})
}

// apeItem is one item of a built APEv2 tag, its value as stored.
type apeItem struct {
	key    string
	value  []byte
	binary bool
}

// apeTagItems builds a footer-only APEv2 tag holding items in order.
func apeTagItems(items ...apeItem) []byte { return apeTagCounted(len(items), items...) }

// apeTagCounted is [apeTagItems] with the footer counting count items.
func apeTagCounted(count int, items ...apeItem) []byte {
	var body []byte
	for _, it := range items {
		var hdr [8]byte
		put32le(hdr[0:4], len(it.value))
		if it.binary {
			put32le(hdr[4:8], 2) // item flags: binary value (NonText)
		}
		body = slices.Concat(body, hdr[:], []byte(it.key), []byte{0}, it.value)
	}
	foot := make([]byte, 32)
	copy(foot[0:8], "APETAGEX")
	put32le(foot[8:12], 2000)
	put32le(foot[12:16], len(body)+32)
	put32le(foot[16:20], count)
	return append(body, foot...)
}

// applyLintFix runs a document's safe remediation and returns the saved bytes.
func applyLintFix(t *testing.T, data []byte) []byte {
	t.Helper()
	doc := mustParseBytes(t, data)
	fix := doc.PlanLintFix()
	plan, err := doc.Edit().Apply(fix.Patch).Prepare(fix.Options...)
	if err != nil {
		t.Fatalf("lint --fix Prepare: %v", err)
	}
	return applyToBytes(t, data, plan)
}

// lintHasCode reports whether a document's lint findings include the given code.
func lintHasCode(doc *wl.Document, code string) bool {
	for _, f := range doc.Lint() {
		if f.Code == code {
			return true
		}
	}
	return false
}

// hasFamily reports whether a document carries a family entry of the given family for key.
func hasFamily(doc *wl.Document, fam wl.Family, key tag.Key) bool {
	for _, f := range doc.Families() {
		if f.Family == fam && f.Key == key {
			return true
		}
	}
	return false
}

// mp3WithLegacyOnlyID3v1 builds an MP3 whose only metadata lives in a trailing ID3v1, so a
// legacy strip would destroy it.
func mp3WithLegacyOnlyID3v1(t *testing.T) []byte {
	t.Helper()
	data := slices.Clone(mp3Audio(t))
	return append(data, testfile.ID3v1("V1 Only Title", "V1 Only Artist", "", "", "", 255)...)
}

func TestLintFixPreservesID3v1OnlyMetadata(t *testing.T) {
	// ID3v1 carries the only copy of the title/artist (no front ID3v2). A legacy strip would
	// destroy them, so the safe fix must decline it and the values must survive.
	data := mp3WithLegacyOnlyID3v1(t)

	doc := mustParseBytes(t, data)
	if len(doc.LegacyOnlyKeys()) == 0 {
		t.Fatal("expected ID3v1-only values to be reported as legacy-only")
	}
	if !lintHasCode(doc, "legacy-only-tags") {
		t.Error("lint should surface a legacy-only-tags finding")
	}

	out := applyLintFix(t, data)
	if !bytes.Contains(out, []byte("V1 Only Title")) {
		t.Error("lint --fix destroyed the ID3v1-only title")
	}
	if len(mustParseBytes(t, out).LegacyOnlyKeys()) == 0 {
		t.Error("legacy-only values missing after lint --fix")
	}
}

func TestLintFixPreservesAPEv2OnlyMetadata(t *testing.T) {
	// The APEv2 holds the only copy of the title. lint --fix must keep it.
	data := slices.Clone(mp3Audio(t))
	data = append(data, apeTag(map[string]string{"Title": "APE Only Title"})...)

	doc := mustParseBytes(t, data)
	if len(doc.LegacyOnlyKeys()) == 0 {
		t.Fatal("expected APEv2-only values to be reported as legacy-only")
	}

	out := applyLintFix(t, data)
	if !bytes.Contains(out, []byte("APE Only Title")) {
		t.Error("lint --fix destroyed the APEv2-only title")
	}
}

func TestLintFixPreservesAPEv2BinaryItem(t *testing.T) {
	// An APEv2 carrying a binary (cover) item holds content the projection does not fold in, so a
	// legacy strip cannot prove it redundant even though it contributes no legacy-only tag.
	data := slices.Clone(mp3Audio(t))
	data = append(data, apeTagBinaryItem("Cover Art (front)", []byte("\x89PNG binary payload"))...)

	doc := mustParseBytes(t, data)
	if !doc.HasOpaqueLegacyContent() {
		t.Fatal("expected the APEv2 binary item to mark opaque legacy content")
	}
	if !lintHasCode(doc, "legacy-opaque-content") {
		t.Error("lint should surface a legacy-opaque-content finding")
	}

	out := applyLintFix(t, data)
	if !bytes.Contains(out, []byte("Cover Art (front)")) {
		t.Error("lint --fix destroyed the APEv2 binary item")
	}
}

func TestLintFixStripsRedundantID3v1(t *testing.T) {
	// When the ID3v1 only duplicates the authoritative ID3v2, it holds nothing unique, so the
	// safe fix still strips it.
	data := testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "Same Title"))
	data = append(data, mp3Audio(t)...)
	data = append(data, testfile.ID3v1("Same Title", "", "", "", "", 255)...)

	doc := mustParseBytes(t, data)
	if got := doc.LegacyOnlyKeys(); len(got) != 0 {
		t.Fatalf("a redundant ID3v1 should report no legacy-only keys, got %v", got)
	}

	out := applyLintFix(t, data)
	if bytes.HasSuffix(out, testfile.ID3v1("Same Title", "", "", "", "", 255)) {
		t.Error("lint --fix should strip a fully redundant ID3v1")
	}
	if mustParseBytes(t, out).Fields().Title != "Same Title" {
		t.Error("the authoritative ID3v2 title must survive the strip")
	}
}

func TestLintFixPreservesFLACLeadingID3v2Only(t *testing.T) {
	// A leading ID3v2 holds the only title (the Vorbis comment is empty). It must surface as a
	// legacy family and legacy-only tag, and the safe fix must keep it.
	data := slices.Concat(testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "Leading Only")), testfile.TaggedFLAC("test"))

	doc := mustParseBytes(t, data)
	if doc.Format() != wl.FormatFLAC {
		t.Fatalf("format = %v, want FLAC", doc.Format())
	}
	if len(doc.LegacyOnlyKeys()) == 0 {
		t.Fatal("expected the leading ID3v2 title to be reported as legacy-only")
	}
	if !hasFamily(doc, wl.FamilyID3v2, tag.Title) {
		t.Error("expected a leading-ID3v2 family entry for the title")
	}
	if !lintHasCode(doc, "legacy-only-tags") {
		t.Error("lint should surface a legacy-only-tags finding for FLAC")
	}

	out := applyLintFix(t, data)
	if !bytes.Contains(out, []byte("Leading Only")) {
		t.Error("lint --fix destroyed the FLAC leading ID3v2 title")
	}
	if !hasFamily(mustParseBytes(t, out), wl.FamilyID3v2, tag.Title) {
		t.Error("the leading ID3v2 family entry is missing after lint --fix")
	}
}

func TestLintFixPreservesFLACTrailingID3v1Only(t *testing.T) {
	// A trailing ID3v1 holds the only title. Same parity as MP3: keep it.
	data := slices.Concat(testfile.TaggedFLAC("test"), testfile.ID3v1("Trailing Only", "", "", "", "", 255))

	doc := mustParseBytes(t, data)
	if doc.Format() != wl.FormatFLAC {
		t.Fatalf("format = %v, want FLAC", doc.Format())
	}
	if len(doc.LegacyOnlyKeys()) == 0 {
		t.Fatal("expected the trailing ID3v1 title to be reported as legacy-only")
	}
	if !hasFamily(doc, wl.FamilyID3v1, tag.Title) {
		t.Error("expected a trailing-ID3v1 family entry for the title")
	}

	out := applyLintFix(t, data)
	if !bytes.Contains(out, []byte("Trailing Only")) {
		t.Error("lint --fix destroyed the FLAC trailing ID3v1 title")
	}
}

func TestLintFixPreservesFLACLeadingID3v2Picture(t *testing.T) {
	// A leading ID3v2 holding only a cover carries no legacy-only tag, but the picture is content
	// the FLAC canonical does not fold in, so the strip must be declined on the opaque flag.
	lead := testfile.ID3v2(3, testfile.FrontCover("image/png", testfile.PNG()))
	data := slices.Concat(lead, testfile.TaggedFLAC("test", "TITLE=Vorbis Title"))

	doc := mustParseBytes(t, data)
	if doc.Format() != wl.FormatFLAC {
		t.Fatalf("format = %v, want FLAC", doc.Format())
	}
	if !doc.HasOpaqueLegacyContent() {
		t.Fatal("expected the leading ID3v2 picture to mark opaque legacy content")
	}
	if got := doc.LegacyOnlyKeys(); len(got) != 0 {
		t.Fatalf("a picture-only leading ID3v2 should report no legacy-only keys, got %v", got)
	}
	if !lintHasCode(doc, "legacy-opaque-content") {
		t.Error("lint should surface a legacy-opaque-content finding")
	}

	out := applyLintFix(t, data)
	if !bytes.HasPrefix(out, []byte("ID3")) {
		t.Error("lint --fix stripped the leading ID3v2 that held the only cover")
	}
	if mustParseBytes(t, out).Fields().Title != "Vorbis Title" {
		t.Error("the Vorbis title must be unaffected")
	}
}

func TestFLACEditKeepsLeadingID3LegacySignals(t *testing.T) {
	// A FLAC with a preserved leading ID3v2 (unique title + cover) edited under the default
	// preserve policy: the written file still reports the title as legacy-only and the cover as
	// opaque legacy content.
	lead := testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "Lead Title"), testfile.FrontCover("image/png", testfile.PNG()))
	data := slices.Concat(lead, testfile.TaggedFLAC("test"))

	plan, err := mustParseBytes(t, data).Edit().Set(tag.Artist, "New Artist").Prepare()
	if err != nil {
		t.Fatal(err)
	}
	re := mustParseBytes(t, applyToBytes(t, data, plan))
	if len(re.LegacyOnlyKeys()) == 0 {
		t.Error("the leading ID3v2 title is no longer legacy-only")
	}
	if !re.HasOpaqueLegacyContent() {
		t.Error("the leading ID3v2 cover is no longer opaque legacy content")
	}
	if !hasFamily(re, wl.FamilyID3v2, tag.Title) {
		t.Error("the leading ID3v2 family entry is missing")
	}
	for _, code := range []string{"legacy-only-tags", "legacy-opaque-content"} {
		if !lintHasCode(re, code) {
			t.Errorf("lint does not report %s", code)
		}
	}
}

func TestMP3EditKeepsOpaqueAPELegacy(t *testing.T) {
	// An MP3 with an APEv2 binary item edited under the default preserve policy: the written file
	// still reports opaque legacy content.
	data := testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "V2 Title"))
	data = append(data, mp3Audio(t)...)
	data = append(data, apeTagBinaryItem("Cover Art (front)", []byte("\x89PNG binary"))...)

	plan, err := mustParseBytes(t, data).Edit().Set(tag.Artist, "New Artist").Prepare()
	if err != nil {
		t.Fatal(err)
	}
	re := mustParseBytes(t, applyToBytes(t, data, plan))
	if !re.HasOpaqueLegacyContent() {
		t.Error("the APEv2 binary item is no longer opaque legacy content")
	}
	if !lintHasCode(re, "legacy-opaque-content") {
		t.Error("lint does not report legacy-opaque-content")
	}
}

func TestLegacyTagAndOpaqueContentBothSurface(t *testing.T) {
	// A leading ID3v2 carrying both a unique title and a cover: the title is legacy-only and the cover
	// is opaque non-tag content.
	lead := testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "Lead Title"), testfile.FrontCover("image/png", testfile.PNG()))
	data := slices.Concat(lead, testfile.TaggedFLAC("test"))

	doc := mustParseBytes(t, data)
	if len(doc.LegacyOnlyKeys()) == 0 {
		t.Fatal("expected the leading ID3v2 title to be legacy-only")
	}
	if !doc.HasOpaqueLegacyContent() {
		t.Fatal("expected the leading ID3v2 cover to mark opaque legacy content")
	}
	if !lintHasCode(doc, "legacy-only-tags") {
		t.Error("lint missing legacy-only-tags")
	}
	if !lintHasCode(doc, "legacy-opaque-content") {
		t.Error("lint missing legacy-opaque-content")
	}
}

func TestLintFixStripsRedundantFLACLeadingID3v2(t *testing.T) {
	// A leading ID3v2 whose title duplicates the Vorbis comment holds nothing unique, so the
	// safe fix still strips it.
	data := slices.Concat(testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "Same")), testfile.TaggedFLAC("test", "TITLE=Same"))

	doc := mustParseBytes(t, data)
	if got := doc.LegacyOnlyKeys(); len(got) != 0 {
		t.Fatalf("a redundant leading ID3v2 should report no legacy-only keys, got %v", got)
	}

	out := applyLintFix(t, data)
	if bytes.HasPrefix(out, []byte("ID3")) {
		t.Error("lint --fix should strip a fully redundant leading ID3v2")
	}
	if mustParseBytes(t, out).Fields().Title != "Same" {
		t.Error("the Vorbis title must survive the strip")
	}
}

// The legacy-conflict check keys on a family entry being legacy, not on the container's name, so
// FLAC's stray leading ID3v2 warns as MP3's ID3v1 does when an edit leaves it holding a stale
// value. The APEv2-native formats, whose APE tag is their own store, must not.
func TestFLACLeadingID3ConflictWarns(t *testing.T) {
	// The legacy value must agree before the edit: the warning is for a divergence the
	// edit introduces, not one the file already had.
	src := append(testfile.ID3v2(4, testfile.TextFrame(4, "TIT2", "Current")), flacWithComments("TITLE=Current")...)
	plan, err := mustParseBytes(t, src).Edit().Set(tag.Title, "Edited").Prepare()
	if err != nil {
		t.Fatal(err)
	}
	if !planHasWarning(plan, wl.WarnLegacyConflict) {
		t.Error("editing TITLE past a stale leading ID3v2 should warn about the legacy conflict")
	}

	wv := readFixture(t, sampleWV)
	plan2, err := mustParseBytes(t, wv).Edit().Set(tag.Title, "Edited").Prepare()
	if err != nil {
		t.Fatal(err)
	}
	if planHasWarning(plan2, wl.WarnLegacyConflict) {
		t.Error("an APEv2-native file must not warn about a conflict with its own tag")
	}
}

// strayContentTag is an ID3v2.3 tag holding what no family entry shows: a cover, chapters, synced
// lyrics, a described comment and a lyric in another language. The last chapter starts past the end
// of any stream here and ends where it starts, as an ID3 writer bounds an open one.
func strayContentTag() []byte {
	chap := func(id string, start, end int, title string) []byte {
		return testfile.ID3Frame(3, "CHAP", slices.Concat([]byte(id+"\x00"), testfile.BE32(start), testfile.BE32(end),
			[]byte{0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF}, testfile.TextFrame(3, "TIT2", title)))
	}
	sylt := testfile.ID3Frame(3, "SYLT", slices.Concat([]byte{0}, []byte("eng"), []byte{2, 1, 0}, []byte("line\x00"), testfile.BE32(1000)))
	return testfile.ID3v2(3, testfile.FrontCover("image/png", testfile.PNG()), chap("ch0", 0, 1000, "Intro"),
		chap("ch1", 60000, 60000, "Past the end"), sylt, commFrame(3, "eng", "desc", "the comment"), usltFrame(3, "deu", "", "the words"))
}

// legacyContentOf is the content tagBytes holds as an MP3 reads the tag as its own.
func legacyContentOf(t *testing.T, tagBytes []byte) wl.LegacyContent {
	t.Helper()
	own := mustParseBytes(t, slices.Concat(tagBytes, mp3Audio(t)))
	return wl.LegacyContent{Family: wl.FamilyID3v2, Pictures: own.Pictures(), Chapters: own.Chapters(),
		SyncedLyrics: own.SyncedLyrics(), Comments: own.Comments(), Lyrics: own.Lyrics()}
}

// A stray leading ID3v2 tag's cover, chapter, synced lyrics, comment and lyric read as the same tag
// reads at the front of an MP3, listed as the tag's legacy content apart from the file's own. An
// edit that keeps the tag keeps the content; a legacy strip removes it.
func TestStrayLeadingTagContent(t *testing.T) {
	lead := strayContentTag()
	want := []wl.LegacyContent{legacyContentOf(t, lead)}
	if w := want[0]; len(w.Pictures) != 1 || !bytes.Equal(w.Pictures[0].Data, testfile.PNG()) ||
		!slices.Equal(w.Chapters, []wl.Chapter{{End: time.Second, Title: "Intro"}, {Start: time.Minute, Title: "Past the end"}}) || len(w.SyncedLyrics) != 1 ||
		!slices.Equal(w.Comments, []wl.Comment{{Text: "the comment", Description: "desc", Language: "eng"}}) ||
		!slices.Equal(w.Lyrics, []wl.Lyrics{{Text: "the words", Language: "deu"}}) {
		t.Fatalf("setup: the tag reads as %+v", w)
	}
	for _, path := range []string{sampleFLAC, sampleOgg, sampleWV, sampleAPE, chaptersMPC} {
		t.Run(filepath.Base(path), func(t *testing.T) {
			plain := mustParseBytes(t, readFixture(t, path))
			src := slices.Concat(lead, readFixture(t, path))
			doc := mustParseBytes(t, src)
			if got := doc.LegacyContent(); !reflect.DeepEqual(got, want) {
				t.Errorf("legacy content = %+v, want %+v", got, want)
			}
			if !reflect.DeepEqual(doc.Pictures(), plain.Pictures()) || !reflect.DeepEqual(doc.Chapters(), plain.Chapters()) ||
				!reflect.DeepEqual(doc.Comments(), plain.Comments()) || !doc.HasOpaqueLegacyContent() {
				t.Error("the stray tag's content reads as the file's own, or as no opaque legacy content")
			}

			plan, err := doc.Edit().Set(tag.Album, "Edited").Prepare()
			if err != nil {
				t.Fatal(err)
			}
			if got := mustParseBytes(t, applyToBytes(t, src, plan)).LegacyContent(); !reflect.DeepEqual(got, want) {
				t.Errorf("after an edit: legacy content = %+v, want it kept", got)
			}
			plan, err = doc.Edit().Prepare(wl.WithLegacyPolicy(wl.LegacyStrip))
			if err != nil {
				t.Fatal(err)
			}
			if got := mustParseBytes(t, applyToBytes(t, src, plan)).LegacyContent(); got != nil {
				t.Errorf("after a legacy strip: legacy content = %+v, want none", got)
			}
		})
	}
}

// A stray leading tag holding values alone, a comment among them as a TXXX frame holds one, gives
// no legacy content: the family view shows all it holds.
func TestStrayTagOfValuesHoldsNoLegacyContent(t *testing.T) {
	lead := testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "Lead Title"), testfile.TextFrame(3, "TPE1", "Lead Artist"),
		txxxFrame(3, "COMMENT", "a comment in a TXXX frame"))
	for _, path := range []string{sampleFLAC, sampleOgg, sampleWV, sampleAPE, chaptersMPC} {
		doc := mustParseBytes(t, slices.Concat(lead, readFixture(t, path)))
		if !hasFamily(doc, wl.FamilyID3v2, tag.Title) || !hasFamily(doc, wl.FamilyID3v2, tag.Comment) {
			t.Fatalf("%s: families %+v, want the stray tag's title and comment", filepath.Base(path), doc.Families())
		}
		if got := doc.LegacyContent(); got != nil {
			t.Errorf("%s: legacy content = %+v, want none", filepath.Base(path), got)
		}
	}
}

// A legacy APEv2 tag's cover reads as the tag's own store reads it, listed as legacy content in file
// order behind a stray leading tag's. An edit keeps it; a legacy strip removes it.
func TestLegacyAPECoverContent(t *testing.T) {
	cover := apeTagBinaryItem("Cover Art (Front)", slices.Concat([]byte("cover.png\x00"), testfile.PNG()))
	ape := wl.LegacyContent{Family: wl.FamilyAPEv2, Pictures: mustParseBytes(t, slices.Concat(readFixture(t, notagsWV), cover)).Pictures()}
	if len(ape.Pictures) != 1 || !bytes.Equal(ape.Pictures[0].Data, testfile.PNG()) {
		t.Fatalf("setup: the store reads pictures %+v, want the cover", ape.Pictures)
	}
	lead := strayContentTag()
	for _, c := range []struct {
		name string
		src  []byte
		want []wl.LegacyContent
	}{
		{"MP3", slices.Concat(mp3Audio(t), cover), []wl.LegacyContent{ape}},
		{"MP3 behind its own tag", slices.Concat(lead, mp3Audio(t), cover), []wl.LegacyContent{ape}},
		{"ADTS", slices.Concat(readFixture(t, notagsAAC), cover), []wl.LegacyContent{ape}},
		{"FLAC", slices.Concat(readFixture(t, sampleFLAC), cover), []wl.LegacyContent{ape}},
		{"FLAC behind a stray tag", slices.Concat(lead, readFixture(t, sampleFLAC), cover), []wl.LegacyContent{legacyContentOf(t, lead), ape}},
		{"Ogg behind a stray tag", slices.Concat(lead, readFixture(t, sampleOgg), cover), []wl.LegacyContent{legacyContentOf(t, lead), ape}},
	} {
		t.Run(c.name, func(t *testing.T) {
			doc := mustParseBytes(t, c.src)
			if got := doc.LegacyContent(); !reflect.DeepEqual(got, c.want) {
				t.Errorf("legacy content = %+v, want %+v", got, c.want)
			}
			plan, err := doc.Edit().Set(tag.Album, "Edited").Prepare()
			if err != nil {
				t.Fatal(err)
			}
			if got := mustParseBytes(t, applyToBytes(t, c.src, plan)).LegacyContent(); !reflect.DeepEqual(got, c.want) {
				t.Errorf("after an edit: legacy content = %+v, want it kept", got)
			}
			plan, err = doc.Edit().Prepare(wl.WithLegacyPolicy(wl.LegacyStrip))
			if err != nil {
				t.Fatal(err)
			}
			if got := mustParseBytes(t, applyToBytes(t, c.src, plan)).LegacyContent(); got != nil {
				t.Errorf("after a legacy strip: legacy content = %+v, want none", got)
			}
		})
	}
}

// Legacy content no accessor returns is reported apart from what LegacyContent returns: a stray
// tag's rating, the image a chapter holds, its unreadable bytes, a tag chained behind it and bytes
// kept with it, and a legacy APEv2 tag's binary item, a cover of it that does not decode, a text item
// whose name no key takes, and a Lyrics3 block, are uncarried, while a stray tag's cover, chapters,
// synced lyrics and qualified comments and a legacy APEv2 tag's cover are opaque alone. A WavPack
// store's own binary item is no legacy content. Opaque content a strip cannot prove redundant, lint
// --fix keeps the containers holding it.
func TestUncarriedLegacyContent(t *testing.T) {
	title := testfile.TextFrame(3, "TIT2", "Sample Title")
	chapImage := testfile.ID3Frame(3, "CHAP", slices.Concat([]byte("ch0\x00"), testfile.BE32(0), testfile.BE32(1000),
		[]byte{0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF}, testfile.TextFrame(3, "TIT2", "Intro"),
		testfile.FrontCover("image/png", testfile.PNG())))
	dirty := make([]byte, 40)
	copy(dirty[30:], "JUNK")
	cover := apeTagBinaryItem("Cover Art (Front)", slices.Concat([]byte("cover.png\x00"), testfile.PNG()))
	flac, ogg, wv, mp3 := readFixture(t, sampleFLAC), readFixture(t, sampleOgg), readFixture(t, sampleWV), mp3Audio(t)
	for _, c := range []struct {
		name              string
		src               []byte
		opaque, uncarried bool
	}{
		{"a stray tag of values", slices.Concat(testfile.ID3v2(3, title), flac), false, false},
		{"a stray tag's cover, chapters, synced lyrics and qualified text", slices.Concat(strayContentTag(), flac), true, false},
		{"a legacy APEv2 tag's cover", slices.Concat(mp3, cover), true, false},
		{"a stray tag's rating", slices.Concat(testfile.ID3v2(3, title, testfile.ID3Frame(3, "POPM", []byte("me@example.com\x00\xC8"))), flac), true, true},
		{"a stray tag's chapter holding an image", slices.Concat(testfile.ID3v2(3, chapImage), flac), true, true},
		{"a stray tag's unreadable bytes", slices.Concat(testfile.ID3v2(3, title, dirty), wv), true, true},
		{"a tag chained behind a stray one", slices.Concat(testfile.ID3v2(3, title), testfile.ID3v2(3, title), ogg), true, true},
		{"bytes behind a stray tag, FLAC", slices.Concat(testfile.ID3v2(3, title), leadingGap, flac), true, true},
		{"bytes behind a stray tag, Ogg", slices.Concat(testfile.ID3v2(3, title), leadingGap, ogg), true, true},
		{"bytes behind a stray tag, WavPack", slices.Concat(testfile.ID3v2(3, title), leadingGap, wv), true, true},
		{"a legacy APEv2 tag's binary item", slices.Concat(mp3, apeTagBinaryItem("Extra", []byte{1, 2, 3})), true, true},
		{"a legacy APEv2 cover that does not decode", slices.Concat(mp3, apeTagBinaryItem("Cover Art (Front)", []byte("no name"))), true, true},
		{"a legacy APEv2 text item whose name no key takes", slices.Concat(mp3, apeTagItems(apeItem{"Odd~Name", []byte("value"), false})), true, true},
		{"a Lyrics3 block behind MP3", slices.Concat(mp3, testfile.Lyrics3v1("la la la")), true, true},
		{"a Lyrics3 block behind WavPack", slices.Concat(wv, testfile.Lyrics3v1("la la la")), true, true},
		{"a WavPack store's binary item", slices.Concat(readFixture(t, notagsWV), apeTagBinaryItem("Extra", []byte{1, 2, 3})), false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			doc := mustParseBytes(t, c.src)
			if doc.HasOpaqueLegacyContent() != c.opaque || doc.HasUncarriedLegacyContent() != c.uncarried {
				t.Fatalf("opaque %v, uncarried %v; want %v, %v", doc.HasOpaqueLegacyContent(), doc.HasUncarriedLegacyContent(), c.opaque, c.uncarried)
			}
			if fixed := mustParseBytes(t, applyLintFix(t, c.src)); fixed.HasOpaqueLegacyContent() != c.opaque || fixed.HasUncarriedLegacyContent() != c.uncarried {
				t.Errorf("after lint --fix: opaque %v, uncarried %v; want the content kept", fixed.HasOpaqueLegacyContent(), fixed.HasUncarriedLegacyContent())
			}
		})
	}
}

// The native view lists, block by block, the legacy content no accessor returns: under a stray tag
// each frame no reader carries whole, under a legacy APEv2 tag each item no reader takes, its cover
// aside, the block's note counting them; and a tag chained behind a stray one, which is not read.
func TestNativeViewNamesUncarriedLegacyContent(t *testing.T) {
	title := testfile.TextFrame(3, "TIT2", "Sample Title")
	popm := testfile.ID3Frame(3, "POPM", []byte("me@example.com\x00\xC8"))
	priv := testfile.ID3Frame(3, "PRIV", []byte("owner\x00data"))
	lead := testfile.ID3v2(3, title, popm, priv, popm)
	ape := apeTagItems(apeItem{"Album", []byte("Ape Album"), false}, apeItem{"Extra", []byte{1, 2, 3}, true},
		apeItem{"Cover Art (Front)", slices.Concat([]byte("cover.png\x00"), testfile.PNG()), true}, apeItem{"Odd~Name", []byte("v"), false})
	entries := func(doc *wl.Document, from, n int) []wl.NativeEntry {
		t.Helper()
		native := doc.Native().Describe()
		if from+n > len(native) {
			t.Fatalf("native view %+v has no entries %d to %d", native, from, from+n-1)
		}
		return native[from : from+n]
	}
	flac := mustParseBytes(t, slices.Concat(lead, readFixture(t, sampleFLAC)))
	if got, want := entries(flac, 0, 4), []wl.NativeEntry{
		{Kind: "ID3v2", Size: len(lead), Note: "leading, legacy, preserved, 3 frame(s) not read"},
		{Kind: "  POPM", Size: 16, Note: "not read"}, {Kind: "  PRIV", Size: 10, Note: "not read"}, {Kind: "  POPM", Size: 16, Note: "not read"},
	}; !slices.Equal(got, want) {
		t.Errorf("stray tag: %+v, want %+v", got, want)
	}
	wv := mustParseBytes(t, slices.Concat(testfile.ID3v2(3, title), lead, readFixture(t, sampleWV)))
	if got := entries(wv, 1, 1)[0]; got.Note != "leading, chained, preserved, not read" {
		t.Errorf("chained tag: %+v, want it not read", got)
	}
	mp3 := mustParseBytes(t, slices.Concat(mp3Audio(t), ape))
	if got, want := entries(mp3, 1, 3), []wl.NativeEntry{
		{Kind: "APEv2", Size: len(ape), Note: "4 items, legacy, preserved, 2 item(s) not read"},
		{Kind: "  Extra", Size: 3, Note: "not read"}, {Kind: "  Odd~Name", Size: 1, Note: "not read"},
	}; !slices.Equal(got, want) {
		t.Errorf("legacy APEv2 tag: %+v, want %+v", got, want)
	}
}

// The legacy content a Document returns is the caller's: changing it changes nothing a later call
// returns.
func TestLegacyContentIsDetached(t *testing.T) {
	doc := mustParseBytes(t, slices.Concat(strayContentTag(), readFixture(t, sampleFLAC)))
	got := doc.LegacyContent()
	if len(got) != 1 {
		t.Fatalf("legacy content = %+v, want the stray tag's", got)
	}
	l := got[0]
	l.Pictures[0].Data[0] ^= 0xFF
	l.Pictures[0].MIME = "changed"
	l.Chapters[0].Title = "changed"
	l.SyncedLyrics[0].Lines[0].Text = "changed"
	l.Comments[0].Description = "changed"
	l.Lyrics[0].Text = "changed"
	got[0] = wl.LegacyContent{}
	again := doc.LegacyContent()[0]
	if !bytes.Equal(again.Pictures[0].Data, testfile.PNG()) || again.Pictures[0].MIME != "image/png" ||
		again.Chapters[0].Title != "Intro" || again.SyncedLyrics[0].Lines[0].Text != "line" ||
		again.Comments[0].Description != "desc" || again.Lyrics[0].Text != "the words" {
		t.Errorf("a later call returns %+v, changed with the first call's copy", again)
	}
}

// A legacy block's reader warns as the reader of a file that owns the block does, once a warning:
// the same code and native names, no keys, as no tag of the file's is at fault, and the message
// naming the block legacy. Where the owner names the field by its key alone, the legacy warning
// names the frame. A transcoder stamp the owner notes is the owner's alone. The file's
// other warnings are the stream's own and the one that reports the block. A stray leading tag holds
// a cover that does not decode, lyrics timed in MPEG frames, text that is no UTF-8 and a frame
// running past the tag, or is of a major version no specification defines; a legacy APEv2 tag
// holds a cover item that does not decode, text that is no UTF-8, a name no key takes, a name the
// specification does not allow and a transcoder stamp.
func TestLegacyBlockWarnsAsItsOwnReader(t *testing.T) {
	sylt := testfile.ID3Frame(3, "SYLT", slices.Concat([]byte{0}, []byte("eng"), []byte{1, 1, 0}, []byte("line\x00"), testfile.BE32(1000)))
	stray := testfile.ID3v2(3, testfile.ID3Frame(3, "APIC", []byte("\x00image/png")), sylt,
		testfile.ID3Frame(3, "TIT2", []byte("\x03bad \xff text")), testfile.OverrunFrame("TALB"))
	v25 := testfile.ID3v2(5, testfile.TextFrame(3, "TIT2", "Five"), make([]byte, 5))
	ape := apeTagItems(apeItem{"Album", []byte("Ape Album"), false}, apeItem{"Artist", []byte("\xffbad artist"), false},
		apeItem{"Odd~Name", []byte("value"), false}, apeItem{"X", []byte("short name"), false},
		apeItem{"Encoder", []byte("Lavf62.3.100"), false}, apeItem{"Cover Art (Front)", []byte("cover.png"), true})
	ownTag := mustParseBytes(t, slices.Concat(stray, mp3Audio(t))).Warnings()
	ownV25 := mustParseBytes(t, slices.Concat(v25, mp3Audio(t))).Warnings()
	var ownAPE []wl.Warning
	for _, w := range mustParseBytes(t, slices.Concat(bareWV(t), ape)).Warnings() {
		if w.Code != wl.WarnInheritedEncoder {
			ownAPE = append(ownAPE, w)
		}
	}
	if len(ownTag) != 4 || len(ownV25) != 1 || len(ownAPE) != 4 {
		t.Fatalf("setup: an MP3 owning the tags warns %v and %v, a WavPack owning the APE tag %v", ownTag, ownV25, ownAPE)
	}
	type tc struct {
		name         string
		plain, src   []byte
		own          []wl.Warning
		reportsBlock wl.WarningCode
		keyFrames    map[tag.Key][]string // what a legacy warning names where the owner names a key alone
	}
	var cases []tc
	for _, path := range []string{sampleFLAC, sampleOgg, sampleWV, sampleAPE, chaptersMPC} {
		plain := readFixture(t, path)
		cases = append(cases, tc{filepath.Base(path) + " behind the tag", plain, slices.Concat(stray, plain), ownTag, wl.WarnStrayLeadingID3,
			map[tag.Key][]string{tag.Title: {"TIT2"}}},
			tc{filepath.Base(path) + " behind a v2.5 tag", plain, slices.Concat(v25, plain), ownV25, wl.WarnStrayLeadingID3, nil})
	}
	for _, path := range []string{notagsMP3, notagsAAC, sampleFLAC, sampleOgg} {
		plain := readFixture(t, path)
		cases = append(cases, tc{filepath.Base(path) + " ahead of the APE tag", plain, slices.Concat(plain, ape), ownAPE, wl.WarnLegacyAPE, nil})
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rest := mustParseBytes(t, c.src).Warnings()
			for _, own := range c.own {
				names := own.NativeNames
				if len(names) == 0 && len(own.Keys) == 1 {
					names = c.keyFrames[own.Keys[0]]
				}
				i := slices.IndexFunc(rest, func(w wl.Warning) bool {
					head, found := strings.CutSuffix(w.Message, own.Message)
					return found && strings.Contains(head, "legacy") && w.Code == own.Code &&
						len(w.Keys) == 0 && slices.Equal(w.NativeNames, names)
				})
				if i < 0 {
					t.Errorf("no warning as the owner's %+v, marked legacy, among %+v", own, rest)
					continue
				}
				rest = slices.Delete(rest, i, i+1)
			}
			var got, want []string
			for _, w := range rest {
				got = append(got, w.Code.String())
			}
			for _, w := range mustParseBytes(t, c.plain).Warnings() {
				want = append(want, w.Code.String())
			}
			want = append(want, c.reportsBlock.String())
			slices.Sort(got)
			slices.Sort(want)
			if !slices.Equal(got, want) {
				t.Errorf("other warnings %v, want the stream's own and %s: %v", rest, c.reportsBlock, want)
			}
		})
	}
}

// A stray leading tag that is its header alone says why once, where the chain is read: its header,
// read on its own, adds nothing. Here an ID3v2.2 tag sets compression and declares more than the
// file holds.
func TestHeaderAloneStrayTagWarnsOnce(t *testing.T) {
	compressed := slices.Concat([]byte{'I', 'D', '3', 2, 0, 0x40}, testfile.Syncsafe(0), textFrame22("TT2", "Tag Title"))
	for _, path := range []string{sampleFLAC, sampleOgg, sampleWV, sampleAPE, chaptersMPC} {
		plain := readFixture(t, path)
		doc := mustParseBytes(t, slices.Concat(declaring(compressed, len(plain)+1000), plain))
		var reasons []string
		for _, w := range doc.Warnings() {
			if w.Code == wl.WarnMalformedTagEntry {
				reasons = append(reasons, w.Message)
			}
		}
		if len(reasons) != 1 || !strings.Contains(reasons[0], "compression") {
			t.Errorf("%s: malformed-tag-entry %q, want one reason naming compression", filepath.Base(path), reasons)
		}
	}
}

// A legacy block's warning names no key: none of the file's tags is at fault, so lint's finding for
// it has none either. The file's own warnings, their findings with their keys and fixable marks,
// and the warnings an edit reports read as they do without the block.
func TestLegacyWarningsNameNoKeys(t *testing.T) {
	plain := testfile.TaggedFLAC("Lavf61.7.100", "ARTIST=caf\xe9")
	alone := mustParseBytes(t, plain)
	doc := mustParseBytes(t, slices.Concat(testfile.ID3v2(3, testfile.ID3Frame(3, "TPE1", []byte("\x03bad \xff artist"))), plain))
	legacy := func(code, msg string) bool {
		return code == wl.WarnInvalidText.String() && strings.Contains(msg, "(legacy)")
	}
	i := slices.IndexFunc(doc.Warnings(), func(w wl.Warning) bool { return legacy(w.Code.String(), w.Message) })
	if i < 0 {
		t.Fatalf("no legacy invalid-text warning among %+v", doc.Warnings())
	}
	if w := doc.Warnings()[i]; len(w.Keys) != 0 || !strings.Contains(w.Message, "ARTIST") || !slices.Equal(w.NativeNames, []string{"TPE1"}) {
		t.Errorf("the stray tag's warning %+v, want no key, ARTIST in its message and TPE1 as its native name", w)
	}
	findings := doc.Lint()
	if j := slices.IndexFunc(findings, func(f wl.Finding) bool { return legacy(f.Code, f.Message) }); j < 0 || findings[j].Key != "" {
		t.Errorf("lint findings %+v, want the stray tag's with no key", findings)
	}
	for _, w := range alone.Warnings() {
		if !slices.ContainsFunc(doc.Warnings(), func(x wl.Warning) bool { return reflect.DeepEqual(x, w) }) {
			t.Errorf("the file's own warning %+v is not read as it is without the block", w)
		}
	}
	for _, f := range alone.Lint() {
		if !slices.Contains(findings, f) {
			t.Errorf("the file's own finding %+v is not read as it is without the block", f)
		}
	}
	edit := func(d *wl.Document) []wl.Warning {
		plan, err := d.Edit().Set(tag.Album, "Edited").Prepare()
		if err != nil {
			t.Fatal(err)
		}
		return plan.Report().Warnings
	}
	if got, want := edit(doc), edit(alone); !reflect.DeepEqual(got, want) {
		t.Errorf("an edit reports %+v, want %+v as without the block", got, want)
	}
}

// A legacy APEv2 tag whose items are not all read says so as its store would, less what an edit of
// the store does with them, as a legacy tag is kept or stripped whole, and its native entry counts
// the item bytes left unread as the store's does. The footer counts fewer items than the tag holds,
// a cover among those left, or the element limit is lower than the count.
func TestLegacyAPEUnreadItemsWarn(t *testing.T) {
	title, artist := apeItem{"Title", []byte("T"), false}, apeItem{"Artist", []byte("A"), false}
	cover := apeItem{"Cover Art (Back)", slices.Concat([]byte("back.png\x00"), testfile.PNG()), true}
	for _, c := range []struct {
		name   string
		tag    []byte
		limits wl.Limits
		code   wl.WarningCode
	}{
		{"a footer counting 2 of 3 items", apeTagCounted(2, title, artist, cover), wl.Limits{}, wl.WarnMalformedTagEntry},
		{"3 items past an element limit of 2", apeTagItems(title, artist, apeItem{"Album", []byte("B"), false}), wl.Limits{MaxElements: 2}, wl.WarnElementCap},
	} {
		t.Run(c.name, func(t *testing.T) {
			owner := mustParseLimited(t, slices.Concat(bareWV(t), c.tag), c.limits)
			own := slices.IndexFunc(owner.Warnings(), func(w wl.Warning) bool { return w.Code == c.code })
			if own < 0 {
				t.Fatalf("setup: the store warns %+v, want %s", owner.Warnings(), c.code)
			}
			for _, path := range []string{notagsMP3, notagsAAC} {
				doc := mustParseLimited(t, slices.Concat(readFixture(t, path), c.tag), c.limits)
				var got []string
				for _, w := range doc.Warnings() {
					if text, ok := strings.CutPrefix(w.Message, "APEv2 tag (legacy): "); ok && w.Code == c.code {
						got = append(got, text)
					}
				}
				store := owner.Warnings()[own].Message
				if len(got) != 1 || !strings.HasPrefix(store, got[0]) || strings.Contains(got[0], "edit") || !strings.Contains(store[len(got[0]):], "an edit of the tag") {
					t.Errorf("%s: legacy %s warnings %q, want the store's %q less what an edit does", filepath.Base(path), c.code, got, store)
				}
				if c.code != wl.WarnMalformedTagEntry {
					continue
				}
				storeNote, legacyNote := apeEntryNote(t, owner), apeEntryNote(t, doc)
				if unread := storeNote[strings.LastIndex(storeNote, ", ")+2:]; !strings.HasSuffix(legacyNote, ", "+unread) || !strings.Contains(unread, "unparsed") {
					t.Errorf("%s: native note %q, want the store's unread count from %q", filepath.Base(path), legacyNote, storeNote)
				}
			}
		})
	}
}

// apeEntryNote is the note of the native entry of the APEv2 tag doc holds.
func apeEntryNote(t *testing.T, doc *wl.Document) string {
	t.Helper()
	for _, e := range doc.Native().Describe() {
		if strings.HasPrefix(e.Kind, "APEv") {
			return e.Note
		}
	}
	t.Fatalf("native view %+v, want an APEv2 tag", doc.Native().Describe())
	return ""
}

// Two legacy APEv2 tags holding the same faults warn apart, each tag named by its place.
func TestTwoLegacyAPETagsNameTheirPlace(t *testing.T) {
	bad := apeTagItems(apeItem{"Artist", []byte("\xffbad artist"), false}, apeItem{"Cover Art (Front)", []byte("cover.png"), true})
	seen := map[string]bool{}
	places := map[string]int{}
	for _, w := range mustParseBytes(t, slices.Concat(mp3Audio(t), bad, bad)).Warnings() {
		head, _, legacy := strings.Cut(w.Message, " (legacy): ")
		if !legacy {
			continue
		}
		if seen[w.Message] {
			t.Errorf("warning %q twice", w.Message)
		}
		seen[w.Message] = true
		places[head]++
	}
	if want := map[string]int{"APEv2 tag 1 of 2": 2, "APEv2 tag 2 of 2": 2}; !reflect.DeepEqual(places, want) {
		t.Errorf("legacy warnings by tag %v, want %v", places, want)
	}
}

// A stray tag shorter than an ID3v2 header reads as bytes the legacy view could not read, and an
// empty one as no tag.
func TestStrayTagShorterThanAHeader(t *testing.T) {
	for _, raw := range [][]byte{[]byte("I"), []byte("ID3"), []byte("ID3\x04\x00\x00\x00\x00\x00")} {
		if v := id3.LegacyV2Families(tag.NewTagSet(), id3.Stray{Raw: raw}, 0); !v.Opaque || !v.Uncarried || v.Read.Unread != int64(len(raw)) || v.Families != nil {
			t.Errorf("%d byte(s): view %+v, want opaque, uncarried and every byte unread", len(raw), v)
		}
	}
	if v := id3.LegacyV2Families(tag.NewTagSet(), id3.Stray{}, 0); !reflect.DeepEqual(v, id3.LegacyV2View{}) {
		t.Errorf("no tag: view %+v, want none", v)
	}
}

// A legacy warning about text that is no UTF-8 names each field as the file does: a frame by its
// ID, a user text field by its description, as an invalid-tag-key warning and the name table name
// one. The owner names those fields by their keys alone.
func TestLegacyTextWarningNamesItsField(t *testing.T) {
	bad := func(id string, body string) []byte { return testfile.ID3Frame(3, id, []byte("\x03"+body)) }
	stray := testfile.ID3v2(3, bad("TPE1", "bad \xff artist"), bad("TXXX", "MOOD\x00bad \xff mood"), bad("TXXX", "My Key\x00bad \xff value"))
	got := map[string][]string{}
	for _, w := range mustParseBytes(t, slices.Concat(stray, readFixture(t, sampleFLAC))).Warnings() {
		if text, ok := strings.CutPrefix(w.Message, "leading ID3v2 tag (legacy): "); ok && w.Code == wl.WarnInvalidText {
			key, _, _ := strings.Cut(text, " is not valid text")
			got[key] = w.NativeNames
		}
	}
	if want := map[string][]string{"ARTIST": {"TPE1"}, "MOOD": {"MOOD"}, "MY KEY": {"My Key"}}; !reflect.DeepEqual(got, want) {
		t.Errorf("legacy invalid-text names %v, want %v", got, want)
	}
}

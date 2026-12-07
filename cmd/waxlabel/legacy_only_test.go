package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	wl "github.com/colespringer/waxlabel"
	"github.com/colespringer/waxlabel/internal/testfile"
)

// id3v1Block builds a valid 128-byte ID3v1 tag. Parameterized fields share one offset table.
func id3v1Block(title, album, comment string, genre byte) []byte {
	return testfile.ID3v1(title, "", album, "2020", comment, genre)
}

// stackedID3v1MP3 appends n contiguous ID3v1 tags to notags.mp3.
func stackedID3v1MP3(t *testing.T, n int) []byte {
	t.Helper()
	audio, err := os.ReadFile(td("notags.mp3"))
	if err != nil {
		t.Fatal(err)
	}
	out := audio
	for range n {
		out = append(out, id3v1Block("Tag", "", "", 255)...)
	}
	return out
}

// trailingID3v1Count counts contiguous 128-byte "TAG" blocks at the end of b.
func trailingID3v1Count(b []byte) int {
	n := 0
	for len(b) >= 128 && bytes.Equal(b[len(b)-128:len(b)-128+3], []byte("TAG")) {
		n++
		b = b[:len(b)-128]
	}
	return n
}

// TestLegacyStripRemovesStackedID3v1: --legacy strip clears full stacked run; normal edit preserves it.
func TestLegacyStripRemovesStackedID3v1(t *testing.T) {
	t.Parallel()
	stacked := stackedID3v1MP3(t, 2)
	if got := trailingID3v1Count(stacked); got != 2 {
		t.Fatalf("fixture setup: trailing ID3v1 blocks = %d, want 2", got)
	}

	// Dump reports stacked run length, not singular.
	raw := filepath.Join(t.TempDir(), "raw.mp3")
	if err := os.WriteFile(raw, stacked, 0o644); err != nil {
		t.Fatal(err)
	}
	if out, _, _ := runCLI(t, "dump", raw); !strings.Contains(out, "2 stacked legacy ID3v1") {
		t.Errorf("dump should report the stacked ID3v1 run length, not a singular message; got:\n%s", out)
	}

	// One --legacy strip removes both blocks.
	strip := filepath.Join(t.TempDir(), "strip.mp3")
	if err := os.WriteFile(strip, stacked, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, errb, code := runCLI(t, "set", strip, "--legacy", "strip", "--set", "TITLE=X"); code != 0 {
		t.Fatalf("legacy strip exit = %d\n%s", code, errb)
	}
	stripped, err := os.ReadFile(strip)
	if err != nil {
		t.Fatal(err)
	}
	if got := trailingID3v1Count(stripped); got != 0 {
		t.Errorf("after one --legacy strip, trailing ID3v1 blocks = %d, want 0", got)
	}

	// Normal edit preserves full run (no inner-block truncation).
	norm := filepath.Join(t.TempDir(), "norm.mp3")
	if err := os.WriteFile(norm, stacked, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, errb, code := runCLI(t, "set", norm, "--set", "TITLE=Y"); code != 0 {
		t.Fatalf("normal edit exit = %d\n%s", code, errb)
	}
	edited, err := os.ReadFile(norm)
	if err != nil {
		t.Fatal(err)
	}
	if got := trailingID3v1Count(edited); got != 2 {
		t.Errorf("after a normal edit, preserved trailing ID3v1 blocks = %d, want 2 (no inner-block truncation)", got)
	}
}

// legacyOnlyFLAC: title only in trailing ID3v1; canonical tags empty.
func legacyOnlyFLAC() []byte {
	return slices.Concat(testfile.TaggedFLAC("test"), testfile.ID3v1("Trailing Only Title", "", "", "", "", 255))
}

// leadingTitlePictureFLAC: leading ID3v2 has legacy-only title plus cover.
func leadingTitlePictureFLAC() []byte {
	id3 := testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "Lead Title"),
		testfile.FrontCover("image/png", []byte("\x89PNG dummy cover"))) // cover bytes the decoder does not validate
	return slices.Concat(id3, testfile.TaggedFLAC("test"))
}

// TestDumpNoteNamesLeadingBytes: bytes kept with a leading ID3v2 are opaque legacy content, and the
// dump note names them as the lint finding does.
func TestDumpNoteNamesLeadingBytes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gap.flac")
	gap := slices.Concat(testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "Lead Title")), []byte{1, 2, 3}, testfile.TaggedFLAC("test"))
	if err := os.WriteFile(path, gap, 0o644); err != nil {
		t.Fatal(err)
	}
	out, _, code := runCLI(t, "dump", path)
	if code != 0 {
		t.Fatalf("dump exit = %d", code)
	}
	for line := range strings.Lines(out) {
		if strings.Contains(line, "a legacy container holds content not shown") {
			if !strings.Contains(line, "leading bytes") {
				t.Errorf("the opaque-content note does not name the leading bytes: %q", line)
			}
			return
		}
	}
	t.Errorf("dump missing the opaque-content note:\n%s", out)
}

// TestDumpNoteNamesChainedTags: a stray tag chained behind another, whose frames no legacy view reads,
// is opaque legacy content, and the dump note and the lint finding name it.
func TestDumpNoteNamesChainedTags(t *testing.T) {
	path := filepath.Join(t.TempDir(), "chained.flac")
	lead := testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "Lead Title"))
	if err := os.WriteFile(path, slices.Concat(lead, lead, testfile.TaggedFLAC("test")), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, cmd := range []string{"dump", "lint"} {
		out, _, _ := runCLI(t, cmd, path)
		if !strings.Contains(out, "a legacy container holds content not shown") || !strings.Contains(out, "chained tag") {
			t.Errorf("%s output does not name the chained tag as content not shown:\n%s", cmd, out)
		}
	}
}

// TestDumpNativeNotesOnlyContentNoReaderReturns: dump --native lists a stray tag's cover and chapters
// as legacy content, so its note names only what no reader returns, a rating here, and is left out
// where nothing is; dump without --native notes both.
func TestDumpNativeNotesOnlyContentNoReaderReturns(t *testing.T) {
	cover := testfile.ID3v2(3, testfile.FrontCover("image/png", testfile.PNG()))
	rated := testfile.ID3v2(3, testfile.FrontCover("image/png", testfile.PNG()), testfile.ID3Frame(3, "POPM", []byte("me@example.com\x00\xC8")))
	for _, c := range []struct {
		name              string
		lead              []byte
		native, notNative string
	}{
		{"a cover", cover, "", "content not shown"},
		{"a cover and a rating", rated, "content no reader returns", "content not shown"},
	} {
		path := filepath.Join(t.TempDir(), "lead.flac")
		if err := os.WriteFile(path, slices.Concat(c.lead, testfile.TaggedFLAC("test")), 0o644); err != nil {
			t.Fatal(err)
		}
		for _, args := range [][]string{{"dump", "--native", path}, {"dump", path}} {
			out, _, code := runCLI(t, args...)
			want := c.notNative
			if len(args) == 3 {
				want = c.native
			}
			var note string
			for line := range strings.Lines(out) {
				if strings.Contains(line, "note:    a legacy container holds content") {
					note = line
				}
			}
			if code != 0 || want == "" && note != "" || want != "" && (!strings.Contains(note, want) || !strings.Contains(note, "unread frame or item")) {
				t.Errorf("%s, %v: exit %d, note %q; want one naming %q and an unread frame among its kinds", c.name, args[:len(args)-1], code, note, want)
			}
		}
	}
}

// TestDumpAndLintSurfaceLegacyOnly: dump legacy note and lint legacy-only-tags for legacy-only tag.
// The note points dump to --native, and dump --native to the families it lists.
func TestDumpAndLintSurfaceLegacyOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.flac")
	if err := os.WriteFile(path, legacyOnlyFLAC(), 0o644); err != nil {
		t.Fatal(err)
	}

	for _, c := range []struct {
		args []string
		see  string
	}{
		{[]string{"dump", path}, "see --native"},
		{[]string{"dump", "--native", path}, "see the families"},
	} {
		out, _, code := runCLI(t, c.args...)
		if code != 0 {
			t.Fatalf("%v exit = %d", c.args[:len(c.args)-1], code)
		}
		if !strings.Contains(out, "only in a legacy container; "+c.see+"\n") {
			t.Errorf("%v missing the legacy note, %q:\n%s", c.args[:len(c.args)-1], c.see, out)
		}
	}

	lintOut, _, _ := runCLI(t, "lint", path)
	if !strings.Contains(lintOut, "legacy-only-tags") {
		t.Errorf("lint missing legacy-only-tags finding:\n%s", lintOut)
	}
}

// TestDumpShowsBothLegacyNotes: legacy-only tag and opaque legacy content both surface.
func TestDumpShowsBothLegacyNotes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "both.flac")
	if err := os.WriteFile(path, leadingTitlePictureFLAC(), 0o644); err != nil {
		t.Fatal(err)
	}

	out, _, code := runCLI(t, "dump", path)
	if code != 0 {
		t.Fatalf("dump exit = %d", code)
	}
	if !strings.Contains(out, "only in a legacy container") {
		t.Errorf("dump missing the legacy-only-tags note:\n%s", out)
	}
	if !strings.Contains(out, "a legacy container holds content not shown") {
		t.Errorf("dump missing the opaque-content note (shadowed?):\n%s", out)
	}

	lintOut, _, _ := runCLI(t, "lint", path)
	for _, code := range []string{"legacy-only-tags", "legacy-opaque-content"} {
		if !strings.Contains(lintOut, code) {
			t.Errorf("lint missing %s finding:\n%s", code, lintOut)
		}
	}
}

// TestStackedID3v1AfterTheStream: value-bearing stacked ID3v1 after a WavPack, Monkey's Audio,
// Musepack, MP3, ADTS or FLAC stream. lint reports the values held only there and leaves the ID3v1
// finding unfixable, lint --fix keeps both tags, --legacy strip --strict refuses naming the keys, and
// one --legacy strip removes the whole run.
func TestStackedID3v1AfterTheStream(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"notags.wv", "notags.ape", "chapters.mpc", "notags.mp3", "notags.aac", "notags.flac"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			audio, err := os.ReadFile(td(name))
			if err != nil {
				t.Fatal(err)
			}
			stacked := slices.Concat(audio, id3v1Block("First", "Album One", "", 255), id3v1Block("Second", "", "a comment", 255))
			write := func() string {
				path := filepath.Join(t.TempDir(), name)
				if err := os.WriteFile(path, stacked, 0o644); err != nil {
					t.Fatal(err)
				}
				return path
			}

			path := write()
			out, _, _ := runCLI(t, "--json", "lint", path)
			codes := map[string]jsonFinding{}
			for _, jl := range decodeJSONList[jsonLint](t, out) {
				for _, f := range jl.Findings {
					codes[f.Code] = f
				}
			}
			if _, ok := codes["legacy-only-tags"]; !ok {
				t.Errorf("lint missing legacy-only-tags: %v", codes)
			}
			if f, ok := codes["trailing-id3v1"]; !ok || f.Fixable {
				t.Errorf("trailing-id3v1 finding = %+v (present %v), want it present and not fixable", f, ok)
			}

			runCLI(t, "lint", "--fix", path)
			fixed, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if got := trailingID3v1Count(fixed); got != 2 {
				t.Errorf("after lint --fix, trailing ID3v1 tags = %d, want both kept", got)
			}

			strict := write()
			_, errb, code := runCLI(t, "set", strict, "--legacy", "strip", "--strict", "--set", "ARTIST=X")
			if code != 2 {
				t.Errorf("--legacy strip --strict exit = %d, want 2:\n%s", code, errb)
			}
			for _, key := range []string{"TITLE", "ALBUM", "COMMENT"} {
				if !strings.Contains(errb, key) {
					t.Errorf("the refusal does not name %s:\n%s", key, errb)
				}
			}
			if kept, err := os.ReadFile(strict); err != nil || !bytes.Equal(kept, stacked) {
				t.Errorf("--strict refused but the file changed (read error %v)", err)
			}

			strip := write()
			if _, errb, code := runCLI(t, "set", strip, "--legacy", "strip", "--set", "ARTIST=X"); code != 0 {
				t.Fatalf("--legacy strip exit = %d\n%s", code, errb)
			}
			stripped, err := os.ReadFile(strip)
			if err != nil {
				t.Fatal(err)
			}
			if got := trailingID3v1Count(stripped); got != 0 || bytes.Contains(stripped, []byte("Album One")) {
				t.Errorf("after one --legacy strip, trailing ID3v1 tags = %d, want the whole run gone", got)
			}
		})
	}
}

// legacyContentTag is an ID3v2.3 tag holding a cover, a chapter, synced lyrics, a described comment
// and a lyric in another language.
func legacyContentTag() []byte {
	described := func(id, lang, desc, text string) []byte {
		return testfile.ID3Frame(3, id, slices.Concat([]byte{3}, []byte(lang), []byte(desc), []byte{0}, []byte(text)))
	}
	chap := testfile.ID3Frame(3, "CHAP", slices.Concat([]byte("ch0\x00"), testfile.BE32(0), testfile.BE32(1000),
		[]byte{0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF}, testfile.TextFrame(3, "TIT2", "Intro")))
	sylt := testfile.ID3Frame(3, "SYLT", slices.Concat([]byte{0}, []byte("eng"), []byte{2, 1, 0}, []byte("line\x00"), testfile.BE32(1000)))
	return testfile.ID3v2(3, testfile.FrontCover("image/png", testfile.PNG()), chap, sylt,
		described("COMM", "eng", "desc", "the comment"), described("USLT", "deu", "", "the words"))
}

// TestDumpNativeListsLegacyContent: dump --native shows what a stray leading tag holds, in JSON as
// legacyContent in the shapes an MP3 owning the same tag dumps as its own, and in text under the
// renderers of the file's own content. Without --native, or with no legacy content, neither shows.
func TestDumpNativeListsLegacyContent(t *testing.T) {
	dir := t.TempDir()
	write := func(name, fixture string) string {
		audio, err := os.ReadFile(td(fixture))
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, slices.Concat(legacyContentTag(), audio), 0o644); err != nil {
			t.Fatal(err)
		}
		return path
	}
	stray, own := write("stray.flac", "notags.flac"), write("own.mp3", "notags.mp3")

	o := decodeJSONOne[jsonDocument](t, mustRun(t, 0, "--json", "dump", own))
	want := []jsonLegacyContent{{Family: "id3v2", Pictures: o.Pictures, Chapters: o.Chapters, SyncedLyrics: o.SyncedLyrics,
		Comments: o.Comments, Lyrics: o.Lyrics}}
	if len(o.Pictures) != 1 || len(o.Chapters) != 1 || len(o.SyncedLyrics) != 1 || len(o.Comments) != 1 || len(o.Lyrics) != 1 {
		t.Fatalf("setup: the MP3 dumps %+v", want)
	}
	if got := decodeJSONOne[jsonDocument](t, mustRun(t, 0, "--json", "dump", "--native", stray)).LegacyContent; !reflect.DeepEqual(got, want) {
		t.Errorf("legacyContent = %+v, want %+v", got, want)
	}
	for _, args := range [][]string{{"--json", "dump", stray}, {"--json", "dump", "--native", td("notags.flac")}} {
		docs := decodeJSONList[map[string]any](t, mustRun(t, 0, args...))
		if len(docs) != 1 {
			t.Fatalf("%v: %d documents, want 1", args, len(docs))
		}
		if v, ok := docs[0]["legacyContent"]; ok {
			t.Errorf("%v: legacyContent = %v, want the key left out", args, v)
		}
	}

	doc, err := wl.ParseFile(context.Background(), own)
	if err != nil {
		t.Fatal(err)
	}
	block := "  legacy content (1 container):\n" +
		"    id3v2:\n" +
		"      pictures (1):\n" +
		"        1. " + pictureRow(doc.Pictures()[0]) + "\n" +
		"      chapters (1):\n" +
		"        0:00:00.000  Intro\n" +
		"      synced lyrics (1 set, 1 line):\n" +
		"        [lang: eng]\n" +
		"          0:00:01.000  line\n" +
		"      comments (1):\n" +
		"        the comment  (eng, \"desc\")\n" +
		"      lyrics (1):\n" +
		"        the words  (deu)\n"
	if out := mustRun(t, 0, "dump", "--native", stray); !strings.Contains(out, block) {
		t.Errorf("dump --native lacks the legacy content block\n%s\nin:\n%s", block, out)
	}
	if out := mustRun(t, 0, "dump", stray); strings.Contains(out, "legacy content") {
		t.Errorf("dump without --native lists legacy content:\n%s", out)
	}
}

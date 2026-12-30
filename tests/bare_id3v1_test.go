package waxlabel_test

import (
	"bytes"
	"fmt"
	"slices"
	"strings"
	"testing"

	wl "github.com/colespringer/waxlabel"
	"github.com/colespringer/waxlabel/internal/id3"
	"github.com/colespringer/waxlabel/internal/testfile"
	"github.com/colespringer/waxlabel/tag"
)

// id3v2Tagged is stream between the tags Debian's id3v2 0.1.12 gives a file titled title: an ID3v2.3
// tag in UTF-16, and an ID3v1 one of the low byte of each of its units, whatever they spell.
func id3v2Tagged(t *testing.T, title string, stream []byte) []byte {
	t.Helper()
	units := utf16LENoBOM(title)
	low := make([]byte, 0, len(units)/2)
	for i := 0; i < len(units); i += 2 {
		low = append(low, units[i])
	}
	v1 := testfile.ID3v1(string(low[:min(len(low), 30)]), "", "", "", "", 255)
	if id3.LooksLikeID3v1(v1) {
		t.Fatalf("setup: the ID3v1 tag of %q passes for one on its own", title)
	}
	return slices.Concat(testfile.ID3v2(3, testfile.ID3Frame(3, "TIT2", append([]byte{1, 0xFF, 0xFE}, units...))), stream, v1)
}

// An ID3v1 tag that holds text no such tag does is one all the same where it ends the audio or
// stands between joined streams, as chapters tagged by Debian's id3v2 with a title in Cyrillic or
// one with a curly quote do: read as the title it cuts short, which is no conflict, removed by a
// strip, and hiding no chapter behind it.
func TestBareID3v1TagEndsAStream(t *testing.T) {
	frames := mp3Frames(180)
	for _, f := range []struct {
		name, kind string
		stream     []byte
	}{
		{"mp3, headed", "MPEG", mp3InfoStream(300, 128, 576, 1080)},
		{"mp3, headerless", "MPEG", frames},
		{"adts", "ADTS", adtsStream(2, 100, 200)},
	} {
		alone := mustParseBytes(t, f.stream).Properties().First().TotalSamples
		for _, titles := range [][]string{
			{"\u0413\u043b\u0430\u0432\u0430 1"},
			{"\u0413\u043b\u0430\u0432\u0430 1", "\u0413\u043b\u0430\u0432\u0430 2", "\u0413\u043b\u0430\u0432\u0430 3"},
			{"It" + string(rune(0x2019)) + "s here", strings.Repeat("\u0413", 40)},
		} {
			what := fmt.Sprintf("%s, %d chapters", f.name, len(titles))
			var data []byte
			for _, title := range titles {
				data = append(data, id3v2Tagged(t, title, f.stream)...)
			}
			doc := mustParseBytes(t, data)
			if got, want := doc.Properties().First().TotalSamples, uint64(len(titles))*alone; got != want {
				t.Errorf("%s: %d samples, want %d", what, got, want)
			}
			if !hasWarning(doc, wl.WarnTrailingID3v1) || !hasFamily(doc, wl.FamilyID3v1, tag.Title) {
				t.Errorf("%s: the last ID3v1 tag is not read: %v", what, doc.Warnings())
			}
			between := ""
			for _, w := range doc.Warnings() {
				if w.Code == wl.WarnTrailingBytes {
					between += w.Message + ";"
				}
			}
			want := ""
			if n := 2 * (len(titles) - 1); n > 0 {
				want = fmt.Sprintf("%d ID3 tag(s) between joined %s streams stay in the audio essence; preserved verbatim, not read;", n, f.kind)
			}
			if between != want {
				t.Errorf("%s: trailing-bytes %q, want %q", what, between, want)
			}
			// Only the first chapter's title is the file's, so only a lone chapter's ID3v1 tag echoes it.
			if conflicts := findingCodes(doc.Lint())["conflicting-families"]; conflicts != (len(titles) > 1) {
				t.Errorf("%s: lints conflicting-families %v", what, conflicts)
			}

			plan, err := doc.Edit().Prepare(wl.WithLegacyPolicy(wl.LegacyStrip), wl.WithVerifyEssence())
			if err != nil {
				t.Fatalf("%s: %v", what, err)
			}
			stripped := applyToBytes(t, data, plan)
			re := mustParseBytes(t, stripped)
			if hasWarning(re, wl.WarnTrailingID3v1) || !essenceOf(t, stripped).Equal(essenceOf(t, data)) || bytes.HasPrefix(stripped[len(stripped)-128:], []byte("TAG")) {
				t.Errorf("%s: a strip left the tag or changed the digest: %v", what, re.Warnings())
			}
			if len(titles) == 1 {
				if fixed := applyLintFix(t, data); hasWarning(mustParseBytes(t, fixed), wl.WarnTrailingID3v1) {
					t.Errorf("%s: the safe fix kept a tag that holds nothing of its own", what)
				}
			}
		}
	}
}

// Parsed WithUnmeasuredAudio such a tag is read where the last frames show the audio's end, as an
// MP3's do, and is not where only a walk of them all would, as the option says of ADTS.
func TestBareID3v1TagUnmeasured(t *testing.T) {
	for _, c := range []struct {
		name   string
		stream []byte
		read   bool
	}{
		{"mp3", mp3InfoStream(300, 128, 576, 1080), true},
		{"adts", adtsStream(2, 100, 200), false},
	} {
		data := id3v2Tagged(t, string(rune(0x413))+" 1", c.stream)
		doc, err := wl.Parse(t.Context(), wl.BytesSource(data), wl.WithUnmeasuredAudio())
		if err != nil {
			t.Fatal(err)
		}
		if got := hasFamily(doc, wl.FamilyID3v1, tag.Title); got != c.read || doc.Fields().Title == "" {
			t.Errorf("%s: ID3v1 family read %v, title %q; want %v and the ID3v2 title", c.name, got, doc.Fields().Title, c.read)
		}
	}
}

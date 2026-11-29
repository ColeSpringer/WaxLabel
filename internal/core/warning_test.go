package core

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/colespringer/waxlabel/tag"
)

// TestWarningCodeStrings pins the machine codes (JSON and lint surface them) and checks the codes
// with a String case are one unbroken run, each with its own string.
func TestWarningCodeStrings(t *testing.T) {
	for code, want := range map[WarningCode]string{
		WarnTrailingLyrics3:   "trailing-lyrics3",
		WarnLeadingBytes:      "leading-bytes",
		WarnPageGap:           "page-gap",
		WarnMultiplexedStream: "multiplexed-stream",
	} {
		if got := code.String(); got != want {
			t.Errorf("WarningCode(%d).String() = %q, want %q", code, got, want)
		}
	}
	seen := map[string]WarningCode{}
	last := WarnUnknown
	for c := WarnUnknown + 1; c != WarnUnknown; c++ { // every value of the uint8, wrapping to 0
		s := c.String()
		if s == "unknown" {
			continue
		}
		if c != last+1 {
			t.Errorf("WarningCode(%d) has no String case but WarningCode(%d) does", last+1, c)
		}
		if prev, dup := seen[s]; dup {
			t.Errorf("WarningCode(%d) and WarningCode(%d) both render %q", prev, c, s)
		}
		seen[s], last = c, c
	}
}

// A tally lists kinds in the order they first appear and sums what each kind is counted again.
func TestTally(t *testing.T) {
	var tl Tally
	if tl.Counts() != nil {
		t.Errorf("an empty tally lists %v, want nil", tl.Counts())
	}
	tl.Add("b", 1)
	tl.Add("a", 2)
	tl.Add("b", 3)
	if got, want := tl.Counts(), []ContentCount{{Kind: "b", N: 4}, {Kind: "a", N: 2}}; !slices.Equal(got, want) {
		t.Errorf("counts %v, want %v", got, want)
	}
}

// A dropped-duplicate warning sums each kind of lost content across the duplicates, does not name a
// value the parsed set or the written one still holds, and lists at most a dozen losses, counting
// the rest, while Keys keeps every key.
func TestAppendDuplicateBlockDropped(t *testing.T) {
	before, written := tag.NewTagSet(), tag.NewTagSet()
	before.Set(tag.Title, "Old")
	written.Set(tag.Title, "New")
	dupTags := tag.NewTagSet()
	dupTags.Set(tag.Title, "Old")
	dupTags.Set(tag.Album, "Only Here")
	popm := ContentCount{Kind: `"POPM" frame(s)`, N: 1}
	ws := AppendDuplicateBlockDropped(nil, "ID3v2 tag", before, written, []DuplicateContent{
		{Tags: dupTags, Other: []ContentCount{popm}}, {Other: []ContentCount{popm}},
	})
	if len(ws) != 1 || !slices.Equal(ws[0].Keys, []tag.Key{tag.Album}) || !strings.Contains(ws[0].Message, `(ALBUM, 2 "POPM" frame(s))`) {
		t.Errorf("warnings %v, want ALBUM and two POPM frames named, the title's old value not", ws)
	}
	var many []ContentCount
	for i := range 20 {
		many = append(many, ContentCount{Kind: fmt.Sprintf("kind %d", i), N: 1})
	}
	ws = AppendDuplicateBlockDropped(nil, "ID3v2 tag", before, written, []DuplicateContent{{Other: many}})
	if len(ws) != 1 || strings.Contains(ws[0].Message, "kind 12") || !strings.Contains(ws[0].Message, "kind 11, 8 more)") {
		t.Errorf("warnings %v, want twelve kinds listed and the other eight counted", ws)
	}
}

// A warning's line holds a key it names to the length a key is shown at; Message keeps it whole.
func TestWarningTextElidesItsKeys(t *testing.T) {
	long := tag.Key(strings.Repeat("K", 5000))
	w := Warning{Code: WarnMP4MultiValue, Message: string(long) + " has 2 values; " + string(long) + " again, beside TITLE", Keys: []tag.Key{long, tag.Title}}
	want := tag.ElideKey(long) + " has 2 values; " + tag.ElideKey(long) + " again, beside TITLE"
	if got := w.Text(); got != want {
		t.Errorf("Text = %.150q (%d bytes), want %.150q", got, len(got), want)
	}
	if got := w.String(); got != "[mp4-multi-value] "+want {
		t.Errorf("String = %.150q (%d bytes)", got, len(got))
	}
	if !strings.Contains(w.Message, string(long)) {
		t.Error("Message lost the key")
	}
	// A key within the bound, and a warning that names none, read as written.
	short := Warning{Code: WarnValueDropped, Message: "TITLE value dropped", Keys: []tag.Key{tag.Title}}
	if short.Text() != short.Message || (Warning{Message: "plain"}).Text() != "plain" {
		t.Errorf("Text changed a message with no long key: %q", short.Text())
	}
}

// A clone's keys and native names are its own.
func TestCloneWarningsDetachesSlices(t *testing.T) {
	ws := []Warning{{Code: WarnInvalidTagKey, Keys: []tag.Key{tag.Title}, NativeNames: []string{"title"}}}
	c := CloneWarnings(ws)
	c[0].Keys[0], c[0].NativeNames[0] = tag.Album, "album"
	if ws[0].Keys[0] != tag.Title || ws[0].NativeNames[0] != "title" {
		t.Errorf("the clone shares the original's slices: %+v", ws[0])
	}
}

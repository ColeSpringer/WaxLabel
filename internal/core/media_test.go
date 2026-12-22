package core

import (
	"reflect"
	"testing"
)

// TestCloneDetachesTextItems: a clone's comment and lyrics items are its own.
func TestCloneDetachesTextItems(t *testing.T) {
	m := &Media{
		Comments: []TextItem{{Text: "c", Description: "d", Language: "eng"}},
		Lyrics:   []TextItem{{Text: "l", Language: "deu"}},
	}
	c := m.Clone()
	if len(c.Comments) != 1 || c.Comments[0] != m.Comments[0] || len(c.Lyrics) != 1 || c.Lyrics[0] != m.Lyrics[0] {
		t.Fatalf("clone items = %+v / %+v, want %+v / %+v", c.Comments, c.Lyrics, m.Comments, m.Lyrics)
	}
	c.Comments[0].Text = "changed"
	c.Lyrics[0].Text = "changed"
	if m.Comments[0].Text != "c" || m.Lyrics[0].Text != "l" {
		t.Errorf("mutating the clone changed the original: %+v / %+v", m.Comments, m.Lyrics)
	}
}

// A clone of media for reading only is for reading only.
func TestCloneKeepsUnmeasured(t *testing.T) {
	if !(&Media{Unmeasured: true}).Clone().Unmeasured {
		t.Error("the clone lost Unmeasured")
	}
}

// TestCloneDetachesLegacyContent: a clone's legacy content is its own, picture data shared.
func TestCloneDetachesLegacyContent(t *testing.T) {
	m := &Media{Legacy: []LegacyContent{{
		Family:       FamilyID3v2,
		Pictures:     []Picture{{Type: PicFrontCover, MIME: "image/png", Data: []byte{1}}},
		Chapters:     []Chapter{{Title: "c"}},
		SyncedLyrics: []SyncedLyrics{{Lines: []SyncedLine{{Text: "s"}}}},
		Comments:     []TextItem{{Text: "c", Description: "d"}},
		Lyrics:       []TextItem{{Text: "l", Language: "deu"}},
	}}, LegacyOpaqueContent: true, LegacyUncarried: true}
	c := m.Clone()
	if !reflect.DeepEqual(c.Legacy, m.Legacy) || !c.LegacyOpaqueContent || !c.LegacyUncarried {
		t.Fatalf("clone legacy content = %+v, opaque %v, uncarried %v; want %+v, both set", c.Legacy, c.LegacyOpaqueContent, c.LegacyUncarried, m.Legacy)
	}
	l := c.Legacy[0]
	l.Pictures[0].MIME = "changed"
	l.Chapters[0].Title = "changed"
	l.SyncedLyrics[0].Lines[0].Text = "changed"
	l.Comments[0].Text = "changed"
	l.Lyrics[0].Text = "changed"
	c.Legacy[0].Family = FamilyAPEv2
	o := m.Legacy[0]
	if o.Family != FamilyID3v2 || o.Pictures[0].MIME != "image/png" || o.Chapters[0].Title != "c" ||
		o.SyncedLyrics[0].Lines[0].Text != "s" || o.Comments[0].Text != "c" || o.Lyrics[0].Text != "l" {
		t.Errorf("mutating the clone changed the original: %+v", o)
	}
	if (&Media{}).Clone().Legacy != nil {
		t.Error("a clone of media with no legacy content holds some")
	}
}

// TestAppendLegacySkipsEmptyContent: only a container holding something gets an entry.
func TestAppendLegacySkipsEmptyContent(t *testing.T) {
	if got := AppendLegacy(nil, LegacyContent{Family: FamilyID3v2}); got != nil {
		t.Errorf("an empty container appended %+v", got)
	}
	for _, c := range []LegacyContent{
		{Pictures: []Picture{{}}}, {Chapters: []Chapter{{}}}, {SyncedLyrics: []SyncedLyrics{{}}},
		{Comments: []TextItem{{}}}, {Lyrics: []TextItem{{}}},
	} {
		if got := AppendLegacy(nil, c); len(got) != 1 {
			t.Errorf("a container holding %+v appended %d entries, want 1", c, len(got))
		}
	}
}

// TestFamilyNumbering: nothing projects Lyrics3, so its slot is retired but kept, and the families
// after it keep the numbers the root package re-exports.
func TestFamilyNumbering(t *testing.T) {
	if got := Family(5).String(); got != "unknown" {
		t.Errorf("Family(5) = %q, want unknown", got)
	}
	if FamilyAPEv2 != 4 || FamilyMP4 != 6 || FamilyASF != 10 {
		t.Errorf("APEv2, MP4, ASF = %d, %d, %d; want 4, 6, 10", FamilyAPEv2, FamilyMP4, FamilyASF)
	}
}

package waxlabel_test

import (
	"bytes"
	"os"
	"slices"
	"testing"

	wl "github.com/colespringer/waxlabel"
	"github.com/colespringer/waxlabel/internal/testfile"
	"github.com/colespringer/waxlabel/tag"
)

// A remixer sits under the item name MixArtist, as Picard and Mp3tag write it, in every format whose
// tags are APEv2. An edit keeps the name the file holds it by, and a new one takes that name.
func TestAPEMixArtistIsTheRemixer(t *testing.T) {
	for _, fixture := range []string{notagsWV, sv8Stereo, notagsAPE} {
		audio, err := os.ReadFile(fixture)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range []struct {
			name, item string // the item the file holds, none for ""
			edit       func(*wl.Editor) *wl.Editor
			want       []string
			held       string // the item written, none for ""
		}{
			{"read", "MixArtist", nil, []string{"Old"}, "MixArtist\x00Old"},
			{"an edit of another key", "MixArtist", func(e *wl.Editor) *wl.Editor { return e.Set(tag.Album, "A") }, []string{"Old"}, "MixArtist\x00Old"},
			{"an edit", "MixArtist", func(e *wl.Editor) *wl.Editor { return e.Set(tag.Remixer, "New") }, []string{"New"}, "MixArtist\x00New"},
			{"a clear", "MixArtist", func(e *wl.Editor) *wl.Editor { return e.Clear(tag.Remixer) }, nil, ""},
			{"an edit by the item's name", "MixArtist", func(e *wl.Editor) *wl.Editor { return e.Set("MIXARTIST", "New") }, []string{"New"}, "MixArtist\x00New"},
			{"a clear by it", "MixArtist", func(e *wl.Editor) *wl.Editor { return e.Clear("MIXARTIST") }, nil, ""},
			{"an edit under another name", "REMIXER", func(e *wl.Editor) *wl.Editor { return e.Set(tag.Remixer, "New") }, []string{"New"}, "REMIXER\x00New"},
			{"a new one", "", func(e *wl.Editor) *wl.Editor { return e.Set(tag.Remixer, "New") }, []string{"New"}, "MixArtist\x00New"},
		} {
			data := audio
			if c.item != "" {
				data = slices.Concat(audio, apeTagText(map[string]string{c.item: "Old"}))
			}
			doc := mustParseBytes(t, data)
			if c.edit != nil {
				plan, err := c.edit(doc.Edit()).Prepare()
				if err != nil {
					t.Fatalf("%s, %s: %v", fixture, c.name, err)
				}
				data = applyToBytes(t, data, plan)
				doc = mustParseBytes(t, data)
			}
			if got, _ := doc.Get(tag.Remixer); !slices.Equal(got, c.want) {
				t.Errorf("%s, %s: REMIXER = %q, want %q", fixture, c.name, got, c.want)
			}
			if got, ok := doc.Get("MIXARTIST"); ok {
				t.Errorf("%s, %s: custom key MIXARTIST = %q", fixture, c.name, got)
			}
			items := bytes.Count(data, []byte("MixArtist\x00")) + bytes.Count(data, []byte("REMIXER\x00"))
			if want := min(len(c.held), 1); items != want || !bytes.Contains(data, []byte(c.held)) {
				t.Errorf("%s, %s: %d remixer items, want %d holding %q", fixture, c.name, items, want, c.held)
			}
		}
	}
}

// MIXARTIST is the remixer in the other formats too: Mp3tag names the field so in a FLAC or an MP4,
// and ffmpeg hands an APE item's name on to whatever it writes. An edit by either name replaces it,
// and a copy onto a file that holds a MixArtist replaces that.
func TestMixArtistIsTheRemixerInOtherFormats(t *testing.T) {
	audio, err := os.ReadFile(notagsWV)
	if err != nil {
		t.Fatal(err)
	}
	edited := func(what string, src []byte, prepare func(*wl.Document) (*wl.Plan, error)) *wl.Document {
		t.Helper()
		var doc *wl.Document
		for range 2 {
			doc = mustParseBytes(t, src)
			plan, err := prepare(doc)
			if err != nil {
				t.Fatalf("%s: %v", what, err)
			}
			if bytes.Equal(src, applyToBytes(t, src, plan)) != plan.IsNoOp() {
				t.Errorf("%s: the plan's no-op %v is not what it writes", what, plan.IsNoOp())
			}
			src = applyToBytes(t, src, plan)
		}
		if plan, err := prepare(mustParseBytes(t, src)); err != nil || !plan.IsNoOp() {
			t.Errorf("%s: made again it is not a no-op (err %v)", what, err)
		}
		return mustParseBytes(t, src)
	}
	for name, src := range map[string][]byte{
		"flac":     flacWithComments("MIXARTIST=Old"),
		"mp3":      slices.Concat(testfile.ID3v2(3, txxxFrame(3, "MixArtist", "Old")), mp3Audio(t)),
		"mp4":      testfile.MP4Tagged(mp4Freeform("com.apple.iTunes", "MIXARTIST", "Old")),
		"matroska": testfile.Matroska("matroska", "", testfile.El(testfile.IDTags, testfile.El(testfile.IDTag, concat(testfile.El(testfile.IDTargets, nil), testfile.SimpleTag("MIXARTIST", "Old"))))),
	} {
		doc := mustParseBytes(t, src)
		for what, c := range map[string]struct {
			doc  *wl.Document
			want string
		}{
			"read":                {doc, "Old"},
			"an edit":             {edited(name+", an edit", src, func(d *wl.Document) (*wl.Plan, error) { return d.Edit().Set(tag.Remixer, "New").Prepare() }), "New"},
			"an edit by the name": {edited(name+", an edit by the name", src, func(d *wl.Document) (*wl.Plan, error) { return d.Edit().Set("MIXARTIST", "New").Prepare() }), "New"},
			"a copy onto a WavPack": {edited(name+", a copy", slices.Concat(audio, apeTagText(map[string]string{"MixArtist": "Other"})), func(d *wl.Document) (*wl.Plan, error) {
				plan, _, err := doc.PrepareTransfer(d)
				return plan, err
			}), "Old"},
		} {
			if got, _ := c.doc.Get(tag.Remixer); !slices.Equal(got, []string{c.want}) {
				t.Errorf("%s, %s: REMIXER = %q, want %q", name, what, got, c.want)
			}
			if got, ok := c.doc.Get("MIXARTIST"); ok {
				t.Errorf("%s, %s: custom key MIXARTIST = %q", name, what, got)
			}
		}
	}
}

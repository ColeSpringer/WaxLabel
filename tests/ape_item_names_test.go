package waxlabel_test

import (
	"bytes"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	wl "github.com/colespringer/waxlabel"
	"github.com/colespringer/waxlabel/tag"
	"github.com/colespringer/waxlabel/waxerr"
)

// An edit of a file whose own tag is APEv2 may name an item as the tag does, and is an edit of the key
// the item reads as: a set replaces its value and, made again, writes nothing, an add goes beside the
// value, and a clear takes the item out. None leaves two items of one name, which APEv2 forbids.
func TestAPEEditByItemName(t *testing.T) {
	for _, fixture := range []string{notagsWV, sv8Stereo, notagsAPE} {
		audio, err := os.ReadFile(fixture)
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range wl.NameTable(wl.FamilyAPEv2) {
			key, name := row.Keys[0], tag.Key(strings.ToUpper(row.Name))
			src := slices.Concat(audio, apeTagText(map[string]string{row.Name: "1"}))
			for what, c := range map[string]struct {
				edit func(*wl.Editor) *wl.Editor
				want []string
			}{
				"a set":   {func(e *wl.Editor) *wl.Editor { return e.Set(name, "2") }, []string{"2"}},
				"an add":  {func(e *wl.Editor) *wl.Editor { return e.Add(name, "2") }, []string{"1", "2"}},
				"a clear": {func(e *wl.Editor) *wl.Editor { return e.Clear(name) }, nil},
				"a patch": {func(e *wl.Editor) *wl.Editor { p := tag.NewPatch(); return e.Apply(*p.Set(name, "2")) }, []string{"2"}},
			} {
				plan, err := c.edit(mustParseBytes(t, src).Edit()).Prepare()
				if err != nil {
					t.Fatalf("%s, %s, %s: %v", fixture, row.Name, what, err)
				}
				out := applyToBytes(t, src, plan)
				doc := mustParseBytes(t, out)
				if got, _ := doc.Get(key); !slices.Equal(got, c.want) {
					t.Errorf("%s, %s of %s: %s = %q, want %q", fixture, what, row.Name, key, got, c.want)
				}
				items := bytes.Count(bytes.ToUpper(out[len(out)-min(len(out), 300):]), []byte(string(name)+"\x00"))
				if items > min(len(c.want), 1) {
					t.Errorf("%s, %s of %s: %d items of that name", fixture, what, row.Name, items)
				}
				if what == "an add" {
					continue // adds again
				}
				if again, err := c.edit(doc.Edit()).Prepare(); err != nil || !again.IsNoOp() {
					t.Errorf("%s, %s of %s: made again it is not a no-op (err %v)", fixture, what, row.Name, err)
				}
			}
		}
	}
}

// CATALOG in a FLAC is the disc's UPC, as a cue sheet names it, and in an APEv2 tag the label's catalog
// number. A copy leaves the number of the destination alone, and where it has none stores the UPC under
// the name it had, for the players that go by it, reported as what it reads as here.
func TestCopyKeepsAUPCOffTheCatalogNumber(t *testing.T) {
	audio, err := os.ReadFile(notagsWV)
	if err != nil {
		t.Fatal(err)
	}
	src := mustParseBytes(t, flacWithComments("CATALOG=4988001"))
	numbered := slices.Concat(audio, apeTagText(map[string]string{"Catalog": "ABC-1"}))
	plan, report, err := src.PrepareTransfer(mustParseBytes(t, numbered))
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := mustParseBytes(t, applyToBytes(t, numbered, plan)).Get(tag.CatalogNumber); !slices.Equal(got, []string{"ABC-1"}) || !report.HasDropped() {
		t.Errorf("CATALOGNUMBER = %q, dropped %v; want ABC-1 and the UPC reported dropped", got, report.HasDropped())
	}
	plan, report, err = src.PrepareTransfer(mustParseBytes(t, audio))
	if err != nil {
		t.Fatal(err)
	}
	out := applyToBytes(t, audio, plan)
	if !bytes.Contains(out, []byte("CATALOG\x004988001")) || len(report.Items) != 1 || report.Items[0].Reason != "stored as CATALOGNUMBER" {
		t.Errorf("a file with no number: items %+v; want CATALOG kept as an item of that name", report.Items)
	}
}

// Only an APEv2 tag's own names are keys of other formats' files: elsewhere CATALOG is a field of its own.
func TestCatalogIsAFieldOfItsOwnOutsideAPEv2(t *testing.T) {
	for _, path := range []string{sampleFLAC, sampleMP3, sampleOpus, sampleMP4, sampleMKA} {
		doc := mustParseFile(t, path)
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		plan, err := doc.Edit().Set("CATALOG", "4988001").Prepare()
		if err != nil {
			t.Fatal(err)
		}
		out := mustParseBytes(t, applyToBytes(t, data, plan))
		got, _ := out.Get("CATALOG")
		was, _ := doc.Get(tag.CatalogNumber)
		if now, _ := out.Get(tag.CatalogNumber); !slices.Equal(got, []string{"4988001"}) || !slices.Equal(now, was) {
			t.Errorf("%s: CATALOG = %q, CATALOGNUMBER = %q; want 4988001 and %q as before", path, got, now, was)
		}
	}
}

// A key no format takes is refused in a file tagged with APEv2 as in any other, an item's name in
// small letters among them.
func TestAPEEditRefusesTheKeysOthersDo(t *testing.T) {
	for _, path := range []string{notagsWV, notagsAPE, sv8Stereo, sampleFLAC} {
		for _, key := range []tag.Key{"title", "catalog", "Catalog"} {
			for what, edit := range map[string]func(*wl.Editor) *wl.Editor{
				"a set": func(e *wl.Editor) *wl.Editor { return e.Set(key, "x") },
				"a patch": func(e *wl.Editor) *wl.Editor {
					p := tag.NewPatch()
					return e.Apply(*p.Add(key, "x"))
				},
			} {
				if _, err := edit(mustParseFile(t, path).Edit()).Prepare(); !errors.Is(err, waxerr.ErrInvalidKey) {
					t.Errorf("%s, %s of %q: err = %v, want an invalid key", path, what, key, err)
				}
			}
		}
	}
}

package waxlabel_test

import (
	"bytes"
	"errors"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	wl "github.com/colespringer/waxlabel"
	"github.com/colespringer/waxlabel/internal/core"
	"github.com/colespringer/waxlabel/internal/testfile"
	"github.com/colespringer/waxlabel/internal/vorbis"
	"github.com/colespringer/waxlabel/tag"
	"github.com/colespringer/waxlabel/waxerr"
)

// unwritableFixture is a file the drop tests edit. opts go with every Prepare of it, and big is
// one byte past the value and picture size its capabilities state, 0 where they state none.
type unwritableFixture struct {
	name, path    string
	opts          []wl.WriteOption
	big           int
	valueTooLarge error // what a value of big bytes is refused with
}

// smallItems holds a format whose item size is the write allocation limit to 64 KiB.
func smallItems() []wl.WriteOption {
	return []wl.WriteOption{func(o *core.WriteOptions) { o.Limits.MaxAllocBytes = 64 << 10 }}
}

var unwritableFixtures = []unwritableFixture{
	{name: "MP3", path: "../testdata/notags.mp3"},
	{name: "FLAC", path: "../testdata/notags.flac", big: 1 << 24, valueTooLarge: waxerr.ErrContentTooLarge},
	{name: "M4A", path: "../testdata/notags.m4a", opts: smallItems(), big: 64<<10 + 1, valueTooLarge: waxerr.ErrContentTooLarge},
	{name: "MKA", path: "../testdata/notags.mka"},
	{name: "WavPack", path: "../testdata/notags.wv", big: 16<<20 + 1, valueTooLarge: waxerr.ErrContentTooLarge},
	// The one format here that stores an output gain.
	{name: "Opus", path: "../testdata/notags.opus", opts: smallItems(), big: 64<<10 + 1, valueTooLarge: waxerr.ErrContentTooLarge},
}

// seedUnwritable writes into the fixture what a dropped edit must leave alone: tags, a comment
// and a lyric, a back cover, and the chapters, synced lyrics and R128 gains its format stores.
func seedUnwritable(t *testing.T, fx unwritableFixture) []byte {
	t.Helper()
	src := readFixture(t, fx.path)
	doc := mustParseBytes(t, src)
	caps := doc.Capabilities(fx.opts...)
	ed := doc.Edit().Set(tag.Artist, "held").
		SetComments(wl.Comment{Text: "held comment"}).SetLyrics(wl.Lyrics{Text: "held lyrics"}).
		AddPicture(wl.Picture{Type: wl.PicBackCover, Data: testfile.JPEG()})
	if caps.Chapters.Write >= wl.AccessPartial {
		ed.SetChapters(wl.Chapter{Start: 0, Title: "one"}, wl.Chapter{Start: 10 * time.Millisecond, Title: "two"})
	}
	if caps.SyncedLyrics.Write >= wl.AccessPartial {
		ed.SetSyncedLyrics(wl.SyncedLyrics{Lines: []wl.SyncedLine{{Time: 10 * time.Millisecond, Text: "held line"}}})
	}
	if caps.OutputGain >= wl.AccessFull {
		// A gain change rebases the first before it finds the second has no room.
		ed.Set("R128_ALBUM_GAIN", "100").Set("R128_TRACK_GAIN", "32000")
	}
	plan, err := ed.Prepare(fx.opts...)
	if err != nil {
		t.Fatalf("%s: seeding: %v", fx.name, err)
	}
	return applyToBytes(t, src, plan)
}

// unwritableCase is one item no writer stores as given, authored beside a title.
type unwritableCase struct {
	name string
	code wl.WarningCode
	// refused is the error the edit gets without the option, nil where the format stores the
	// item as it is.
	refused func(fx unwritableFixture, caps wl.Capabilities) error
	// stored is false where the format stores nothing of the item's kind, so its own reason
	// speaks: nil where every format here does.
	stored func(caps wl.Capabilities) bool
	edit   func(ed *wl.Editor, fx unwritableFixture, caps wl.Capabilities)
	// keys are the keys of the warning, nil for a keyless one.
	keys []tag.Key
	// kept is the picture of the edit the write stores beside the file's own, without the
	// description it was given.
	kept []byte
}

func always(err error) func(unwritableFixture, wl.Capabilities) error {
	return func(unwritableFixture, wl.Capabilities) error { return err }
}

func storesChapters(caps wl.Capabilities) bool { return caps.Chapters.Write >= wl.AccessPartial }
func storesLyrics(caps wl.Capabilities) bool   { return caps.SyncedLyrics.Write >= wl.AccessPartial }
func storesGain(caps wl.Capabilities) bool     { return caps.OutputGain >= wl.AccessFull }

// bigPNG is a PNG of n bytes.
func bigPNG(n int) []byte { return append(testfile.PNG(), make([]byte, n-len(testfile.PNG()))...) }

// otherPNG is a PNG no fixture holds, told from [testfile.PNG] by its last byte.
func otherPNG() []byte { return append(testfile.PNG(), 1) }

func lyricSet(text string) wl.SyncedLyrics {
	return wl.SyncedLyrics{Lines: []wl.SyncedLine{{Time: time.Second, Text: text}}}
}

func manyChapters(n int) []wl.Chapter {
	chs := make([]wl.Chapter, n)
	for i := range chs {
		chs[i] = wl.Chapter{Start: time.Duration(i) * time.Millisecond, Title: "c"}
	}
	return chs
}

var unwritableCases = []unwritableCase{
	{
		name: "an invalid key", code: wl.WarnValueDropped, refused: always(waxerr.ErrInvalidKey),
		edit: func(ed *wl.Editor, _ unwritableFixture, _ wl.Capabilities) { ed.Set("bad=key", "x") },
		keys: []tag.Key{"bad=key"},
	},
	{
		name: "a value holding a NUL", code: wl.WarnValueDropped, refused: always(waxerr.ErrInvalidData),
		edit: func(ed *wl.Editor, _ unwritableFixture, _ wl.Capabilities) { ed.Set(tag.Artist, "new\x00") },
		keys: []tag.Key{tag.Artist},
	},
	{
		name: "a value of invalid UTF-8 added to the file's", code: wl.WarnValueDropped, refused: always(waxerr.ErrInvalidData),
		edit: func(ed *wl.Editor, _ unwritableFixture, _ wl.Capabilities) { ed.Add(tag.Artist, "new\xff") },
		keys: []tag.Key{tag.Artist},
	},
	{
		name: "a value past the format's size", code: wl.WarnValueDropped,
		refused: func(fx unwritableFixture, _ wl.Capabilities) error { return fx.valueTooLarge },
		edit: func(ed *wl.Editor, fx unwritableFixture, _ wl.Capabilities) {
			ed.Set(tag.Artist, strings.Repeat("a", fx.big))
		},
		keys: []tag.Key{tag.Artist},
	},
	{
		name: "a comment description holding a NUL", code: wl.WarnValueDropped, refused: always(waxerr.ErrInvalidData),
		edit: func(ed *wl.Editor, _ unwritableFixture, _ wl.Capabilities) {
			ed.SetComments(wl.Comment{Text: "new", Description: "d\x00"})
		},
		keys: []tag.Key{tag.Comment},
	},
	{
		name: "a lyrics language of invalid UTF-8", code: wl.WarnValueDropped, refused: always(waxerr.ErrInvalidData),
		edit: func(ed *wl.Editor, _ unwritableFixture, _ wl.Capabilities) {
			ed.SetLyrics(wl.Lyrics{Text: "new", Language: "\xff\xfe\xfd"})
		},
		keys: []tag.Key{tag.Lyrics},
	},
	{
		name: "a machine comment description", code: wl.WarnValueDropped, refused: always(waxerr.ErrUnsupportedTag),
		edit: func(ed *wl.Editor, _ unwritableFixture, _ wl.Capabilities) {
			ed.SetComments(wl.Comment{Text: "new", Description: "iTunNORM"})
		},
		keys: []tag.Key{tag.Comment},
	},
	{
		name: "a picture description holding a NUL", code: wl.WarnPictureMetadataDropped, refused: always(waxerr.ErrInvalidData),
		edit: func(ed *wl.Editor, _ unwritableFixture, _ wl.Capabilities) {
			ed.AddPicture(wl.Picture{Type: wl.PicFrontCover, Data: testfile.PNG(), Description: "d\x00"})
		},
		kept: testfile.PNG(),
	},
	{
		name: "a second file icon", code: wl.WarnPictureUnsupported, refused: always(waxerr.ErrUnsupportedTag),
		edit: func(ed *wl.Editor, _ unwritableFixture, _ wl.Capabilities) {
			ed.AddPicture(wl.Picture{Type: wl.PicFileIcon, Data: testfile.PNG()}).
				AddPicture(wl.Picture{Type: wl.PicFileIcon, Data: otherPNG()})
		},
		kept: testfile.PNG(),
	},
	{
		name: "a picture past the format's size", code: wl.WarnPictureUnsupported,
		refused: func(fx unwritableFixture, _ wl.Capabilities) error {
			if fx.big == 0 {
				return nil
			}
			return waxerr.ErrPictureTooLarge
		},
		edit: func(ed *wl.Editor, fx unwritableFixture, _ wl.Capabilities) {
			ed.AddPicture(wl.Picture{Type: wl.PicFrontCover, Data: bigPNG(fx.big)})
		},
	},
	{
		name: "an unrecognized picture", code: wl.WarnPictureUnsupported, refused: always(waxerr.ErrInvalidData),
		edit: func(ed *wl.Editor, _ unwritableFixture, _ wl.Capabilities) {
			ed.AddPicture(wl.Picture{Type: wl.PicFrontCover, Data: []byte("not an image")})
		},
	},
	{
		name: "a chapter title holding a NUL", code: wl.WarnChaptersUnsupported, refused: always(waxerr.ErrInvalidData),
		stored: storesChapters,
		edit: func(ed *wl.Editor, _ unwritableFixture, _ wl.Capabilities) {
			ed.SetChapters(wl.Chapter{Start: 0, Title: "a\x00"})
		},
	},
	{
		name: "a chapter starting before zero", code: wl.WarnChaptersUnsupported,
		refused: func(_ unwritableFixture, caps wl.Capabilities) error {
			if !storesChapters(caps) {
				return waxerr.ErrUnsupportedTag
			}
			return waxerr.ErrInvalidData
		},
		stored: storesChapters,
		edit: func(ed *wl.Editor, _ unwritableFixture, _ wl.Capabilities) {
			ed.SetChapters(wl.Chapter{Start: -time.Second, Title: "a"})
		},
	},
	{
		name: "a chapter ending before it starts", code: wl.WarnChaptersUnsupported,
		refused: func(_ unwritableFixture, caps wl.Capabilities) error {
			if !storesChapters(caps) {
				return waxerr.ErrUnsupportedTag
			}
			return waxerr.ErrInvalidData
		},
		stored: storesChapters,
		edit: func(ed *wl.Editor, _ unwritableFixture, _ wl.Capabilities) {
			ed.SetChapters(wl.Chapter{Start: 2 * time.Second, End: time.Second, Title: "a"})
		},
	},
	{
		name: "more chapters than the format stores", code: wl.WarnChaptersUnsupported,
		refused: func(_ unwritableFixture, caps wl.Capabilities) error {
			if !storesChapters(caps) || caps.Chapters.MaxItems == 0 {
				return nil
			}
			return waxerr.ErrUnsupportedTag
		},
		edit: func(ed *wl.Editor, _ unwritableFixture, caps wl.Capabilities) {
			ed.SetChapters(manyChapters(caps.Chapters.MaxItems + 1)...)
		},
	},
	{
		name: "a synced lyrics line holding a NUL", code: wl.WarnSyncedLyricsUnsupported, refused: always(waxerr.ErrInvalidData),
		stored: storesLyrics,
		edit: func(ed *wl.Editor, _ unwritableFixture, _ wl.Capabilities) {
			ed.SetSyncedLyrics(lyricSet("a\x00"))
		},
	},
	{
		name: "more synced lyrics sets than the format stores", code: wl.WarnSyncedLyricsUnsupported,
		refused: func(_ unwritableFixture, caps wl.Capabilities) error {
			if !storesLyrics(caps) || caps.SyncedLyrics.MaxItems == 0 {
				return nil
			}
			return waxerr.ErrUnsupportedTag
		},
		edit: func(ed *wl.Editor, _ unwritableFixture, caps wl.Capabilities) {
			sets := make([]wl.SyncedLyrics, caps.SyncedLyrics.MaxItems+1)
			for i := range sets {
				sets[i] = lyricSet("new")
			}
			ed.SetSyncedLyrics(sets...)
		},
	},
	{
		name: "an output gain outside Q7.8", code: wl.WarnOutputGainUnsupported, refused: always(waxerr.ErrInvalidData),
		stored: storesGain,
		edit:   func(ed *wl.Editor, _ unwritableFixture, _ wl.Capabilities) { ed.SetOutputGain(1 << 20) },
	},
	{
		name: "an output gain whose R128 rebase overflows", code: wl.WarnOutputGainUnsupported,
		refused: func(_ unwritableFixture, caps wl.Capabilities) error {
			if !storesGain(caps) {
				return nil
			}
			return waxerr.ErrUnsupportedTag
		},
		edit: func(ed *wl.Editor, _ unwritableFixture, _ wl.Capabilities) { ed.SetOutputGain(-1000) },
	},
}

// Under WithAllowUnwritableDrop an item no writer stores as given is dropped with one warning of
// its code, the rest of the edit is written and the file keeps what it held. Without the option
// the edit is refused as before. Where the format stores nothing of the item's kind its own
// reason speaks: a refusal, or under WithAllowUnsupportedDrop that option's drop.
func TestUnwritableDrop(t *testing.T) {
	for _, fx := range unwritableFixtures {
		seed := seedUnwritable(t, fx)
		held := mustParseBytes(t, seed)
		caps := held.Capabilities(fx.opts...)
		for _, tc := range unwritableCases {
			refused := tc.refused(fx, caps)
			if refused == nil {
				continue
			}
			t.Run(fx.name+"/"+tc.name, func(t *testing.T) {
				prepare := func(opts ...wl.WriteOption) (*wl.Plan, error) {
					ed := mustParseBytes(t, seed).Edit().Set(tag.Title, "kept")
					tc.edit(ed, fx, caps)
					return ed.Prepare(append(slices.Clone(fx.opts), opts...)...)
				}
				dropped := func(under string, plan *wl.Plan, err error) {
					t.Helper()
					if err != nil {
						t.Errorf("%s: %v, want the item dropped", under, err)
						return
					}
					var keys []tag.Key
					n := 0
					for _, w := range plan.Report().Warnings {
						if w.Code == tc.code {
							n, keys = n+1, w.Keys
						}
					}
					if n != 1 || !slices.Equal(keys, tc.keys) {
						t.Errorf("%s: %d %s warning(s) keyed %q, want one keyed %q: %v", under, n, tc.code, keys, tc.keys, plan.Report().Warnings)
					}
					got := mustParseBytes(t, applyToBytes(t, seed, plan))
					want := held.Tags()
					want.Set(tag.Title, "kept")
					if !got.Tags().Equal(want) {
						t.Errorf("%s: tags = %v, want the file's and the title %v", under, shownTags(got.Tags()), shownTags(want))
					}
					var pics, wantPics [][]byte
					for _, p := range got.Pictures() {
						pics = append(pics, p.Data)
						if bytes.Equal(p.Data, tc.kept) && p.Description != "" {
							t.Errorf("%s: the picture kept its description %q", under, p.Description)
						}
					}
					for _, p := range held.Pictures() {
						wantPics = append(wantPics, p.Data)
					}
					if tc.kept != nil {
						wantPics = append(wantPics, tc.kept)
					}
					if !slices.EqualFunc(pics, wantPics, bytes.Equal) {
						t.Errorf("%s: %d picture(s), want the file's %d and %d of the edit's", under, len(pics), len(held.Pictures()), len(wantPics)-len(held.Pictures()))
					}
					if !wl.EqualChapters(got.Chapters(), held.Chapters()) {
						t.Errorf("%s: chapters = %+v, want the file's %+v", under, got.Chapters(), held.Chapters())
					}
					if !wl.EqualSyncedLyrics(got.SyncedLyrics(), held.SyncedLyrics()) {
						t.Errorf("%s: synced lyrics = %+v, want the file's %+v", under, got.SyncedLyrics(), held.SyncedLyrics())
					}
					if !slices.Equal(got.Comments(), held.Comments()) || !slices.Equal(got.Lyrics(), held.Lyrics()) {
						t.Errorf("%s: comments %+v and lyrics %+v, want the file's %+v and %+v", under, got.Comments(), got.Lyrics(), held.Comments(), held.Lyrics())
					}
					if g, w := got.Properties().First().OutputGain, held.Properties().First().OutputGain; g != w {
						t.Errorf("%s: output gain = %d, want the file's %d", under, g, w)
					}
				}

				if _, err := prepare(); !errors.Is(err, refused) {
					t.Errorf("without the option: %v, want %v", err, refused)
				}
				plan, err := prepare(wl.WithAllowUnwritableDrop())
				if tc.stored == nil || tc.stored(caps) {
					dropped("under the option", plan, err)
				} else if !errors.Is(err, waxerr.ErrUnsupportedTag) {
					t.Errorf("under the option, in a format that stores no such item: %v, want unsupported-tag", err)
				}
				plan, err = prepare(wl.WithAllowUnwritableDrop(), wl.WithAllowUnsupportedDrop())
				dropped("under both drop options", plan, err)
			})
		}
	}
}

// shownTags is a tag set for a failure message, each value at the length a snippet is shown at.
func shownTags(ts tag.TagSet) map[tag.Key][]string {
	out := map[tag.Key][]string{}
	for k, vs := range ts.All() {
		for i, v := range vs {
			vs[i] = tag.ElideSnippet(v)
		}
		out[k] = vs
	}
	return out
}

// prepareUnwritable prepares ed under the option and returns the plan and the written file.
func prepareUnwritable(t *testing.T, src []byte, ed *wl.Editor, opts ...wl.WriteOption) (*wl.Plan, *wl.Document) {
	t.Helper()
	plan, err := ed.Prepare(append(opts, wl.WithAllowUnwritableDrop())...)
	if err != nil {
		t.Fatalf("under the option: %v", err)
	}
	return plan, mustParseBytes(t, applyToBytes(t, src, plan))
}

// A chapter list set after a clear and then dropped leaves the clear undone too: FLAC keeps the
// CHAPTERxxx comments nothing read, which a clear alone removes.
func TestUnwritableDropUndoesTheClearOfADroppedList(t *testing.T) {
	src := testfile.TaggedFLAC("v", "CHAPTER001=bogus", "CHAPTER001NAME=Intro", "SYNCEDLYRICS=just words")
	if plan, err := mustParseBytes(t, src).Edit().ClearChapters().ClearSyncedLyrics().Prepare(); err != nil || plan.IsNoOp() {
		t.Fatalf("setup: a clear alone: %v, no-op %v; want it to remove the unread comments", err, plan.IsNoOp())
	}
	ed := mustParseBytes(t, src).Edit().
		ClearChapters().SetChapters(wl.Chapter{Start: -time.Second}).
		ClearSyncedLyrics().SetSyncedLyrics(lyricSet("a\x00"))
	if _, err := ed.Prepare(); !errors.Is(err, waxerr.ErrInvalidData) {
		t.Fatalf("without the option: %v, want invalid-data", err)
	}
	plan, _ := prepareUnwritable(t, src, ed)
	if !plan.IsNoOp() {
		t.Errorf("the plan writes: %v, want the unread comments left as they are", plan.Report().Operations)
	}
	ws := plan.Report().Warnings
	if countWarning(ws, wl.WarnChaptersUnsupported) != 1 || countWarning(ws, wl.WarnSyncedLyricsUnsupported) != 1 || len(ws) != 2 {
		t.Errorf("warnings = %v, want one for the chapters and one for the synced lyrics", ws)
	}
}

// An edit under the option is held to the chapters and synced lyrics it authors, as a refusal
// is: what the file holds unwritable does not drop a list that adds beside it, nor a set the
// edit gives again.
func TestUnwritableDropJudgesWhatTheEditAuthors(t *testing.T) {
	src := testfile.TaggedFLAC("v",
		"CHAPTER001=00:00:00.000", "CHAPTER001NAME=Intro\x00", "SYNCEDLYRICS=[00:01.00]held\x00")
	doc := mustParseBytes(t, src)
	if len(doc.SyncedLyrics()) != 1 || wl.WritableTextReason(doc.SyncedLyrics()[0].Lines[0].Text) == "" {
		t.Fatalf("setup: synced lyrics %+v, want one set the file holds unwritable", doc.SyncedLyrics())
	}
	const start = 50 * time.Millisecond // inside the fixture's one 4096-sample frame
	added := append(doc.Chapters(), wl.Chapter{Start: start, Title: "Chorus"})
	plan, got := prepareUnwritable(t, src, doc.Edit().SetChapters(added...).SetSyncedLyrics(doc.SyncedLyrics()...))
	if len(plan.Report().Warnings) != 0 || len(got.Chapters()) != 2 || !wl.EqualSyncedLyrics(got.SyncedLyrics(), doc.SyncedLyrics()) {
		t.Errorf("a chapter added beside the file's own and its synced lyrics given again: warnings %v, %d chapters, synced lyrics %+v; want both written",
			plan.Report().Warnings, len(got.Chapters()), got.SyncedLyrics())
	}
	bad := append(doc.Chapters(), wl.Chapter{Start: start, Title: "Cho\x00rus"})
	plan, got = prepareUnwritable(t, src, doc.Edit().SetChapters(bad...))
	if countWarning(plan.Report().Warnings, wl.WarnChaptersUnsupported) != 1 || !wl.EqualChapters(got.Chapters(), doc.Chapters()) {
		t.Errorf("an unwritable chapter added beside the file's own: warnings %v, chapters %+v; want the list dropped", plan.Report().Warnings, got.Chapters())
	}
}

// One synced lyrics set of two is dropped and the other written, also where the format holds
// one set: the dropped set leaves before the sets are counted. With every set dropped the edit
// is, its clear with it, and the file keeps its own.
func TestUnwritableDropOfSyncedLyricsSets(t *testing.T) {
	seed := seedUnwritable(t, unwritableFixtures[0])
	held := mustParseBytes(t, seed)
	good := wl.SyncedLyrics{Language: "deu", Lines: []wl.SyncedLine{{Time: time.Second, Text: "neu"}}}
	bad := wl.SyncedLyrics{Language: "fra", Description: "d\x00", Lines: []wl.SyncedLine{{Time: time.Second, Text: "x"}}}

	plan, got := prepareUnwritable(t, seed, held.Edit().SetSyncedLyrics(bad, good))
	if countWarning(plan.Report().Warnings, wl.WarnSyncedLyricsUnsupported) != 1 || !wl.EqualSyncedLyrics(got.SyncedLyrics(), []wl.SyncedLyrics{good}) {
		t.Errorf("one set of two: warnings %v, sets %+v; want the writable set alone", plan.Report().Warnings, got.SyncedLyrics())
	}
	flac := readFixture(t, "../testdata/notags.flac")
	if limit := mustParseBytes(t, flac).Capabilities().SyncedLyrics.MaxItems; limit != 1 {
		t.Fatalf("setup: FLAC holds %d synced lyrics sets, want 1", limit)
	}
	plan, got = prepareUnwritable(t, flac, mustParseBytes(t, flac).Edit().SetSyncedLyrics(lyricSet("x\x00"), lyricSet("neu")))
	if ws := plan.Report().Warnings; len(ws) != 1 || ws[0].Code != wl.WarnSyncedLyricsUnsupported || !wl.EqualSyncedLyrics(got.SyncedLyrics(), []wl.SyncedLyrics{lyricSet("neu")}) {
		t.Errorf("one set of two where the format holds one: warnings %v, sets %+v; want the writable set alone", ws, got.SyncedLyrics())
	}
	plan, got = prepareUnwritable(t, seed, held.Edit().ClearSyncedLyrics().SetSyncedLyrics(bad, bad))
	if countWarning(plan.Report().Warnings, wl.WarnSyncedLyricsUnsupported) != 2 || !wl.EqualSyncedLyrics(got.SyncedLyrics(), held.SyncedLyrics()) {
		t.Errorf("every set: warnings %v, sets %+v; want the file's own kept", plan.Report().Warnings, got.SyncedLyrics())
	}
	if !plan.IsNoOp() {
		t.Errorf("every set dropped: the plan writes %v", plan.Report().Operations)
	}
}

// A clear with nothing dropped behind it is the caller's and stands under the option.
func TestUnwritableDropLeavesAClearAlone(t *testing.T) {
	seed := seedUnwritable(t, unwritableFixtures[0])
	held := mustParseBytes(t, seed)
	if len(held.Chapters()) == 0 || len(held.SyncedLyrics()) == 0 || len(held.Pictures()) == 0 {
		t.Fatalf("setup: %d chapters, %d synced lyrics sets, %d pictures; want some of each", len(held.Chapters()), len(held.SyncedLyrics()), len(held.Pictures()))
	}
	plan, got := prepareUnwritable(t, seed, held.Edit().ClearChapters().ClearSyncedLyrics().ClearPictures())
	if len(got.Chapters())+len(got.SyncedLyrics())+len(got.Pictures()) != 0 || len(plan.Report().Warnings) != 0 {
		t.Errorf("%d chapters, %d synced lyrics sets, %d pictures, warnings %v; want all cleared and no warning",
			len(got.Chapters()), len(got.SyncedLyrics()), len(got.Pictures()), plan.Report().Warnings)
	}
}

// coverPictures is a FLAC holding a front cover, a back cover and a second front cover.
func coverPictures() (src []byte, front, back, front2 wl.Picture) {
	front = wl.Picture{Type: wl.PicFrontCover, MIME: "image/png", Data: testfile.PNG()}
	back = wl.Picture{Type: wl.PicBackCover, MIME: "image/jpeg", Data: testfile.JPEG()}
	front2 = wl.Picture{Type: wl.PicFrontCover, MIME: "image/png", Data: otherPNG()}
	return flacWithCommentBlock(nil, front, back, front2), front, back, front2
}

func isFront(p wl.Picture) bool { return p.Type == wl.PicFrontCover }

func junkPicture() wl.Picture {
	return wl.Picture{Type: wl.PicFrontCover, Data: []byte("not an image")}
}

func pictureData(doc *wl.Document) [][]byte {
	var out [][]byte
	for _, p := range doc.Pictures() {
		out = append(out, p.Data)
	}
	return out
}

// A replacement that is dropped puts back the pictures it displaced, each where it stood.
func TestUnwritableDropOfAReplacementKeepsTheFilesCovers(t *testing.T) {
	src, front, back, front2 := coverPictures()
	ed := mustParseBytes(t, src).Edit().ReplacePictures(isFront, junkPicture())
	if _, err := ed.Prepare(); !errors.Is(err, waxerr.ErrInvalidData) {
		t.Fatalf("without the option: %v, want invalid-data", err)
	}
	plan, got := prepareUnwritable(t, src, ed)
	if want := [][]byte{front.Data, back.Data, front2.Data}; !slices.EqualFunc(pictureData(got), want, bytes.Equal) {
		t.Errorf("pictures = %d, want the file's three in their order", len(got.Pictures()))
	}
	if !plan.IsNoOp() || countWarning(plan.Report().Warnings, wl.WarnPictureUnsupported) != 1 {
		t.Errorf("no-op %v, warnings %v; want nothing written and one warning", plan.IsNoOp(), plan.Report().Warnings)
	}

	// A replacement of a replacement: the picture the dropped one displaced comes back.
	good := wl.Picture{Type: wl.PicFrontCover, Data: append(testfile.PNG(), 2)}
	ed = mustParseBytes(t, src).Edit().ReplacePictures(isFront, good).ReplacePictures(isFront, junkPicture())
	_, got = prepareUnwritable(t, src, ed)
	if want := [][]byte{good.Data, back.Data}; !slices.EqualFunc(pictureData(got), want, bytes.Equal) {
		t.Errorf("pictures = %d, want the first replacement and the back cover", len(got.Pictures()))
	}
}

// A dropped replacement puts back what it displaced where it stood also after a later edit took
// out a picture that stood between the two: the set is the edit's less the replacement.
func TestUnwritableDropOfAReplacementKeepsTheOrderALaterEditLeaves(t *testing.T) {
	x, m1, y1, y2, m2, z := idPicture(wl.PicOther, 1), idPicture(wl.PicFrontCover, 2), idPicture(wl.PicBackCover, 3), idPicture(wl.PicBackCover, 4), idPicture(wl.PicFrontCover, 5), idPicture(wl.PicArtist, 6)
	q, f, g := idPicture(wl.PicLeaflet, 7), idPicture(wl.PicFrontCover, 8), idPicture(wl.PicLeaflet, 9)
	for _, c := range []struct {
		name string
		held []wl.Picture
		// rest is the edit less the dropped replacement.
		edit, rest func(*wl.Editor)
	}{
		{"a removal between", []wl.Picture{x, m1, y1, m2, z},
			func(ed *wl.Editor) { ed.ReplacePictures(isFront, junkPicture()).RemovePictures(picturesOf(y1)) },
			func(ed *wl.Editor) { ed.RemovePictures(picturesOf(y1)) }},
		{"the other matches of a later replacement between", []wl.Picture{x, m1, y1, y2, m2, z},
			func(ed *wl.Editor) { ed.ReplacePictures(isFront, junkPicture()).ReplacePictures(picturesOf(y1, y2), g) },
			func(ed *wl.Editor) { ed.ReplacePictures(picturesOf(y1, y2), g) }},
		{"a removal ahead of the file's first front cover", []wl.Picture{y1, q, m2, f},
			func(ed *wl.Editor) {
				ed.ReplacePictures(picturesOf(y1, m2), junkPicture()).RemovePictures(picturesOf(q))
			},
			func(ed *wl.Editor) { ed.RemovePictures(picturesOf(q)) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			src := flacWithCommentBlock(nil, c.held...)
			ed := mustParseBytes(t, src).Edit()
			c.edit(ed)
			plan, got := prepareUnwritable(t, src, ed)
			ref := mustParseBytes(t, src).Edit()
			c.rest(ref)
			refPlan, err := ref.Prepare()
			if err != nil {
				t.Fatal(err)
			}
			want := mustParseBytes(t, applyToBytes(t, src, refPlan))
			if !bytes.Equal(pictureIDs(got), pictureIDs(want)) || countWarning(plan.Report().Warnings, wl.WarnPictureUnsupported) != 1 {
				t.Errorf("pictures %v, warnings %v; want %v and one warning", pictureIDs(got), plan.Report().Warnings, pictureIDs(want))
			}
		})
	}
}

// idPicture is a PNG of typ told from the others of a test by its last byte, id.
func idPicture(typ wl.PictureType, id byte) wl.Picture {
	return wl.Picture{Type: typ, MIME: "image/png", Data: append(testfile.PNG(), id)}
}

// picturesOf selects the pictures that hold the bytes of one of these.
func picturesOf(these ...wl.Picture) func(wl.Picture) bool {
	return func(p wl.Picture) bool {
		return slices.ContainsFunc(these, func(w wl.Picture) bool { return bytes.Equal(p.Data, w.Data) })
	}
}

// pictureIDs lists the last byte of each picture doc holds, in order.
func pictureIDs(doc *wl.Document) []byte {
	var out []byte
	for _, p := range doc.Pictures() {
		out = append(out, p.Data[len(p.Data)-1])
	}
	return out
}

// What a dropped replacement puts back is held to no picture call after it: a later removal or
// replacement never saw it, so it stays even where one of them would have matched it.
func TestUnwritableDropPutsBackWhatALaterEditNeverSaw(t *testing.T) {
	x, m1, y, m2, k := idPicture(wl.PicOther, 1), idPicture(wl.PicFrontCover, 2), idPicture(wl.PicBackCover, 3), idPicture(wl.PicFrontCover, 4), idPicture(wl.PicFrontCover, 5)
	src := flacWithCommentBlock(nil, x, m1, y, m2)
	junk := wl.Picture{Type: wl.PicLeaflet, Data: []byte("not an image")}
	for _, c := range []struct {
		name string
		edit func(*wl.Editor)
		want []byte
	}{
		{"a later removal", func(ed *wl.Editor) { ed.ReplacePictures(picturesOf(m1), junk).RemovePictures(isFront) }, []byte{1, 2, 3}},
		{"a later replacement", func(ed *wl.Editor) { ed.ReplacePictures(picturesOf(m1), junk).ReplacePictures(isFront, k) }, []byte{1, 2, 3, 5}},
	} {
		ed := mustParseBytes(t, src).Edit()
		c.edit(ed)
		plan, got := prepareUnwritable(t, src, ed)
		if !bytes.Equal(pictureIDs(got), c.want) || countWarning(plan.Report().Warnings, wl.WarnPictureUnsupported) != 1 {
			t.Errorf("%s: pictures %v, warnings %v; want %v and one warning", c.name, pictureIDs(got), plan.Report().Warnings, c.want)
		}
	}
}

// A removal is the caller's own and stands beside an added picture that is dropped.
func TestUnwritableDropOfAnAddKeepsTheRemoval(t *testing.T) {
	src, _, back, _ := coverPictures()
	ed := mustParseBytes(t, src).Edit().RemovePictures(isFront).AddPicture(junkPicture())
	plan, got := prepareUnwritable(t, src, ed)
	if want := [][]byte{back.Data}; !slices.EqualFunc(pictureData(got), want, bytes.Equal) {
		t.Errorf("pictures = %d, want the back cover alone", len(got.Pictures()))
	}
	if countWarning(plan.Report().Warnings, wl.WarnPictureUnsupported) != 1 {
		t.Errorf("warnings = %v, want one for the dropped picture", plan.Report().Warnings)
	}
}

// ClearPictures and adds set the whole set. With every added picture dropped the set edit is,
// and the file keeps its pictures, the PICTURE block that did not decode among them; with one
// stored the set is that one.
func TestUnwritableDropOfAClearedSet(t *testing.T) {
	front := wl.Picture{Type: wl.PicFrontCover, MIME: "image/png", Data: testfile.PNG()}
	src := testfile.FLAC(testfile.FLACBlock(6, vorbis.RenderPicture(front)), testfile.FLACBlock(6, []byte{0, 0, 4, 0xFF, 0xFF, 0xFF, 0xFF}),
		testfile.FLACBlock(4, testfile.VorbisComments("v")), testfile.FLACBlock(1, make([]byte, 4)))
	if plan, err := mustParseBytes(t, src).Edit().ClearPictures().Prepare(); err != nil || len(plan.Report().Operations) < 2 {
		t.Fatalf("setup: a clear alone: %v, operations %v; want the undecodable block removed too", err, plan.Report().Operations)
	}

	ed := mustParseBytes(t, src).Edit().ClearPictures().AddPicture(junkPicture())
	plan, got := prepareUnwritable(t, src, ed)
	if !plan.IsNoOp() || !slices.EqualFunc(pictureData(got), [][]byte{front.Data}, bytes.Equal) {
		t.Errorf("every added picture dropped: no-op %v (%v), %d pictures; want the file left as it is", plan.IsNoOp(), plan.Report().Operations, len(got.Pictures()))
	}

	good := wl.Picture{Type: wl.PicBackCover, Data: testfile.JPEG()}
	ed = mustParseBytes(t, src).Edit().ClearPictures().AddPicture(junkPicture()).AddPicture(good)
	plan, got = prepareUnwritable(t, src, ed)
	if !slices.EqualFunc(pictureData(got), [][]byte{good.Data}, bytes.Equal) || len(plan.Report().Operations) < 2 {
		t.Errorf("one added picture stored: %d pictures, operations %v; want that one and the clear", len(got.Pictures()), plan.Report().Operations)
	}
}

// A picture the format cannot label, which WithAllowUnsupportedDrop drops, goes as one no writer
// stores goes under WithAllowUnwritableDrop, with that option or without: a clear and adds whose
// every add is dropped leave the file's pictures, one add stored makes the set that one, and a
// dropped replacement puts back the picture it took the place of.
func TestUnlabelledPictureDropKeepsWhatItWouldHaveReplaced(t *testing.T) {
	jpeg := testfile.JPEG()
	src := testfile.MP4Tagged(testfile.MP4Atom("covr", testfile.MP4Data(13, jpeg)))
	gif := wl.Picture{Type: wl.PicFrontCover, MIME: "image/gif", Data: testfile.GIF()}
	png := wl.Picture{Type: wl.PicBackCover, MIME: "image/png", Data: testfile.PNG()}
	for name, opts := range map[string][]wl.WriteOption{
		"unsupported drops":                {wl.WithAllowUnsupportedDrop()},
		"unsupported and unwritable drops": {wl.WithAllowUnsupportedDrop(), wl.WithAllowUnwritableDrop()},
	} {
		for _, c := range []struct {
			name string
			edit func(*wl.Editor)
			want [][]byte
		}{
			{"a clear and its add dropped", func(e *wl.Editor) { e.ClearPictures().AddPicture(gif) }, [][]byte{jpeg}},
			{"a clear and two adds, one stored", func(e *wl.Editor) { e.ClearPictures().AddPicture(gif).AddPicture(png) }, [][]byte{png.Data}},
			{"a replacement dropped", func(e *wl.Editor) { e.ReplacePictures(isFront, gif) }, [][]byte{jpeg}},
		} {
			t.Run(name+"/"+c.name, func(t *testing.T) {
				ed := mustParseBytes(t, src).Edit()
				c.edit(ed)
				plan, err := ed.Prepare(opts...)
				if err != nil {
					t.Fatal(err)
				}
				if n := countWarning(plan.Report().Warnings, wl.WarnPictureUnsupported); n != 1 {
					t.Errorf("warnings %v, want one for the dropped GIF", plan.Report().Warnings)
				}
				if got := mustParseBytes(t, applyToBytes(t, src, plan)); !slices.EqualFunc(pictureData(got), c.want, bytes.Equal) {
					t.Errorf("%d picture(s) written, want %d", len(got.Pictures()), len(c.want))
				}
			})
		}
	}
}

// An edit of the pictures that comes to nothing is no edit of them: a cover the file holds that
// the format cannot label, which any picture edit drops under WithAllowUnsupportedDrop, stays.
func TestUnwritableDropOfTheOnlyPictureEditLeavesTheSetUntouched(t *testing.T) {
	src := testfile.MP4Tagged(testfile.MP4Atom("covr", testfile.MP4Data(0, testfile.GIF())))
	added := mustParseBytes(t, src).Edit().AddPicture(wl.Picture{Type: wl.PicFrontCover, Data: testfile.PNG()})
	if plan, err := added.Prepare(wl.WithAllowUnsupportedDrop()); err != nil || countWarning(plan.Report().Warnings, wl.WarnPictureUnsupported) != 1 {
		t.Fatalf("setup: a picture added beside the GIF cover: %v, want the file's cover dropped with a warning", err)
	}
	ed := mustParseBytes(t, src).Edit().AddPicture(junkPicture())
	plan, got := prepareUnwritable(t, src, ed, wl.WithAllowUnsupportedDrop())
	if ws := plan.Report().Warnings; !plan.IsNoOp() || len(ws) != 1 || !strings.Contains(ws[0].Message, "not a recognized image") {
		t.Errorf("no-op %v, warnings %v; want nothing written and the one warning of the dropped picture", plan.IsNoOp(), plan.Report().Warnings)
	}
	if !slices.EqualFunc(pictureData(got), [][]byte{testfile.GIF()}, bytes.Equal) {
		t.Errorf("%d pictures, want the file's GIF cover", len(got.Pictures()))
	}
}

// The duplicate icons a file holds are not the edit's: under the option a picture edit beside
// them is planned, and the icon it adds to them is dropped.
func TestUnwritableDropLeavesTheFilesOwnIcons(t *testing.T) {
	src := flacTwoType1Icons()
	ed := mustParseBytes(t, src).Edit().AddPicture(wl.Picture{Type: wl.PicBackCover, Data: testfile.JPEG()}).
		AddPicture(wl.Picture{Type: wl.PicFileIcon, Data: otherPNG()})
	if _, err := ed.Prepare(); !errors.Is(err, waxerr.ErrUnsupportedTag) {
		t.Fatalf("without the option: %v, want unsupported-tag", err)
	}
	plan, got := prepareUnwritable(t, src, ed)
	if countType1(got) != 2 || len(got.Pictures()) != 3 || countWarning(plan.Report().Warnings, wl.WarnPictureUnsupported) != 1 {
		t.Errorf("%d pictures, %d icons, warnings %v; want the file's two icons, the back cover and one warning", len(got.Pictures()), countType1(got), plan.Report().Warnings)
	}

	// The file's icon stands also behind an added one, and the cover that one displaced is back.
	front := wl.Picture{Type: wl.PicFrontCover, MIME: "image/jpeg", Data: testfile.JPEG()}
	src = flacWithCommentBlock(nil, front, pngIcon())
	ed = mustParseBytes(t, src).Edit().ReplacePictures(isFront, wl.Picture{Type: wl.PicFileIcon, Data: otherPNG()})
	plan, got = prepareUnwritable(t, src, ed)
	if want := [][]byte{front.Data, testfile.PNG()}; !plan.IsNoOp() || !slices.EqualFunc(pictureData(got), want, bytes.Equal) {
		t.Errorf("an icon placed ahead of the file's: no-op %v, %d pictures; want the file's cover and icon as they were", plan.IsNoOp(), len(got.Pictures()))
	}
}

// The file's own picture description is the file's: a picture edit beside it leaves it as it is.
func TestUnwritableDropLeavesTheFilesOwnDescription(t *testing.T) {
	held := wl.Picture{Type: wl.PicFrontCover, MIME: "image/png", Description: "d\x00", Data: testfile.PNG()}
	src := flacWithCommentBlock(nil, held)
	doc := mustParseBytes(t, src)
	if len(doc.Pictures()) != 1 || doc.Pictures()[0].Description != held.Description {
		t.Fatalf("setup: pictures %+v, want the one with its unwritable description", doc.Pictures())
	}
	plan, got := prepareUnwritable(t, src, doc.Edit().AddPicture(wl.Picture{Type: wl.PicBackCover, Data: testfile.JPEG()}))
	if pics := got.Pictures(); len(plan.Report().Warnings) != 0 || len(pics) != 2 || pics[0].Description != held.Description {
		t.Errorf("warnings %v, pictures %+v; want both and the file's description kept", plan.Report().Warnings, pics)
	}
}

// WithUnrecognizedPictures beside the option embeds a picture that is no recognized image, as it
// does alone.
func TestUnwritableDropKeepsAnUnrecognizedPictureTheOptionsAllow(t *testing.T) {
	src := readFixture(t, "../testdata/notags.flac")
	junk := junkPicture()
	plan, got := prepareUnwritable(t, src, mustParseBytes(t, src).Edit().AddPicture(junk), wl.WithUnrecognizedPictures())
	if countWarning(plan.Report().Warnings, wl.WarnPictureUnsupported) != 0 || !slices.EqualFunc(pictureData(got), [][]byte{junk.Data}, bytes.Equal) {
		t.Errorf("warnings %v, %d pictures; want the picture embedded", plan.Report().Warnings, len(got.Pictures()))
	}
}

// In a format that stores no pictures an added one is left to the format's own reason, whatever
// else is wrong with it: refused under the option, dropped beside WithAllowUnsupportedDrop as a
// picture the format has no place for.
func TestUnwritableDropLeavesAPictureToAFormatThatStoresNone(t *testing.T) {
	src := readFixture(t, "../testdata/sample.webm")
	doc := mustParseBytes(t, src)
	if doc.Capabilities().Pictures.Write != wl.AccessNone || len(doc.Pictures()) != 0 {
		t.Fatalf("setup: %d pictures, write access %v; want a file whose format stores none", len(doc.Pictures()), doc.Capabilities().Pictures.Write)
	}
	ed := doc.Edit().AddPicture(junkPicture())
	if _, err := ed.Prepare(wl.WithAllowUnwritableDrop()); !errors.Is(err, waxerr.ErrUnsupportedTag) {
		t.Errorf("under the option: %v, want unsupported-tag", err)
	}
	plan, _ := prepareUnwritable(t, src, ed, wl.WithAllowUnsupportedDrop())
	if ws := plan.Report().Warnings; len(ws) != 1 || ws[0].Code != wl.WarnPictureUnsupported || ws[0].Message != core.PictureUnsupportedMessage() || !plan.IsNoOp() {
		t.Errorf("under both drop options: no-op %v, warnings %v; want nothing written and the format's one warning", plan.IsNoOp(), ws)
	}
}

// A value is judged as it is written: a number padded past the size the format holds in one
// value is trimmed to one that fits, with the option as without.
func TestUnwritableDropJudgesAValueAsWritten(t *testing.T) {
	src := readFixture(t, "../testdata/notags.m4a")
	padded := strings.Repeat(" ", 64<<10) + "3"
	for _, opts := range [][]wl.WriteOption{smallItems(), append(smallItems(), wl.WithAllowUnwritableDrop())} {
		plan, err := mustParseBytes(t, src).Edit().Set(tag.TrackNumber, padded).Prepare(opts...)
		if err != nil {
			t.Fatalf("%d option(s): %v", len(opts), err)
		}
		got, _ := mustParseBytes(t, applyToBytes(t, src, plan)).Get(tag.TrackNumber)
		if !slices.Equal(got, []string{"3"}) || len(plan.Report().Warnings) != 0 {
			t.Errorf("%d option(s): TRACKNUMBER = %q, warnings %v; want 3 written", len(opts), got, plan.Report().Warnings)
		}
	}
}

// A dropped explicit total no longer overrides the total the number holds.
func TestUnwritableDropOfATotalLetsTheNumbersOwnThrough(t *testing.T) {
	src := readFixture(t, "../testdata/notags.mp3")
	ed := mustParseBytes(t, src).Edit().Set(tag.TrackNumber, "3/12").Set(tag.TrackTotal, "9\x00")
	plan, got := prepareUnwritable(t, src, ed)
	if n, _ := got.Get(tag.TrackNumber); !slices.Equal(n, []string{"3"}) {
		t.Errorf("TRACKNUMBER = %q, want 3", n)
	}
	if n, _ := got.Get(tag.TrackTotal); !slices.Equal(n, []string{"12"}) {
		t.Errorf("TRACKTOTAL = %q, want the number's own 12", n)
	}
	if ws := plan.Report().Warnings; len(ws) != 1 || ws[0].Code != wl.WarnValueDropped || !slices.Equal(ws[0].Keys, []tag.Key{tag.TrackTotal}) {
		t.Errorf("warnings = %v, want one value-dropped for TRACKTOTAL", ws)
	}
}

// A dropped set of an R128 gain no longer exempts the tag from the rebase a gain change makes.
func TestUnwritableDropOfAnR128SetIsRebased(t *testing.T) {
	base := readFixture(t, "../testdata/notags.opus")
	seedPlan, err := mustParseBytes(t, base).Edit().Set("R128_TRACK_GAIN", "100").Prepare()
	if err != nil {
		t.Fatal(err)
	}
	src := applyToBytes(t, base, seedPlan)
	ed := mustParseBytes(t, src).Edit().Set("R128_TRACK_GAIN", "5\x00").SetOutputGain(256)
	plan, got := prepareUnwritable(t, src, ed)
	if g, _ := got.Get("R128_TRACK_GAIN"); !slices.Equal(g, []string{"-156"}) || got.Properties().First().OutputGain != 256 {
		t.Errorf("R128_TRACK_GAIN = %q beside a gain of %d, want the file's 100 rebased to -156 beside 256", g, got.Properties().First().OutputGain)
	}
	if countWarning(plan.Report().Warnings, wl.WarnValueDropped) != 1 {
		t.Errorf("warnings = %v, want one value-dropped", plan.Report().Warnings)
	}
}

// Prepare leaves the editor as it was: a second one drops the same items, and one without the
// option still refuses.
func TestUnwritableDropPreparesAgainTheSame(t *testing.T) {
	seed := seedUnwritable(t, unwritableFixtures[0])
	_, front, _, _ := coverPictures()
	ed := mustParseBytes(t, seed).Edit().Set(tag.Title, "kept").Set("bad=key", "x").Add(tag.Artist, "a\x00").
		SetComments(wl.Comment{Text: "c", Language: "\xff"}).
		ReplacePictures(func(wl.Picture) bool { return true }, junkPicture()).
		AddPicture(wl.Picture{Type: front.Type, Data: front.Data, Description: "d\x00"}).
		SetChapters(wl.Chapter{Start: -time.Second}).SetSyncedLyrics(lyricSet("a\x00"), lyricSet("b"))
	first, err := ed.Prepare(wl.WithAllowUnwritableDrop())
	if err != nil {
		t.Fatal(err)
	}
	second, err := ed.Prepare(wl.WithAllowUnwritableDrop())
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(first.Report(), second.Report()) {
		t.Errorf("the second report differs:\n%v\n%v", first.Report(), second.Report())
	}
	if a, b := applyToBytes(t, seed, first), applyToBytes(t, seed, second); !bytes.Equal(a, b) {
		t.Error("the second plan writes other bytes")
	}
	if n := len(first.Report().Warnings); n != 7 {
		t.Errorf("%d warnings, want one for each of the seven dropped items: %v", n, first.Report().Warnings)
	}
	if _, err := ed.Prepare(); !errors.Is(err, waxerr.ErrInvalidKey) {
		t.Errorf("without the option afterwards: %v, want the invalid key refused", err)
	}

	// The same where the one drop is a description, which leaves the set as it is but for that.
	described := mustParseBytes(t, seed).Edit().AddPicture(wl.Picture{Type: front.Type, Data: front.Data, Description: "d\x00"})
	for range 2 {
		plan, err := described.Prepare(wl.WithAllowUnwritableDrop())
		if err != nil {
			t.Fatal(err)
		}
		if ws := plan.Report().Warnings; len(ws) != 1 || ws[0].Code != wl.WarnPictureMetadataDropped {
			t.Errorf("a description alone: warnings %v, want the one of its drop", ws)
		}
	}
	if _, err := described.Prepare(); !errors.Is(err, waxerr.ErrInvalidData) {
		t.Errorf("a description alone, without the option afterwards: %v, want it refused", err)
	}
}

// An edit that comes to nothing once its items are dropped is a no-op plan that says what it
// discarded.
func TestUnwritableDropReportsOnANoOpPlan(t *testing.T) {
	seed := seedUnwritable(t, unwritableFixtures[0])
	plan, err := mustParseBytes(t, seed).Edit().Set(tag.Artist, "a\x00").Prepare(wl.WithAllowUnwritableDrop())
	if err != nil {
		t.Fatal(err)
	}
	report := plan.Report()
	if !plan.IsNoOp() || len(report.Warnings) != 1 || report.Warnings[0].Code != wl.WarnValueDropped {
		t.Fatalf("no-op %v, warnings %v; want a no-op plan with one value-dropped", plan.IsNoOp(), report.Warnings)
	}
	if s := report.String(); !strings.Contains(s, wl.NoChangesLine(true)) || !strings.Contains(s, "[value-dropped] ARTIST: a value contains a NUL byte") {
		t.Errorf("report = %q, want the discarded line and the warning", s)
	}
}

// The option is an authored edit's. A copy has graded its items already and reports each drop
// once, and a file that cannot be written or holds no audio is refused as before, for that.
func TestUnwritableDropIsNotForACopyOrAFileThatIsNotWritten(t *testing.T) {
	src := mustParseBytes(t, testfile.TaggedFLAC("v", "TITLE=T", "ARTIST=bad\x00"))
	dst := mustParseFile(t, "../testdata/notags.mp3")
	plan, report, err := src.PrepareTransfer(dst, wl.WithAllowUnwritableDrop())
	if err != nil {
		t.Fatal(err)
	}
	if _, _, dropped := report.Counts(); dropped != 1 || len(plan.Report().Warnings) != 0 {
		t.Errorf("a copy: %d dropped, plan warnings %v; want the drop in the transfer report alone", dropped, plan.Report().Warnings)
	}
	// A copy carries a second icon, which an authored edit drops.
	icons := mustParseBytes(t, flacTwoType1Icons())
	if plan, _, err = icons.PrepareTransfer(dst, wl.WithAllowUnwritableDrop()); err != nil {
		t.Fatal(err)
	}
	if got := mustParseBytes(t, applyToBytes(t, readFixture(t, "../testdata/notags.mp3"), plan)); countType1(got) != 2 || len(plan.Report().Warnings) != 0 {
		t.Errorf("a copy of two icons: %d carried, plan warnings %v; want both and no warning", countType1(got), plan.Report().Warnings)
	}
	wma := mustParseFile(t, "../testdata/notags.wma")
	if _, err := wma.Edit().Set("bad=key", "x").Prepare(wl.WithAllowUnwritableDrop()); !errors.Is(err, waxerr.ErrInvalidKey) {
		t.Errorf("a read-only file: %v, want the invalid key refused as without the option", err)
	}
	if _, err := wma.Edit().Set(tag.Title, "x").Prepare(wl.WithAllowUnwritableDrop()); !errors.Is(err, waxerr.ErrUnsupportedFormat) {
		t.Errorf("a read-only file: %v, want it refused as read-only", err)
	}
	noAudio := mustParseBytes(t, append(testfile.ID3v2(4, testfile.TextFrame(4, "TIT2", "x")), "this is not audio, just plain text\n"...))
	_, err = noAudio.Edit().Set("bad=key", "x").SetOutputGain(1 << 20).Prepare(wl.WithAllowUnwritableDrop())
	if !errors.Is(err, waxerr.ErrInvalidData) || !strings.Contains(err.Error(), "no audio") {
		t.Errorf("a file with no audio: %v, want it refused for that", err)
	}
}

// An authored edit and a copy lose the same things: the items a source holds that no writer
// stores as given are dropped from a copy, and from an edit that authors them under the option.
func TestUnwritableDropMatchesACopy(t *testing.T) {
	cover := wl.Picture{Type: wl.PicFrontCover, MIME: "image/png", Description: "d\x00", Data: testfile.PNG()}
	src := mustParseBytes(t, flacWithCommentBlock([]vorbis.Comment{
		{Name: "TITLE", Value: "Song"}, {Name: "ARTIST", Value: "bad\x00artist"}, {Name: "ALBUM", Value: "Album"},
		{Name: "CHAPTER001", Value: "00:00:00.000"}, {Name: "CHAPTER001NAME", Value: "In\x00tro"},
		{Name: "SYNCEDLYRICS", Value: "[00:01.00]li\x00ne"},
	}, cover))
	if len(src.Chapters()) != 1 || len(src.SyncedLyrics()) != 1 || len(src.Pictures()) != 1 || wl.WritableTextReason(src.Pictures()[0].Description) == "" {
		t.Fatalf("setup: %d chapters, %d synced lyrics sets, pictures %+v; want one of each, unwritable", len(src.Chapters()), len(src.SyncedLyrics()), src.Pictures())
	}
	for _, c := range []struct {
		name, path string
		opts       []wl.WriteOption
	}{
		{"MP3", "../testdata/notags.mp3", nil},
		// MP4 stores no synced lyrics, which is the other option's to drop.
		{"M4A", "../testdata/notags.m4a", []wl.WriteOption{wl.WithAllowUnsupportedDrop()}},
	} {
		seed := seedUnwritable(t, unwritableFixture{name: c.name, path: c.path})
		copied, report, err := src.PrepareTransfer(mustParseBytes(t, seed))
		if err != nil {
			t.Fatalf("%s: copy: %v", c.name, err)
		}
		ed := mustParseBytes(t, seed).Edit()
		for k, vals := range src.Tags().All() {
			ed.Set(k, vals...)
		}
		ed.RemovePictures(func(wl.Picture) bool { return true })
		for _, p := range src.Pictures() {
			ed.AddPicture(p)
		}
		ed.SetChapters(src.Chapters()...).SetSyncedLyrics(src.SyncedLyrics()...)
		authored, err := ed.Prepare(append(c.opts, wl.WithAllowUnwritableDrop())...)
		if err != nil {
			t.Fatalf("%s: edit: %v", c.name, err)
		}
		a, b := mustParseBytes(t, applyToBytes(t, seed, copied)), mustParseBytes(t, applyToBytes(t, seed, authored))
		if !a.Tags().Equal(b.Tags()) || !wl.EqualPictures(a.Pictures(), b.Pictures()) ||
			!wl.EqualChapters(a.Chapters(), b.Chapters()) || !wl.EqualSyncedLyrics(a.SyncedLyrics(), b.SyncedLyrics()) {
			t.Errorf("%s: the copy holds %v, %d pictures, %+v, %+v;\nthe edit %v, %d pictures, %+v, %+v", c.name,
				shownTags(a.Tags()), len(a.Pictures()), a.Chapters(), a.SyncedLyrics(),
				shownTags(b.Tags()), len(b.Pictures()), b.Chapters(), b.SyncedLyrics())
		}
		_, _, dropped := report.Counts()
		discards := 0
		for _, w := range authored.Report().Warnings {
			if wl.IsDiscardWarning(w.Code) {
				discards++
			}
		}
		if dropped != 3 || discards != 3 || countWarning(authored.Report().Warnings, wl.WarnPictureMetadataDropped) != 1 {
			t.Errorf("%s: the copy drops %d items (%+v), the edit %d with warnings %v; want the value, the chapters and the synced lyrics from both, and the picture's description from the edit",
				c.name, dropped, report.Items, discards, authored.Report().Warnings)
		}
	}
}

// Chapters set on a transfer whose times no writer stores are graded dropped under the option,
// in place of the refusal, and the destination keeps its own. Unwritable text is graded dropped
// either way.
func TestTransferSetChaptersUnderTheUnwritableOption(t *testing.T) {
	src := mustParseFile(t, "../testdata/notags.flac")
	seed := seedUnwritable(t, unwritableFixtures[3])
	dst := mustParseBytes(t, seed)
	droppedChapters := func(what string, report wl.TransferReport, n int) {
		t.Helper()
		for _, it := range report.Items {
			if it.Kind == wl.TransferChapter && it.Disposition == wl.Dropped && it.Count == n && it.Reason != "" {
				return
			}
		}
		t.Errorf("%s: items = %+v, want %d chapters dropped with a reason", what, report.Items, n)
	}
	for _, bad := range []wl.Chapter{{Start: -5 * time.Second}, {Start: 2 * time.Second, End: time.Second}} {
		carry := src.Transfer().SetChapters(wl.Chapter{Start: 0, Title: "new"}, bad)
		if _, err := carry.Plan(wl.FormatMatroska); !errors.Is(err, waxerr.ErrInvalidData) {
			t.Errorf("%+v, Plan without the option: %v, want invalid-data", bad, err)
		}
		if _, _, err := carry.Prepare(dst); !errors.Is(err, waxerr.ErrInvalidData) {
			t.Errorf("%+v, Prepare without the option: %v, want invalid-data", bad, err)
		}
		report, err := carry.Plan(wl.FormatMatroska, wl.WithAllowUnwritableDrop())
		if err != nil {
			t.Errorf("%+v, Plan: %v", bad, err)
		}
		droppedChapters("Plan", report, 2)
		plan, report, err := carry.Prepare(dst, wl.WithAllowUnwritableDrop())
		if err != nil {
			t.Fatalf("%+v, Prepare: %v", bad, err)
		}
		droppedChapters("Prepare", report, 2)
		if got := mustParseBytes(t, applyToBytes(t, seed, plan)); !wl.EqualChapters(got.Chapters(), dst.Chapters()) {
			t.Errorf("%+v: chapters = %+v, want the destination's own %+v", bad, got.Chapters(), dst.Chapters())
		}
	}
	text := src.Transfer().SetChapters(wl.Chapter{Start: 0, Title: "a\x00"})
	for _, opts := range [][]wl.WriteOption{nil, {wl.WithAllowUnwritableDrop()}} {
		_, report, err := text.Prepare(dst, opts...)
		if err != nil {
			t.Fatalf("unwritable text: %v", err)
		}
		droppedChapters("unwritable text", report, 1)
	}
}

// setKeys sets n keys of the edit's own.
func setKeys(ed *wl.Editor, n int) {
	for i := range n {
		ed.Set(tag.Key("K"+strconv.Itoa(i)), "v")
	}
}

// Every refusal a codec's plan raises for one item of an edit is in one of three classes: the
// unwritable drop's, the unsupported drop's, or a limit of the whole tag or a file too damaged
// to take the item, which stays a refusal under both options.
func TestCodecRefusalsUnderBothDropOptions(t *testing.T) {
	read := func(path string) func(*testing.T) []byte {
		return func(t *testing.T) []byte { return readFixture(t, path) }
	}
	link := wl.Picture{Type: wl.PicFrontCover, MIME: "-->", Data: []byte("https://example.com/cover.png")}
	half := strings.Repeat("a", 9<<20)
	for _, c := range []struct {
		name    string
		src     func(*testing.T) []byte
		edit    func(*wl.Editor)
		opts    []wl.WriteOption
		refused error
		// dropped: under both options the item goes with one warning of code. Else it is refused still.
		dropped bool
		code    wl.WarningCode
	}{
		{name: "MP4, a cover its atom cannot label", src: read("../testdata/notags.m4a"), refused: waxerr.ErrUnsupportedTag,
			edit:    func(ed *wl.Editor) { ed.AddPicture(wl.Picture{Type: wl.PicFrontCover, Data: testfile.GIF()}) },
			dropped: true, code: wl.WarnPictureUnsupported},
		{name: "WavPack, a link picture", src: read("../testdata/notags.wv"), refused: waxerr.ErrUnsupportedTag,
			edit: func(ed *wl.Editor) { ed.AddPicture(link) }, opts: []wl.WriteOption{wl.WithUnrecognizedPictures()},
			dropped: true, code: wl.WarnPictureUnsupported},
		{name: "Matroska, a picture that is no image", src: read("../testdata/notags.mka"), refused: waxerr.ErrUnsupportedTag,
			edit: func(ed *wl.Editor) { ed.AddPicture(link) }, opts: []wl.WriteOption{wl.WithUnrecognizedPictures()},
			dropped: true, code: wl.WarnPictureUnsupported},
		{name: "WebM, a cover", src: read("../testdata/sample.webm"), refused: waxerr.ErrUnsupportedTag,
			edit:    func(ed *wl.Editor) { ed.AddPicture(wl.Picture{Type: wl.PicFrontCover, Data: testfile.PNG()}) },
			dropped: true, code: wl.WarnPictureUnsupported},
		{name: "WavPack, a second picture of a slot", src: read("../testdata/notags.wv"), refused: waxerr.ErrUnsupportedTag,
			edit: func(ed *wl.Editor) {
				ed.AddPicture(wl.Picture{Type: wl.PicFrontCover, Data: testfile.PNG()}).AddPicture(wl.Picture{Type: wl.PicFrontCover, Data: testfile.JPEG()})
			},
			dropped: true, code: wl.WarnPictureUnsupported},
		{name: "Musepack, a chapter change", src: read("../testdata/chapters.mpc"), refused: waxerr.ErrUnsupportedTag,
			edit:    func(ed *wl.Editor) { ed.SetChapters(wl.Chapter{Start: 0, Title: "new"}) },
			dropped: true, code: wl.WarnChaptersUnsupported},

		{name: "FLAC, more comments than a reader takes", src: read("../testdata/notags.flac"), refused: waxerr.ErrContentTooLarge,
			edit: func(ed *wl.Editor) { ed.Set(tag.Comment, numberedValues(100001)...) }},
		{name: "FLAC, a comment block of values that each fit", src: read("../testdata/notags.flac"), refused: waxerr.ErrContentTooLarge,
			edit: func(ed *wl.Editor) { ed.Set(tag.Artist, half).Set(tag.Album, half) }},
		{name: "WavPack, a tag of values that each fit", src: read("../testdata/notags.wv"), refused: waxerr.ErrContentTooLarge,
			edit: func(ed *wl.Editor) { ed.Set(tag.Artist, half).Set(tag.Album, half) }},
		{name: "WavPack, a tag of pictures that each fit", src: read("../testdata/notags.wv"), refused: waxerr.ErrContentTooLarge,
			edit: func(ed *wl.Editor) {
				ed.AddPicture(wl.Picture{Type: wl.PicFrontCover, Data: bigPNG(9 << 20)}).AddPicture(wl.Picture{Type: wl.PicBackCover, Data: bigPNG(9<<20 + 1)})
			}},
		{name: "MP4, an item of values that each fit", src: read("../testdata/notags.m4a"), refused: waxerr.ErrContentTooLarge,
			edit: func(ed *wl.Editor) { ed.Set(tag.Artist, strings.Repeat("a", 40<<10), strings.Repeat("b", 40<<10)) }, opts: smallItems()},
		{name: "MP3, more frames than a reader takes", src: read("../testdata/notags.mp3"), refused: waxerr.ErrContentTooLarge,
			edit: func(ed *wl.Editor) { setKeys(ed, 100001) }},
		{name: "WavPack, more items than a reader takes", src: read("../testdata/notags.wv"), refused: waxerr.ErrContentTooLarge,
			edit: func(ed *wl.Editor) { setKeys(ed, 1<<16+1) }},
		{name: "Matroska, a title in a file with no Info element", refused: waxerr.ErrUnsupportedTag,
			src: func(*testing.T) []byte {
				return testfile.Matroska("matroska", "", testfile.El(testfile.IDTags, testfile.El(testfile.IDTag, concat(
					testfile.El(testfile.IDTargets, testfile.Uint(testfile.IDTgtTypeVal, 50)), testfile.SimpleTag("ARTIST", "A")))))
			},
			edit: func(ed *wl.Editor) { ed.Set(tag.Title, "new") }},
	} {
		t.Run(c.name, func(t *testing.T) {
			src := c.src(t)
			prepare := func(opts ...wl.WriteOption) (*wl.Plan, error) {
				ed := mustParseBytes(t, src).Edit()
				c.edit(ed)
				return ed.Prepare(append(slices.Clone(c.opts), opts...)...)
			}
			if _, err := prepare(); !errors.Is(err, c.refused) {
				t.Errorf("without the options: %v, want %v", err, c.refused)
			}
			plan, err := prepare(wl.WithAllowUnwritableDrop(), wl.WithAllowUnsupportedDrop())
			switch {
			case !c.dropped:
				if !errors.Is(err, c.refused) {
					t.Errorf("under both drop options: %v, want it refused still with %v", err, c.refused)
				}
			case err != nil:
				t.Errorf("under both drop options: %v, want the item dropped", err)
			case countWarning(plan.Report().Warnings, c.code) != 1:
				t.Errorf("under both drop options: warnings %v, want one %s", plan.Report().Warnings, c.code)
			}
		})
	}
}

package waxlabel_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	wl "github.com/colespringer/waxlabel"
	"github.com/colespringer/waxlabel/internal/testfile"
	"github.com/colespringer/waxlabel/tag"
)

// gstTrackTags is what GStreamer makes of a tagged FLAC, its tags and cover in the sound track's own
// udta and an empty ilst in the movie's; mp4mux with faststart=true and qtmux write them alike. In an
// ubuntu:24.04 container (GStreamer 1.24.2):
//
//	ffmpeg -f lavfi -i sine=f=440:r=44100:d=0.7 -ac 2 src.wav
//	ffmpeg -f lavfi -i testsrc2=s=64x64:d=1 -frames:v 1 -q:v 8 cover.jpg
//	flac --picture=cover.jpg -T TITLE=Song -T ARTIST=Band -T ALBUM=Record -T TRACKNUMBER=3 -T DATE=2021 -o src.flac src.wav
//	gst-launch-1.0 filesrc location=src.flac ! decodebin ! audioconvert ! avenc_aac bitrate=64000 ! aacparse ! mp4mux ! filesink location=out.m4a
const gstTrackTags = "../testdata/gst-trak-tags.m4a"

// mp4Store is a meta with an iTunes store of items.
func mp4Store(items ...[]byte) []byte {
	return testfile.MP4Meta(testfile.MP4HdlrMdir(), testfile.MP4Ilst(items...))
}

// mp4TrackCover is a cover no other bytes of the files here hold.
var mp4TrackCover = slices.Concat(testfile.JPEG(), bytes.Repeat([]byte{0x5A}, 300))

// mp4TrackItems are the items of a sound track's store as mp4mux orders them, the cover last.
func mp4TrackItems() [][]byte {
	return [][]byte{testfile.MP4Text("\xa9ART", "Track Artist"), testfile.MP4Text("\xa9nam", "Track Title"),
		testfile.MP4Atom("covr", testfile.MP4Data(13, mp4TrackCover))}
}

// mp4GstFile is a file as mp4mux lays it out: the store in the sound track, the movie's ilst empty.
func mp4GstFile(moovFirst bool, movieItems ...[]byte) []byte {
	return testfile.MP4TrackStoreFile(moovFirst, mp4Store(mp4TrackItems()...), testfile.MP4Atom("udta", mp4Store(movieItems...)))
}

// A file cut inside its sound track's own udta, behind the track's media, reads its samples and the
// items wholly ahead of the cut, and is read-only; cut inside the track's media, it is refused.
func TestMP4CutInTheTracksUdta(t *testing.T) {
	data := mp4GstFile(false)
	udta, _ := mp4BoxAt(t, data, "moov", "trak", "udta")
	_, trakEnd := mp4BoxAt(t, data, "moov", "trak")
	_, art := mp4BoxAt(t, data, "moov", "trak", "udta", "meta", "ilst", "\xa9ART")
	_, nam := mp4BoxAt(t, data, "moov", "trak", "udta", "meta", "ilst", "\xa9nam")
	for cut := udta; cut < trakEnd; cut++ {
		doc := mp4CutRead(t, data[:cut], 44100)
		artist, _ := doc.Get(tag.Artist)
		if got, want := len(artist) == 1, art <= cut; got != want {
			t.Errorf("cut at %d: artist read %v, want %v", cut, got, want)
		}
		if got, want := doc.Fields().Title != "", nam <= cut; got != want {
			t.Errorf("cut at %d: title read %v, want %v", cut, got, want)
		}
		if n := len(doc.Pictures()); n != 0 {
			t.Errorf("cut at %d: %d pictures from a cut cover", cut, n)
		}
		if n := countWarnings(doc, wl.WarnTruncatedAudio); n != 1 || hasWarning(doc, wl.WarnNoAudioFrames) {
			t.Errorf("cut at %d: warnings %v, want one truncated-audio", cut, doc.Warnings())
		}
	}
	covr, _ := mp4BoxAt(t, data, "moov", "trak", "udta", "meta", "ilst", "covr")
	if got := warningText(mustParseBytes(t, data[:covr+50]), wl.WarnTruncatedAudio); len(got) != 1 || !strings.Contains(got[0], "moov.trak.udta.meta.ilst.covr") {
		t.Errorf("truncated-audio warnings %q, want the cover named", got)
	}
	stsz, stszEnd := mp4BoxAt(t, data, "moov", "trak", "mdia", "minf", "stbl", "stsz")
	for cut := stsz + 1; cut < stszEnd; cut++ {
		if _, err := wl.Parse(t.Context(), wl.BytesSource(data[:cut])); err == nil || !strings.Contains(err.Error(), "before the sound track's boxes are whole") {
			t.Errorf("cut at %d, in the sample sizes: %v, want it refused", cut, err)
		}
	}
	// The real file, cut in its cover.
	real := readFixture(t, gstTrackTags)
	covr, _ = mp4BoxAt(t, real, "moov", "trak", "udta", "meta", "ilst", "covr")
	doc := mp4CutRead(t, real[:covr+500], mustParseBytes(t, real).Properties().First().TotalSamples)
	if f := doc.Fields(); f.Title != "Song" || f.Album != "Record" || len(doc.Pictures()) != 0 {
		t.Errorf("title %q, album %q, %d pictures; want the items ahead of the cover", f.Title, f.Album, len(doc.Pictures()))
	}
}

// The store GStreamer's muxers put in the sound track is read, its values and cover for what no store
// of the movie's holds. A value the movie holds too is the movie's, the track's a family beside it.
func TestMP4TrackStoreIsRead(t *testing.T) {
	doc := mustParseFile(t, gstTrackTags)
	if f := doc.Fields(); f.Title != "Song" || f.Album != "Record" || !slices.Equal(f.Artists, []string{"Band"}) || f.TrackNumber != 3 {
		t.Errorf("fields %+v, want the tags of the FLAC it was made from", f)
	}
	if pics := doc.Pictures(); len(pics) != 1 || pics[0].MIME != "image/jpeg" {
		t.Errorf("%d pictures, want the cover", len(pics))
	}
	if got := nativeSize(doc, "moov.trak.udta.meta.ilst"); got <= 0 {
		t.Errorf("native view %+v, want the track's store", doc.Native().Describe())
	}

	movieCover := testfile.MP4Atom("covr", testfile.MP4Data(14, testfile.PNG()))
	doc = mustParseBytes(t, mp4GstFile(true, testfile.MP4Text("\xa9nam", "Movie Title"), movieCover))
	if f := doc.Fields(); f.Title != "Movie Title" || !slices.Equal(f.Artists, []string{"Track Artist"}) {
		t.Errorf("title %q, artists %v; want the movie's title and the track's artist", f.Title, f.Artists)
	}
	if pics := doc.Pictures(); len(pics) != 1 || !bytes.Equal(pics[0].Data, testfile.PNG()) {
		t.Errorf("%d pictures, want the movie's cover alone", len(pics))
	}
	if !hasLintCode(doc, "conflicting-families") || !slices.ContainsFunc(doc.Families(), func(f wl.FamilyValue) bool {
		return f.Key == tag.Title && !f.Selected && slices.Equal(f.Values, []string{"Track Title"})
	}) {
		t.Errorf("the track's title does not show as a conflicting family: %+v", doc.Families())
	}
}

// mp4TrackEdit applies edit to data and checks what every write leaves of the track's store: its tags
// in the movie's, nothing of it in the track, the audio and its digest in place, and no more to write.
func mp4TrackEdit(t *testing.T, data []byte, opts []wl.WriteOption, edit func(*wl.Editor)) (*wl.Document, []byte) {
	t.Helper()
	ed := mustParseBytes(t, data).Edit()
	edit(ed)
	plan, err := ed.Prepare(append(opts, wl.WithVerifyEssence())...)
	if err != nil {
		t.Fatal(err)
	}
	out := applyToBytes(t, data, plan)
	re := mustParseBytes(t, out)
	if ops := plan.Report().Operations; !slices.Contains(ops, "track-level tags moved to the movie's store") {
		t.Errorf("operations %q, want the move named", ops)
	}
	if w, ok := warningFor(plan, wl.WarnDuplicateTagBlockDropped); ok {
		t.Errorf("warning %q for a store the movie's does not disagree with", w.Message)
	}
	trak, trakEnd := mp4BoxAt(t, out, "moov", "trak")
	if i := bytes.Index(out[trak:trakEnd], []byte("ilst")); i >= 0 {
		t.Error("the track still holds a store")
	}
	if !essenceOf(t, out).Equal(essenceOf(t, data)) {
		t.Error("the digest changed")
	}
	if got, want := re.Properties().First(), mustParseBytes(t, data).Properties().First(); got != want {
		t.Errorf("properties %+v, want %+v", got, want)
	}
	if codes := re.Lint(); slices.ContainsFunc(codes, func(f wl.Finding) bool { return f.Severity >= wl.LintWarning }) {
		t.Errorf("lint after the edit: %v", codes)
	}
	again := re.Edit()
	edit(again)
	if p, err := again.Prepare(opts...); err != nil || !p.IsNoOp() {
		t.Errorf("the same edit again: no-op %v, %v", p != nil && p.IsNoOp(), err)
	}
	return re, out
}

// A write moves the track's tags to the movie's store, whatever it edits: nothing of an old value or a
// second copy of the cover stays, and what the edit leaves alone reads as before.
func TestMP4TrackStoreMovesOnWrite(t *testing.T) {
	jpeg := func(pics []wl.Picture) bool { return len(pics) == 1 && bytes.Equal(pics[0].Data, mp4TrackCover) }
	foreign := testfile.MP4Atom("keyw", testfile.MP4Data(1, []byte("kept words")))
	sibling := testfile.MP4Atom("XTRA", []byte("a udta sibling"))
	files := map[string][]byte{
		"moov last":         mp4GstFile(false),
		"moov first":        mp4GstFile(true),
		"no movie store":    testfile.MP4TrackStoreFile(true, mp4Store(mp4TrackItems()...)),
		"beside a sibling":  testfile.MP4TrackStoreFile(true, slices.Concat(sibling, mp4Store(mp4TrackItems()...)), testfile.MP4Atom("udta", mp4Store())),
		"an item of no key": testfile.MP4TrackStoreFile(true, mp4Store(append(mp4TrackItems(), foreign)...), testfile.MP4Atom("udta", mp4Store())),
	}
	for name, data := range files {
		t.Run(name, func(t *testing.T) {
			for _, c := range []struct {
				name   string
				opts   []wl.WriteOption
				edit   func(*wl.Editor)
				title  string
				artist []string
				cover  func([]wl.Picture) bool
			}{
				{"set a key", nil, func(e *wl.Editor) { e.Set(tag.Title, "New Title") }, "New Title", []string{"Track Artist"}, jpeg},
				{"set another", nil, func(e *wl.Editor) { e.Set(tag.Genre, "Jazz") }, "Track Title", []string{"Track Artist"}, jpeg},
				{"clear a key", nil, func(e *wl.Editor) { e.Clear(tag.Artist) }, "Track Title", nil, jpeg},
				{"replace the cover", nil, func(e *wl.Editor) {
					e.ClearPictures().AddPicture(wl.Picture{Type: wl.PicFrontCover, MIME: "image/png", Data: testfile.PNG()})
				}, "Track Title", []string{"Track Artist"}, func(p []wl.Picture) bool { return len(p) == 1 && bytes.Equal(p[0].Data, testfile.PNG()) }},
				{"clear the cover", nil, func(e *wl.Editor) { e.ClearPictures() }, "Track Title", []string{"Track Artist"},
					func(p []wl.Picture) bool { return len(p) == 0 }},
				{"chapters", nil, func(e *wl.Editor) {
					e.SetChapters(wl.Chapter{Title: "One", End: 500 * time.Millisecond}, wl.Chapter{Start: 500 * time.Millisecond, Title: "Two"})
				}, "Track Title", []string{"Track Artist"}, jpeg},
				{"padding", []wl.WriteOption{wl.WithPadding(wl.PaddingPolicy{Target: 700, Min: 700})}, func(*wl.Editor) {},
					"Track Title", []string{"Track Artist"}, jpeg},
			} {
				t.Run(c.name, func(t *testing.T) {
					re, out := mp4TrackEdit(t, data, c.opts, c.edit)
					artist, _ := re.Get(tag.Artist)
					if re.Fields().Title != c.title || !slices.Equal(artist, c.artist) || !c.cover(re.Pictures()) {
						t.Errorf("title %q, artist %q, %d pictures; want %q, %q", re.Fields().Title, artist, len(re.Pictures()), c.title, c.artist)
					}
					for value, want := range map[string]int{"Track Title": 0, "Track Artist": 0, string(mp4TrackCover): 0} {
						if value == c.title || slices.Contains(c.artist, value) || value == string(mp4TrackCover) && c.cover(mustParseBytes(t, data).Pictures()) {
							want = 1
						}
						if n := strings.Count(string(out), value); n != want {
							t.Errorf("%d copies of %.12q in the output, want %d", n, value, want)
						}
					}
					for _, kept := range [][]byte{foreign, sibling} {
						if a, b := bytes.Count(out, kept), bytes.Count(data, kept); a != b {
							t.Errorf("%.20q: %d copies, want the %d of the source", kept, a, b)
						}
					}
				})
			}
		})
	}
}

// A numeric genre asked for is written for one the track's store holds as text.
func TestMP4TrackStoreNumericGenre(t *testing.T) {
	data := testfile.MP4TrackStoreFile(true, mp4Store(append(mp4TrackItems(), testfile.MP4Text("\xa9gen", "Rock"))...), testfile.MP4Atom("udta", mp4Store()))
	plan, err := mustParseBytes(t, data).Edit().Prepare(wl.WithNumericGenre())
	if err != nil {
		t.Fatal(err)
	}
	out := applyToBytes(t, data, plan)
	re := mustParseBytes(t, out)
	if genres := re.Fields().Genres; !slices.Equal(genres, []string{"Rock"}) || !hasWarning(re, wl.WarnNumericGenre) || bytes.Contains(out, []byte("\xa9gen")) {
		t.Errorf("genres %q, warnings %v; want Rock, stored as a number alone", genres, re.Warnings())
	}
	if re.Fields().Title != "Track Title" || nativeSize(re, "moov.trak.udta.meta.ilst") >= 0 {
		t.Errorf("title %q; want the track's tags moved with it", re.Fields().Title)
	}
}

// Clearing a Nero chapter list, which touches no chapter track, moves them too.
func TestMP4TrackStoreMovesWithAClearedChpl(t *testing.T) {
	chpl := mp4Chpl(1, []time.Duration{0, 500 * time.Millisecond}, []string{"One", "Two"})
	data := testfile.MP4TrackStoreFile(true, mp4Store(mp4TrackItems()...), testfile.MP4Atom("udta", slices.Concat(mp4Store(), chpl)))
	if n := len(mustParseBytes(t, data).Chapters()); n != 2 {
		t.Fatalf("%d chapters, want 2", n)
	}
	re, _ := mp4TrackEdit(t, data, nil, func(e *wl.Editor) { e.ClearChapters() })
	if len(re.Chapters()) != 0 || re.Fields().Title != "Track Title" || len(re.Pictures()) != 1 {
		t.Errorf("%d chapters, title %q, %d pictures; want the tags and cover alone", len(re.Chapters()), re.Fields().Title, len(re.Pictures()))
	}
}

// A value or a cover the movie's store holds otherwise goes with the track's, which a write warns of,
// and naming the key settles it even with the value it reads.
func TestMP4TrackStoreDisagreement(t *testing.T) {
	data := mp4GstFile(true, testfile.MP4Text("\xa9nam", "Movie Title"), testfile.MP4Atom("covr", testfile.MP4Data(14, testfile.PNG())))
	doc := mustParseBytes(t, data)
	for name, edit := range map[string]func(*wl.Editor){
		"naming the key": func(e *wl.Editor) { e.Set(tag.Title, "Movie Title") },
		"another edit":   func(e *wl.Editor) { e.Set(tag.Album, "A") },
		"chapters":       func(e *wl.Editor) { e.SetChapters(wl.Chapter{Title: "One"}) },
		"a new cover": func(e *wl.Editor) {
			e.ClearPictures().AddPicture(wl.Picture{Type: wl.PicFrontCover, MIME: "image/jpeg", Data: testfile.JPEG()})
		},
	} {
		ed := doc.Edit()
		edit(ed)
		plan, err := ed.Prepare()
		if err != nil {
			t.Fatal(err)
		}
		if w, ok := warningFor(plan, wl.WarnDuplicateTagBlockDropped); !ok || !slices.Equal(w.Keys, []tag.Key{tag.Title}) || !strings.Contains(w.Message, "(TITLE, 1 picture(s))") {
			t.Errorf("%s: warning %+v, want the track's title and cover named as dropped", name, w)
		}
		out := applyToBytes(t, data, plan)
		if re := mustParseBytes(t, out); re.Fields().Title != "Movie Title" || len(re.Pictures()) != 1 || hasLintCode(re, "conflicting-families") {
			t.Errorf("%s: title %q, %d pictures, lint %v; want the movie's alone", name, re.Fields().Title, len(re.Pictures()), re.Lint())
		}
		if bytes.Contains(out, []byte("Track Title")) || bytes.Contains(out, mp4TrackCover) {
			t.Errorf("%s: the track's title or cover is still in the file", name)
		}
	}
	// A store that says what the movie's does loses nothing.
	same := mp4GstFile(true, mp4TrackItems()...)
	if plan, err := mustParseBytes(t, same).Edit().Set(tag.Album, "A").Prepare(); err != nil || planHasWarning(plan, wl.WarnDuplicateTagBlockDropped) {
		t.Errorf("a store the movie's repeats: %v, warnings %v; want none dropped", err, plan.Report().Warnings)
	}
}

// An item no key reads that both stores hold is the movie's alone once the track's moves there, and one
// the two hold otherwise is named.
func TestMP4TrackStoreItemBothStoresHold(t *testing.T) {
	items := func(value string) [][]byte {
		return [][]byte{testfile.MP4Atom("keyw", testfile.MP4Data(1, []byte(value))), mp4Freeform("org.example", "note", value)}
	}
	for value, lost := range map[string]string{"kept": "", "gone": `(1 "keyw" item(s), 1 "----:org.example:note" item(s))`} {
		data := testfile.MP4TrackStoreFile(true, mp4Store(append(mp4TrackItems(), items(value)...)...), testfile.MP4Atom("udta", mp4Store(items("kept")...)))
		for name, edit := range map[string]func(*wl.Editor){
			"a key":    func(e *wl.Editor) { e.Set(tag.Album, "A") },
			"chapters": func(e *wl.Editor) { e.SetChapters(wl.Chapter{Title: "One"}) },
		} {
			ed := mustParseBytes(t, data).Edit()
			edit(ed)
			plan, err := ed.Prepare()
			if err != nil {
				t.Fatal(err)
			}
			if w, ok := warningFor(plan, wl.WarnDuplicateTagBlockDropped); ok != (lost != "") || !strings.Contains(w.Message, lost) {
				t.Errorf("%s, the track's items %s: warning %q, want %q named", name, value, w.Message, lost)
			}
			out := applyToBytes(t, data, plan)
			if n, m := bytes.Count(out, []byte("kept")), bytes.Count(out, []byte("gone")); n != 2 || m != 0 {
				t.Errorf("%s, the track's items %s: %d values of the movie's and %d of the track's, want its two alone", name, value, n, m)
			}
			if re := mustParseBytes(t, out); re.Fields().Title != "Track Title" {
				t.Errorf("%s, the track's items %s: title %q", name, value, re.Fields().Title)
			}
		}
	}
}

// A gapless item trims the track whichever store holds it, the movie's where both do, so the edit that
// moves it leaves the length.
func TestMP4TrackStoreGaplessItem(t *testing.T) {
	smpb := func(length uint64) []byte { return mp4SMPBItem(mp4SMPB(2112, 892, length)) }
	for _, c := range []struct {
		name         string
		track, movie [][]byte
		samples      uint64
	}{
		{"the track's", [][]byte{smpb(44100)}, nil, 44100},
		{"the movie's", nil, [][]byte{smpb(44000)}, 44000},
		{"both", [][]byte{smpb(44100)}, [][]byte{smpb(44000)}, 44000},
	} {
		sizes := mp4Sizes(46)
		data := testfile.MP4MoovFirst(44100, func(at int) []byte {
			trak := testfile.MP4SoundTrack(mp4AACEntry(), testfile.MP4MdhdOf(0, 44100, 47104), nil, [][2]int{{46, 1024}}, at, sizes)
			return testfile.MP4Atom("trak", slices.Concat(trak[8:], testfile.MP4Atom("udta", mp4Store(append(mp4TrackItems(), c.track...)...))))
		}, testfile.MP4Atom("udta", mp4Store(c.movie...)), make([]byte, mp4Sum(sizes)))
		doc := mustParseBytes(t, data)
		if got := doc.Properties().First().TotalSamples; got != c.samples {
			t.Errorf("%s: %d samples, want %d", c.name, got, c.samples)
		}
		plan, err := doc.Edit().Set(tag.Title, "New Title").Prepare()
		if err != nil {
			t.Fatal(err)
		}
		out := applyToBytes(t, data, plan)
		re := mustParseBytes(t, out)
		if got, n := re.Properties().First().TotalSamples, bytes.Count(out, []byte("iTunSMPB")); got != c.samples || n != 1 || re.Fields().Title != "New Title" {
			t.Errorf("%s, after an edit: %d samples from %d items, want %d from one", c.name, got, n, c.samples)
		}
	}
}

// The movie's store keyed by an index has no place for an iTunes item, so the track's beside it is
// left alone, as one keyed so in the track is.
func TestMP4TrackStoreBesideAKeysStore(t *testing.T) {
	keyed := testfile.MP4Meta(testfile.MP4HdlrMdta(), testfile.MP4Keys("title"), testfile.MP4Ilst(testfile.MP4KeyItem(1, "Movie Title")))
	track := mp4Store(append(mp4TrackItems(), testfile.MP4Atom("keyw", testfile.MP4Data(1, []byte("words"))))...)
	data := testfile.MP4TrackStoreFile(true, track, testfile.MP4Atom("udta", keyed))
	doc := mustParseBytes(t, data)
	if f := doc.Fields(); f.Title != "Movie Title" || len(f.Artists) != 0 || len(doc.Pictures()) != 0 {
		t.Errorf("title %q, artists %q, %d pictures; want the movie's alone", f.Title, f.Artists, len(doc.Pictures()))
	}
	plan, err := doc.Edit().Set(tag.Album, "A").Prepare()
	if err != nil {
		t.Fatal(err)
	}
	out := applyToBytes(t, data, plan)
	from, to := mp4BoxAt(t, out, "moov", "trak", "udta")
	if !bytes.Equal(out[from:to], testfile.MP4Atom("udta", track)) || bytes.Count(out, []byte("keyw")) != 1 {
		t.Error("the track's store did not stay as it was")
	}
	if re := mustParseBytes(t, out); re.Fields().Title != "Movie Title" || re.Fields().Album != "A" {
		t.Errorf("fields %+v, want the movie's title and the album set", re.Fields())
	}
}

// A file no edit changes keeps its track's store: nothing named, a key named with the value the track
// alone holds, a copy onto its twin.
func TestMP4TrackStoreStaysWithoutAnEdit(t *testing.T) {
	data := mp4GstFile(true)
	doc := mustParseBytes(t, data)
	for name, edit := range map[string]func(*wl.Editor){
		"nothing": func(*wl.Editor) {}, "the artist as it reads": func(e *wl.Editor) { e.Set(tag.Artist, "Track Artist") },
	} {
		ed := doc.Edit()
		edit(ed)
		if plan, err := ed.Prepare(); err != nil || !plan.IsNoOp() {
			t.Errorf("%s: no-op %v, %v", name, plan != nil && plan.IsNoOp(), err)
		}
	}
	if plan, _, err := doc.PrepareTransfer(mustParseBytes(t, slices.Clone(data))); err != nil || !plan.IsNoOp() {
		t.Errorf("a copy onto its twin: no-op %v, %v", plan != nil && plan.IsNoOp(), err)
	}
}

// ffprobe reads the tags GStreamer wrote as the track's, and after an edit as the file's.
func TestDifferentialMP4TrackStore(t *testing.T) {
	requireTool(t, "ffprobe")
	plan, err := mustParseFile(t, gstTrackTags).Edit().Set(tag.Title, "Edited").Prepare()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "edited.m4a")
	if err := os.WriteFile(path, applyToBytes(t, readFixture(t, gstTrackTags), plan), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("ffprobe", "-v", "error", "-show_entries", "format_tags:stream=codec_type:stream_tags", "-of", "json", path).Output()
	if err != nil {
		t.Fatal(err)
	}
	var probed struct {
		Format  struct{ Tags map[string]string }
		Streams []struct {
			CodecType string `json:"codec_type"`
			Tags      map[string]string
		}
	}
	if err := json.Unmarshal(out, &probed); err != nil {
		t.Fatal(err)
	}
	if f := probed.Format.Tags; f["title"] != "Edited" || f["artist"] != "Band" || f["album"] != "Record" {
		t.Errorf("format tags %v, want the title set and GStreamer's artist and album", f)
	}
	covers := 0
	for _, s := range probed.Streams {
		if s.Tags["title"] != "" || s.Tags["artist"] != "" {
			t.Errorf("a stream still holds tags: %v", s.Tags)
		}
		if s.CodecType == "video" {
			covers++
		}
	}
	if covers != 1 {
		t.Errorf("%d cover streams, want 1: %s", covers, fmt.Sprint(probed))
	}
}

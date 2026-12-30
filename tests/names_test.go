package waxlabel_test

import (
	"cmp"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	wl "github.com/colespringer/waxlabel"
	"github.com/colespringer/waxlabel/internal/testfile"
	"github.com/colespringer/waxlabel/tag"
)

// nameRow is family's name table row for name in store, if it has one.
func nameRow(family wl.Family, store, name string) (wl.NameMapping, bool) {
	for _, r := range wl.NameTable(family) {
		if r.Store == store && r.Name == name {
			return r, true
		}
	}
	return wl.NameMapping{}, false
}

// storeFiles builds, by family and store, a file holding a name with a value.
func storeFiles(t *testing.T) map[wl.Family]map[string]func(name, value string) []byte {
	return map[wl.Family]map[string]func(name, value string) []byte{
		wl.FamilyMP4: {
			"atom":     func(n, v string) []byte { return testfile.MP4Tagged(testfile.MP4Text(n, v)) },
			"freeform": func(n, v string) []byte { return testfile.MP4Tagged(mp4Freeform("com.apple.iTunes", n, v)) },
			"keys":     func(n, v string) []byte { return testfile.MP4MdtaFile([]string{n}, []string{v}) },
			"udta": func(n, v string) []byte {
				return testfile.MP4AssembleUdta(mp4UdtaText(n, mp4QTTextEntry(langUnd, v)))
			},
		},
		wl.FamilyID3v2: {
			"frame": func(n, v string) []byte { return mp3WithFrames(t, testfile.TextFrame(4, n, v)) },
			"TXXX":  func(n, v string) []byte { return mp3WithFrames(t, txxxFrame(4, n, v)) },
			"TIPL": func(n, v string) []byte {
				return mp3WithFrames(t, testfile.ID3Frame(4, "TIPL", concat([]byte{3}, []byte(n), []byte{0}, []byte(v))))
			},
			"UFID": func(n, v string) []byte {
				return mp3WithFrames(t, testfile.ID3Frame(4, "UFID", concat([]byte(n), []byte{0}, []byte(v))))
			},
		},
		wl.FamilyAPEv2: {"item": func(n, v string) []byte {
			return append(mpcSV7(100, 0), apeTagText(map[string]string{n: v})...)
		}},
		wl.FamilyASF: {"descriptor": func(n, v string) []byte {
			return asfFile(asfFileProperties(3*time.Second, 500), asfStreamProperties(0x0161, 2, 44100, 16),
				asfExtContentDescription(asfDescriptor{n, 0, asfUTF16(v)}))
		}},
		wl.FamilyVorbis: {"comment": func(n, v string) []byte { return flacWithComments(n + "=" + v) }},
		wl.FamilyRIFF: {"INFO": func(n, v string) []byte {
			return testfile.WAV(testfile.WAVFmtPCM(), testfile.WAVInfo([2]string{n, v}), testfile.WAVData(400))
		}},
		wl.FamilyAIFF: {"chunk": func(n, v string) []byte { return testfile.AIFF("AIFF", stdCOMM(), aiffText(n, v), stdSSND()) }},
		wl.FamilyMatroska: {
			"track": func(n, v string) []byte {
				return testfile.Matroska("matroska", "", testfile.El(testfile.IDTags,
					testfile.El(testfile.IDTag, testfile.El(testfile.IDTargets, nil), testfile.SimpleTag(n, v))))
			},
			// A file tagged by level: the name at level 50 with the album's TITLE, a title at 30.
			"album": func(n, v string) []byte {
				simples := [][]byte{testfile.SimpleTag(n, v)}
				if !strings.EqualFold(n, "TITLE") {
					simples = append(simples, testfile.SimpleTag("TITLE", "The Album"))
				}
				upper, _ := mkLevelTag(50, simples...)
				lower, _ := mkLevelTag(30, testfile.SimpleTag("TITLE", "Track Title"))
				return matroskaNoTitle(testfile.El(testfile.IDTags, upper, lower))
			},
		},
	}
}

// Every row of every family's name table reads as listed: a file holding the name reads the value
// it holds under the row's keys and under no other. A store's names are written by one builder,
// and a name read by a rule of its own by its own case, so a row the readers do not read as listed
// fails, as does one nothing builds (a Segment Info element the reader never reads).
func TestNameTableRowsReadAsListed(t *testing.T) {
	// A name holds marker, or pair where it is a number read with its total.
	const marker, pair = "Marker", "7/9"
	atom := func(name string, typ uint32, value []byte) []byte {
		return testfile.MP4Tagged(testfile.MP4Atom(name, testfile.MP4Data(typ, value)))
	}
	v23 := func(frames ...[]byte) []byte { return append(testfile.ID3v2(3, frames...), mp3Audio(t)...) }
	stores := storeFiles(t)
	type place struct {
		family      wl.Family
		store, name string
	}
	// ruled holds a file for each name read by a rule of its own, from data no text value spells,
	// with the values its row's keys read, in order.
	type held struct {
		file []byte
		vals [][]string
	}
	ruled := map[place]held{
		{wl.FamilyMP4, "atom", "trkn"}:    {atom("trkn", 0, []byte{0, 0, 0, 7, 0, 9, 0, 0}), [][]string{{"7"}, {"9"}}},
		{wl.FamilyMP4, "atom", "disk"}:    {atom("disk", 0, []byte{0, 0, 0, 7, 0, 9}), [][]string{{"7"}, {"9"}}},
		{wl.FamilyMP4, "atom", "gnre"}:    {atom("gnre", 0, testfile.BE16(18)), [][]string{{"Rock"}}},
		{wl.FamilyMP4, "atom", "cpil"}:    {atom("cpil", 21, []byte{1}), [][]string{{"1"}}},
		{wl.FamilyMP4, "atom", "pgap"}:    {atom("pgap", 21, []byte{1}), [][]string{{"1"}}},
		{wl.FamilyMP4, "atom", "shwm"}:    {atom("shwm", 21, []byte{1}), [][]string{{"1"}}},
		{wl.FamilyMP4, "atom", "stik"}:    {atom("stik", 21, []byte{2}), [][]string{{"2"}}},
		{wl.FamilyMP4, "atom", "rtng"}:    {atom("rtng", 21, []byte{4}), [][]string{{"4"}}},
		{wl.FamilyMP4, "atom", "tmpo"}:    {atom("tmpo", 21, testfile.BE16(120)), [][]string{{"120"}}},
		{wl.FamilyMP4, "atom", "\xa9mvi"}: {atom("\xa9mvi", 21, testfile.BE16(2)), [][]string{{"2"}}},
		{wl.FamilyMP4, "atom", "\xa9mvc"}: {atom("\xa9mvc", 21, testfile.BE16(3)), [][]string{{"3"}}},
		{wl.FamilyMP4, "atom", "tves"}:    {atom("tves", 21, testfile.BE32(5)), [][]string{{"5"}}},
		{wl.FamilyMP4, "atom", "tvsn"}:    {atom("tvsn", 21, testfile.BE32(6)), [][]string{{"6"}}},
		{wl.FamilyID3v2, "frame", "COMM"}: {mp3WithFrames(t, commFrame(4, "eng", "", marker)), [][]string{{marker}}},
		{wl.FamilyID3v2, "frame", "USLT"}: {mp3WithFrames(t, usltFrame(4, "eng", "", marker)), [][]string{{marker}}},
		{wl.FamilyID3v2, "frame", "TMCL"}: {mp3WithFrames(t, testfile.ID3Frame(4, "TMCL", []byte("\x03guitar\x00"+marker))), [][]string{{marker + " (guitar)"}}},
		{wl.FamilyID3v2, "frame", "TDAT"}: {v23(testfile.TextFrame(3, "TYER", "1999"), testfile.TextFrame(3, "TDAT", "0102")),
			[][]string{{"1999-02-01"}}},
		{wl.FamilyID3v2, "frame", "TIME"}: {v23(testfile.TextFrame(3, "TYER", "1999"), testfile.TextFrame(3, "TDAT", "0102"),
			testfile.TextFrame(3, "TIME", "1030")), [][]string{{"1999-02-01T10:30"}}},
		{wl.FamilyMatroska, "info", "Title"}: {testfile.Matroska("matroska", marker), [][]string{{marker}}},
	}
	for i := range 1 << 8 {
		f := wl.Family(i)
		for _, row := range wl.NameTable(f) {
			at := place{f, row.Store, row.Name}
			c, isRuled := ruled[at]
			delete(ruled, at)
			if !isRuled {
				build, ok := stores[f][row.Store]
				if !ok {
					t.Errorf("%s %s %q: nothing builds a file holding it", f, row.Store, row.Name)
					continue
				}
				c = held{file: build(row.Name, marker)}
				switch len(row.Keys) {
				case 1:
					c.vals = [][]string{{marker}}
				case 2:
					c.file, c.vals = build(row.Name, pair), [][]string{{"7"}, {"9"}}
				}
			}
			if len(c.vals) != len(row.Keys) {
				t.Errorf("%s %s %q: %d values for the keys %v", f, row.Store, row.Name, len(c.vals), row.Keys)
				continue
			}
			want := map[tag.Key][]string{}
			own := []string{marker}
			for j, k := range row.Keys {
				want[k] = c.vals[j]
				own = append(own, c.vals[j]...)
			}
			got := tagMap(mustParseBytes(t, c.file))
			for k, w := range want {
				if !slices.Equal(got[k], w) {
					t.Errorf("%s %s %q: reads %v under %s, listed to read %v", f, row.Store, row.Name, got[k], k, w)
				}
			}
			for k, vals := range got {
				if _, listed := want[k]; !listed && slices.ContainsFunc(vals, func(v string) bool { return slices.Contains(own, v) }) {
					t.Errorf("%s %s %q: reads %v under %s, which its row does not list", f, row.Store, row.Name, vals, k)
				}
			}
		}
	}
	for at := range ruled {
		t.Errorf("%s %s %q: a file for a name no row lists", at.family, at.store, at.name)
	}
}

// NameTable gives each call rows of its own, sorted by store then name and naming their family.
// Every family a reader maps has rows; ID3v1, whose fields have no names, and any other family
// have none.
func TestNameTableRowsAreTheCallers(t *testing.T) {
	mapped := []wl.Family{wl.FamilyVorbis, wl.FamilyID3v2, wl.FamilyAPEv2, wl.FamilyMP4,
		wl.FamilyRIFF, wl.FamilyMatroska, wl.FamilyAIFF, wl.FamilyASF}
	for i := range 1 << 8 {
		f := wl.Family(i)
		rows := wl.NameTable(f)
		if slices.Contains(mapped, f) != (len(rows) > 0) {
			t.Errorf("%s: %d rows", f, len(rows))
		}
		if !slices.IsSortedFunc(rows, func(a, b wl.NameMapping) int {
			return cmp.Or(cmp.Compare(a.Store, b.Store), cmp.Compare(a.Name, b.Name))
		}) {
			t.Errorf("%s: rows are not sorted by store then name", f)
		}
		for _, r := range rows {
			if r.Family != f {
				t.Errorf("%s: row %s %q names family %s", f, r.Store, r.Name, r.Family)
			}
		}
	}
	if rows := wl.NameTable(wl.FamilyID3v1); rows != nil {
		t.Errorf("id3v1: rows %v, want none", rows)
	}

	mine := wl.NameTable(wl.FamilyMP4)
	i := slices.IndexFunc(mine, func(r wl.NameMapping) bool { return r.Store == "atom" && r.Name == "trkn" })
	if i < 0 {
		t.Fatal("no trkn row")
	}
	mine[i].Keys[0], mine[i].Name = tag.Title, "mine"
	if row, ok := nameRow(wl.FamilyMP4, "atom", "trkn"); !ok || !slices.Equal(row.Keys, []tag.Key{tag.TrackNumber, tag.TrackTotal}) {
		t.Errorf("a caller's edit of its rows reached the next call: trkn lists %v", row.Keys)
	}
	doc := mustParseBytes(t, testfile.MP4Tagged(testfile.MP4Atom("trkn", testfile.MP4Data(0, []byte{0, 0, 0, 3}))))
	if got := tagMap(doc); !maps.EqualFunc(got, map[tag.Key][]string{tag.TrackNumber: {"3"}}, slices.Equal[[]string]) {
		t.Errorf("a caller's edit of its rows reached the reader: trkn reads %v", got)
	}
}

// A store of free names reads what no row lists, as NameTable says: the alias spellings and any
// name that is itself a key, in any case where it says so; keys folds any name, descriptor looks
// past a slash, frame reads a T frame by its ID. A name kept for chapters, synced lyrics or a
// picture reads as no key, under a row with no Keys where it is no pattern, as does a Matroska
// statistics name.
func TestFreeNameStoresReadBeyondTheirRows(t *testing.T) {
	files := storeFiles(t)
	family := map[string]wl.Family{"freeform": wl.FamilyMP4, "keys": wl.FamilyMP4, "frame": wl.FamilyID3v2,
		"TXXX": wl.FamilyID3v2, "TIPL": wl.FamilyID3v2, "item": wl.FamilyAPEv2, "descriptor": wl.FamilyASF,
		"comment": wl.FamilyVorbis, "track": wl.FamilyMatroska}
	cases := []struct {
		store, name string
		key         tag.Key // "" where the name reads as none
		row         string  // the row listing the name, where one must
	}{
		{"freeform", "date", tag.RecordingDate, ""},
		{"freeform", "MOOD", "MOOD", ""},
		{"freeform", "Mood", "", ""},
		{"freeform", "musicbrainz track id", tag.MBRecordingID, ""},
		{"keys", "com.apple.quicktime.title", tag.Title, ""},
		{"keys", "Date", tag.RecordingDate, ""},
		{"keys", "org.example.thing", "ORG.EXAMPLE.THING", ""},
		{"keys", "Software", "SOFTWARE", ""}, // a row, software, matches only as spelled
		{"frame", "TFOO", "TFOO", ""},
		{"TXXX", "date", tag.RecordingDate, ""},
		{"TXXX", "mood", "MOOD", ""},
		{"TXXX", "acoustid id", tag.AcoustID, ""},
		{"TIPL", "PRODUCER", tag.Producer, ""},
		{"TIPL", "guitar", tag.Performer, ""},
		{"item", "date", tag.RecordingDate, ""},
		{"item", "mood", "MOOD", ""},
		{"item", "ALBUM ARTIST", tag.AlbumArtist, ""},
		{"descriptor", "WM/Mood", "MOOD", ""},
		{"descriptor", "Foo/date", tag.RecordingDate, ""},
		{"descriptor", "WM/ALBUMTITLE", tag.Album, ""},
		{"comment", "date", tag.RecordingDate, ""},
		{"comment", "mood", "MOOD", ""},
		{"track", "part_number", tag.TrackNumber, ""},
		{"track", "mood", "MOOD", ""},
		{"track", "_STATISTICS_TAGS", "", ""},
		{"comment", "CHAPTER001", "", ""},
		{"comment", "chapter002name", "", ""},
		{"comment", "SYNCEDLYRICS", "", "SYNCEDLYRICS"},
		{"comment", "metadata_block_picture", "", "METADATA_BLOCK_PICTURE"},
		{"descriptor", "WM/Picture", "", "wm/picture"},
		{"keys", "covr", "", "covr"},
		{"keys", "com.apple.quicktime.artwork", "", ""},
		{"keys", "com.apple.quicktime.covr", "COVR", ""}, // only a bare covr holds a picture
	}
	for _, c := range cases {
		want := map[tag.Key][]string{}
		var rowKeys []tag.Key
		if c.key != "" {
			want[c.key], rowKeys = []string{"v"}, []tag.Key{c.key}
		}
		if c.key == tag.Performer {
			want[c.key] = []string{"v (" + c.name + ")"} // the function is the credit's role
		}
		file := files[family[c.store]][c.store](c.name, "v")
		if got := tagMap(mustParseBytes(t, file)); !maps.EqualFunc(got, want, slices.Equal[[]string]) {
			t.Errorf("%s %q: reads %v, want %v", c.store, c.name, got, want)
		}
		if c.row == "" {
			continue
		}
		if row, ok := nameRow(family[c.store], c.store, c.row); !ok || !slices.Equal(row.Keys, rowKeys) {
			t.Errorf("%s %q: row %q is %v (listed %v), want one reading %v", c.store, c.name, c.row, row.Keys, ok, rowKeys)
		}
	}
}

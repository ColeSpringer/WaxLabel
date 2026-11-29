package waxlabel_test

import (
	"encoding/json"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	wl "github.com/colespringer/waxlabel"
	"github.com/colespringer/waxlabel/internal/core"
	"github.com/colespringer/waxlabel/internal/testfile"
	"github.com/colespringer/waxlabel/tag"
)

// A native key the canonical vocabulary cannot represent is preserved on disk but never reaches the
// tag set, so without a warning it is absent from dump, lint and diff while copy reports a lossless
// carry. Every format that holds string keys must warn, and give the name whole as data: the
// message elides a long one and escapes a control byte. The lint finding equals the literal a
// caller builds with NewNameList.
func TestUnprojectableKeyReportedEverywhere(t *testing.T) {
	for _, tc := range []struct {
		name string
		data func(t *testing.T, key string) []byte
	}{
		{"vorbis comment", func(t *testing.T, key string) []byte {
			return testfile.TaggedFLAC("ref", key+"=calm", "TITLE=Song")
		}},
		{"apev2 item", func(t *testing.T, key string) []byte {
			return wavPackWithAPE(t, [2]string{key, "calm"}, [2]string{"Title", "Song"})
		}},
		{"id3 txxx description", func(t *testing.T, key string) []byte {
			return mp3WithFrames(t, txxxFrame(4, key, "calm"), testfile.TextFrame(4, "TIT2", "Song"))
		}},
		{"mp4 freeform", func(t *testing.T, key string) []byte {
			return testfile.MP4Tagged(mp4Freeform("com.apple.iTunes", key, "calm"), testfile.MP4Text("\xa9nam", "Song"))
		}},
		{"matroska simpletag", func(t *testing.T, key string) []byte {
			return testfile.Matroska("matroska", "Song", testfile.El(testfile.IDTags, testfile.TagGroup(0, testfile.SimpleTag(key, "calm"))))
		}},
		{"asf descriptor", func(t *testing.T, key string) []byte {
			return asfFile(asfFileProperties(time.Second, 0), asfStreamProperties(0x0161, 2, 44100, 16),
				asfContentDescription("Song", "", "", "", ""), asfExtContentDescription(asfDescriptor{key, 0, asfUTF16("calm")}))
		}},
	} {
		for _, k := range []struct{ shape, key string }{
			{"short", "MOOD~X"}, {"long", "MOOD~" + strings.Repeat("X", 100)}, {"control byte", "MOOD~\x01X"},
		} {
			t.Run(tc.name+" "+k.shape, func(t *testing.T) {
				doc := mustParseBytes(t, tc.data(t, k.key))
				var warned []wl.Warning
				for _, w := range doc.Warnings() {
					if w.Code == wl.WarnInvalidTagKey {
						warned = append(warned, w)
					}
				}
				if len(warned) != 1 {
					t.Fatalf("want one invalid-tag-key warning; warnings = %v", doc.Warnings())
				}
				if w := warned[0]; !strings.Contains(w.Message, "MOOD~") || !slices.Equal(w.NativeNames, []string{k.key}) || len(w.Keys) != 0 {
					t.Errorf("warning %q names %q keys %v, want the name whole and no key", w.Message, w.NativeNames, w.Keys)
				}
				var linted []wl.Finding
				for _, f := range doc.Lint() {
					if f.Code == "invalid-tag-key" {
						linted = append(linted, f)
					}
				}
				want := wl.Finding{Severity: wl.LintWarning, Code: "invalid-tag-key", Message: warned[0].Message, NativeNames: wl.NewNameList(k.key)}
				if len(linted) != 1 || linted[0] != want {
					t.Errorf("lint findings %#v, want one equal to %#v", linted, want)
				}
				// The value the file can represent still projects: the warning is scoped to the
				// key that failed.
				if doc.Fields().Title != "Song" {
					t.Errorf("title = %q, want Song", doc.Fields().Title)
				}
			})
		}
	}
}

// An MP4 keys item that holds no text shows under no key. Where its name reads as a known key, the
// warning names that key too; Apple's rating reads as none.
func TestMP4HiddenKeyIsNamed(t *testing.T) {
	float := testfile.MP4Data(23, []byte{0x40, 0xA0, 0, 0})
	data := testfile.MP4Assemble(testfile.MP4HdlrMdta(),
		testfile.MP4Keys("com.apple.quicktime.rating.user", "com.apple.quicktime.title"),
		testfile.MP4Ilst(testfile.MP4KeyItemData(1, float), testfile.MP4KeyItemData(2, float)))
	var got []wl.Warning
	for _, w := range mustParseBytes(t, data).Warnings() {
		if w.Code == wl.WarnInvalidTagKey {
			got = append(got, w)
		}
	}
	if len(got) != 2 || len(got[0].Keys) != 0 || !slices.Equal(got[0].NativeNames, []string{"com.apple.quicktime.rating.user"}) ||
		!slices.Equal(got[1].Keys, []tag.Key{tag.Title}) || !slices.Equal(got[1].NativeNames, []string{"com.apple.quicktime.title"}) {
		t.Errorf("invalid-tag-key warnings = %+v, want the rating keyless and the title under TITLE, each named", got)
	}
}

// One warning reports the APE items whose names the specification does not allow. Its message
// names the first; NativeNames holds each name once, and lint carries them.
func TestAPEItemNamesOutsideSpecAllNamed(t *testing.T) {
	long := strings.Repeat("Z", 300)
	doc := mustParseBytes(t, wavPackWithAPE(t,
		[2]string{"A", "1"}, [2]string{long, "2"}, [2]string{"Title", "Song"}, [2]string{"A", "3"}, [2]string{"B", "4"}))
	want := []string{"A", long, "B"}
	var named []wl.Warning
	for _, w := range doc.Warnings() {
		if w.Code == wl.WarnMalformedTagEntry && strings.Contains(w.Message, "APE item name") {
			named = append(named, w)
		}
	}
	if len(named) != 1 || !strings.Contains(named[0].Message, "(and 3 more)") || !slices.Equal(named[0].NativeNames, want) ||
		!slices.Equal(named[0].Keys, []tag.Key{"A", tag.Key(long), "B"}) {
		t.Fatalf("item-name warnings = %+v, want one naming %q", named, want)
	}
	if !slices.ContainsFunc(doc.Lint(), func(f wl.Finding) bool {
		return f.Code == "malformed-tag-entry" && slices.Equal(f.NativeNames.Names(), want)
	}) {
		t.Errorf("lint does not name the items: %+v", doc.Lint())
	}
}

// Frames with a non-standard ID are reported in one warning that names each ID once, in its
// message as in NativeNames.
func TestID3NonStandardFrameIDsNamed(t *testing.T) {
	doc := mustParseBytes(t, mp3WithFrames(t, testfile.TextFrame(4, "Tlow", "a"), testfile.TextFrame(4, "abcd", "b"),
		testfile.TextFrame(4, "Tlow", "c"), testfile.TextFrame(4, "TIT2", "Song")))
	var got []wl.Warning
	for _, w := range doc.Warnings() {
		if w.Code == wl.WarnMalformedTagEntry && strings.Contains(w.Message, "non-standard ID") {
			got = append(got, w)
		}
	}
	if len(got) != 1 || !slices.Equal(got[0].NativeNames, []string{"Tlow", "abcd"}) || !strings.Contains(got[0].Message, `("Tlow", "abcd")`) {
		t.Errorf("non-standard ID warnings = %+v, want one naming Tlow and abcd once each", got)
	}
}

// The chapter and synced-lyrics comments FLAC and Ogg read nothing from, and those read with a
// substitution, are reported once per kind; each warning names its comments in file order, once each.
func TestVorbisOwnedCommentsNamed(t *testing.T) {
	doc := mustParseBytes(t, testfile.TaggedFLAC("ref",
		"CHAPTER002=00:00:05.000", "CHAPTER002NAME=caf\xe9", "CHAPTER001=00:00:01.000", "CHAPTER001NAME=na\xefve",
		"CHAPTER003=garbage", "chapter004NAME=Orphan", "CHAPTER003=junk",
		"SYNCEDLYRICS=[00:01.00]caf\xe9", "syncedlyrics=no timed lines"))
	for _, c := range []struct {
		code  wl.WarningCode
		about string
		want  []string
	}{
		{wl.WarnMalformedTagEntry, "as a chapter", []string{"CHAPTER003", "chapter004NAME"}},
		{wl.WarnMalformedTagEntry, "as synced lyrics", []string{"syncedlyrics"}},
		{wl.WarnInvalidText, "CHAPTER002NAME", []string{"CHAPTER002NAME", "CHAPTER001NAME"}},
		{wl.WarnInvalidText, "SYNCEDLYRICS", []string{"SYNCEDLYRICS"}},
	} {
		var got [][]string
		for _, w := range doc.Warnings() {
			if w.Code == c.code && strings.Contains(w.Message, c.about) {
				got = append(got, w.NativeNames)
			}
		}
		if len(got) != 1 || !slices.Equal(got[0], c.want) {
			t.Errorf("%v warnings about %q name %q, want one naming %q; warnings = %v", c.code, c.about, got, c.want, doc.Warnings())
		}
	}
}

// A warning about a field the file holds names it as the file does, where the message spells it the
// format's way (a picture comment, descriptor or item in any case), shows it as text (a QuickTime
// atom's (c)), or quotes a frame or chunk ID; an ID3v2.2 frame goes by the ID the native frame list
// shows, and an ID the frame walk cannot read by its bytes. One about padding, or about a chunk that
// is no text field (any WAV chunk), names no field.
func TestWarningsNameTheFieldsTheyAreAbout(t *testing.T) {
	title := testfile.TextFrame(4, "TIT2", "Song")
	nam := func(text string) []byte { return mp4UdtaText("\xa9nam", mp4QTTextEntry(langUnd, text)) }
	sylt := func(format, content byte) []byte {
		return testfile.ID3Frame(4, "SYLT", slices.Concat([]byte{0}, []byte("eng"), []byte{format, content, 0}, []byte("line\x00"), testfile.BE32(1000)))
	}
	// aiffChunk is an AIFF whose last chunk, id, declares size bytes and holds five.
	aiffChunk := func(id string, size uint32) []byte {
		return testfile.AIFF("AIFF", testfile.COMM(2, 100, 16, 44100), slices.Concat([]byte(id), testfile.BE32(int(size)), []byte("Title")))
	}
	for _, tc := range []struct {
		name  string
		data  []byte
		code  wl.WarningCode
		about string // a part of the message, where the file draws other warnings of the code
		want  []string
	}{
		{"ape cover item", append(readFixture(t, "../testdata/notags.wv"), apeTagBinaryItem("Cover Art (Front)", []byte("cover.png"))...),
			wl.WarnInvalidPicture, "", []string{"Cover Art (Front)"}},
		{"mp4 udta text atoms", testfile.MP4AssembleUdta(nam("First"), nam("Second")), wl.WarnDuplicateTagBlock, "", []string{"\xa9nam"}},
		{"flac picture comment", testfile.FLAC(testfile.CommentBlock("test", "TITLE=x", "metadata_block_picture=not~base64")),
			wl.WarnInvalidPicture, "", []string{"metadata_block_picture"}},
		{"ogg picture comment", testfile.OggFLAC(testfile.CommentBlock("test", "TITLE=x", "Metadata_Block_Picture=not~base64")),
			wl.WarnInvalidPicture, "", []string{"Metadata_Block_Picture"}},
		{"asf picture descriptor", asfFile(asfStreamProperties(0x0161, 2, 44100, 16), asfExtContentDescription(asfDescriptor{"wm/picture", 1, []byte{3, 0, 0, 0, 0}})),
			wl.WarnInvalidPicture, "", []string{"wm/picture"}},
		{"id3 picture frame", mp3WithMalformedAPIC(t), wl.WarnInvalidPicture, "", []string{"APIC"}},
		{"id3 frame id outside printable ascii", mp3WithFrames(t, title, testfile.TextFrame(4, "TI\x01T", "junk")),
			wl.WarnMalformedTagEntry, "frame walk", []string{"TI\x01T"}},
		{"id3 frame past the tag", mp3WithFrames(t, title, testfile.OverrunFrame("TALB")), wl.WarnMalformedTagEntry, "frame walk", []string{"TALB"}},
		{"id3v2.2 frame past the tag, as listed", append(testfile.ID3v2(2, slices.Concat([]byte("TAL"), []byte{0x0F, 0xFF, 0xFF}, []byte("short"))), mp3Audio(t)...),
			wl.WarnMalformedTagEntry, "frame walk", []string{"TALB"}},
		{"id3v2.2 frame v2.3 has no ID for, past the tag, as listed", append(testfile.ID3v2(2, slices.Concat([]byte("XYZ"), []byte{0x0F, 0xFF, 0xFF}, []byte("short"))), mp3Audio(t)...),
			wl.WarnMalformedTagEntry, "frame walk", []string{"XYZ "}},
		{"id3v2.2 frame id outside printable ascii", append(testfile.ID3v2(2, slices.Concat([]byte("TT2"), []byte{0, 0, 5}, []byte("\x00Song")),
			slices.Concat([]byte("T\x01L"), []byte{0, 0, 4}, []byte("junk"))), mp3Audio(t)...), wl.WarnMalformedTagEntry, "frame walk", []string{"T\x01L"}},
		{"id3 frame header the tag ends inside", mp3WithFrames(t, title, []byte("TPE1\x00\x00")), wl.WarnMalformedTagEntry, "frame walk", []string{"TPE1"}},
		{"id3 padding holding bytes", mp3WithFrames(t, title, []byte("\x00\x00\x00\x00\x01")), wl.WarnMalformedTagEntry, "frame walk", nil},
		{"id3 synced lyrics timed in frames", mp3WithFrames(t, title, sylt(1, 1)), wl.WarnSyncedLyricsTimestampFormat, "", []string{"SYLT"}},
		{"id3 synced chords", mp3WithFrames(t, title, sylt(2, 5)), wl.WarnSyncedLyricsContentType, "", []string{"SYLT"}},
		{"vorbis synced lyrics past the line cap", testfile.TaggedFLAC("ref", "SyncedLyrics="+strings.Repeat("[00:01.00]x\n", core.MaxSyncedLines+1)),
			wl.WarnSyncedLyricsTruncated, "", []string{"SyncedLyrics"}},
		{"aiff text chunk past the file", aiffChunk("NAME", 9999), wl.WarnOversizedChunk, "", []string{"NAME"}},
		{"aiff text chunk of unknown size", aiffChunk("(c) ", 0xFFFFFFFF), wl.WarnUnknownChunkSize, "", []string{"(c) "}},
		{"aiff chunk that is no text field, past the file", aiffChunk("APPL", 9999), wl.WarnOversizedChunk, "", nil},
		{"aiff chunk that is no text field, of unknown size", aiffChunk("APPL", 0xFFFFFFFF), wl.WarnUnknownChunkSize, "", nil},
		{"wav chunk of unknown size, under an aiff text id", testfile.WAV(testfile.WAVFmtPCM(), slices.Concat([]byte("NAME"), testfile.LE32(-1), []byte("Title"))),
			wl.WarnUnknownChunkSize, "", nil},
	} {
		var got []wl.Warning
		for _, w := range mustParseBytes(t, tc.data).Warnings() {
			if w.Code == tc.code && strings.Contains(w.Message, tc.about) {
				got = append(got, w)
			}
		}
		if len(got) != 1 || !slices.Equal(got[0].NativeNames, tc.want) {
			t.Errorf("%s: %v warnings %+v, want one naming %q", tc.name, tc.code, got, tc.want)
		}
	}

	// A rewrite that drops fields the file holds names them too.
	chapters := testfile.FLAC(testfile.CommentBlock("test", "TITLE=x", "CHAPTER001=bogus", "CHAPTER001NAME=Intro",
		"CHAPTER002=00:00:01.000", "CHAPTER002=00:00:05.000", "CHAPTER002NAME=Verse",
		"SYNCEDLYRICS=[00:01.00]sung", "syncedlyrics=just words"), testfile.FLACBlock(1, make([]byte, 1024)))
	for _, tc := range []struct {
		name string
		data []byte
		edit func(*wl.Editor) *wl.Editor
		want []string
	}{
		{"id3 unreadable tail", mp3WithFrames(t, title, testfile.OverrunFrame("TALB")),
			func(e *wl.Editor) *wl.Editor { return e.Set(tag.Artist, "Band") }, []string{"TALB"}},
		{"vorbis unread chapters", chapters,
			func(e *wl.Editor) *wl.Editor { return e.SetChapters(wl.Chapter{Start: 2 * time.Second, Title: "New"}) },
			[]string{"CHAPTER001", "CHAPTER001NAME", "CHAPTER002"}},
		{"vorbis unread chapters, one cleared by name", chapters,
			func(e *wl.Editor) *wl.Editor {
				return e.Clear("CHAPTER001").SetChapters(wl.Chapter{Start: 2 * time.Second, Title: "New"})
			}, []string{"CHAPTER001NAME", "CHAPTER002"}},
		{"vorbis unread synced lyrics", chapters,
			func(e *wl.Editor) *wl.Editor {
				return e.SetSyncedLyrics(wl.SyncedLyrics{Lines: []wl.SyncedLine{{Time: time.Second, Text: "new"}}})
			}, []string{"syncedlyrics"}},
	} {
		plan, err := tc.edit(mustParseBytes(t, tc.data).Edit()).Prepare()
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		var got []wl.Warning
		for _, w := range plan.Report().Warnings {
			if w.Code == wl.WarnMalformedTagEntryDropped {
				got = append(got, w)
			}
		}
		if len(got) != 1 || !slices.Equal(got[0].NativeNames, tc.want) {
			t.Errorf("%s: malformed-tag-entry-dropped warnings %+v, want one naming %q", tc.name, got, tc.want)
		}
	}
}

// A caller compares findings whole: every field is exported, so a reflection-based comparer such
// as go-cmp reaches all of them, and ==, slices.Equal and reflect.DeepEqual agree on findings with
// native names and without.
func TestFindingsCompareWhole(t *testing.T) {
	for f := range reflect.TypeFor[wl.Finding]().Fields() {
		if !f.IsExported() {
			t.Errorf("Finding.%s is unexported, which a reflection-based comparer cannot read", f.Name)
		}
	}
	for name, data := range map[string][]byte{
		"named":   testfile.TaggedFLAC("ref", "MOOD~X=calm", "TITLE=Song"),
		"unnamed": testfile.TaggedFLAC("ref", "ENCODER=Lavf60.3.100", "TITLE=Song"),
	} {
		doc := mustParseBytes(t, data)
		a, b := doc.Lint(), doc.Lint()
		if len(a) == 0 || !slices.Equal(a, b) || !reflect.DeepEqual(a, b) {
			t.Errorf("%s: two lints of one file = %+v and %+v, want equal and not empty", name, a, b)
		}
	}
}

// Findings go through encoding/json and back with their names, which JSON carries as an array: a
// name past 127 bytes as it was, and a byte that is not UTF-8 as U+FFFD, as for a []string.
func TestFindingsRoundTripJSON(t *testing.T) {
	long := "MOOD~" + strings.Repeat("X", 200)
	fs := mustParseBytes(t, testfile.TaggedFLAC("ref", "MOOD~X=a", long+"=b", "MOOD~\xff=c", "ENCODER=Lavf60.3.100")).Lint()
	b, err := json.Marshal(fs)
	if err != nil {
		t.Fatal(err)
	}
	var back []wl.Finding
	if err := json.Unmarshal(b, &back); err != nil || len(back) != len(fs) {
		t.Fatalf("decode: %v, %d findings for %d\n%s", err, len(back), len(fs), b)
	}
	var named [][]string
	for i, f := range fs {
		if len(f.NativeNames.Names()) > 0 {
			named = append(named, back[i].NativeNames.Names())
		}
		var asSlice []string
		if raw, err := json.Marshal(f.NativeNames.Names()); err != nil || json.Unmarshal(raw, &asSlice) != nil {
			t.Fatalf("[]string round trip: %v", err)
		}
		f.NativeNames = wl.NewNameList(asSlice...)
		if back[i] != f {
			t.Errorf("finding %d came back as %#v, want %#v", i, back[i], f)
		}
	}
	want := [][]string{{"MOOD~X"}, {long}, {"MOOD~" + string(utf8.RuneError)}}
	if !slices.EqualFunc(named, want, slices.Equal) || !strings.Contains(string(b), `"NativeNames":["MOOD~X"]`) {
		t.Errorf("names after the round trip = %q, want %q\n%s", named, want, b)
	}
}

// A fixture whose keys all project must not draw the warning, or it would fire on every ordinary
// file.
func TestRepresentableKeysStayQuiet(t *testing.T) {
	for _, f := range []string{"sample.flac", "sample.mp3", "sample.wv", "sample.mka", "sample.m4a", "sample.wma"} {
		data, err := os.ReadFile("../testdata/" + f)
		if err != nil {
			t.Fatal(err)
		}
		if doc := mustParseBytes(t, data); hasWarning(doc, wl.WarnInvalidTagKey) {
			t.Errorf("%s: reported an unprojectable key it does not have: %v", f, doc.Warnings())
		}
	}
}

// wavPackWithAPE appends an APEv2 tag holding the given items to the tagless WavPack fixture.
func wavPackWithAPE(t *testing.T, items ...[2]string) []byte {
	t.Helper()
	audio, err := os.ReadFile("../testdata/notags.wv")
	if err != nil {
		t.Fatal(err)
	}
	var body []byte
	for _, it := range items {
		body = append(body, testfile.LE32(len(it[1]))...)
		body = append(body, testfile.LE32(0)...)
		body = append(body, it[0]...)
		body = append(body, 0)
		body = append(body, it[1]...)
	}
	size := len(body) + 32
	rec := func(flags uint32) []byte {
		b := append([]byte("APETAGEX"), testfile.LE32(2000)...)
		b = append(b, testfile.LE32(size)...)
		b = append(b, testfile.LE32(len(items))...)
		b = append(b, testfile.LE32(int(flags))...)
		return append(b, make([]byte, 8)...)
	}
	const hasHeader, isHeader = 1 << 31, 1 << 29
	out := append(audio, rec(hasHeader|isHeader)...)
	out = append(out, body...)
	return append(out, rec(hasHeader)...)
}

// An APE item that is not valid UTF-8 reads as Latin-1, and lint reports it as dump does. The
// warning names the item, and the key that reads it where one does; so does the finding.
func TestLintReportsInvalidTextInAPE(t *testing.T) {
	doc := mustParseBytes(t, wavPackWithAPE(t, [2]string{"Title", "caf\xe9"}, [2]string{"MOOD~X", "\xe9"}))
	var got []wl.Warning
	for _, w := range doc.Warnings() {
		if w.Code == wl.WarnInvalidText {
			got = append(got, w)
		}
	}
	if len(got) != 2 || !slices.Equal(got[0].Keys, []tag.Key{tag.Title}) || !slices.Equal(got[0].NativeNames, []string{"Title"}) ||
		len(got[1].Keys) != 0 || !slices.Equal(got[1].NativeNames, []string{"MOOD~X"}) {
		t.Fatalf("invalid-text warnings = %+v, want Title under TITLE and MOOD~X under no key", got)
	}
	var keys []tag.Key
	for _, f := range doc.Lint() {
		if f.Code == "invalid-text" {
			keys = append(keys, f.Key)
		}
	}
	if !slices.Equal(keys, []tag.Key{tag.Title, ""}) {
		t.Errorf("lint invalid-text findings are about %q, want TITLE and no key", keys)
	}
}

// The invalid-text warning for an APE item holds a long item name to the length a warning quotes a
// name at; NativeNames keeps it whole.
func TestAPEInvalidTextMessageElidesTheName(t *testing.T) {
	long := strings.Repeat("z", 300)
	w, ok := docWarning(mustParseBytes(t, wavPackWithAPE(t, [2]string{long, "\xe9"})), wl.WarnInvalidText)
	if !ok || strings.Contains(w.Message, long) || !strings.Contains(w.Message, `APE item "`+long[:96]) || !slices.Equal(w.NativeNames, []string{long}) {
		t.Errorf("warning %+v, want the name elided in the message and whole in NativeNames", w)
	}
}

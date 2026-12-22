package waxlabel_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	wl "github.com/colespringer/waxlabel"
	"github.com/colespringer/waxlabel/internal/core"
	"github.com/colespringer/waxlabel/internal/testfile"
	"github.com/colespringer/waxlabel/tag"
	"github.com/colespringer/waxlabel/waxerr"
)

// Musepack files whose tail, laid out as a rewrite lays it out, reads with other tags. FuzzParse
// found them.
var (
	// SV8 of a frame whose audio ends in the first 17 bytes of an APE footer; the 15 trailing bytes
	// behind its tag complete it once a rewrite moves them ahead of the tag.
	relaidJoin = []byte("MPCKSH\x0f0000\x08B00\x10000AP\x04\x0f000000000000000APETAGEX0000 \x00\x00\x000\x01\x00\x00\x00000000000\x000APETAGEX\xd0\x07\x00\x00/\x00\x00\x00\x01\x00\x00\x00000A00000000000000A00000000")
	// SV7 whose duplicate tag overlaps by a byte an older one, which the audio then holds; a
	// rewrite drops the duplicate.
	relaidOverlap = slices.Concat([]byte("MP+\x07\x04\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x01\x00\x00\x00\x00\x00\x00\x00Title\x00aAPETAGEX\xd0\x07\x00\x00/\x00\x00\x00\x01\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x01\x00\x00\x00\x00\x00\x00\x00Title\x00bAPETAGEX\xd0\x07\x00\x00/\x00\x00\x00\x01\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00"),
		bytes.Repeat([]byte{0xa5}, 39), []byte("\x00\x00\x00\x00\x00\x00\x00\x00\x00\x01\x00\x00\x00\x00\x00\x00\x00Title\x00bAPETAGEX\xd0\x07\x00\x00/\x00\x00\x00\x01\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00"))
	// The same overlap, then trailing bytes, a Lyrics3 block, an ID3v1 tag and two more tags.
	relaidOverlaps = slices.Concat([]byte("MP+\x07\x04\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x01\x00\x00\x00\x00\x00\x00\x00Title\x00aAPETAGEX\xd0\x07\x00\x00/\x00\x00\x00\x01\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x01\x00\x00\x00\x00\x00\x00\x00Title\x00bAPETAGEX\xd0\x07\x00\x00/\x00\x00\x00\x01\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00"),
		bytes.Repeat([]byte{0xa5}, 40), []byte("LYRICSBEGINLYR00001x000020LYRICS200TAGt"), make([]byte, 222),
		[]byte("\x01\x00\x00\x00\x00\x00\x00\x00Title\x00aAPETAGEX\xd0\x07\x00\x00/\x00\x00\x00\x01\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x01\x00\x00\x00\x00\x00\x00\x00T\x10tle\x00bAPETAGEX\xd0\x07\x00\x00/\x00\x00\x00\x01\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00"))
	// SV7 whose audio holds an APE tag (Title V) at offset 1024, behind an ID3v1 tag, the store and
	// 30 more ID3v1 tags, which spend the tags a scan takes, so it never searches the audio. A strip
	// takes the ID3v1 tags out and so finds the tag in the audio; a rewrite that keeps them does not.
	relaidBudget = budgetMPC(testfile.ID3v1("A", "Artist", "", "2001", "", 255), testfile.ID3v1("B", "Artist", "", "2001", "", 255))
	// ADTS: two frames, then an APE tag whose last byte the one behind it overlaps, a byte of junk
	// and three more frames, which run on from the tag a strip uncovers.
	relaidADTS = slices.Concat(adtsFrame, adtsFrame, apeTag(map[string]string{"Title": "a"})[:46],
		apeTag(map[string]string{"Title": "b"}), []byte{0xa5}, adtsFrame, adtsFrame, adtsFrame)
)

// adtsFrame is an ADTS frame of 23 bytes, its payload zero.
var adtsFrame = slices.Concat([]byte("\xff\xf1P\x80\x02\xe0"), make([]byte, 17))

// budgetMPC is relaidBudget with first the ID3v1 tag ahead of the store and rest each of the 30
// behind it.
func budgetMPC(first, rest []byte) []byte {
	return slices.Concat(mpcSV7(100, 0)[:24], make([]byte, 1000), apeTag(map[string]string{"Title": "V"}), make([]byte, 4096-1000-47),
		first, apeTag(map[string]string{"Title": "S"}), bytes.Repeat(rest, 30))
}

// joinedTail is the first end bytes of data, the audio, its last 17 made the head of an APE footer,
// then a tag holding a transcoder stamp and the 15 trailing bytes that complete that footer once a
// rewrite moves them ahead of the tag.
func joinedTail(data []byte, end int) []byte {
	audio := slices.Clone(data[:end])
	copy(audio[end-17:], slices.Concat([]byte("APETAGEX"), testfile.LE32(2000), testfile.LE32(32), []byte{0}))
	return slices.Concat(audio, apeTag(map[string]string{"Title": "Relaid", "Encoder": "Lavf58.76.100"}), make([]byte, 15))
}

// A stream whose APE tag is its store, where the tail as every rewrite lays it out (the trailing
// bytes ahead of the tag, no duplicate tag) would read the audio as other byte ranges than the
// rewrite plans, is read-only for that reason: an edit is refused at Prepare and lint marks none of
// its findings fixable. The same tail with audio that joins nothing stays writable.
func TestTrailerRewriteThatMovesTheAudioIsReadOnly(t *testing.T) {
	const reason = "the audio would read as bytes"
	wv, mac := readFixture(t, notagsWV), readFixture(t, notagsAPE)
	blocks := mustParseBytes(t, wv).Native().Describe()[0] // trailing bytes follow the blocks
	if blocks.Kind != "WavPack blocks" {
		t.Fatalf("native view opens with %+v, want the blocks", blocks)
	}
	for _, c := range []struct {
		name   string
		data   []byte
		ranges string // where the refusal says the audio would lie, as offsets of the file
	}{
		{"Musepack, a footer joined", relaidJoin, ""},
		{"Musepack, a duplicate overlapping an older tag", relaidOverlap, "bytes [0, 24) and [71, 118), not bytes [0, 118)"},
		{"Musepack, duplicates overlapping an older tag", relaidOverlaps, ""},
		{"Musepack SV7, a footer joined", joinedTail(mpcSV7(100, 0), 24+512), ""},
		{"WavPack, a footer joined", joinedTail(wv, blocks.Size), "bytes [0, 35707), not bytes [0, 35724)"},
		{"Monkey's Audio, a footer joined", joinedTail(mac, len(mac)), ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			doc := mustParseBytes(t, c.data)
			caps := doc.Capabilities()
			if !caps.ReadOnly || caps.ReadOnlyReason() == nil || !strings.Contains(caps.ReadOnlyReason().Error(), reason) ||
				!strings.Contains(caps.ReadOnlyReason().Error(), c.ranges) {
				t.Errorf("read-only %v, reason %v; want read-only for the moved audio end", caps.ReadOnly, caps.ReadOnlyReason())
			}
			if _, err := doc.Edit().Set(tag.Title, "Edited").Prepare(); !errors.Is(err, waxerr.ErrInvalidData) || !strings.Contains(err.Error(), reason) {
				t.Errorf("Prepare err = %v, want the refusal", err)
			}
			for _, f := range doc.Lint() {
				if f.Fixable {
					t.Errorf("finding %s is fixable on a file no rewrite of which is planned", f.Code)
				}
			}
		})
	}

	t.Run("WavPack, trailing bytes joining nothing", func(t *testing.T) {
		src := slices.Concat(wv[:blocks.Size], apeTag(map[string]string{"Title": "Kept", "Encoder": "Lavf58.76.100"}), make([]byte, 15))
		doc := mustParseBytes(t, src)
		if caps := doc.Capabilities(); caps.ReadOnly {
			t.Fatalf("read-only: %v", caps.ReadOnlyReason())
		}
		if !slices.ContainsFunc(doc.Lint(), func(f wl.Finding) bool { return f.Code == "inherited-encoder" && f.Fixable }) {
			t.Errorf("findings %+v, want the transcoder stamp fixable", doc.Lint())
		}
		plan, err := doc.Edit().Set(tag.Title, "Edited").Prepare()
		if err != nil {
			t.Fatal(err)
		}
		if got := mustParseBytes(t, applyToBytes(t, src, plan)).Fields().Title; got != "Edited" {
			t.Errorf("title read back %q", got)
		}
	})
}

// A Musepack SV8 stream cut inside its first audio packet's header, trailing bytes behind its tag, is
// read-only where those bytes, which a rewrite moves behind the stream, make that header none: it
// would then read as holding no audio, where it reads as cut short. FuzzParse found it. Where they
// leave it cut, or a packet ahead holds audio, an edit goes ahead.
func TestTrailerRewriteThatLeavesNoAudioIsReadOnly(t *testing.T) {
	const reason = "once a rewrite moves the trailing bytes ahead of the tags, the file would not read back " +
		"(invalid data: the Musepack stream would hold no audio frames)"
	sv8 := readFixture(t, sv8Stereo)
	for _, c := range []struct {
		name    string
		cut     int
		junk    byte
		refused bool
	}{
		{"in the packet's length", 48, 0xA5, true},
		{"ahead of its length", 47, 0xA5, true},
		{"by bytes that leave it cut", 48, 0x7F, false},
		{"in the second packet's length", 15_833, 0xA5, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			data := slices.Concat(sv8[:c.cut], apeTag(map[string]string{"Title": "Relaid"}), bytes.Repeat([]byte{c.junk}, 40))
			doc := mustParseBytes(t, data)
			if hasWarning(doc, wl.WarnNoAudioFrames) {
				t.Fatalf("setup: warnings %v, want the stream read as audio", doc.Warnings())
			}
			caps := doc.Capabilities()
			plan, err := doc.Edit().Set(tag.Title, "Edited").Prepare()
			if c.refused {
				if !caps.ReadOnly || !errors.Is(err, waxerr.ErrInvalidData) || !strings.Contains(err.Error(), reason) {
					t.Errorf("read-only %v, Prepare err = %v; want it refused: %s", caps.ReadOnly, err, reason)
				}
				return
			}
			if caps.ReadOnly || err != nil {
				t.Fatalf("read-only for %v, Prepare err = %v; want it writable", caps.ReadOnlyReason(), err)
			}
			if got := mustParseBytes(t, applyToBytes(t, data, plan)).Fields().Title; got != "Edited" {
				t.Errorf("title read back %q", got)
			}
		})
	}
}

// A legacy strip removes the tags with trailing bytes behind them and joins those bytes to what lay
// before the tags; where the audio would then read as other byte ranges than the strip plans, the
// strip is refused at Prepare, lint leaves it out of the fix and no warning advises it. An edit that
// keeps the tail as it is goes through.
func TestStripThatMovesTheAudioIsRefused(t *testing.T) {
	const reason = "the audio would read as bytes"
	budget := taggedFrameADTS(t)
	adts := []byte("\xff\xf1P\x80\x02\xe0\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\xff\xf1P\x80\x02\xe0\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x01\x00\x00\x00\x00\x00\x00\x00Title\x00aAPETAGEX\xd0\x07\x00\x00/\x00\x00\x00\x01\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x01\x00\x00\x00\x00\x00\x00\x00Title\x00bAPETAGEX\xd0\x07\x00\x00/\x00\x00\x00\x01\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\xa5\xa5\xa5\xa5\xa5\xa5")
	for _, c := range []struct {
		name string
		data []byte
	}{
		// Each holds an APE tag overlapped by a byte by the one behind it, which the strip removes.
		{"ADTS", adts},
		{"FLAC", []byte("fLaC\x80\x00\x00\"G\x00\x00\x00\x00\x00\x00\x0a\xc4B\xf0\x00\x00\x00\x00\x00\x00\x00\x00\x00\xff\xf8\x19\x18\x00\xed\x00\x124\x00\x124`x\x01\x00\x00\x00\x00\x00\x00\x00Title\x00aAPETAGEX\xd0\x07\x00\x00/\x00\x00\x00\x01\x00\x00\x00\x00\x00\x00\x00\xda\xda\x00\x00\x00\x00\x00\x01\x00\x00\x00\x00\x00\x00\x00Title\x00bAPETAGEX\xd0\x07\x00\x00/\x00\x00\x00\x01\x00\x00\x00\x00\x00\x00\x00\xda\xda\xda\x00\x00\x00\x00\x00\x00\x01\x00\x00\x00\x00\x00\x00\x00Title\x00bAPETAGEX\xd0\x07\x00\x00/\x00\x00\x00\x01\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\xa5")},
		{"MP3", slices.Concat([]byte("\xff\xfb\x00\xff\xfb\x90"), make([]byte, 414), []byte("\xff\xfb\x90"), make([]byte, 157), []byte("\x15"), make([]byte, 217),
			[]byte("\x01\x00\x00\x00\x00\x00\x00\x00Title\x00aAPETAGEX\xd0\x07\x00\x00/\x00\x00\x00\x01\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x01\x00\x00\x00\x00\x00\x00\x00Title\x00bAPETAGEX\xd0\x07\x00\x00/\x00\x00\x00\x01\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00"),
			bytes.Repeat([]byte{0xa5}, 40), []byte("LYRICSBEGINLYR00001x000020LYRICS200TAGt"), make([]byte, 123), []byte("\xff"))},
		// The tag the strip removes holds the title the leading tag holds, so the strip is safe.
		{"ADTS, nothing of the tag's own", slices.Concat(testfile.ID3v2(4, testfile.TextFrame(4, "TIT2", "b")), adts)},
		// The ID3v1 tags spend the tags a scan takes, so the file's read never searches the frames;
		// the strip takes them out and finds the tag a frame holds.
		{"ADTS, a tag in a frame behind the tag budget", budget},
	} {
		t.Run(c.name, func(t *testing.T) {
			doc := mustParseBytes(t, c.data)
			if _, err := doc.Edit().Prepare(wl.WithLegacyPolicy(wl.LegacyStrip)); !errors.Is(err, waxerr.ErrInvalidData) || !strings.Contains(err.Error(), reason) {
				t.Errorf("strip: err = %v, want the refusal", err)
			}
			if caps := doc.Capabilities(); caps.ReadOnly {
				t.Errorf("read-only: %v; only the strip moves the audio end", caps.ReadOnlyReason())
			}
			for _, f := range doc.Lint() {
				switch f.Code {
				case "stray-leading-id3", "trailing-id3v1", "legacy-ape":
					if f.Fixable {
						t.Errorf("finding %s is fixable by a strip that is refused", f.Code)
					}
				}
			}
			if _, err := lintFixPrepare(doc); err != nil {
				t.Errorf("fix: %v", err)
			}
			plan, err := doc.Edit().Set(tag.Title, "Edited").Prepare()
			if err != nil {
				t.Fatal(err)
			}
			for _, w := range plan.Report().Warnings {
				if w.Code == wl.WarnLegacyConflict && strings.Contains(w.Message, "--legacy strip") {
					t.Errorf("warning %q advises the strip that is refused", w.Message)
				}
			}
			if got := mustParseBytes(t, applyToBytes(t, c.data, plan)).Fields().Title; got != "Edited" {
				t.Errorf("title read back %q", got)
			}
		})
	}
}

// A strip of a file whose APE tag is its store is refused where only the strip reads the audio as
// other byte ranges, and only the strip: here the ID3v1 tags spend the tags the scan takes, so the
// file's read and a rewrite that keeps them never search the audio, while a strip searches it and
// finds the tag it holds. A title edit writes with the essence kept, the file is not read-only, and
// lint leaves the strip out of its fix; with ID3v1 tags that hold only what the store holds, the
// strip is otherwise safe, so that is the refusal alone.
func TestTrailerStripThatMovesTheAudioIsRefusedAlone(t *testing.T) {
	ctx := context.Background()
	for name, data := range map[string][]byte{
		"ID3v1 tags of their own":          relaidBudget,
		"ID3v1 tags the store holds alike": budgetMPC(testfile.ID3v1("S", "", "", "", "", 255), testfile.ID3v1("S", "", "", "", "", 255)),
	} {
		t.Run(name, func(t *testing.T) {
			doc := mustParseBytes(t, data)
			if caps := doc.Capabilities(); caps.ReadOnly {
				t.Fatalf("read-only: %v", caps.ReadOnlyReason())
			}
			_, err := doc.Edit().Prepare(wl.WithLegacyPolicy(wl.LegacyStrip))
			if !errors.Is(err, waxerr.ErrInvalidData) || !strings.Contains(err.Error(), "once a strip takes out the ID3v1 tags") || !strings.HasSuffix(err.Error(), "refusing to strip") {
				t.Errorf("strip: err = %v, want the strip refused", err)
			}
			if r, ok := doc.Native().(core.StripRefuser); !ok || r.RefuseStrip() == nil {
				t.Errorf("the native document reports no strip refusal")
			}
			found := false
			for _, f := range doc.Lint() {
				switch f.Code {
				case "trailing-id3v1":
					found = true
					fallthrough
				case "stray-leading-id3", "legacy-ape":
					if f.Fixable {
						t.Errorf("finding %s is fixable by a strip that is refused", f.Code)
					}
				}
			}
			if !found {
				t.Error("no trailing-id3v1 finding")
			}
			plan, err := doc.Edit().Set(tag.Title, "Edited").Prepare()
			if err != nil {
				t.Fatal(err)
			}
			for _, w := range plan.Report().Warnings {
				if w.Code == wl.WarnLegacyConflict && strings.Contains(w.Message, "--legacy strip") {
					t.Errorf("warning %q advises the strip that is refused", w.Message)
				}
			}
			out := applyToBytes(t, data, plan)
			before, err := doc.HashAudioEssence(ctx, wl.WithHashSource(wl.BytesSource(data)))
			if err != nil {
				t.Fatal(err)
			}
			after, err := mustParseBytes(t, out).HashAudioEssence(ctx, wl.WithHashSource(wl.BytesSource(out)))
			if err != nil {
				t.Fatal(err)
			}
			if before.String() != after.String() {
				t.Errorf("essence %s after the edit, %s before", after, before)
			}
		})
	}
}

// Reading a file as a strip leaves it changes nothing of how the file reads: this ADTS stream ends
// where its frames run into a tag, the bytes behind it stay trailing bytes, as they read before the
// strip's read existed, and the strip, which uncovers a tag the frames behind it run on from, is
// refused with where the audio would then lie.
func TestStripReadLeavesTheFilesReadAlone(t *testing.T) {
	ctx := context.Background()
	doc := mustParseBytes(t, relaidADTS)
	var entries []string
	for _, e := range doc.Native().Describe() {
		entries = append(entries, fmt.Sprintf("%s %d", e.Kind, e.Size))
	}
	if want := []string{"ADTS audio 46", "trailing bytes 46", "APEv2 47", "trailing bytes 70"}; !slices.Equal(entries, want) {
		t.Errorf("native %q, want %q", entries, want)
	}
	if n := doc.Properties().First().TotalSamples; n != 2048 {
		t.Errorf("%d samples, want the two frames' 2048", n)
	}
	d, err := doc.HashAudioEssence(ctx, wl.WithHashSource(wl.BytesSource(relaidADTS)))
	if err != nil {
		t.Fatal(err)
	}
	if want := "sha256/aac-adts-v2:e64622c7a8f67776a0b455ecf69e1cb9f5dfe42309e924204297b4c4c6ac376e"; d.String() != want {
		t.Errorf("essence %s, want %s", d, want)
	}
	_, err = doc.Edit().Prepare(wl.WithLegacyPolicy(wl.LegacyStrip))
	if !errors.Is(err, waxerr.ErrInvalidData) || !strings.Contains(err.Error(), "the audio would read as bytes [0, 46) and [93, 162), not bytes [0, 46)") {
		t.Errorf("strip: err = %v, want the refusal naming where the audio would lie", err)
	}
}

// An Ogg file's audio ends where its pages do, which is where its tail starts, so a strip that
// uncovers a tag in the tail moves nothing: it writes, and the audio reads back as it was.
func TestOggStripUncoveringATagWrites(t *testing.T) {
	ctx := context.Background()
	data := slices.Concat(readFixture(t, notagsOgg), apeTag(map[string]string{"Title": "a"})[:46],
		apeTag(map[string]string{"Title": "b"}), []byte{0xa5})
	doc := mustParseBytes(t, data)
	plan, err := doc.Edit().Prepare(wl.WithLegacyPolicy(wl.LegacyStrip))
	if err != nil {
		t.Fatal(err)
	}
	out := applyToBytes(t, data, plan)
	before, err := doc.HashAudioEssence(ctx, wl.WithHashSource(wl.BytesSource(data)))
	if err != nil {
		t.Fatal(err)
	}
	re := mustParseBytes(t, out)
	after, err := re.HashAudioEssence(ctx, wl.WithHashSource(wl.BytesSource(out)))
	if err != nil {
		t.Fatal(err)
	}
	if before.String() != after.String() {
		t.Errorf("essence %s after the strip, %s before", after, before)
	}
	if !slices.ContainsFunc(re.Native().Describe(), func(e core.NativeEntry) bool { return strings.HasPrefix(e.Kind, "APEv") }) {
		t.Error("the strip uncovered no tag; the test no longer holds its shape")
	}
}

// taggedFrameADTS is notags.aac with an APE tag in the payload of a frame past the middle, then 32
// ID3v1 tags, which spend the tags a scan takes.
func taggedFrameADTS(t *testing.T) []byte {
	t.Helper()
	aac := readFixture(t, notagsAAC)
	tg := apeTag(map[string]string{"Title": "V"})
	starts := unitStarts("ADTS", aac)
	for i := len(starts) / 2; i+1 < len(starts); i++ {
		if starts[i+1]-starts[i] >= 7+8+len(tg) {
			copy(aac[starts[i]+11:], tg)
			return slices.Concat(aac, bytes.Repeat(testfile.ID3v1("B", "Artist", "", "2001", "", 255), 32))
		}
	}
	t.Fatal("no frame long enough for the tag")
	return nil
}

// An Ogg strip that joins its junk into an APE footer declaring more item bytes than the caller's
// limit allows would not read back under that limit, and is refused at Prepare: the file's own read
// never reads that footer, as its marker lies within 32 bytes of the tag the strip takes out.
func TestOggStripThatWouldNotReadBackIsRefused(t *testing.T) {
	junk1 := slices.Concat(bytes.Repeat([]byte{0xa5}, 70000-12), []byte("APETAGEX\xd0\x07\x00\x00"))
	junk2 := slices.Concat(testfile.LE32(69000), testfile.LE32(1), make([]byte, 12))
	data := slices.Concat(readFixture(t, notagsOgg), junk1, apeTag(map[string]string{"Title": "t"}), junk2)
	doc, err := wl.Parse(context.Background(), wl.BytesSource(data), wl.WithLimits(wl.Limits{MaxAllocBytes: 65536}))
	if err != nil {
		t.Fatalf("parse under the lowered limit: %v", err)
	}
	_, err = doc.Edit().Prepare(wl.WithLegacyPolicy(wl.LegacyStrip))
	if !errors.Is(err, waxerr.ErrInvalidData) || !strings.Contains(err.Error(), "the file would not read back") {
		t.Errorf("strip: err = %v, want it refused as not reading back", err)
	}
	if r, ok := doc.Native().(core.StripRefuser); !ok || r.RefuseStrip() == nil {
		t.Error("the native document reports no strip refusal")
	}
}

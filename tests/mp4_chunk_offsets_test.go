package waxlabel_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"

	wl "github.com/colespringer/waxlabel"
	"github.com/colespringer/waxlabel/internal/testfile"
	"github.com/colespringer/waxlabel/tag"
	"github.com/colespringer/waxlabel/waxerr"
)

// A chunk offset names where a chunk's samples start, inside an mdat, which no rewrite changes. A write
// refuses a chunk only when the bytes its sample sizes give it are ones the write replaces, removes or
// splits, and a write whose tables the read-back would refuse. Every other offset moves with the byte
// it names.

// mp4Co64 builds a 64-bit chunk-offset table.
func mp4Co64(entries ...uint64) []byte {
	body := slices.Concat([]byte{0, 0, 0, 0}, testfile.BE32(len(entries)))
	for _, e := range entries {
		b := make([]byte, 8)
		binary.BigEndian.PutUint64(b, e)
		body = append(body, b...)
	}
	return testfile.MP4Atom("co64", body)
}

// mp4AudioTrakChapCo64 is testfile.MP4AudioTrakChap with a co64 in place of the stco, and, given
// sizes, sample tables that put samples of those sizes in its one chunk.
func mp4AudioTrakChapCo64(chapTrackID int, chunk uint64, sizes ...int) []byte {
	tkhd := testfile.MP4Atom("tkhd", slices.Concat([]byte{0, 0, 0, 0}, make([]byte, 8), testfile.BE32(1), make([]byte, 4)))
	tref := testfile.MP4Atom("tref", testfile.MP4Atom("chap", testfile.BE32(chapTrackID)))
	var tables []byte
	if len(sizes) > 0 {
		var stsz []byte
		for _, s := range sizes {
			stsz = append(stsz, testfile.BE32(s)...)
		}
		tables = slices.Concat(
			testfile.MP4Atom("stts", slices.Concat([]byte{0, 0, 0, 0}, testfile.BE32(1), testfile.BE32(len(sizes)), testfile.BE32(1024))),
			testfile.MP4Atom("stsc", slices.Concat([]byte{0, 0, 0, 0}, testfile.BE32(1), testfile.BE32(1), testfile.BE32(len(sizes)), testfile.BE32(1))),
			testfile.MP4Atom("stsz", slices.Concat([]byte{0, 0, 0, 0}, testfile.BE32(0), testfile.BE32(len(sizes)), stsz)))
	}
	stbl := testfile.MP4Atom("stbl", slices.Concat(testfile.MP4StsdAudio(), tables, mp4Co64(chunk)))
	minf := testfile.MP4Atom("minf", stbl)
	mdia := testfile.MP4Atom("mdia", slices.Concat(testfile.MP4HdlrSoun(), testfile.MP4Mdhd(44100), minf))
	return testfile.MP4Atom("trak", slices.Concat(tkhd, tref, mdia))
}

// movingChunk builds a file of a sound track whose first chunk holds the audio, two 60-byte samples at
// the start of the audio mdat, unless alone, and whose last chunk, the moving one, lies where a test
// puts it.
type movingChunk struct {
	samples   []int                  // the moving chunk's sample sizes; nil leaves the track no sample sizes at all
	alone     bool                   // the moving chunk is the track's only one, so none opens the audio mdat
	external  bool                   // the moving chunk lies in a second sound track, of another file
	firstAt   func(probe []byte) int // where the first chunk lies, if not at the start of the audio mdat
	chaptered bool                   // a chapter text track, its samples in an mdat behind the audio's
	tagged    bool                   // an ilst
	keyed     bool                   // an ilst keyed by a keys box, which a new key rewrites as well
	chplOnly  bool                   // the sound track holds the highest track id, so a chapter edit writes the chpl alone
	moovFree  bool                   // a free atom ends the moov
	moovLast  bool                   // the moov behind the mdats
	tail      []byte
}

// file is the file with the moving chunk at where(probe), a position in the file built with that
// chunk at 0.
func (m movingChunk) file(where func(probe []byte) int) []byte {
	titles := []string{"One", "Two"}
	tablesOf := func(offs []uint32, sizes [][]int) []byte {
		if m.samples != nil {
			return testfile.MP4SampleTables(offs, sizes)
		}
		stco := slices.Concat([]byte{0, 0, 0, 0}, testfile.BE32(len(offs)))
		for _, off := range offs {
			stco = append(stco, testfile.BE32(int(off))...)
		}
		return testfile.MP4Atom("stco", stco)
	}
	build := func(audio, moving, text uint32) []byte {
		offs, sizes := []uint32{audio, moving}, [][]int{{60, 60}, m.samples}
		if m.alone {
			offs, sizes = offs[1:], sizes[1:]
		}
		var second []byte
		if m.external {
			dinf := mp4DataRefs(mp4DataRef("url ", 0, "file:///media/other.mov\x00"))
			second = mp4SoundTrakIn(3, dinf, slices.Concat(testfile.MP4StsdAudio(), tablesOf(offs[1:], sizes[1:])))
			offs, sizes = offs[:1], sizes[:1]
		}
		tables := tablesOf(offs, sizes)
		id := 1
		if m.chplOnly {
			id = -1
		}
		var tref, kids []byte
		if m.chaptered {
			tref = testfile.MP4TrefChap(2)
			kids = testfile.MP4TextTrak(2, 1000, []int{0, 1000}, titles, text)
		}
		if m.tagged {
			kids = append(kids, testfile.MP4Atom("udta", testfile.MP4Meta(testfile.MP4HdlrMdir(), testfile.MP4Ilst(testfile.MP4Text("\xa9nam", "T"))))...)
		}
		if m.keyed {
			kids = append(kids, testfile.MP4Atom("udta", testfile.MP4Meta(testfile.MP4HdlrMdta(), testfile.MP4Keys("title"), testfile.MP4Ilst(testfile.MP4KeyItem(1, "T"))))...)
		}
		if m.moovFree {
			kids = append(kids, testfile.MP4Atom("free", make([]byte, 20))...)
		}
		moov := testfile.MP4Atom("moov", slices.Concat(testfile.MP4Mvhd(1000, 1000),
			mp4SoundTrakIn(id, nil, slices.Concat(testfile.MP4StsdAudio(), tables), tref), second, kids))
		mdats := testfile.MP4Atom("mdat", bytes.Repeat([]byte{0xA7}, 120))
		if m.chaptered {
			mdats = append(mdats, testfile.MP4Atom("mdat", testfile.MP4SamplesBlob(titles))...)
		}
		if m.moovLast {
			return slices.Concat(testfile.MP4Ftyp(), mdats, moov, m.tail)
		}
		return slices.Concat(testfile.MP4Ftyp(), moov, mdats, m.tail)
	}
	probe := build(0, 0, 0)
	audio, text := uint32(bytes.Index(probe, []byte("mdat"))+4), uint32(bytes.LastIndex(probe, []byte("mdat"))+4)
	if m.firstAt != nil {
		audio = uint32(m.firstAt(probe))
	}
	return build(audio, uint32(where(probe)), text)
}

// mp4SoundTrakIn is testfile.MP4Trak for a sound trak whose minf holds dinf ahead of its stbl.
func mp4SoundTrakIn(id int, dinf, stbl []byte, extra ...[]byte) []byte {
	tkhd := testfile.MP4Atom("tkhd", slices.Concat([]byte{0, 0, 0, 0}, make([]byte, 8), testfile.BE32(id), make([]byte, 4)))
	minf := testfile.MP4Atom("minf", slices.Concat(dinf, testfile.MP4Atom("stbl", stbl)))
	mdia := testfile.MP4Atom("mdia", slices.Concat(testfile.MP4HdlrSoun(), testfile.MP4Mdhd(44100), minf))
	return testfile.MP4Atom("trak", slices.Concat(tkhd, slices.Concat(extra...), mdia))
}

// atomByte finds the byte into bytes past where the first (or the last) atom of a name starts.
func atomByte(name string, into int, last bool) func([]byte) int {
	return func(b []byte) int {
		if last {
			return bytes.LastIndex(b, []byte(name)) - 4 + into
		}
		return bytes.Index(b, []byte(name)) - 4 + into
	}
}

// audioEnd is where the audio mdat of a movingChunk file ends.
func audioEnd(b []byte) int { return bytes.Index(b, []byte("mdat")) - 4 + 128 }

// movingOffset reads the moving chunk's offset back, the stco's last.
func movingOffset(b []byte) int {
	at := bytes.Index(b, []byte("stco"))
	return int(binary.BigEndian.Uint32(b[at+8+4*int(binary.BigEndian.Uint32(b[at+8:])):]))
}

func setTitle(title string) func(*wl.Editor) {
	return func(e *wl.Editor) { e.Set(tag.Title, title) }
}

func setChapterTitles(titles ...string) func(*wl.Editor) {
	return func(e *wl.Editor) { e.SetChapters(chaptersFromTitles(titles...)...) }
}

// A chunk that holds no bytes, an empty last chunk at the end of the audio mdat, takes every write and
// moves with the byte at its offset: still the moov's size field, the first byte of a chapter mdat, the
// end of the file. A write refused it where it named a byte the write patches.
func TestMP4EmptyChunkMovesWithTheByteAtItsOffset(t *testing.T) {
	empty := []int{0}
	end := func(b []byte) int { return len(b) }
	grow := setTitle(strings.Repeat("Long ", 40))
	for _, c := range []struct {
		name   string
		m      movingChunk
		writes []func(*wl.Editor)
		names  func([]byte) int // where the chunk should lie after each write
	}{
		{"behind it a last moov, tagged: a growing title", movingChunk{samples: empty, tagged: true, moovLast: true},
			[]func(*wl.Editor){grow}, audioEnd},
		{"behind it a last moov: an ilst created", movingChunk{samples: empty, moovLast: true},
			[]func(*wl.Editor){setTitle("T")}, audioEnd},
		{"behind it a last moov: chapters written, rewritten and cleared", movingChunk{samples: empty, moovLast: true},
			[]func(*wl.Editor){setChapterTitles("A", "B"), setChapterTitles("C", "D"), setChapterTitles()}, audioEnd},
		{"at the end of the file: chapters written, rewritten and cleared", movingChunk{samples: empty, tagged: true},
			[]func(*wl.Editor){setChapterTitles("A", "B"), setChapterTitles("C", "D"), setChapterTitles()}, end},
		{"behind it the chapter mdat of an earlier write: chapters rewritten", movingChunk{samples: empty, chaptered: true},
			[]func(*wl.Editor){setChapterTitles("C", "D")}, audioEnd},
		{"behind it the chapter mdat of an earlier write: chapters cleared", movingChunk{samples: empty, chaptered: true},
			[]func(*wl.Editor){setChapterTitles()}, audioEnd},
	} {
		t.Run(c.name, func(t *testing.T) {
			out := c.m.file(audioEnd)
			for i, write := range c.writes {
				e := mustParseBytes(t, out).Edit()
				write(e)
				plan, err := e.Prepare(wl.WithVerifyEssence())
				if err != nil {
					t.Fatalf("write %d: %v", i, err)
				}
				out = applyToBytes(t, out, plan)
				if got, want := movingOffset(out), c.names(out); got != want {
					t.Errorf("write %d: the empty chunk is at %d, want %d", i, got, want)
				}
			}
		})
	}
}

// A chunk that starts in an mdat holds nothing past that mdat's end, as the reader takes it: one ten
// bytes short of the audio mdat's end, whose samples run on 50 bytes into the moov behind it, takes a
// write that resizes that moov.
func TestMP4ChunkRunningPastItsMdatTakesAWrite(t *testing.T) {
	for name, m := range map[string]movingChunk{
		"tagged, a growing title": {samples: []int{30, 30}, tagged: true, moovLast: true},
		"an ilst created":         {samples: []int{30, 30}, moovLast: true},
	} {
		t.Run(name, func(t *testing.T) {
			data := m.file(func(b []byte) int { return audioEnd(b) - 10 })
			plan, err := mustParseBytes(t, data).Edit().Set(tag.Title, strings.Repeat("Long ", 40)).Prepare(wl.WithVerifyEssence())
			if err != nil {
				t.Fatal(err)
			}
			if out := applyToBytes(t, data, plan); movingOffset(out) != audioEnd(out)-10 {
				t.Errorf("the chunk is at %d, want %d", movingOffset(out), audioEnd(out)-10)
			}
		})
	}
}

// A chunk holding bytes a write replaces, removes or splits refuses the write at Prepare: its samples
// would read other bytes, whether the write patches them in place, takes them away or puts bytes
// between them.
func TestMP4WriteRefusesAChunkOverBytesItRewrites(t *testing.T) {
	sized := []int{30, 30}
	for _, c := range []struct {
		name string
		data []byte
		edit func(*wl.Editor)
	}{
		{"an in-place title over the ilst", movingChunk{samples: sized, tagged: true}.file(atomByte("ilst", 0, false)), setTitle("U")},
		{"a growing title over the moov size", movingChunk{samples: sized, tagged: true}.file(atomByte("moov", 0, false)), setTitle(strings.Repeat("Long ", 40))},
		{"a growing title over the chunk offsets it patches", movingChunk{samples: sized, tagged: true}.file(atomByte("stco", 0, false)), setTitle(strings.Repeat("Long ", 40))},
		{"a growing title over one chunk offset alone", movingChunk{samples: []int{4}, tagged: true}.file(atomByte("stco", 16, false)), setTitle(strings.Repeat("Long ", 40))},
		{"an ilst created inside it, at the end of the moov", movingChunk{samples: sized, moovFree: true}.file(atomByte("mdat", -10, false)), setTitle("T")},
		{"a chapter clear over the chapter trak it removes", movingChunk{samples: sized, chaptered: true}.file(atomByte("trak", 16, true)), setChapterTitles()},
		{"a chapter rewrite over the chapter trak it replaces", movingChunk{samples: sized, chaptered: true}.file(atomByte("trak", 16, true)), setChapterTitles("A", "B")},
		{"a chapter clear over the chapter mdat it removes", movingChunk{samples: sized, chaptered: true}.file(atomByte("mdat", 0, true)), setChapterTitles()},
		{"a chapter edit of the chpl alone over the udta", movingChunk{samples: sized, tagged: true, chplOnly: true}.file(atomByte("udta", 8, false)), setChapterTitles("A", "B")},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := mustParseBytes(t, c.data).Edit()
			c.edit(e)
			_, err := e.Prepare(wl.WithVerifyEssence())
			if !errors.Is(err, waxerr.ErrInvalidData) || !strings.Contains(fmt.Sprint(err), "holds bytes this write rewrites") {
				t.Errorf("prepare: %v, want ErrInvalidData naming bytes the chunk holds", err)
			}
		})
	}
}

// behindNoSizes is a tagged file of an mdat, then a moov of two sound tracks, then tail: the first
// track gives no sample sizes, so no table places its audio, and the second has one chunk at
// where(probe), 30 frames of 16-bit stereo, and an stsd padded past 600 bytes, more than a tight
// allocation limit lets a read take.
func behindNoSizes(where func(probe []byte) int, tail ...byte) []byte {
	build := func(audio, chunk uint32) []byte {
		entry := testfile.MP4StsdEntry("sowt", 2, 16, 44100, testfile.MP4Atom("free", make([]byte, 600)))
		stbl := slices.Concat(testfile.MP4Stsd(entry),
			testfile.MP4Atom("stts", slices.Concat([]byte{0, 0, 0, 0}, testfile.BE32(1), testfile.BE32(30), testfile.BE32(1))),
			testfile.MP4Atom("stsc", slices.Concat([]byte{0, 0, 0, 0}, testfile.BE32(1), testfile.BE32(1), testfile.BE32(30), testfile.BE32(1))),
			testfile.MP4Atom("stsz", slices.Concat([]byte{0, 0, 0, 0}, testfile.BE32(1), testfile.BE32(30))),
			testfile.MP4Atom("stco", slices.Concat([]byte{0, 0, 0, 0}, testfile.BE32(1), testfile.BE32(int(chunk)))))
		udta := testfile.MP4Atom("udta", testfile.MP4Meta(testfile.MP4HdlrMdir(), testfile.MP4Ilst(testfile.MP4Text("\xa9nam", "T"))))
		moov := testfile.MP4Atom("moov", slices.Concat(testfile.MP4Mvhd(1000, 1000), testfile.MP4SoundTrak(1, audio), testfile.MP4Trak("soun", 2, stbl), udta))
		return slices.Concat(testfile.MP4Ftyp(), testfile.MP4Atom("mdat", bytes.Repeat([]byte{0xA7}, 120)), moov, tail)
	}
	probe := build(0, 0)
	return build(uint32(bytes.Index(probe, []byte("mdat"))+4), uint32(where(probe)))
}

// parseWithLimit parses data under an allocation limit, none for 0.
func parseWithLimit(t *testing.T, data []byte, limit int64) *wl.Document {
	t.Helper()
	var opts []wl.ParseOption
	if limit > 0 {
		opts = append(opts, wl.WithLimits(wl.Limits{MaxAllocBytes: limit}))
	}
	doc, err := wl.Parse(context.Background(), wl.BytesSource(data), opts...)
	if err != nil {
		t.Fatalf("parse under a limit of %d: %v", limit, err)
	}
	return doc
}

// A sample table the essence does not need fails no parse: behind a sound track whose tables place no
// audio, a later track's stsd, more than a tight allocation limit lets a read take, leaves that track's
// chunk lengths unknown, and a write of the moov takes the file, the chunk lying in the mdat ahead of
// it, whose bytes no write rewrites.
func TestMP4TightLimitFailsNoParseOverATableTheEssenceNeedsNot(t *testing.T) {
	data := behindNoSizes(atomByte("mdat", 8, false))
	for _, limit := range []int64{128, 256, 512} {
		t.Run(fmt.Sprint(limit), func(t *testing.T) {
			plan, err := parseWithLimit(t, data, limit).Edit().Set(tag.Title, "A longer title").Prepare(wl.WithVerifyEssence())
			if err != nil {
				t.Fatal(err)
			}
			applyToBytes(t, data, plan)
		})
	}
}

// A chunk whose length the parse could not read, as when a tight allocation limit refuses the stsd
// that sizes its frames or its tables hold fewer sizes than they declare, holds all it could: the rest
// of the mdat it starts in, or, outside one, every byte from its offset on, past the end of the file
// too. A write refuses where it rewrites those bytes or puts bytes in among them, and takes the file
// where it touches none. The lengths the essence does not need are read all the same: those of a sound
// track behind one whose tables place no audio, and of the chunks behind one that starts in no mdat.
func TestMP4ChunkOfUnreadLengthHoldsAllItCould(t *testing.T) {
	free := testfile.MP4Atom("free", make([]byte, 16))
	overdeclared := movingChunk{samples: []int{30, 30}, tagged: true}.file(atomByte("ilst", 0, false))
	count := bytes.Index(overdeclared, []byte("stsz")) + 12
	binary.BigEndian.PutUint32(overdeclared[count:], binary.BigEndian.Uint32(overdeclared[count:])+1)
	grow := setTitle(strings.Repeat("Long ", 20))
	for _, c := range []struct {
		name    string
		data    []byte
		limit   int64
		edit    func(*wl.Editor)
		refuses bool
	}{
		{"at the ilst, an in-place title", behindNoSizes(atomByte("ilst", 0, false)), 256, setTitle("U"), true},
		{"in the mvhd, a growing title", behindNoSizes(atomByte("mvhd", 8, false)), 256, grow, true},
		{"in the mvhd, its 120 bytes read, a growing title", behindNoSizes(atomByte("mvhd", 8, false)), 0, grow, false},
		{"in the mvhd, behind a chunk of its track that starts in no mdat, its 60 bytes read, a growing title",
			movingChunk{samples: []int{30, 30}, tagged: true, moovLast: true, firstAt: atomByte("ftyp", 0, false)}.file(atomByte("mvhd", 8, false)), 0, grow, false},
		{"at the ilst, in tables that hold fewer sizes than they declare, an in-place title", overdeclared, 0, setTitle("U"), true},
		{"in the mdat ahead of the moov, a growing title", behindNoSizes(atomByte("mdat", 8, false)), 256, grow, false},
		{"in a free behind the moov, a chapter track put in behind it", behindNoSizes(atomByte("free", 8, true), free...), 256, setChapterTitles("A", "B"), true},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := parseWithLimit(t, c.data, c.limit).Edit()
			c.edit(e)
			plan, err := e.Prepare(wl.WithVerifyEssence())
			switch {
			case !c.refuses && err != nil:
				t.Fatal(err)
			case !c.refuses:
				applyToBytes(t, c.data, plan)
			case !errors.Is(err, waxerr.ErrInvalidData) || !strings.Contains(fmt.Sprint(err), "holds bytes this write rewrites"):
				t.Errorf("prepare: %v, want ErrInvalidData naming bytes the chunk holds", err)
			}
		})
	}
}

// An offset among bytes a write patches in place stays as those bytes do, on each path a write takes:
// in the moov's size field or in the entries of its own chunk-offset table. The report names a table
// shift only where the table written holds a moved entry.
func TestMP4OffsetInBytesPatchedInPlaceStays(t *testing.T) {
	empty := []int{0}
	entries := func(b []byte) []byte { i := bytes.Index(b, []byte("stco")); return b[i+12 : i+20] }
	for _, c := range []struct {
		name string
		m    movingChunk
		edit func(*wl.Editor)
	}{
		{"a growing title", movingChunk{samples: empty, tagged: true, moovLast: true}, setTitle(strings.Repeat("Long ", 40))},
		{"chapters in the chpl alone", movingChunk{samples: empty, tagged: true, chplOnly: true, moovLast: true}, setChapterTitles("A", "B")},
		{"a new key", movingChunk{samples: empty, keyed: true, moovLast: true}, func(e *wl.Editor) { e.Set(tag.Artist, "A") }},
		{"a chapter track", movingChunk{samples: empty, tagged: true, moovLast: true}, setChapterTitles("A", "B")},
	} {
		for _, at := range []struct {
			name  string
			where func([]byte) int
		}{
			{"in the moov's size field", atomByte("moov", 2, false)},
			{"in the chunk offsets", atomByte("stco", 17, false)},
		} {
			t.Run(c.name+", "+at.name, func(t *testing.T) {
				data := c.m.file(at.where)
				e := mustParseBytes(t, data).Edit()
				c.edit(e)
				plan, err := e.Prepare(wl.WithVerifyEssence())
				if err != nil {
					t.Fatal(err)
				}
				out := applyToBytes(t, data, plan)
				if got, want := movingOffset(out), at.where(out); got != want {
					t.Errorf("the chunk is at %d, want %d", got, want)
				}
				moved := !bytes.Equal(entries(data), entries(out))
				if shift := slices.ContainsFunc(plan.Report().Operations, func(op string) bool { return strings.Contains(op, "offset table shift") }); shift != moved {
					t.Errorf("the report names a table shift %v, the table written moved an entry %v", shift, moved)
				}
			})
		}
	}
}

// A write that would leave a chunk offset behind the last atom, among bytes there that form no atom, is
// refused at Prepare for the reason the read-back would give: a chunk that holds no bytes at the start
// of what a chapter clear removes, the chapter mdat or the chapter trak of a last moov, comes to name
// the stray bytes behind it. With no stray bytes the same clear writes.
func TestMP4WriteRefusesAnOffsetTheReadBackWould(t *testing.T) {
	stray := []byte{0, 0, 0, 5, 1, 2, 3, 4, 5, 6, 7, 8}
	for _, c := range []struct {
		name  string
		m     movingChunk
		where func([]byte) int
	}{
		{"an empty chunk at the chapter mdat", movingChunk{samples: []int{0}, chaptered: true}, atomByte("mdat", 0, true)},
		{"a chunk of no sample sizes at the chapter mdat", movingChunk{chaptered: true}, atomByte("mdat", 4, true)},
		{"an empty chunk at the chapter trak of a last moov", movingChunk{samples: []int{0}, chaptered: true, moovLast: true}, atomByte("trak", 0, true)},
	} {
		t.Run(c.name, func(t *testing.T) {
			m := c.m
			m.tail = stray
			_, err := mustParseBytes(t, m.file(c.where)).Edit().SetChapters().Prepare()
			if !errors.Is(err, waxerr.ErrInvalidData) || !strings.Contains(fmt.Sprint(err), "form no atom, and the chunk offsets would point behind them") {
				t.Errorf("prepare: %v, want the read-back's refusal", err)
			}
			data := c.m.file(c.where)
			plan, err := mustParseBytes(t, data).Edit().SetChapters().Prepare(wl.WithVerifyEssence())
			if err != nil {
				t.Fatalf("with no stray bytes: %v", err)
			}
			applyToBytes(t, data, plan)
		})
	}
}

// A chapter clear refuses a chunk inside the text trak it removes, here in a 64-bit table: the chunk's
// samples are bytes of that trak.
func TestMP4ChapterClearRefusesAChunkInsideTheTrakItRemoves(t *testing.T) {
	titles := []string{"One", "Two"}
	build := func(chunk uint64) []byte {
		kids := slices.Concat(mp4AudioTrakChapCo64(2, chunk, 30, 30), testfile.MP4TextTrak(2, 1000, []int{0, 1000}, titles, 99999))
		return slices.Concat(testfile.MP4Ftyp(), testfile.MP4Atom("moov", kids),
			testfile.MP4Atom("mdat", slices.Concat(bytes.Repeat([]byte{0xA7}, 120), testfile.MP4SamplesBlob(titles))))
	}
	data := build(uint64(atomByte("trak", 16, true)(build(0))))
	_, err := mustParseBytes(t, data).Edit().SetChapters().Prepare()
	if !errors.Is(err, waxerr.ErrInvalidData) || !strings.Contains(fmt.Sprint(err), "co64") {
		t.Fatalf("clear-chapters error = %v, want ErrInvalidData naming the co64 whose chunk the clear removes", err)
	}
}

// An offset of a table that gives its chunks no length, a video track's, inside the trak a chapter
// clear removes refuses the clear as a sound chunk there does: no byte is left for it to name.
func TestMP4ChapterClearRefusesAnyOffsetInsideTheTrakItRemoves(t *testing.T) {
	titles := []string{"One", "Two"}
	build := func(audio uint64, video uint32) []byte {
		kids := slices.Concat(mp4AudioTrakChapCo64(2, audio, 30, 30), testfile.MP4VideoTrak(3, video), testfile.MP4TextTrak(2, 1000, []int{0, 1000}, titles, 99999))
		return slices.Concat(testfile.MP4Ftyp(), testfile.MP4Atom("moov", kids),
			testfile.MP4Atom("mdat", slices.Concat(bytes.Repeat([]byte{0xA7}, 120), testfile.MP4SamplesBlob(titles))))
	}
	plain := build(0, 0)
	data := build(uint64(atomByte("mdat", 8, false)(plain)), uint32(atomByte("trak", 16, true)(plain)))
	_, err := mustParseBytes(t, data).Edit().SetChapters().Prepare()
	if !errors.Is(err, waxerr.ErrInvalidData) || !strings.Contains(fmt.Sprint(err), "stco") {
		t.Fatalf("clear-chapters error = %v, want ErrInvalidData naming the stco whose chunk the clear removes", err)
	}
}

// An offset inside the moov that no edit touches moves by the edits ahead of it alone: a chapter clear
// that removes a tref and a text trak keeps one ahead of both where it is and carries one between them
// back by the tref, where the moov's whole shrink once took both below the start of the file and
// refused the write.
func TestMP4ChapterClearMovesAnOffsetInsideTheMoovByTheEditsAheadOfIt(t *testing.T) {
	tref := uint64(len(testfile.MP4TrefChap(2)))
	titles := []string{"One", "Two"}
	co64At := func(where func([]byte) int) []byte {
		build := func(chunk uint64) []byte {
			kids := slices.Concat(mp4AudioTrakChapCo64(2, chunk), testfile.MP4TextTrak(2, 1000, []int{0, 1000}, titles, 99999))
			return slices.Concat(testfile.MP4Ftyp(), testfile.MP4Atom("moov", kids), testfile.MP4Atom("mdat", bytes.Repeat([]byte{0xA7}, 120)))
		}
		return build(uint64(where(build(0))))
	}
	entry := func(b []byte) uint64 { return binary.BigEndian.Uint64(b[bytes.Index(b, []byte("co64"))+12:]) }
	for _, c := range []struct {
		name string
		data []byte
		by   uint64 // how far back the clear carries it
	}{
		{"in the sound track's tkhd, ahead of the tref", co64At(atomByte("tkhd", 12, false)), 0},
		{"in the sound track's stsd, behind the tref", co64At(atomByte("stsd", 4, false)), tref},
	} {
		t.Run(c.name, func(t *testing.T) {
			plan, err := mustParseBytes(t, c.data).Edit().SetChapters().Prepare(wl.WithVerifyEssence())
			if err != nil {
				t.Fatal(err)
			}
			if was, got := entry(c.data), entry(applyToBytes(t, c.data, plan)); got != was-c.by {
				t.Errorf("the offset %d is at %d after the clear, want %d", was, got, was-c.by)
			}
		})
	}
}

// A 64-bit offset past every position a file can have stays as it is: one no int64 holds on every
// write, which a growing tag or chapter write turned into a small offset into the file, and one a
// growing write would move past the last position an int64 holds, from that position or just below
// it, which that write refused.
func TestMP4OffsetPastEveryPositionStays(t *testing.T) {
	plain := func(chunk uint64) []byte {
		stbl := slices.Concat(testfile.MP4StsdAudio(), mp4Co64(chunk))
		udta := testfile.MP4Atom("udta", testfile.MP4Meta(testfile.MP4HdlrMdir(), testfile.MP4Ilst(testfile.MP4Text("\xa9nam", "T"))))
		return slices.Concat(testfile.MP4Ftyp(), testfile.MP4Atom("moov", slices.Concat(testfile.MP4Trak("soun", 1, stbl), udta)),
			testfile.MP4Atom("mdat", bytes.Repeat([]byte{0xA7}, 120)))
	}
	chaptered := func(chunk uint64) []byte {
		titles := []string{"One", "Two"}
		build := func(text uint32) []byte {
			kids := slices.Concat(mp4AudioTrakChapCo64(2, chunk), testfile.MP4TextTrak(2, 1000, []int{0, 1000}, titles, text))
			return slices.Concat(testfile.MP4Ftyp(), testfile.MP4Atom("moov", kids),
				testfile.MP4Atom("mdat", bytes.Repeat([]byte{0xA7}, 120)), testfile.MP4Atom("mdat", testfile.MP4SamplesBlob(titles)))
		}
		return build(uint32(bytes.LastIndex(build(0), []byte("mdat")) + 4))
	}
	grow := setTitle(strings.Repeat("Long ", 40))
	unaddressable := []uint64{1 << 63, 0xFFFFFFFFFFFFFFF0}
	for _, c := range []struct {
		name   string
		data   func(uint64) []byte
		edit   func(*wl.Editor)
		chunks []uint64
	}{
		{"a tag edit growing the moov", plain, grow, append(unaddressable, math.MaxInt64, math.MaxInt64-1)},
		{"a chapter track write", plain, setChapterTitles("A", "B"), append(unaddressable, math.MaxInt64, math.MaxInt64-1)},
		{"a chapter track clear", chaptered, setChapterTitles(), unaddressable},
		{"a chapter track rewrite", chaptered, setChapterTitles("A", "B"), unaddressable},
	} {
		for _, chunk := range c.chunks {
			t.Run(fmt.Sprintf("%s, offset %#x", c.name, chunk), func(t *testing.T) {
				data := c.data(chunk)
				e := mustParseBytes(t, data).Edit()
				c.edit(e)
				plan, err := e.Prepare(wl.WithVerifyEssence())
				if err != nil {
					t.Fatal(err)
				}
				out := applyToBytes(t, data, plan)
				if got := binary.BigEndian.Uint64(out[bytes.Index(out, []byte("co64"))+12:]); got != chunk {
					t.Errorf("the offset is %#x after the write, want %#x", got, chunk)
				}
			})
		}
	}
}

// Wherever a chunk lies, at any byte of a small file or past its end, holding samples, none, or sizes
// the tables do not give, alone in its track or behind the chunk that opens the audio mdat, in a track
// of this file or of another, a write Prepare accepts writes and reads back, its essence unchanged. A
// chunk refuses only where it holds bytes the write rewrites, so a third of the files or more take
// each write.
func TestMP4AnyChunkAWriteAcceptsReadsBack(t *testing.T) {
	stray := []byte{0, 0, 0, 5, 1, 2, 3, 4, 5, 6, 7, 8}
	edits := map[string]func(*wl.Editor){
		"a title in place":        setTitle("U"),
		"a title growing":         setTitle(strings.Repeat("Long ", 40)),
		"shorter chapters":        setChapterTitles("A", "B"),
		"longer chapters":         setChapterTitles("Longer one", "Longer two", "Three"),
		"a clear of the chapters": setChapterTitles(),
	}
	for _, samples := range [][]int{{30, 30}, {0}, nil} {
		for _, alone := range []bool{false, true} {
			for _, external := range []bool{false, true} {
				for _, moovLast := range []bool{false, true} {
					for _, tail := range [][]byte{nil, stray} {
						switch {
						case (alone || external) && tail != nil:
							continue // the stray bytes' rule reads the offsets, not the chunks
						case alone && external:
							continue // the track of this file would hold no chunk
						}
						m := movingChunk{samples: samples, alone: alone, external: external, chaptered: true, tagged: true, moovLast: moovLast, tail: tail}
						name := fmt.Sprintf("samples %v, alone %v, external %v, moov last %v, %d stray bytes", samples, alone, external, moovLast, len(tail))
						t.Run(name, func(t *testing.T) {
							written, parsed := map[string]int{}, 0
							for pos := 0; pos <= len(m.file(atomByte("ftyp", 0, false)))+24; pos++ {
								data := m.file(func([]byte) int { return pos })
								doc, err := wl.Parse(context.Background(), wl.BytesSource(data))
								if err != nil {
									continue // the read refuses what no write can keep
								}
								parsed++
								for what, edit := range edits {
									e := doc.Edit()
									edit(e)
									plan, err := e.Prepare(wl.WithVerifyEssence())
									if err != nil {
										continue
									}
									var w writerTo
									if _, _, err := plan.Execute(context.Background(), wl.WriteTo(&w, wl.BytesSource(data))); err != nil {
										t.Errorf("a chunk at %d, %s: Prepare accepted and Execute refused: %v", pos, what, err)
										continue
									}
									if bytes.Equal(w.b, data) {
										t.Errorf("a chunk at %d, %s: the write changed nothing", pos, what)
									}
									written[what]++
								}
							}
							for what := range edits {
								if written[what] < parsed/3 {
									t.Errorf("%s: %d of %d files written, want a third or more", what, written[what], parsed)
								}
							}
						})
					}
				}
			}
		}
	}
}

// mp4DataRefs is a dinf whose dref holds entries.
func mp4DataRefs(entries ...[]byte) []byte {
	return testfile.MP4Atom("dinf", testfile.MP4Atom("dref", slices.Concat([]byte{0, 0, 0, 0}, testfile.BE32(len(entries)), slices.Concat(entries...))))
}

// mp4DataRef is a dref entry of a kind with flags, 1 marking this file, and a location.
func mp4DataRef(kind string, flags byte, location string) []byte {
	return testfile.MP4Atom(kind, slices.Concat([]byte{0, 0, 0, flags}, []byte(location)))
}

// refTrack is a tagged file of a sound track holding the audio, 60 bytes of the 120 its mdat holds,
// and a second sound track of two 30-byte chunks at chunks, whose minf holds dinf (nothing for nil)
// and whose stsd holds a sample description for each of refs, the dref entries they name. chaptered
// adds a chapter text track, its samples in an mdat behind the audio's.
func refTrack(dinf []byte, refs []int, chaptered bool, chunks ...uint32) []byte {
	titles := []string{"One", "Two"}
	build := func(audio, text uint32) []byte {
		var descriptions [][]byte
		for _, ref := range refs {
			entry := testfile.MP4StsdEntry("mp4a", 2, 16, 44100)
			binary.BigEndian.PutUint16(entry[14:], uint16(ref))
			descriptions = append(descriptions, entry)
		}
		second := mp4SoundTrakIn(2, dinf, slices.Concat(testfile.MP4Stsd(descriptions...), testfile.MP4SampleTables(chunks, [][]int{{30}, {30}})))
		var tref, kids []byte
		if chaptered {
			tref, kids = testfile.MP4TrefChap(3), testfile.MP4TextTrak(3, 1000, []int{0, 1000}, titles, text)
		}
		first := testfile.MP4Trak("soun", 1, slices.Concat(testfile.MP4StsdAudio(), testfile.MP4SampleTables([]uint32{audio}, [][]int{{30, 30}})), tref)
		udta := testfile.MP4Atom("udta", testfile.MP4Meta(testfile.MP4HdlrMdir(), testfile.MP4Ilst(testfile.MP4Text("\xa9nam", "T"))))
		mdats := testfile.MP4Atom("mdat", bytes.Repeat([]byte{0xA7}, 120))
		if chaptered {
			mdats = append(mdats, testfile.MP4Atom("mdat", testfile.MP4SamplesBlob(titles))...)
		}
		return slices.Concat(testfile.MP4Ftyp(), testfile.MP4Atom("moov", slices.Concat(testfile.MP4Mvhd(1000, 1000), first, second, kids, udta)), mdats)
	}
	probe := build(0, 0)
	return build(uint32(bytes.Index(probe, []byte("mdat"))+4), uint32(bytes.LastIndex(probe, []byte("mdat"))+4))
}

// refChunks reads the second sound track's chunk offsets back: the entries of the file's second stco.
func refChunks(b []byte) []uint32 {
	at := bytes.Index(b, []byte("stco"))
	at += bytes.Index(b[at+4:], []byte("stco")) + 4
	n := int(binary.BigEndian.Uint32(b[at+8:]))
	var out []uint32
	for i := range n {
		out = append(out, binary.BigEndian.Uint32(b[at+12+4*i:]))
	}
	return out
}

// A chunk offset into another file, as a track's dref and the sample descriptions naming it say, stays
// where it is under every write, padding and all, and refuses none: its bytes are no part of this file.
// A track of this file, one whose dref is missing, damaged or no whole reference to another file, and
// one only some of whose descriptions name another file, write as they did: chunks inside the file
// refuse a write that rewrites their bytes, and those past its end move with it.
func TestMP4ChunkIntoAnotherFileStays(t *testing.T) {
	external := mp4DataRefs(mp4DataRef("url ", 0, "file:///media/other.mov\x00"))
	refs := map[string]struct {
		dinf      []byte
		refs      []int
		elsewhere bool
	}{
		"a url of another file":                        {external, []int{1}, true},
		"an alis of another file":                      {mp4DataRefs(mp4DataRef("alis", 0, "\x00\x00\x00\x00\x00\x96Media:other.mov")), []int{1}, true},
		"a urn of another file":                        {mp4DataRefs(mp4DataRef("urn ", 0, "urn:x\x00")), []int{1}, true},
		"the second of a dref whose first is the file": {mp4DataRefs(mp4DataRef("url ", 1, ""), mp4DataRef("url ", 0, "file:///media/other.mov\x00")), []int{2}, true},
		"a url of this file":                           {mp4DataRefs(mp4DataRef("url ", 1, "")), []int{1}, false},
		"no dinf":                                      {nil, []int{1}, false},
		"a dinf of no dref":                            {testfile.MP4Atom("dinf", testfile.MP4Atom("free", nil)), []int{1}, false},
		"a dref declaring more entries than it holds":  {recount(external, 1), []int{1}, false},
		"a dref holding more entries than it declares": {recount(mp4DataRefs(mp4DataRef("url ", 0, "file:///media/other.mov\x00"), mp4DataRef("url ", 0, "file:///media/b.mov\x00")), -1), []int{1}, false},
		"a url of no location":                         {mp4DataRefs(mp4DataRef("url ", 0, "")), []int{1}, false},
		"a url whose location runs past the entry":     {mp4DataRefs(mp4DataRef("url ", 0, "file:///media/other.mov")), []int{1}, false},
		"a url of an empty location":                   {mp4DataRefs(mp4DataRef("url ", 0, "\x00")), []int{1}, false},
		"an alis of no alias":                          {mp4DataRefs(mp4DataRef("alis", 0, "")), []int{1}, false},
		"a urn carrying the self-contained flag":       {mp4DataRefs(mp4DataRef("urn ", 1, "urn:x\x00")), []int{1}, false},
		"an entry of an unknown kind":                  {mp4DataRefs(mp4DataRef("rsrc", 0, "x\x00")), []int{1}, false},
		"a description naming an entry the dref lacks": {external, []int{2}, false},
		"a description naming entry 0":                 {external, []int{0}, false},
		"an entry too short for its flags":             {mp4DataRefs(testfile.MP4Atom("url ", nil)), []int{1}, false},
		"descriptions of another file and this one":    {mp4DataRefs(mp4DataRef("url ", 0, "file:///media/other.mov\x00"), mp4DataRef("url ", 1, "")), []int{1, 2}, false},
	}
	writes := []struct {
		name      string
		chaptered bool
		edit      func(*wl.Editor)
	}{
		{"a growing title", false, setTitle(strings.Repeat("Long ", 40))},
		{"a chapter track written", false, setChapterTitles("A", "B")},
		{"chapters rewritten", true, setChapterTitles("C", "D", "E")},
		{"chapters cleared", true, setChapterTitles()},
	}
	for name, r := range refs {
		for _, chunks := range [][]uint32{{8, 96}, {5000, 9000}, {50000, 90000}} {
			for _, w := range writes {
				t.Run(fmt.Sprintf("%s, chunks at %v, %s", name, chunks, w.name), func(t *testing.T) {
					data := refTrack(r.dinf, r.refs, w.chaptered, chunks...)
					e := mustParseBytes(t, data).Edit()
					w.edit(e)
					plan, err := e.Prepare(wl.WithVerifyEssence())
					if !r.elsewhere && chunks[0] < uint32(len(data)) {
						if !errors.Is(err, waxerr.ErrInvalidData) || !strings.Contains(fmt.Sprint(err), "holds bytes this write rewrites") {
							t.Errorf("prepare: %v, want ErrInvalidData naming bytes the chunk holds", err)
						}
						return
					}
					if err != nil {
						t.Fatal(err)
					}
					out := applyToBytes(t, data, plan)
					want := slices.Clone(chunks)
					if !r.elsewhere {
						for i := range want {
							want[i] += uint32(len(out) - len(data))
						}
					}
					if got := refChunks(out); !slices.Equal(got, want) {
						t.Errorf("the chunks are at %v, want %v", got, want)
					}
				})
			}
		}
	}
}

// recount is a dinf whose dref declares by entries more than it holds.
func recount(dinf []byte, by int) []byte {
	b := slices.Clone(dinf)
	count := bytes.Index(b, []byte("dref")) + 8
	binary.BigEndian.PutUint32(b[count:], uint32(int(binary.BigEndian.Uint32(b[count:]))+by))
	return b
}

// elsewhere puts a dinf naming another file at the start of a trak's minf, and one sample description
// naming it at the start of its stbl.
func elsewhere(trak []byte) []byte {
	dinf := mp4DataRefs(mp4DataRef("url ", 0, "file:///media/other.mov\x00"))
	stsd := testfile.MP4Stsd(testfile.MP4Atom("text", []byte{0, 0, 0, 0, 0, 0, 0, 1}))
	minf := bytes.Index(trak, []byte("minf")) + 4
	stbl := bytes.Index(trak, []byte("stbl")) + 4
	out := slices.Concat(trak[:minf], dinf, trak[minf:stbl], stsd, trak[stbl:])
	for _, c := range []struct {
		name  string
		grows int
	}{{"trak", len(dinf) + len(stsd)}, {"mdia", len(dinf) + len(stsd)}, {"minf", len(dinf) + len(stsd)}, {"stbl", len(stsd)}} {
		at := bytes.Index(out, []byte(c.name)) - 4
		binary.BigEndian.PutUint32(out[at:], binary.BigEndian.Uint32(out[at:])+uint32(c.grows))
	}
	return out
}

// A chapter track's offsets move with the bytes they name whatever its dref says: the reader takes the
// chapter titles from this file, so a growing title leaves them reading back as they were.
func TestMP4ChapterTrackOfAnotherFileKeepsItsTitles(t *testing.T) {
	titles := []string{"One", "Two"}
	build := func(audio, text uint32) []byte {
		chapters := elsewhere(testfile.MP4TextTrak(2, 1000, []int{0, 1000}, titles, text))
		udta := testfile.MP4Atom("udta", testfile.MP4Meta(testfile.MP4HdlrMdir(), testfile.MP4Ilst(testfile.MP4Text("\xa9nam", "T"))))
		sound := testfile.MP4Trak("soun", 1, slices.Concat(testfile.MP4StsdAudio(), testfile.MP4SampleTables([]uint32{audio}, [][]int{{60, 60}})), testfile.MP4TrefChap(2))
		return slices.Concat(testfile.MP4Ftyp(), testfile.MP4Atom("moov", slices.Concat(testfile.MP4Mvhd(1000, 1000), sound, chapters, udta)),
			testfile.MP4Atom("mdat", bytes.Repeat([]byte{0xA7}, 120)), testfile.MP4Atom("mdat", testfile.MP4SamplesBlob(titles)))
	}
	probe := build(0, 0)
	data := build(uint32(bytes.Index(probe, []byte("mdat"))+4), uint32(bytes.LastIndex(probe, []byte("mdat"))+4))
	doc := mustParseBytes(t, data)
	plan, err := doc.Edit().Set(tag.Title, strings.Repeat("Long ", 40)).Prepare(wl.WithVerifyEssence())
	if err != nil {
		t.Fatal(err)
	}
	want := doc.Chapters()
	if got := mustParseBytes(t, applyToBytes(t, data, plan)).Chapters(); len(want) != len(titles) || !slices.Equal(got, want) {
		t.Errorf("the chapters read back as %+v, want %+v", got, want)
	}
}

// A chunk offset into another file names none of this file's bytes, so its chunks are no part of the
// essence or its digest: beside a track of this file, the digest is that track's audio wherever the
// other's chunks point, into this file's mdat, inside the file or past its end. A track of this file
// with chunks in the mdat adds them.
func TestMP4ChunkIntoAnotherFileIsNoPartOfTheEssence(t *testing.T) {
	external := mp4DataRefs(mp4DataRef("url ", 0, "file:///media/other.mov\x00"))
	audio := uint32(bytes.Index(refTrack(external, []int{1}, false, 0, 0), []byte("mdat")) + 4)
	digest := func(dinf []byte, chunks ...uint32) string {
		data := refTrack(dinf, []int{1}, false, chunks...)
		dig, err := mustParseBytes(t, data).HashAudioEssence(context.Background(), wl.WithHashSource(wl.BytesSource(data)))
		if err != nil {
			t.Fatal(err)
		}
		return dig.String()
	}
	want := digest(external, 50000, 90000)
	for _, chunks := range [][]uint32{{audio + 70, audio + 100}, {8, 96}, {5000, 9000}} {
		if got := digest(external, chunks...); got != want {
			t.Errorf("chunks at %v: the digest is %s, want %s", chunks, got, want)
		}
	}
	if got := digest(mp4DataRefs(mp4DataRef("url ", 1, "")), audio+70, audio+100); got == want {
		t.Errorf("a track of this file with chunks in the mdat: the digest is %s, the other track's alone", got)
	}
}

// A file whose one media track's samples lie in another file holds no audio here: it reads with the
// no-audio warning, its digest is refused, and so is a write, as for any file of tags alone. It reports
// the track's properties, its bitrate from its sample sizes: 60 bytes over one second.
func TestMP4TrackOfAnotherFileAloneHoldsNoAudioHere(t *testing.T) {
	external := mp4DataRefs(mp4DataRef("url ", 0, "file:///media/other.mov\x00"))
	for _, chunks := range [][]uint32{{8, 96}, {5000, 9000}} {
		t.Run(fmt.Sprint(chunks), func(t *testing.T) {
			stbl := slices.Concat(testfile.MP4StsdAudio(), testfile.MP4SampleTables(chunks, [][]int{{30}, {30}}))
			udta := testfile.MP4Atom("udta", testfile.MP4Meta(testfile.MP4HdlrMdir(), testfile.MP4Ilst(testfile.MP4Text("\xa9nam", "T"))))
			moov := testfile.MP4Atom("moov", slices.Concat(testfile.MP4Mvhd(1000, 1000), mp4SoundTrakIn(1, external, stbl), udta))
			data := slices.Concat(testfile.MP4Ftyp(), moov, testfile.MP4Atom("mdat", make([]byte, 16)))
			doc := mustParseBytes(t, data)
			if !hasWarning(doc, wl.WarnNoAudioFrames) {
				t.Errorf("warnings %+v, want the no-audio one", doc.Warnings())
			}
			if _, err := doc.HashAudioEssence(context.Background(), wl.WithHashSource(wl.BytesSource(data))); !errors.Is(err, waxerr.ErrInvalidData) || !strings.Contains(fmt.Sprint(err), "no audio essence") {
				t.Errorf("digest: %v, want the refusal of a file of no audio", err)
			}
			if _, err := doc.Edit().Set(tag.Title, "U").Prepare(); !errors.Is(err, waxerr.ErrInvalidData) || !strings.Contains(fmt.Sprint(err), "no audio essence") {
				t.Errorf("prepare: %v, want the refusal of a file of no audio", err)
			}
			if got := doc.Properties().Tracks[0].Bitrate; got != 60*8 {
				t.Errorf("bitrate %d, want %d", got, 60*8)
			}
		})
	}
}

// The reader's refusal of chunk offsets that point behind stray bytes past the last atom counts no
// offset into another file: a file whose only such offsets are of another file reads, and a growing
// title keeps them. A track of this file with the same offsets is refused, as it was.
func TestMP4ChunkIntoAnotherFileMayPointPastStrayBytes(t *testing.T) {
	stray := []byte{0, 0, 0, 5, 1, 2, 3, 4, 5, 6, 7, 8}
	external := mp4DataRefs(mp4DataRef("url ", 0, "file:///media/other.mov\x00"))
	data := append(refTrack(external, []int{1}, false, 50000, 90000), stray...)
	plan, err := mustParseBytes(t, data).Edit().Set(tag.Title, strings.Repeat("Long ", 40)).Prepare(wl.WithVerifyEssence())
	if err != nil {
		t.Fatal(err)
	}
	if got := refChunks(applyToBytes(t, data, plan)); !slices.Equal(got, []uint32{50000, 90000}) {
		t.Errorf("the chunks are at %v, want [50000 90000]", got)
	}
	self := append(refTrack(mp4DataRefs(mp4DataRef("url ", 1, "")), []int{1}, false, 50000, 90000), stray...)
	if _, err := wl.Parse(context.Background(), wl.BytesSource(self)); !errors.Is(err, waxerr.ErrInvalidData) || !strings.Contains(fmt.Sprint(err), "the chunk offsets point behind them") {
		t.Errorf("a track of this file: parse %v, want the refusal of offsets behind stray bytes", err)
	}
}

// A table of a track whose samples lie in another file is not patched, so a chunk of this file over its
// entries holds no byte a write rewrites: a growing title takes the file.
func TestMP4ChunkOverATableOfAnotherFileTakesAWrite(t *testing.T) {
	external := mp4DataRefs(mp4DataRef("url ", 0, "file:///media/other.mov\x00"))
	build := func(audio, over uint32) []byte {
		first := testfile.MP4Trak("soun", 1, slices.Concat(testfile.MP4StsdAudio(), testfile.MP4SampleTables([]uint32{audio, over}, [][]int{{60, 60}, {4}})))
		second := mp4SoundTrakIn(2, external, slices.Concat(testfile.MP4StsdAudio(), testfile.MP4SampleTables([]uint32{50000, 90000}, [][]int{{30}, {30}})))
		udta := testfile.MP4Atom("udta", testfile.MP4Meta(testfile.MP4HdlrMdir(), testfile.MP4Ilst(testfile.MP4Text("\xa9nam", "T"))))
		return slices.Concat(testfile.MP4Ftyp(), testfile.MP4Atom("moov", slices.Concat(testfile.MP4Mvhd(1000, 1000), first, second, udta)),
			testfile.MP4Atom("mdat", bytes.Repeat([]byte{0xA7}, 120)))
	}
	probe := build(0, 0)
	stco := bytes.Index(probe, []byte("stco"))
	stco += bytes.Index(probe[stco+4:], []byte("stco")) + 4
	data := build(uint32(bytes.Index(probe, []byte("mdat"))+4), uint32(stco+14))
	plan, err := mustParseBytes(t, data).Edit().Set(tag.Title, strings.Repeat("Long ", 40)).Prepare(wl.WithVerifyEssence())
	if err != nil {
		t.Fatal(err)
	}
	applyToBytes(t, data, plan)
}

// An offset into another file names none of this file's mdats, so a sample-auxiliary one of a track of
// another file keeps no chapter mdat from going: a chapter rewrite drops the old chapter samples it
// points into.
func TestMP4AuxOffsetIntoAnotherFileKeepsNoChapterMdat(t *testing.T) {
	titles := []string{"One", "Two"}
	external := mp4DataRefs(mp4DataRef("url ", 0, "file:///media/other.mov\x00"))
	build := func(audio, text uint32) []byte {
		first := testfile.MP4Trak("soun", 1, slices.Concat(testfile.MP4StsdAudio(), testfile.MP4SampleTables([]uint32{audio}, [][]int{{60, 60}})), testfile.MP4TrefChap(3))
		second := mp4SoundTrakIn(2, external, slices.Concat(testfile.MP4StsdAudio(), testfile.MP4SampleTables([]uint32{50000}, [][]int{{30}}), mp4Saio(0, false, text)))
		return slices.Concat(testfile.MP4Ftyp(), testfile.MP4Atom("moov", slices.Concat(testfile.MP4Mvhd(1000, 1000), first, second,
			testfile.MP4TextTrak(3, 1000, []int{0, 1000}, titles, text))),
			testfile.MP4Atom("mdat", bytes.Repeat([]byte{0xA7}, 120)), testfile.MP4Atom("mdat", testfile.MP4SamplesBlob(titles)))
	}
	probe := build(0, 0)
	data := build(uint32(bytes.Index(probe, []byte("mdat"))+4), uint32(bytes.LastIndex(probe, []byte("mdat"))+4))
	plan, err := mustParseBytes(t, data).Edit().SetChapters(chaptersFromTitles("C", "D")...).Prepare(wl.WithVerifyEssence())
	if err != nil {
		t.Fatal(err)
	}
	if out := applyToBytes(t, data, plan); bytes.Contains(out, testfile.MP4SamplesBlob(titles)) {
		t.Error("the old chapter samples are still in the file")
	}
}

// A chapter track counts as this file in the reader's refusal of chunk offsets behind stray bytes past
// the last atom too, whatever its dref says, though the rule runs before the reader knows the track:
// one whose chunk lies behind 12 stray bytes is refused, as a chapter track of this file is.
func TestMP4ChapterTrackOfAnotherFileAnswersToTheStrayBytesRule(t *testing.T) {
	titles := []string{"One", "Two"}
	stray := []byte{0, 0, 0, 5, 1, 2, 3, 4, 5, 6, 7, 8}
	for name, track := range map[string]func([]byte) []byte{"of another file": elsewhere, "of this file": func(b []byte) []byte { return b }} {
		t.Run(name, func(t *testing.T) {
			build := func(audio, text uint32) []byte {
				sound := testfile.MP4Trak("soun", 1, slices.Concat(testfile.MP4StsdAudio(), testfile.MP4SampleTables([]uint32{audio}, [][]int{{60, 60}})), testfile.MP4TrefChap(2))
				moov := testfile.MP4Atom("moov", slices.Concat(testfile.MP4Mvhd(1000, 1000), sound, track(testfile.MP4TextTrak(2, 1000, []int{0, 1000}, titles, text))))
				return slices.Concat(testfile.MP4Ftyp(), moov, testfile.MP4Atom("mdat", bytes.Repeat([]byte{0xA7}, 120)), stray)
			}
			probe := build(0, 0)
			data := build(uint32(bytes.Index(probe, []byte("mdat"))+4), uint32(len(probe)-4))
			if _, err := wl.Parse(context.Background(), wl.BytesSource(data)); !errors.Is(err, waxerr.ErrInvalidData) || !strings.Contains(fmt.Sprint(err), "the chunk offsets point behind them") {
				t.Errorf("parse: %v, want the refusal of offsets behind stray bytes", err)
			}
		})
	}
}

package waxlabel_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"

	wl "github.com/colespringer/waxlabel"
	"github.com/colespringer/waxlabel/internal/testfile"
	"github.com/colespringer/waxlabel/tag"
	"github.com/colespringer/waxlabel/waxerr"
)

// keptFields are the fields of the GEOB frame a rewrite keeps the bytes ahead of the audio in, ahead
// of its object: Latin-1, the MIME type, an empty filename and the description.
const keptFields = "\x00application/octet-stream\x00\x00bytes ahead of the audio\x00"

// keptFrame is the GEOB frame of a tag of major version major holding kept as its object.
func keptFrame(major byte, kept []byte) []byte {
	return testfile.ID3Frame(major, "GEOB", slices.Concat([]byte(keptFields), kept))
}

// keptFramePlain is the GEOB frame of a v2.4 tag read plain holding kept as its object: its size
// plain, behind a data-length indicator.
func keptFramePlain(kept []byte) []byte {
	return slices.Concat([]byte("GEOB"), testfile.BE32(4+len(keptFields)+len(kept)), []byte{0, 1},
		testfile.Syncsafe(len(keptFields)+len(kept)), []byte(keptFields), kept)
}

// plainFrames are frames of a v2.4 tag read plain: a PRIV of 200 bytes whose plain size holds a byte
// of 0x80 or more, which no sync-safe writer writes, ahead of a comment of 305 bytes whose size reads
// two ways.
func plainFrames() []byte {
	return slices.Concat(testfile.ID3Frame(3, "PRIV", slices.Concat([]byte("owner\x00"), make([]byte, 194))),
		testfile.ID3Frame(3, "COMM", slices.Concat([]byte("\x00eng\x00"), bytes.Repeat([]byte("c"), 300))))
}

// leadingBytes is how many bytes the native view of doc keeps between its leading tags and its
// stream, 0 for none.
func leadingBytes(doc *wl.Document) int {
	for _, e := range doc.Native().Describe() {
		if e.Kind == "leading bytes" {
			return e.Size
		}
	}
	return 0
}

// coverRunningOn is a 70 KiB front cover whose size runs 100 bytes past its own.
func coverRunningOn() []byte {
	cover := testfile.FrontCover("image/png", append(testfile.PNG(), bytes.Repeat([]byte{0xA5}, 70<<10)...))
	copy(cover[4:8], testfile.BE32(len(cover)-10+100))
	return cover
}

// keptShape is a file, src, that holds stream behind a leading tag and bytes kept ahead of it.
type keptShape struct {
	name        string
	src, stream []byte
}

// keptShapes are files that hold stream behind a leading tag of a wrong size, read short of the
// stream with bytes kept ahead of it that a tag of a true size would leave hiding it: a 70 KiB cover
// that runs on into the audio, the tag read up to it; 70 KiB of bytes no frame holds; stale MPEG
// frames of another sample rate or format behind the frames of a tag past the end of the file, or of
// a tag whose size ends at the stream; a first frame whose successor is damaged, which nothing
// confirms, the tag's last frame running on into it; and the bytes no frame holds and the stale
// frames behind a v2.4 tag whose comment, padded, is 128 bytes or more, so its size reads two ways.
func keptShapes(t *testing.T) []keptShape {
	t.Helper()
	title := testfile.TextFrame(3, "TIT2", "Tag Title")
	frames := slices.Concat(title, testfile.TextFrame(3, "TALB", "Tag Album"))
	fill := bytes.Repeat([]byte{1}, 40)
	junk := bytes.Repeat([]byte{0xA5}, 70<<10)
	comment := slices.Concat([]byte("\x00eng\x00"), bytes.Repeat([]byte("c"), 300))
	v24 := slices.Concat(testfile.TextFrame(4, "TIT2", "Tag Title"), testfile.ID3Frame(4, "COMM", comment), make([]byte, 300))
	at48k := bytes.Repeat(slices.Concat([]byte{0xFF, 0xFB, 0x94, 0x00}, make([]byte, 380)), 3)
	mp3Damaged := bytes.Repeat(slices.Concat([]byte{0xFF, 0xFB, 0x90, 0x00}, bytes.Repeat([]byte{0x55}, 413)), 40)
	copy(mp3Damaged[417:], []byte{1, 2, 3, 4})
	adtsDamaged := bytes.Repeat(adtsStream(2, 1, 400), 40)
	copy(adtsDamaged[407:], []byte{1, 2, 3, 4})
	var shapes []keptShape
	add := func(name string, lead, stream []byte) {
		shapes = append(shapes, keptShape{name, slices.Concat(lead, stream), stream})
	}
	for _, s := range []struct {
		name                 string
		data, stale, damaged []byte
	}{{"MP3", mp3Audio(t), at48k, mp3Damaged}, {"ADTS", readFixture(t, notagsAAC), mp3Frames(3), adtsDamaged}} {
		over := len(s.data) + 1000
		add(s.name+", a 70 KiB cover running on into the audio", declaring(testfile.ID3v2(3, title, coverRunningOn()), over), s.data)
		add(s.name+", 70 KiB of bytes no frame holds", slices.Concat(declaring(testfile.ID3v2(3, title), over+len(junk)), junk), s.data)
		add(s.name+", stale MPEG frames behind a tag past the end", declaring(testfile.ID3v2(3, frames, fill, s.stale, fill), over), s.data)
		add(s.name+", stale MPEG frames behind a tag of a true size", testfile.ID3v2(3, frames, fill, mp3Frames(2), fill), s.data)
		add(s.name+", a first frame whose successor is damaged", declaring(overrunningTag(3, 30), len(s.damaged)+1000), s.damaged)
		add(s.name+", 70 KiB of bytes no frame holds behind a v2.4 tag", slices.Concat(declaring(testfile.ID3v2(4, v24), over+len(junk)), junk), s.data)
		add(s.name+", stale MPEG frames behind a v2.4 tag", declaring(testfile.ID3v2(4, v24, s.stale, fill), over), s.data)
	}
	return shapes
}

// An MP3 or ADTS rewrite of a file whose leading tag of a wrong size is read short of the stream,
// where the tag written with a true size and the bytes kept ahead of the stream behind it would leave
// the stream where detection does not find it, puts those bytes into one GEOB frame of the tag, its
// first in v2.4 (header, GEOB, frames, padding, audio) and its last in v2.3 (header, frames, GEOB,
// padding, audio). The plan names the move with the byte count; the output reads as the clean
// stream with the edit and the tag's own frames, warning of neither the tag's size nor bytes ahead
// of the stream, and lists the GEOB with its description; a second edit keeps the frame byte for
// byte.
func TestRewriteKeepsTheBytesAheadOfTheAudioInAFrame(t *testing.T) {
	for _, c := range keptShapes(t) {
		t.Run(c.name, func(t *testing.T) {
			editsWithTheBytesInAFrame(t, c.src, c.stream)
		})
	}
}

// editsWithTheBytesInAFrame checks src, which holds stream behind a leading tag the format owns and
// bytes kept ahead of the stream that an edit moves into a GEOB frame of the tag.
func editsWithTheBytesInAFrame(t *testing.T, src, stream []byte) {
	t.Helper()
	doc := mustParseBytes(t, src)
	n := leadingBytes(doc)
	if n == 0 || !essenceOf(t, src).Equal(essenceOf(t, stream)) {
		t.Fatalf("native view %+v; want bytes kept ahead of the stream, read with the clean digest", doc.Native().Describe())
	}
	kept := src[len(src)-len(stream)-n : len(src)-len(stream)]
	if caps := doc.Capabilities(); caps.ReadOnly {
		t.Fatalf("read-only: %v", caps.ReadOnlyReason())
	}
	plan, err := doc.Edit().Set(tag.Artist, "Edited").Prepare(wl.WithVerifyEssence())
	if err != nil {
		t.Fatal(err)
	}
	if op := fmt.Sprintf("%d leading byte(s) moved into a GEOB frame", n); !slices.Contains(plan.Report().Operations, op) {
		t.Errorf("operations %q, want %q", plan.Report().Operations, op)
	}
	out := applyToBytes(t, src, plan)
	major := out[3]
	frame := keptFrame(major, kept)
	// The GEOB is a v2.4 tag's first frame, where a frame read two ways cannot land a reading in it,
	// and a v2.3 tag's last.
	at := bytes.Index(out, frame)
	if first := at == 10; at < 0 || first != (major == 4) || !bytes.HasSuffix(out, stream) || !first && !allZeros(out[at+len(frame):len(out)-len(stream)]) {
		t.Fatalf("the output does not hold the GEOB of the %d kept bytes as the tag's first frame in v2.4 or last in v2.3, padding behind the frames, and the stream", n)
	}
	if size, err := tagSize(out); err != nil || size != len(out)-len(stream) {
		t.Errorf("the tag declares %d bytes (%v), want the %d up to the stream", size, err, len(out)-len(stream))
	}
	re := mustParseBytes(t, out)
	if re.Format() != doc.Format() || !essenceOf(t, out).Equal(essenceOf(t, stream)) {
		t.Fatalf("read back as %v; want %v with the clean digest", re.Format(), doc.Format())
	}
	if f := re.Fields(); f.Title != doc.Fields().Title || !slices.Equal(f.Artists, []string{"Edited"}) {
		t.Errorf("read back: title %q, artists %q; want the tag's title and the edit", f.Title, f.Artists)
	}
	if hasWarning(re, wl.WarnMalformedTagEntry) || hasWarning(re, wl.WarnLeadingBytes) {
		t.Errorf("warnings %v, want none of the tag's size or of bytes ahead of the stream", re.Warnings())
	}
	if !slices.Contains(re.Native().Describe(), wl.NativeEntry{Kind: "  GEOB", Size: len(keptFields) + n, Note: "description: bytes ahead of the audio"}) {
		t.Errorf("native view %+v, want the GEOB listed with its description", re.Native().Describe())
	}
	plan, err = re.Edit().Set(tag.Album, "Again").Prepare(wl.WithVerifyEssence())
	if err != nil {
		t.Fatal(err)
	}
	again := applyToBytes(t, out, plan)
	if !bytes.Contains(again, frame) || !bytes.HasSuffix(again, stream) || !essenceOf(t, again).Equal(essenceOf(t, stream)) {
		t.Error("a second edit did not keep the GEOB byte for byte ahead of the stream")
	}
	if f := mustParseBytes(t, again).Fields(); f.Album != "Again" || !slices.Equal(f.Artists, []string{"Edited"}) {
		t.Errorf("after a second edit: album %q, artists %q", f.Album, f.Artists)
	}
}

// allZeros reports whether every byte of b is zero.
func allZeros(b []byte) bool { return len(bytes.Trim(b, "\x00")) == 0 }

// tagSize is the size the ID3v2 tag b opens with declares, its header included.
func tagSize(b []byte) (int, error) {
	if len(b) < 10 || string(b[:3]) != "ID3" {
		return 0, errors.New("no ID3v2 header")
	}
	return 10 + (int(b[6])<<21 | int(b[7])<<14 | int(b[8])<<7 | int(b[9])), nil
}

// Where the bytes kept ahead of the stream leave it found behind a tag of a true size, a rewrite
// keeps them behind the tag, as before: the frame running on into the audio behind a 70 KiB cover,
// and behind a PRIV holding two MPEG frames, the tag read up to that frame and its 20 bytes kept.
func TestBytesThatHideNoStreamStayBehindTheTag(t *testing.T) {
	title := testfile.TextFrame(3, "TIT2", "Tag Title")
	talb := slices.Concat([]byte("TALB"), testfile.BE32(10+100), []byte{0, 0}, []byte("\x00Tag Album"))
	cover := testfile.FrontCover("image/png", append(testfile.PNG(), bytes.Repeat([]byte{0xA5}, 70<<10)...))
	priv := testfile.ID3Frame(3, "PRIV", slices.Concat([]byte("owner\x00"), mp3Frames(2)))
	mp3 := mp3Audio(t)
	for name, lead := range map[string][]byte{
		"a 70 KiB cover":            declaring(testfile.ID3v2(3, title, cover, talb), len(mp3)+1000),
		"a PRIV holding two frames": declaring(testfile.ID3v2(3, title, priv, talb), len(mp3)+1000),
	} {
		t.Run(name, func(t *testing.T) {
			src := slices.Concat(lead, mp3)
			doc := mustParseBytes(t, src)
			if leadingBytes(doc) != 20 {
				t.Fatalf("native view %+v, want the tag read up to its frame running on, 20 bytes kept", doc.Native().Describe())
			}
			plan, err := doc.Edit().Set(tag.Artist, "Edited").Prepare(wl.WithVerifyEssence())
			if err != nil {
				t.Fatal(err)
			}
			out := applyToBytes(t, src, plan)
			if !bytes.HasSuffix(out, src[len(lead)-20:]) || bytes.Contains(out, []byte(keptFields)) {
				t.Error("the edit did not keep the 20 bytes behind the tag, outside any frame")
			}
			if re := mustParseBytes(t, out); leadingBytes(re) != 20 || !essenceOf(t, out).Equal(essenceOf(t, mp3)) {
				t.Errorf("read back with %d bytes ahead of the stream, want 20 and the clean digest", leadingBytes(re))
			}
		})
	}
}

// filler is a source of size bytes: head, then bytes of fill up to tail, which ends it. It holds
// what a file far over the ID3v2 size field holds without allocating it.
type filler struct {
	head, tail []byte
	fill       []byte // a run of the fill byte, copied as often as the run takes
	size       int64
}

func (f filler) Size() int64 { return f.size }

func (f filler) ReadAt(p []byte, off int64) (int, error) {
	n := 0
	for n < len(p) && off < f.size {
		tailAt := f.size - int64(len(f.tail))
		var k int
		switch {
		case off < int64(len(f.head)):
			k = copy(p[n:], f.head[off:])
		case off >= tailAt:
			k = copy(p[n:], f.tail[off-tailAt:])
		default:
			k = copy(p[n:min(len(p), n+int(min(int64(len(f.fill)), tailAt-off)))], f.fill)
		}
		n, off = n+k, off+int64(k)
	}
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

// Bytes kept ahead of the stream that, with the tag's frames, a GEOB frame would hold past the
// 28-bit size field of the tag refuse an edit when it is prepared, as content too large: a tag
// declaring the most that field holds, read as its title, its stream 20 bytes short of that end.
func TestKeptBytesPastTheTagsSizeRefuseAnEdit(t *testing.T) {
	if testing.Short() {
		t.Skip("parses a source of 256 MiB")
	}
	mp3 := mp3Audio(t)
	tg := testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "Tag Title"))
	copy(tg[6:10], testfile.Syncsafe(1<<28-1))
	src := filler{head: tg, tail: mp3, fill: bytes.Repeat([]byte{0xA5}, 64<<10), size: 1<<28 - 20 + int64(len(mp3))}
	doc, err := wl.Parse(context.Background(), src)
	if err != nil {
		t.Fatal(err)
	}
	if n := leadingBytes(doc); n != 1<<28-20-len(tg) {
		t.Fatalf("native view %+v, want the tag read as its title and the bytes up to the stream kept", doc.Native().Describe())
	}
	if _, err := doc.Edit().Set(tag.Artist, "Edited").Prepare(); !errors.Is(err, waxerr.ErrContentTooLarge) || !strings.Contains(err.Error(), "28-bit") {
		t.Errorf("edit: err = %v, want it refused as content too large for the tag's size field", err)
	}
}

// A rewrite that keeps a stray leading tag whose true size would leave the stream where detection
// does not find it, the bytes kept ahead of the stream behind the tag, appends a GEOB holding those
// bytes to the tag, its frames and padding kept byte for byte and its size true: MPEG frames or 70
// KiB of bytes no frame holds behind a tag past the end of the file, ahead of each stream that
// keeps a stray tag. The file takes any edit, the plan names the move, and the output reads as the
// clean stream behind a tag of a true size, warns of neither the tag's size nor bytes ahead of the
// stream, keeps the tag byte for byte on a second edit, and a legacy strip writes the stream alone.
func TestStrayTagHoldsTheBytesAheadOfTheStreamInAFrame(t *testing.T) {
	title := testfile.TextFrame(3, "TIT2", "Tag Title")
	junk := bytes.Repeat([]byte{0xA5}, 70<<10)
	for _, s := range taggedStreams(t) {
		if s.own {
			continue
		}
		over := len(s.data) + 1000
		for name, kept := range map[string][]byte{"MPEG frames": mp3Frames(3), "70 KiB of bytes no frame holds": junk} {
			t.Run(s.name+"/"+name, func(t *testing.T) {
				head := testfile.ID3v2(3, title, keptFrame(3, kept))
				strayHoldsTheBytesInAFrame(t, slices.Concat(declaring(testfile.ID3v2(3, title), over+len(kept)), kept, s.data), s.data, head, len(kept))
			})
		}
	}

	// The tag the GEOB goes in is the last of the chain, a tag a rewrite writes as the file holds it
	// ahead of it, its padding behind the GEOB, its footer last, the GEOB ahead of a v2.4 tag's own
	// frames, carrying a data-length indicator where they are read plain; a tag read as its header
	// alone holds the GEOB alone, its flags clear. A v2.2 tag holds a GEO frame, and an extended
	// header stating neither a CRC nor restrictions stays ahead of the frames as the file holds it,
	// a v2.3 one's padding size among them.
	flac := readFixture(t, notagsFLAC)
	over := len(flac) + 1000
	frames := mp3Frames(3)
	one := testfile.ID3v2(3, title)
	two := testfile.ID3v2(3, testfile.TextFrame(3, "TALB", "Tag Album"))
	padded := testfile.ID3v2(3, title, make([]byte, 100))
	unsynced := slices.Clone(one)
	unsynced[5] = 0x80
	body := testfile.TextFrame(4, "TIT2", "Tag Title")
	size := testfile.Syncsafe(len(body) + over)
	footered := slices.Concat([]byte("ID3\x04\x00\x10"), size, body, []byte("3DI\x04\x00\x10"), size)
	geob4 := keptFrame(4, frames)
	trueSize := testfile.Syncsafe(len(body) + len(geob4))
	v22 := textFrame22("TT2", "Tag Title")
	ext4, ext3 := []byte{0, 0, 0, 6, 1, 0}, []byte{0, 0, 0, 6, 0, 0, 0, 0, 0, 50}
	extended := func(major byte, ext []byte, frames ...[]byte) []byte {
		body := slices.Concat(ext, slices.Concat(frames...))
		return slices.Concat([]byte{'I', 'D', '3', major, 0, 0x40}, testfile.Syncsafe(len(body)), body)
	}
	for _, c := range []struct {
		name       string
		lead, want []byte
		kept       int
	}{
		{"the second tag of a chain", slices.Concat(one, declaring(two, over)), slices.Concat(one, testfile.ID3v2(3, two[10:], keptFrame(3, frames))), len(frames)},
		{"a tag padded behind its frames", declaring(padded, over), testfile.ID3v2(3, title, keptFrame(3, frames), make([]byte, 100)), len(frames)},
		{"a tag unsynchronised as a whole, read as its header", declaring(unsynced, over), testfile.ID3v2(3, keptFrame(3, slices.Concat(title, frames))), len(title) + len(frames)},
		{"a v2.4 tag whose footer is read", footered, slices.Concat([]byte("ID3\x04\x00\x10"), trueSize, geob4, body, []byte("3DI\x04\x00\x10"), trueSize), len(frames)},
		{"a v2.4 tag read plain", declaring(testfile.ID3v2(4, plainFrames()), over), testfile.ID3v2(4, keptFramePlain(frames), plainFrames()), len(frames)},
		{"a v2.2 tag", declaring(testfile.ID3v2(2, v22), over), testfile.ID3v2(2, v22, frame22("GEO", slices.Concat([]byte(keptFields), frames))), len(frames)},
		{"a v2.4 tag with an extended header", declaring(extended(4, ext4, body), over), extended(4, ext4, geob4, body), len(frames)},
		{"a padded v2.3 tag with an extended header", declaring(extended(3, ext3, title, make([]byte, 50)), over), extended(3, ext3, title, keptFrame(3, frames), make([]byte, 50)), len(frames)},
	} {
		t.Run("FLAC/"+c.name, func(t *testing.T) {
			strayHoldsTheBytesInAFrame(t, slices.Concat(c.lead, frames, flac), flac, c.want, c.kept)
		})
	}
}

// strayHoldsTheBytesInAFrame checks src, which holds stream behind a stray leading tag and n bytes
// kept ahead of the stream that an edit moves into a GEOB of the tag, the output opening with head.
func strayHoldsTheBytesInAFrame(t *testing.T, src, stream, head []byte, n int) {
	t.Helper()
	doc := mustParseBytes(t, src)
	if doc.Format() != mustParseBytes(t, stream).Format() || !essenceOf(t, src).Equal(essenceOf(t, stream)) {
		t.Fatalf("format %v, want the stream read with the clean digest", doc.Format())
	}
	if caps := doc.Capabilities(); caps.ReadOnly || caps.StripOnlyReason() != nil {
		t.Fatalf("read-only %v (%v), strip-only %v; want any write", caps.ReadOnly, caps.ReadOnlyReason(), caps.StripOnlyReason())
	}
	plan, err := doc.Edit().Set(tag.Album, "Edited").Prepare(wl.WithVerifyEssence())
	if err != nil {
		t.Fatal(err)
	}
	if op := fmt.Sprintf("%d leading byte(s) moved into a GEOB frame", n); !slices.Contains(plan.Report().Operations, op) {
		t.Errorf("operations %q, want %q", plan.Report().Operations, op)
	}
	out := applyToBytes(t, src, plan)
	if !bytes.HasPrefix(out, head) {
		t.Fatalf("the rewrite opens with %q, want %q", out[:min(len(out), len(head))], head)
	}
	re := mustParseBytes(t, out)
	if re.Format() != doc.Format() || re.Fields().Album != "Edited" || !essenceOf(t, out).Equal(essenceOf(t, stream)) {
		t.Errorf("read back as %v, album %q; want %v with the edit and the clean digest", re.Format(), re.Fields().Album, doc.Format())
	}
	// A chain's tags behind its first are bytes ahead of the stream to a stray tag's reader.
	first, err := tagSize(head)
	if err != nil {
		t.Fatal(err)
	}
	behind := slices.ContainsFunc(re.Warnings(), func(w wl.Warning) bool {
		return w.Code == wl.WarnLeadingBytes && !strings.HasPrefix(w.Message, fmt.Sprintf("%d byte(s) ", len(head)-first))
	})
	if hasWarning(re, wl.WarnMalformedTagEntry) || behind || aheadOfStream(t, re) != len(head) {
		t.Errorf("warnings %v, %d bytes ahead of the stream; want the tags' %d alone, and no warning of their size or of bytes ahead of the stream but a chain's tags",
			re.Warnings(), aheadOfStream(t, re), len(head))
	}
	plan, err = re.Edit().Set(tag.Album, "Again").Prepare(wl.WithVerifyEssence())
	if err != nil {
		t.Fatal(err)
	}
	if again := applyToBytes(t, out, plan); !bytes.HasPrefix(again, head) || mustParseBytes(t, again).Fields().Album != "Again" {
		t.Error("a second edit did not keep the tags byte for byte")
	}
	plan, err = re.Edit().Prepare(wl.WithLegacyPolicy(wl.LegacyStrip), wl.WithVerifyEssence())
	if err != nil {
		t.Fatal(err)
	}
	if stripped := applyToBytes(t, out, plan); !bytes.Equal(stripped, out[len(head):]) {
		t.Errorf("the strip of the rewrite wrote %d bytes, want the %d of its stream", len(stripped), len(out)-len(head))
	}
}

// A stray tag of a wrong size ahead of MPEG frames and a WavPack stream whose first block's marker
// is damaged: an edit holds the frames in a GEOB frame of the tag, the damaged block right behind
// it, read as the stream's first, every sample counted; a strip, which would leave the file opening
// with that block, is still refused.
func TestStrayTagHoldsTheBytesAheadOfADamagedBlock(t *testing.T) {
	wv := readFixture(t, sampleWV)
	damaged := slices.Clone(wv)
	copy(damaged, "xxxx")
	title := testfile.TextFrame(3, "TIT2", "Tag Title")
	frames := mp3Frames(3)
	src := slices.Concat(declaring(testfile.ID3v2(3, title), len(wv)+1000), frames, damaged)
	doc := mustParseBytes(t, src)
	plan, err := doc.Edit().Set(tag.Album, "Edited").Prepare(wl.WithVerifyEssence())
	if err != nil {
		t.Fatal(err)
	}
	head := testfile.ID3v2(3, title, keptFrame(3, frames))
	out := applyToBytes(t, src, plan)
	re := mustParseBytes(t, out)
	if !bytes.HasPrefix(out, head) || aheadOfStream(t, re) != len(head) || re.Properties().First().TotalSamples != 66150 ||
		!essenceOf(t, out).Equal(essenceOf(t, src)) {
		t.Errorf("read back with %d bytes ahead of the stream and %d samples; want the tag holding the frames, %d bytes, and 66150",
			aheadOfStream(t, re), re.Properties().First().TotalSamples, len(head))
	}
	for name, d := range map[string]*wl.Document{"the file": doc, "the rewrite": re} {
		if _, err := d.Edit().Prepare(wl.WithLegacyPolicy(wl.LegacyStrip)); !errors.Is(err, waxerr.ErrInvalidData) || !strings.Contains(err.Error(), "not recognized") {
			t.Errorf("strip of %s: err = %v, want it refused, the file opening with the damaged block", name, err)
		}
	}
}

// Bytes ahead of the stream a frame of a stray tag would hold past its size field leave a rewrite
// that keeps the tag refused, as content too large, and a legacy strip written, which lint, as on
// every file a write must strip, does not mark fixable: a v2.2 tag, whose frame sizes are 24 bits,
// ahead of 17 MiB of bytes no frame holds and FLAC.
func TestStrayTagTooSmallForTheBytesIsWrittenOnlyStripped(t *testing.T) {
	flac := readFixture(t, notagsFLAC)
	const kept = 17 << 20
	tg := slices.Concat([]byte{'I', 'D', '3', 2, 0, 0}, testfile.Syncsafe(len(textFrame22("TT2", "Tag Title"))+kept+len(flac)+1000), textFrame22("TT2", "Tag Title"))
	src := filler{head: tg, tail: flac, fill: bytes.Repeat([]byte{0xA5}, 64<<10), size: int64(len(tg)) + kept + int64(len(flac))}
	doc, err := wl.Parse(context.Background(), src)
	if err != nil {
		t.Fatal(err)
	}
	caps := doc.Capabilities()
	if why := caps.StripOnlyReason(); caps.ReadOnly || !errors.Is(why, waxerr.ErrContentTooLarge) || !strings.Contains(why.Error(), fmt.Sprintf("the %d bytes", kept)) {
		t.Errorf("read-only %v (%v), strip-only %v; want only a strip written, the rest content too large", caps.ReadOnly, caps.ReadOnlyReason(), why)
	}
	if _, err := doc.Edit().Set(tag.Album, "Edited").Prepare(); !errors.Is(err, waxerr.ErrContentTooLarge) {
		t.Errorf("edit: err = %v, want it refused as content too large", err)
	}
	if _, err := doc.Edit().Set(tag.Album, "Edited").Prepare(wl.WithLegacyPolicy(wl.LegacyStrip)); err != nil {
		t.Errorf("strip: %v", err)
	}
	// Its fix would keep the tag or drop the bytes behind it, which nothing proves redundant.
	for _, f := range doc.Lint() {
		if f.Fixable {
			t.Errorf("finding %s is fixable", f.Code)
		}
	}
}

// A tag of a stray chain that cannot be read within the parse limits takes no frame: the nearest tag
// ahead of it that can holds the bytes ahead of the stream, that tag among them, else only a legacy
// strip is written, the limits the reason where the nearest tag is over them. A tag ahead of the
// nearest over the element cap, the nearest flagging every frame unsynchronised; the nearest over
// the allocation limit, a title tag ahead of it; and the same, the tag ahead flagging every frame
// unsynchronised. Each parses under those limits, its stream read with the clean digest.
func TestStrayTagOverTheLimitsHoldsNoBytes(t *testing.T) {
	flac := readFixture(t, notagsFLAC)
	frames := mp3Frames(3)
	title := testfile.TextFrame(3, "TIT2", "Tag Title")
	var txxx [][]byte
	for i := range 10 {
		txxx = append(txxx, testfile.ID3Frame(3, "TXXX", fmt.Appendf(nil, "\x00d%d\x00v", i)))
	}
	many := testfile.ID3v2(3, txxx...)
	unsynced := testfile.ID3v2(4, testfile.TextFrame(4, "TIT2", "Tag Title"))
	unsynced[5] = 0x80
	big := declaring(testfile.ID3v2(3, testfile.ID3Frame(3, "PRIV", slices.Concat([]byte("owner\x00"), make([]byte, 100<<10)))), len(frames)+len(flac)+1000)
	over := len(frames) + len(flac) + 1000
	for _, c := range []struct {
		name   string
		limits wl.Limits
		lead   []byte
		head   []byte // what an edit opens with, nil where only a strip is written
		why    string
	}{
		{"a tag over the element cap ahead of the nearest", wl.Limits{MaxElements: 8}, slices.Concat(many, declaring(unsynced, over)), nil,
			"the nearest flags every frame unsynchronised"},
		{"the nearest over the allocation limit", wl.Limits{MaxAllocBytes: 96 << 10}, slices.Concat(testfile.ID3v2(3, title), big),
			testfile.ID3v2(3, title, keptFrame(3, slices.Concat(big, frames))), ""},
		{"the nearest over the allocation limit, none ahead of it able to hold the bytes", wl.Limits{MaxAllocBytes: 96 << 10}, slices.Concat(unsynced, big), nil,
			"the nearest cannot be read within the parse limits"},
	} {
		t.Run(c.name, func(t *testing.T) {
			src := slices.Concat(c.lead, frames, flac)
			doc, err := wl.Parse(context.Background(), wl.BytesSource(src), wl.WithLimits(c.limits))
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			if doc.Format() != wl.FormatFLAC || !essenceOf(t, src).Equal(essenceOf(t, flac)) {
				t.Fatalf("format %v, want FLAC read with the clean digest", doc.Format())
			}
			caps := doc.Capabilities()
			if c.head == nil {
				if why := caps.StripOnlyReason(); caps.ReadOnly || why == nil || !strings.Contains(why.Error(), c.why) {
					t.Errorf("read-only %v (%v), strip-only %v; want only a strip written, for %q", caps.ReadOnly, caps.ReadOnlyReason(), why, c.why)
				}
				return
			}
			if caps.ReadOnly || caps.StripOnlyReason() != nil {
				t.Fatalf("read-only %v (%v), strip-only %v; want any write", caps.ReadOnly, caps.ReadOnlyReason(), caps.StripOnlyReason())
			}
			plan, err := doc.Edit().Set(tag.Album, "Edited").Prepare(wl.WithVerifyEssence())
			if err != nil {
				t.Fatal(err)
			}
			out := applyToBytes(t, src, plan)
			if !bytes.HasPrefix(out, c.head) || mustParseBytes(t, out).Fields().Album != "Edited" || !essenceOf(t, out).Equal(essenceOf(t, flac)) {
				t.Errorf("the rewrite opens with %d bytes unlike the title tag holding the over-limit tag and the frames, or reads back otherwise", len(out)-len(flac))
			}
		})
	}
}

// A tag still read two ways inside the bytes a GEOB holds is walked by no reading once written, so it
// leaves the edit open: a stray v2.4 tag whose comment's size reads two ways, both short of the MPEG
// frames behind it, that cannot take a frame itself, its every frame flagged unsynchronised, behind a
// title tag, which holds it and the frames in its GEOB.
func TestTagReadTwoWaysInsideTheKeptBytesLeavesTheEditOpen(t *testing.T) {
	flac := readFixture(t, notagsFLAC)
	frames := mp3Frames(3)
	long := strings.Repeat("c", 300)
	twoWays := testfile.ID3v2(4, testfile.TextFrame(4, "TIT2", "Tag Title"),
		slices.Concat([]byte("COMM"), testfile.BE32(5+len(long)), []byte{0, 0}, []byte("\x00eng\x00"), []byte(long)))
	twoWays[5] = 0x80
	tied := slices.Concat(declaring(twoWays, len(flac)+1000), bytes.Repeat([]byte("stale tag bytes "), 30))
	title := testfile.TextFrame(3, "TIT2", "Tag Title")
	src := slices.Concat(testfile.ID3v2(3, title), tied, frames, flac)
	alone := mustParseBytes(t, slices.Concat(tied, flac)).Capabilities()
	if why := alone.StripOnlyReason(); why == nil || !strings.Contains(why.Error(), "two ways") {
		t.Fatalf("setup: strip-only %v; want the tag ahead of the stream alone refused, read two ways", why)
	}
	plan, err := mustParseBytes(t, src).Edit().Set(tag.Album, "Edited").Prepare(wl.WithVerifyEssence())
	if err != nil {
		t.Fatal(err)
	}
	out := applyToBytes(t, src, plan)
	if !bytes.HasPrefix(out, testfile.ID3v2(3, title, keptFrame(3, slices.Concat(tied, frames)))) ||
		mustParseBytes(t, out).Fields().Album != "Edited" || !essenceOf(t, out).Equal(essenceOf(t, flac)) {
		t.Error("the rewrite does not hold the tag read two ways and the frames in the title tag's GEOB, or reads back otherwise")
	}
}

// Kept bytes a GEOB holds are walked by no reading of its tag, so a crafted object cannot sway the
// read: an MP3's v2.4 tag holding a 200-byte PRIV, whose plain size, read past it, would land 66
// bytes into the object of a GEOB behind it, where known frames of plain sizes chain into the
// padding. The edit reads back as edited, with no frame of the object.
func TestCraftedKeptBytesDoNotSwayTheReadOfTheirTag(t *testing.T) {
	mp3 := mp3Audio(t)
	priv := testfile.ID3Frame(4, "PRIV", slices.Concat([]byte("owner\x00"), bytes.Repeat([]byte{0x5A}, 194)))
	junk := bytes.Repeat([]byte{0xA5}, 70<<10)
	kept := slices.Concat(bytes.Repeat([]byte{0xA5}, 66),
		[]byte("TALB"), testfile.BE32(10), []byte{0, 0}, []byte("\x00Crafted!!"),
		[]byte("TPE1"), testfile.BE32(len(junk)+100), []byte{0, 0}, junk)
	lead := declaring(testfile.ID3v2(4, testfile.TextFrame(4, "TIT2", "Tag Title"), priv, make([]byte, 128)), len(kept)+len(mp3)+1000)
	src := slices.Concat(lead, kept, mp3)
	if leadingBytes(mustParseBytes(t, src)) != len(kept) {
		t.Fatal("setup: the tag is not read up to the crafted bytes")
	}
	plan, err := mustParseBytes(t, src).Edit().Set(tag.Title, "Edited").Prepare(wl.WithVerifyEssence())
	if err != nil {
		t.Fatal(err)
	}
	out := applyToBytes(t, src, plan)
	if f := mustParseBytes(t, out).Fields(); f.Title != "Edited" || f.Album != "" || len(f.Artists) != 0 || !bytes.Contains(out, keptFrame(4, kept)) {
		t.Errorf("read back: title %q, album %q, artists %d; want the edit and no frame of the GEOB's object", f.Title, f.Album, len(f.Artists))
	}
}

// The same holds for a stray v2.4 tag read plain, whose GEOB is written plain: its shorter,
// sync-safe reading, which lands inside the object, is told from the plain one by the data-length
// indicator the GEOB carries. The tag's frames are written plain, a comment's sync-safe size landing
// on a frame of an unknown ID inside it that ends where the frames do, so the sync-safe reading
// steps fewer known frames and the plain one is read; the GEOB's sync-safe size lands 19692 bytes into
// its object, where known frames chain to the end of the tag. The edit reads back with the stray
// tag's own frames in the legacy view and none of the object's.
func TestCraftedKeptBytesDoNotSwayAPlainStrayTag(t *testing.T) {
	flac := readFixture(t, notagsFLAC)
	text := slices.Concat(bytes.Repeat([]byte("c"), 172), []byte("XXXX"), testfile.Syncsafe(305-187+21+20), []byte{0, 0}, bytes.Repeat([]byte("c"), 118))
	comm := slices.Concat([]byte("COMM"), testfile.BE32(305), []byte{0, 0}, []byte("\x00eng\x00"), text)
	frames := slices.Concat(testfile.TextFrame(4, "TIT2", "Tag Title"), comm, testfile.TextFrame(4, "TPE1", "Tag Artist"), testfile.TextFrame(4, "TALB", "Tag Album"))
	const n = 0x11A20 - 52 // the GEOB's body, read sync-safe, is 19744 bytes: no size byte is 0x80 or more
	chain := slices.Concat(testfile.TextFrame(4, "TCON", ""), testfile.TextFrame(4, "TCOM", ""), []byte("TPE2"), testfile.Syncsafe(n-19692-32), []byte{0, 0})
	kept := slices.Concat(bytes.Repeat([]byte{0xA5}, 19692), chain, bytes.Repeat([]byte{0xA5}, n-19692-len(chain)))
	src := slices.Concat(declaring(testfile.ID3v2(4, frames), n+len(flac)+1000), kept, flac)
	doc := mustParseBytes(t, src)
	if !hasFamily(doc, wl.FamilyID3v2, tag.Album) || hasFamily(doc, wl.FamilyID3v2, tag.AlbumArtist) || aheadOfStream(t, doc) != len(src)-len(flac) {
		t.Fatalf("setup: families %+v; want the stray tag read plain, the crafted bytes kept ahead of the stream", doc.Families())
	}
	plan, err := doc.Edit().Set(tag.Album, "Edited").Prepare(wl.WithVerifyEssence())
	if err != nil {
		t.Fatal(err)
	}
	out := applyToBytes(t, src, plan)
	re := mustParseBytes(t, out)
	if !hasFamily(re, wl.FamilyID3v2, tag.Album) || !hasFamily(re, wl.FamilyID3v2, tag.Artist) || hasFamily(re, wl.FamilyID3v2, tag.AlbumArtist) ||
		hasFamily(re, wl.FamilyID3v2, tag.Composer) || hasWarning(re, wl.WarnMalformedTagEntry) || re.Fields().Album != "Edited" {
		t.Errorf("read back: families %+v, warnings %v; want the stray tag's own frames and the edit", re.Families(), re.Warnings())
	}
}

// Only a data-length indicator stating the plain reading of its frame's size outranks where the
// readings land: a writer of plain sizes writes the indicator plain too, and read sync-safe it states
// the sync-safe reading. A v2.4 tag in doubt whose writer wrote both plain, a comment of 300 bytes
// carrying such an indicator ahead of an album and an artist, reads plain, as the same tag declaring
// its true size does, and an edit writes the bytes the edit of that tag writes.
func TestIndicatorOfAPlainWriterDoesNotSwayTheRead(t *testing.T) {
	body := slices.Concat([]byte("\x00eng\x00"), bytes.Repeat([]byte("c"), 291))
	comm := slices.Concat([]byte("COMM"), testfile.BE32(4+len(body)), []byte{0, 1}, testfile.BE32(len(body)), body)
	talb := slices.Concat([]byte("TALB"), testfile.BE32(6), []byte{0, 0}, []byte("\x00Album"))
	tpe1 := slices.Concat([]byte("TPE1"), testfile.BE32(7), []byte{0, 0}, []byte("\x00Artist"))
	frames := slices.Concat(testfile.TextFrame(4, "TIT2", "Title"), comm, talb, tpe1)
	mp3 := mp3Audio(t)
	edit := func(t *testing.T, src []byte) []byte {
		t.Helper()
		plan, err := mustParseBytes(t, src).Edit().Set(tag.Genre, "Rock").Prepare(wl.WithVerifyEssence())
		if err != nil {
			t.Fatal(err)
		}
		return applyToBytes(t, src, plan)
	}
	want := edit(t, slices.Concat(testfile.ID3v2(4, frames), mp3))
	for name, lead := range map[string][]byte{
		"a tag declaring past the end":  declaring(testfile.ID3v2(4, frames), len(mp3)+1000),
		"a tag declaring 20 bytes over": declaring(testfile.ID3v2(4, frames), len(frames)+20),
	} {
		t.Run(name, func(t *testing.T) {
			src := slices.Concat(lead, mp3)
			doc := mustParseBytes(t, src)
			f, c := doc.Fields(), doc.Comments()
			if f.Album != "Album" || !slices.Equal(f.Artists, []string{"Artist"}) || len(c) != 1 || c[0].Text != string(body[5:]) {
				t.Errorf("read: album %q, artists %q, comments %+v; want every frame read plain", f.Album, f.Artists, c)
			}
			if out := edit(t, src); !bytes.Equal(out, want) {
				t.Error("the edit wrote bytes unlike those the edit of the tag declaring its true size writes")
			}
		})
	}
}

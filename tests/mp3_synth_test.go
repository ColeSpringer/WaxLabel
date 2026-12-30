package waxlabel_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"image"
	"image/png"
	"math/rand/v2"
	"os"
	"os/exec"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	wl "github.com/colespringer/waxlabel"
	"github.com/colespringer/waxlabel/internal/ape"
	"github.com/colespringer/waxlabel/internal/core"
	"github.com/colespringer/waxlabel/internal/testfile"
	"github.com/colespringer/waxlabel/tag"
)

// Synthetic ID3 builders. The audio body is borrowed from the tagless
// fixture so the synthesized files are real, decodable MP3s.

func mp3Audio(t *testing.T) []byte {
	t.Helper()
	return readFixture(t, notagsMP3)
}

// txxxFrame builds a TXXX user frame: encoding byte, description, NUL, value.
func txxxFrame(version byte, desc, value string) []byte {
	return testfile.ID3Frame(version, "TXXX", slices.Concat([]byte{0}, []byte(desc), []byte{0}, []byte(value)))
}

// frame22 builds a v2.2 frame: 3-char ID, 3-byte size, no flags.
func frame22(id string, body []byte) []byte {
	out := append([]byte(id), byte(len(body)>>16), byte(len(body)>>8), byte(len(body)))
	return append(out, body...)
}

// textFrame22 builds a v2.2 Latin-1 text frame.
func textFrame22(id, text string) []byte {
	return frame22(id, append([]byte{0}, text...))
}

// mp3XingFrameVariant builds one MPEG-1 Layer 3 frame (128 kbps, 44.1 kHz, 417 bytes) carrying a
// Xing header with a frame-count field and LAME's extension, which vouches for the count and states no
// delay or padding. When crc is set the frame's protection bit is cleared and the Xing sits 2 bytes
// later, behind the optional MPEG CRC; mono shrinks the side-information block that precedes it.
func mp3XingFrameVariant(mono, crc bool, declared uint32) []byte {
	const frameLen = 417
	f := make([]byte, frameLen)
	f[0] = 0xFF
	f[1] = 0xFB // MPEG-1 Layer 3, protection bit set (no CRC)
	if crc {
		f[1] = 0xFA // protection bit cleared: a 2-byte CRC follows the header
	}
	f[2] = 0x90 // 128 kbps, 44.1 kHz, no padding
	if mono {
		f[3] = 0xC0 // channel mode 3 = mono (stereo side info is larger)
	}
	side := 32 // MPEG-1 stereo
	if mono {
		side = 17
	}
	off := 4 + side // 4-byte header + side info
	if crc {
		off += 2 // skip the CRC
	}
	copy(f[off:off+4], "Xing")
	f[off+7] = 1 // flags low byte: frame-count present
	binary.BigEndian.PutUint32(f[off+8:off+12], declared)
	copy(f[off+12:], "LAME3.100")
	return f
}

// mp3VBRVariantFile pairs a Xing frame with a bare second frame so parseMPEG's two-frame consensus
// accepts the stream.
func mp3VBRVariantFile(mono, crc bool, declared uint32) []byte {
	f0 := mp3XingFrameVariant(mono, crc, declared)
	f1 := make([]byte, len(f0))
	copy(f1[:4], f0[:4]) // same header so the next-frame check agrees
	return append(f0, f1...)
}

func TestMP3VBRXingOffsetProbing(t *testing.T) {
	// The Xing header sits after an optional 2-byte MPEG CRC and a channel-dependent side-info
	// block. readVBR must probe both the CRC-less and CRC-present offsets, for mono and stereo, or
	// a CRC-protected VBR file loses its header and reports the wrong duration.
	const samplesPerFrame = 1152 // MPEG-1 Layer 3
	declared := uint32(2)
	for _, c := range []struct {
		name      string
		mono, crc bool
	}{
		{"stereo behind CRC", false, true},
		{"stereo without CRC", false, false},
		{"mono behind CRC", true, true},
		{"mono without CRC", true, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			doc := mustParseBytes(t, mp3VBRVariantFile(c.mono, c.crc, declared))
			if doc.Format() != wl.FormatMP3 {
				t.Fatalf("format = %v, want MP3", doc.Format())
			}
			// The decoder's 529 samples come off, as the extension states no delay.
			if want := uint64(declared)*samplesPerFrame - 529; doc.Properties().Tracks[0].TotalSamples != want {
				t.Errorf("TotalSamples = %d, want %d (Xing frame count not read)", doc.Properties().Tracks[0].TotalSamples, want)
			}
		})
	}
}

func TestMP3NumericGenreRead(t *testing.T) {
	data := append(testfile.ID3v2(3, testfile.TextFrame(3, "TCON", "(17)"), testfile.TextFrame(3, "TIT2", "T")), mp3Audio(t)...)
	doc := mustParseBytes(t, data)
	if g := doc.Fields().Genres; len(g) != 1 || g[0] != "Rock" {
		t.Errorf("numeric genre (17) -> %v, want [Rock]", g)
	}
	if !hasWarning(doc, wl.WarnNumericGenre) {
		t.Error("expected a numeric-genre warning")
	}
}

func TestMP3MultipleNumericGenres(t *testing.T) {
	// An ID3v2.3 two-genre TCON "(51)(39)" must resolve to both names.
	data := append(testfile.ID3v2(3, testfile.TextFrame(3, "TCON", "(51)(39)"), testfile.TextFrame(3, "TIT2", "T")), mp3Audio(t)...)
	g := mustParseBytes(t, data).Fields().Genres
	if len(g) != 2 || g[0] != "Techno-Industrial" || g[1] != "Noise" {
		t.Errorf("(51)(39) -> %v, want [Techno-Industrial Noise]", g)
	}
}

func TestMP3NumericGenreWrite(t *testing.T) {
	data := append(testfile.ID3v2(4, testfile.TextFrame(4, "TIT2", "T")), mp3Audio(t)...)
	plan, err := mustParseBytes(t, data).Edit().Set(tag.Genre, "Rock").Prepare(wl.WithNumericGenre())
	if err != nil {
		t.Fatal(err)
	}
	out := applyToBytes(t, data, plan)
	// The written TCON is numeric, but reading resolves it back to the name.
	if g := mustParseBytes(t, out).Fields().Genres; len(g) != 1 || g[0] != "Rock" {
		t.Errorf("genre round-trip = %v", g)
	}
	// Prove the on-disk TCON is the numeric reference "17", not the name "Rock":
	// look for the exact v2.4 frame (header + sync-safe size 3 + flags + Latin-1
	// encoding byte + "17"). A substring match on "17" alone would pass spuriously.
	wantFrame := append([]byte("TCON"), 0, 0, 0, 3, 0, 0, 0)
	wantFrame = append(wantFrame, "17"...)
	if !bytes.Contains(out, wantFrame) {
		t.Error("expected a numeric TCON='17' frame in the output")
	}
	if bytes.Contains(out, []byte("Rock")) {
		t.Error("output should not contain the genre name when numeric is requested")
	}
}

func TestMP3V22EndToEnd(t *testing.T) {
	data := append(testfile.ID3v2(2, textFrame22("TT2", "V22 Title"), textFrame22("TP1", "V22 Artist")), mp3Audio(t)...)
	doc := mustParseBytes(t, data)
	if doc.Fields().Title != "V22 Title" || len(doc.Fields().Artists) != 1 || doc.Fields().Artists[0] != "V22 Artist" {
		t.Fatalf("v2.2 read: title=%q artists=%v", doc.Fields().Title, doc.Fields().Artists)
	}
	// Editing modernises the tag to v2.3.
	plan, err := doc.Edit().Set(tag.Album, "V22 Album").Prepare()
	if err != nil {
		t.Fatal(err)
	}
	out := applyToBytes(t, data, plan)
	if out[3] != 3 {
		t.Errorf("v2.2 should be written back as v2.3, got version byte %d", out[3])
	}
	re := mustParseBytes(t, out)
	if re.Fields().Title != "V22 Title" || re.Fields().Album != "V22 Album" {
		t.Errorf("after upgrade: title=%q album=%q", re.Fields().Title, re.Fields().Album)
	}
}

func TestMP3VersionPreserved(t *testing.T) {
	for _, c := range []struct {
		path string
		want byte
	}{{sampleMP3, 3}, {sampleMP324, 4}} {
		src := readFixture(t, c.path)
		plan, err := mustParseBytes(t, src).Edit().Set(tag.Title, "V").Prepare()
		if err != nil {
			t.Fatal(err)
		}
		out := applyToBytes(t, src, plan)
		if out[3] != c.want {
			t.Errorf("%s: wrote ID3v2.%d, want v2.%d", c.path, out[3], c.want)
		}
	}
}

func TestMP3LegacyConflictSurfaced(t *testing.T) {
	data := testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "V2 Title"))
	data = append(data, mp3Audio(t)...)
	data = append(data, testfile.ID3v1("V1 Different Title", "", "", "", "", 255)...)

	doc := mustParseBytes(t, data)
	if doc.Fields().Title != "V2 Title" {
		t.Errorf("ID3v2 should win: title = %q", doc.Fields().Title)
	}
	// The ID3v1 disagreement is surfaced as an unselected family entry / lint.
	conflict := false
	for _, f := range doc.Families() {
		if f.Family == wl.FamilyID3v1 && f.Key == tag.Title && !f.Selected {
			conflict = true
		}
	}
	if !conflict {
		t.Errorf("expected an unselected ID3v1 Title family entry; families = %+v", doc.Families())
	}
	foundLint := false
	for _, fi := range doc.Lint() {
		if fi.Code == "conflicting-families" {
			foundLint = true
		}
	}
	if !foundLint {
		t.Error("expected a conflicting-families lint finding")
	}
}

func TestMP3APELegacyView(t *testing.T) {
	data := append(slices.Clone(mp3Audio(t)), apeTag(map[string]string{"Title": "APE Title"})...)
	doc := mustParseBytes(t, data)
	if !hasWarning(doc, wl.WarnLegacyAPE) {
		t.Error("expected a legacy-APE warning")
	}
	found := false
	for _, f := range doc.Families() {
		if f.Family == wl.FamilyAPEv2 && f.Key == tag.Title {
			found = true
		}
	}
	if !found {
		t.Errorf("expected an APEv2 Title family entry; families = %+v", doc.Families())
	}
	// A tag edit preserves the APE bytes verbatim.
	plan, _ := doc.Edit().Set(tag.Artist, "X").Prepare()
	out := applyToBytes(t, data, plan)
	if !bytes.Contains(out, []byte("APE Title")) {
		t.Error("APE tag bytes were not preserved across an edit")
	}
}

// An edit preserves the trailing ID3v1 and the family entry its title projects.
func TestMP3EditKeepsID3v1Family(t *testing.T) {
	data := testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "V2 Title"))
	data = append(data, mp3Audio(t)...)
	data = append(data, testfile.ID3v1("V1 Different", "", "", "", "", 255)...)

	plan, err := mustParseBytes(t, data).Edit().Set(tag.Title, "Edited").Prepare()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(mustParseBytes(t, applyToBytes(t, data, plan)).Families(), func(f wl.FamilyValue) bool {
		return f.Family == wl.FamilyID3v1 && f.Key == tag.Title
	}) {
		t.Error("the written file lost the ID3v1 title family entry")
	}
}

// apeTag builds a minimal footer-only APEv2 tag (mirrors the ape package test).
func apeTag(items map[string]string) []byte { return apeTagCount(items, len(items)) }

// apeTagCount is apeTag with an explicitly chosen footer item-count field, so a test can
// overstate it to exercise the decoded-item cap while the raw tag bytes stay preserved.
func apeTagCount(items map[string]string, footerCount int) []byte {
	var body []byte
	for k, v := range items {
		var hdr [8]byte
		put32le(hdr[0:4], len(v))
		put32le(hdr[4:8], 0)
		body = append(body, hdr[:]...)
		body = append(body, []byte(k)...)
		body = append(body, 0)
		body = append(body, []byte(v)...)
	}
	foot := make([]byte, 32)
	copy(foot[0:8], "APETAGEX")
	put32le(foot[8:12], 2000)
	put32le(foot[12:16], len(body)+32)
	put32le(foot[16:20], footerCount)
	return append(body, foot...)
}

// APE footer can overstate its item count without corrupting the read. The decoded item list is
// capped, the raw APE bytes remain available for preservation, and the authoritative ID3v2 tag
// still reads.
func TestMP3APEOverstatedItemCountPreserved(t *testing.T) {
	ape := apeTagCount(map[string]string{"Title": "APE Title"}, 1_000_000)
	data := testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "V2 Title"))
	data = append(data, mp3Audio(t)...)
	data = append(data, ape...)

	doc := mustParseBytes(t, data)
	if got := doc.Fields().Title; got != "V2 Title" {
		t.Errorf("authoritative id3v2 title = %q, want V2 Title", got)
	}
	if !hasWarning(doc, wl.WarnLegacyAPE) {
		t.Error("expected a legacy-APE warning despite the overstated count")
	}
	// The raw APE region round-trips byte-identical across an edit.
	plan, err := doc.Edit().Set(tag.Artist, "X").Prepare()
	if err != nil {
		t.Fatal(err)
	}
	if out := applyToBytes(t, data, plan); !bytes.Contains(out, ape) {
		t.Error("the raw APE region was not preserved verbatim under an overstated item count")
	}
}

func put32le(b []byte, v int) {
	b[0], b[1], b[2], b[3] = byte(v), byte(v>>8), byte(v>>16), byte(v>>24)
}

func TestMP3StripLegacy(t *testing.T) {
	data := testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "Keep"))
	data = append(data, mp3Audio(t)...)
	data = append(data, testfile.ID3v1("Old V1", "", "", "", "", 255)...)

	plan, err := mustParseBytes(t, data).Edit().Set(tag.Title, "Keep").
		Prepare(wl.WithLegacyPolicy(wl.LegacyStrip))
	if err != nil {
		t.Fatal(err)
	}
	if plan.IsNoOp() {
		t.Fatal("stripping a present legacy tag is not a no-op")
	}
	out := applyToBytes(t, data, plan)
	if bytes.HasSuffix(out, testfile.ID3v1("Old V1", "", "", "", "", 255)) {
		t.Error("ID3v1 should have been stripped")
	}
	if mustParseBytes(t, out).Fields().Title != "Keep" {
		t.Error("ID3v2 title should survive the strip")
	}
}

func TestMP3CoverRoundTrip(t *testing.T) {
	src := readFixture(t, sampleMP3)
	before := essenceOf(t, src)

	plan, err := mustParseBytes(t, src).Edit().
		AddPicture(wl.Picture{Type: wl.PicFrontCover, Data: testfile.PNG()}).Prepare()
	if err != nil {
		t.Fatal(err)
	}
	out := applyToBytes(t, src, plan)
	if after := essenceOf(t, out); !before.Equal(after) {
		t.Error("essence changed when adding a cover")
	}
	got := mustParseBytes(t, out)
	if len(got.Pictures()) != 1 || got.Pictures()[0].Type != wl.PicFrontCover {
		t.Fatalf("pictures = %+v", got.Pictures())
	}
	if got.Pictures()[0].MIME != "image/png" {
		t.Errorf("MIME = %q, want image/png", got.Pictures()[0].MIME)
	}
	// Remove it again.
	plan2, _ := got.Edit().ClearPictures().Prepare()
	if n := len(mustParseBytes(t, applyToBytes(t, out, plan2)).Pictures()); n != 0 {
		t.Errorf("ClearPictures left %d pictures", n)
	}
}

func TestMP3NoOpWritesNothing(t *testing.T) {
	path := copyToTemp(t, sampleMP3)
	before, _ := os.ReadFile(path)
	doc := mustParseFile(t, path)
	plan, err := doc.Edit().Set(tag.Title, doc.Fields().Title).Prepare() // same value
	if err != nil {
		t.Fatal(err)
	}
	if !plan.IsNoOp() {
		t.Fatal("re-setting the same title should be a no-op")
	}
	_, res, err := plan.Execute(context.Background(), wl.SaveBack())
	if err != nil {
		t.Fatal(err)
	}
	if res.Committed {
		t.Error("a no-op SaveBack must not write")
	}
	after, _ := os.ReadFile(path)
	if !bytes.Equal(before, after) {
		t.Error("no-op SaveBack changed the file")
	}
}

func TestMP3V23MultiValueWarns(t *testing.T) {
	src := readFixture(t, sampleMP3) // v2.3
	plan, err := mustParseBytes(t, src).Edit().Set(tag.Artist, "A", "B", "C").Prepare()
	if err != nil {
		t.Fatal(err)
	}
	warned := false
	for _, w := range plan.Report().Warnings {
		if w.Code == wl.WarnID3MultiValue {
			warned = true
		}
	}
	if !warned {
		t.Errorf("expected an id3-multi-value warning in the report; got %v", plan.Report().Warnings)
	}
	// The values still round-trip for this reader.
	got := mustParseBytes(t, applyToBytes(t, src, plan)).Fields().Artists
	if !slices.Equal(got, []string{"A", "B", "C"}) {
		t.Errorf("multi-value artists round-trip = %v", got)
	}
}

// mp3XingFrame builds an MPEG-1 Layer III stereo frame header (128 kbps, 44100 Hz) followed by a
// Xing header declaring frameCount frames.
func mp3XingFrame(frameCount uint32) []byte {
	b := []byte{0xFF, 0xFB, 0x90, 0x00} // MPEG-1 L3, 128 kbps, 44100 Hz, stereo
	b = append(b, make([]byte, 32)...)  // side information (MPEG-1 stereo)
	b = append(b, []byte("Xing")...)
	b = append(b, 0, 0, 0, 1) // flags: frame-count present
	fc := make([]byte, 4)
	binary.BigEndian.PutUint32(fc, frameCount)
	return append(b, fc...)
}

// mp3VBRStream builds `frames` valid consecutive MPEG-1 Layer III frames (128 kbps, 44100 Hz,
// stereo, 417 bytes each, zero-filled after the header), with a Xing header in the first frame
// declaring `declared` frames.
func mp3VBRStream(frames int, declared uint32) []byte {
	const frameLen = 417
	out := make([]byte, 0, frames*frameLen)
	for i := range frames {
		f := make([]byte, frameLen)
		f[0], f[1], f[2], f[3] = 0xFF, 0xFB, 0x90, 0x00
		if i == 0 {
			copy(f[36:40], "Xing") // after the 32-byte MPEG-1-stereo side information
			f[43] = 1              // flags: frame-count present
			binary.BigEndian.PutUint32(f[44:48], declared)
		}
		out = append(out, f...)
	}
	return out
}

// mp3LAMEStream is mp3VBRStream with the extension LAME writes behind the Xing header, stating the
// samples of delay and padding the encoder added.
func mp3LAMEStream(frames, delay, padding int) []byte {
	s := mp3VBRStream(frames, uint32(frames))
	copy(s[48:57], "LAME3.100") // behind the tag, its flags and the frame count
	v := delay<<12 | padding
	s[69], s[70], s[71] = byte(v>>16), byte(v>>8), byte(v) // 21 bytes into the extension
	return s
}

// mp3InfoStream is n MPEG-1 Layer III frames at 44.1 kHz, of 128 kbps (417 bytes) or 192 (626), behind
// an Info frame of that bitrate, as LAME writes one for a constant bitrate: it counts the n frames
// and the stream's bytes, its own frame's among them, and states the encoder's delay and padding and,
// as its music length, those bytes.
func mp3InfoStream(n, kbps, delay, padding int) []byte {
	size, rate := 417, byte(0x90)
	if kbps == 192 {
		size, rate = 626, 0xB0
	}
	frame := make([]byte, size)
	frame[0], frame[1], frame[2] = 0xFF, 0xFB, rate
	head := slices.Clone(frame)
	copy(head[36:], "Info") // after the 32-byte MPEG-1-stereo side information
	head[43] = 3            // flags: frame count and byte count present
	binary.BigEndian.PutUint32(head[44:], uint32(n))
	binary.BigEndian.PutUint32(head[48:], uint32((n+1)*size))
	copy(head[52:], "LAME3.100")
	v := delay<<12 | padding
	head[73], head[74], head[75] = byte(v>>16), byte(v>>8), byte(v) // 21 bytes into the extension
	binary.BigEndian.PutUint32(head[80:], uint32((n+1)*size))       // the music length, 28 bytes in
	return slices.Concat(head, bytes.Repeat(frame, n))
}

// mp3Recount has the header of s, a stream of mp3InfoStream's, count frames and the stream's bytes, as
// LAME states them, its music length among them.
func mp3Recount(s []byte, frames, size int) {
	binary.BigEndian.PutUint32(s[44:], uint32(frames))
	binary.BigEndian.PutUint32(s[48:], uint32(size))
	binary.BigEndian.PutUint32(s[80:], uint32(size))
}

// mp3FreeFrames is n free-format MPEG-1 Layer III frames at 44.1 kHz, their bitrate unstated, each
// of size bytes, or when pads every third one a byte longer with its padding bit set.
func mp3FreeFrames(n, size int, pads bool) []byte {
	var out []byte
	for i := range n {
		f := make([]byte, size, size+1)
		f[0], f[1] = 0xFF, 0xFB
		if pads && i%3 == 2 {
			f = append(f, 0)
			f[2] = 0x02
		}
		out = append(out, f...)
	}
	return out
}

// mp3FreeInfoStream is those frames behind a free-format Info frame of their length, as LAME writes
// one for such a stream: it counts the n frames and the stream's bytes, its own frame's among them,
// and states the encoder's delay and padding and, as its music length, those bytes.
func mp3FreeInfoStream(n, size, delay, padding int, pads bool) []byte {
	audio := mp3FreeFrames(n, size, pads)
	head := mp3FreeFrames(1, size, false)
	copy(head[36:], "Info") // after the 32-byte MPEG-1-stereo side information
	head[43] = 3            // flags: frame count and byte count present
	binary.BigEndian.PutUint32(head[44:], uint32(n))
	binary.BigEndian.PutUint32(head[48:], uint32(size+len(audio)))
	copy(head[52:], "LAME3.100")
	v := delay<<12 | padding
	head[73], head[74], head[75] = byte(v>>16), byte(v>>8), byte(v) // 21 bytes into the extension
	binary.BigEndian.PutUint32(head[80:], uint32(size+len(audio)))  // the music length, 28 bytes in
	return slices.Concat(head, audio)
}

// mp3MixedStream is n MPEG-1 Layer III frames at 44.1 kHz, alternately 128 kbps (417 bytes) and
// 192 kbps (626 bytes), with no VBR header: nothing but the frames says how long it plays.
func mp3MixedStream(n int) []byte {
	var out []byte
	for i := range n {
		size, rate := 417, byte(0x90)
		if i%2 == 1 {
			size, rate = 626, 0xB0
		}
		f := make([]byte, size)
		f[0], f[1], f[2] = 0xFF, 0xFB, rate
		out = append(out, f...)
	}
	return out
}

// An MP3 plays what ffmpeg and mpg123 decode: where the Xing or Info header carries the extension
// LAME and libav write, its frames' samples less the encoder's delay and the decoder's 529 samples
// at the head, and the padding past those 529 at the tail. ffmpeg's muxer states no delay or padding
// for a stream it copies, so such a stream loses the 529 alone. A trailing chapter ends there.
func TestMP3DurationTrimsEncoderDelayAndPadding(t *testing.T) {
	const frames = 100
	for _, c := range []struct {
		name string
		data []byte
		want int
	}{
		{"LAME, padding over 529", mp3InfoStream(frames, 128, 576, 1080), frames*1152 - 576 - 1080},
		{"ffmpeg's copy, no delay or padding", mp3InfoStream(frames, 128, 0, 0), frames*1152 - 529},
		{"padding of 528", mp3InfoStream(frames, 128, 576, 528), frames*1152 - 576 - 529},
		{"padding of 529", mp3InfoStream(frames, 128, 576, 529), frames*1152 - 576 - 529},
		{"padding of 530", mp3InfoStream(frames, 128, 576, 530), frames*1152 - 576 - 530},
		{"a delay and no padding", mp3InfoStream(frames, 128, 576, 0), frames*1152 - 576 - 529},
		{"a Xing header without the extension", mp3VBRStream(frames+1, frames), frames * 1152},
	} {
		if tr := mustParseBytes(t, c.data).Properties().First(); tr.TotalSamples != uint64(c.want) {
			t.Errorf("%s: TotalSamples %d, want %d", c.name, tr.TotalSamples, c.want)
		}
	}
	src := mp3LAMEStream(frames, 576, 1080)
	doc := mustParseBytes(t, src)
	want := uint64(frames*1152 - 576 - 1080)
	if tr := doc.Properties().First(); tr.TotalSamples != want || tr.Duration != time.Duration(float64(want)/44100*float64(time.Second)) {
		t.Errorf("TotalSamples %d, duration %v; want %d samples", tr.TotalSamples, tr.Duration, want)
	}
	plain := mustParseBytes(t, mp3LAMEStream(frames, 0, 0)).Properties().First()
	if got := doc.Properties().First().Bitrate; got != plain.Bitrate {
		t.Errorf("bitrate %d, want the %d the frames average as encoded", got, plain.Bitrate)
	}
	plan, err := doc.Edit().SetChapters(wl.Chapter{Start: 0, Title: "A"}, wl.Chapter{Start: time.Second, Title: "B"}).Prepare()
	if err != nil {
		t.Fatal(err)
	}
	chs := mustParseBytes(t, applyToBytes(t, src, plan)).Chapters()
	if end := doc.Properties().Duration().Truncate(time.Millisecond); len(chs) != 2 || chs[1].End != end {
		t.Errorf("chapters %+v, want the last to end at the trimmed %v", chs, end)
	}
}

// A Xing header that states no frame count leaves the frames to be counted; its own frame is not
// one of them, and the delay and padding it states still come off.
func TestMP3HeaderWithoutAFrameCountIsWalkedAndTrimmed(t *testing.T) {
	const frames = 100
	head := mp3LAMEStream(1, 576, 1080)
	head[43] = 0                 // no frame count: the extension moves up four bytes
	copy(head[44:72], head[48:]) // the encoder name and the delays, 21 bytes in
	var audio []byte
	for range frames {
		f := make([]byte, 626) // 192 kbps, where the header's frame is 128
		f[0], f[1], f[2] = 0xFF, 0xFB, 0xB0
		audio = append(audio, f...)
	}
	want := uint64(frames*1152 - 576 - 1080)
	if tr := mustParseBytes(t, slices.Concat(head, audio)).Properties().First(); tr.TotalSamples != want {
		t.Errorf("TotalSamples %d, want %d: %d frames less the delay and padding", tr.TotalSamples, want, frames)
	}
	// Frames of the header's own bitrate are counted too, its frame left out and the trim taken.
	if tr := mustParseBytes(t, slices.Concat(head, mp3Frames(frames))).Properties().First(); tr.TotalSamples != want {
		t.Errorf("frames of the header's bitrate: TotalSamples %d, want %d", tr.TotalSamples, want)
	}
	// With no whole frame behind it the header's stream has no length: its own frame is no audio.
	if tr := mustParseBytes(t, slices.Concat(head, mp3Frames(1)[:200])).Properties().First(); tr.TotalSamples != 0 || tr.Duration != 0 {
		t.Errorf("a cut frame alone behind the header: %d samples, %v; want no length", tr.TotalSamples, tr.Duration)
	}
}

// mp3Restated is s, a stream of mp3InfoStream's, its header counting count frames, its encoder's
// extension named name, none where name is empty, and stating music as its music length.
func mp3Restated(s []byte, count int, name string, music uint32) []byte {
	s = slices.Clone(s)
	binary.BigEndian.PutUint32(s[44:], uint32(count))
	copy(s[52:61], make([]byte, 9))
	copy(s[52:61], name)
	binary.BigEndian.PutUint32(s[80:], music) // 28 bytes into the extension
	return s
}

// A Xing or Info count stands where the extension LAME and libav write vouches for it: its music
// length is the header's byte count, or the header states no byte count. GStreamer's xingmux counts
// its own frame and writes no extension; mp3splt counts a piece one or two frames over and keeps its
// source's extension, music length and all. Their frames are counted: a stream holding fewer than its
// header counts is what it holds less the head's trim, and a byte count that is the stream's own
// warns nothing.
func TestMP3CountTheExtensionDoesNotVouchForIsCounted(t *testing.T) {
	const n = 40
	info := mp3InfoStream(n, 128, 576, 756)
	xing := slices.Concat(mp3Frames(1), mp3MixedStream(n))
	copy(xing[36:], "Xing")
	xing[43] = 3 // flags: frame count and byte count present
	binary.BigEndian.PutUint32(xing[44:], n+1)
	binary.BigEndian.PutUint32(xing[48:], uint32(len(xing)))
	for _, c := range []struct {
		name string
		data []byte
		want int
	}{
		{"an Info header counting its own frame, no extension", mp3Restated(info, n+1, "", 0), n * 1152},
		{"a Xing header counting its own frame, no extension", xing, n * 1152},
		{"a music length unlike the byte count, one frame over", mp3Restated(info, n+1, "LAME3.101", 48900), n*1152 - 576 - 529},
		{"a music length unlike the byte count, two frames over", mp3Restated(info, n+2, "LAME3.101", 48900), n*1152 - 576 - 529},
		{"a music length unlike the byte count, the right count", mp3Restated(info, n, "LAME3.101", 48900), n*1152 - 576 - 756},
		{"LAME's extension vouching", info, n*1152 - 576 - 756},
		{"libav's extension vouching", mp3Restated(info, n, "Lavf\x00\x00\x00\x00\x00", uint32(len(info))), n*1152 - 576 - 756},
	} {
		doc := mustParseBytes(t, c.data)
		if got := doc.Properties().First().TotalSamples; got != uint64(c.want) {
			t.Errorf("%s: TotalSamples %d, want %d", c.name, got, c.want)
		}
		if ws := doc.Warnings(); len(ws) > 0 {
			t.Errorf("%s: warnings %v, want none", c.name, ws)
		}
	}
	// A byte count past the frames held is a cut, as with a count the extension vouches for.
	cut := mp3Restated(info, n+1, "", 0)
	binary.BigEndian.PutUint32(cut[48:], uint32(len(cut)+417))
	if doc := mustParseBytes(t, cut); doc.Properties().First().TotalSamples != n*1152 || !hasWarning(doc, wl.WarnTruncatedAudio) {
		t.Errorf("a byte count a frame past the file: %d samples, warnings %v; want %d, truncated-audio",
			doc.Properties().First().TotalSamples, doc.Warnings(), n*1152)
	}
}

// A count the extension vouches for is read from its header, a few reads however long the stream;
// one it does not vouch for has the stream's frames counted, reading them all.
func TestMP3VouchedCountReadsOnlyTheHeader(t *testing.T) {
	const n = 10000
	info := mp3InfoStream(n, 128, 576, 1080)
	for _, c := range []struct {
		name    string
		data    []byte
		want    int
		vouched bool
	}{
		{"LAME's Info header", info, n*1152 - 576 - 1080, true},
		{"libav's Info header", mp3Restated(info, n, "Lavc62.11", uint32(len(info))), n*1152 - 576 - 1080, true},
		{"LAME's Xing header with no byte count", mp3LAMEStream(n+1, 576, 1080), (n+1)*1152 - 576 - 1080, true},
		{"no extension", mp3Restated(info, n, "", 0), n * 1152, false},
		{"a music length unlike the byte count", mp3Restated(info, n, "LAME3.101", uint32(len(info)-1)), n*1152 - 576 - 1080, false},
	} {
		src := &byteCounter{ReaderAtSized: wl.BytesSource(c.data)}
		doc, err := wl.Parse(context.Background(), src)
		if err != nil {
			t.Fatal(err)
		}
		if got := doc.Properties().First().TotalSamples; got != uint64(c.want) {
			t.Errorf("%s: TotalSamples %d, want %d", c.name, got, c.want)
		}
		if c.vouched && src.n > 4*64<<10 {
			t.Errorf("%s: read %d bytes of %d, want at most %d", c.name, src.n, len(c.data), 4*64<<10)
		}
		if !c.vouched && src.n < int64(len(c.data)) {
			t.Errorf("%s: read %d bytes of %d, want every frame read", c.name, src.n, len(c.data))
		}
	}
}

// A stream whose header xingmux wrote, joined to one whose count LAME's extension vouches for, has its
// frames counted, while the vouched stream is read from its header alone.
func TestMP3JoinedXingmuxStreamIsCounted(t *testing.T) {
	const n = 10000
	vouched := mp3InfoStream(n, 128, 576, 1080)
	xingmux := mp3Restated(mp3InfoStream(40, 128, 0, 0), 41, "", 0)
	want := uint64(n*1152 - 576 - 1080 + 40*1152)
	src := &byteCounter{ReaderAtSized: wl.BytesSource(slices.Concat(vouched, xingmux))}
	doc, err := wl.Parse(context.Background(), src)
	if err != nil {
		t.Fatal(err)
	}
	if got := doc.Properties().First().TotalSamples; got != want {
		t.Errorf("vouched then xingmux's: TotalSamples %d, want %d", got, want)
	}
	if ws := doc.Warnings(); len(ws) > 0 {
		t.Errorf("vouched then xingmux's: warnings %v, want none", ws)
	}
	if src.n > 4*64<<10 {
		t.Errorf("vouched then xingmux's: read %d bytes, want at most %d", src.n, 4*64<<10)
	}
	doc = mustParseBytes(t, slices.Concat(xingmux, vouched))
	if got := doc.Properties().First().TotalSamples; got != want {
		t.Errorf("xingmux's then vouched: TotalSamples %d, want %d", got, want)
	}
	if ws := doc.Warnings(); len(ws) > 0 {
		t.Errorf("xingmux's then vouched: warnings %v, want none", ws)
	}
}

// mp3WholeFileCounted is stream between the tags LAME 3.97 and earlier wrote, an ID3v2 tag of 4096
// bytes, padding included, ahead where v2 and an ID3v1 tag behind where v1, its header's byte count
// at bytesAt made the whole file's size and its extension's music length at musicAt the stream's
// bytes, as those encoders state them.
func mp3WholeFileCounted(stream []byte, bytesAt, musicAt int, v2, v1 bool) []byte {
	var front, back []byte
	if v2 {
		title := testfile.TextFrame(3, "TIT2", "Rip")
		front = testfile.ID3v2(3, title, make([]byte, 4096-10-len(title)))
	}
	if v1 {
		back = testfile.ID3v1("Rip", "", "", "", "", 255)
	}
	file := slices.Concat(front, stream, back)
	binary.BigEndian.PutUint32(file[len(front)+bytesAt:], uint32(len(file)))
	binary.BigEndian.PutUint32(file[len(front)+musicAt:], uint32(len(stream)))
	return file
}

// LAME 3.97 and earlier counted the whole file, their own tags included, as the header's bytes, and
// the stream's own as the extension's music length. Such a file holds every frame it counts, so it
// reads them less the delay and padding, warning of no cut, alone or joined behind another stream; cut
// inside its audio, it is truncated by what the smaller count runs past the file.
func TestMP3ByteCountOfTheWholeFileIsNoCut(t *testing.T) {
	const n = 40
	stream := mp3Restated(mp3InfoStream(n, 128, 576, 756), n, "LAME3.97 ", 0)
	for _, c := range []struct {
		name   string
		v2, v1 bool
	}{
		{"both tags", true, true},
		{"an ID3v2 tag alone", true, false},
		{"an ID3v1 tag alone", false, true},
	} {
		doc := mustParseBytes(t, mp3WholeFileCounted(stream, 48, 80, c.v2, c.v1))
		if got, want := doc.Properties().First().TotalSamples, uint64(n*1152-576-756); got != want {
			t.Errorf("%s: TotalSamples %d, want %d", c.name, got, want)
		}
		for _, w := range doc.Warnings() {
			if w.Code != wl.WarnTrailingID3v1 {
				t.Errorf("%s: warnings %v, want none but the ID3v1 tag's", c.name, doc.Warnings())
				break
			}
		}
	}
	file := mp3WholeFileCounted(stream, 48, 80, true, true)
	joined := slices.Concat(mp3InfoStream(1000, 128, 576, 1080), file)
	doc := mustParseBytes(t, joined)
	if got, want := doc.Properties().First().TotalSamples, uint64(1000*1152-576-1080+n*1152-576-756); got != want {
		t.Errorf("joined behind a stream LAME 3.98 wrote: TotalSamples %d, want %d", got, want)
	}
	if hasWarning(doc, wl.WarnTruncatedAudio) {
		t.Errorf("joined behind a stream LAME 3.98 wrote: warnings %v, want no truncated-audio", doc.Warnings())
	}
	cut := file[:4096+len(stream)-1000]
	doc = mustParseBytes(t, cut)
	if got, want := doc.Properties().First().TotalSamples, uint64(37*1152-576-529); got != want {
		t.Errorf("cut: TotalSamples %d, want %d", got, want)
	}
	if !hasWarning(doc, wl.WarnTruncatedAudio) || !strings.Contains(fmt.Sprint(doc.Warnings()), "by 1000 byte(s)") {
		t.Errorf("cut: warnings %v, want truncated-audio by the 1000 byte(s) cut", doc.Warnings())
	}
}

// A stream of mixed bitrates with no VBR header reports the length and average bitrate of the frames
// it holds, whatever tags surround it, and so does one whose first half is of one bitrate.
func TestMP3HeaderlessVBRReportsItsWalkedLength(t *testing.T) {
	const frames = 400 // 208 KiB
	stream := mp3MixedStream(frames)
	samples := float64(frames * 1152)
	wantDur := time.Duration(samples / 44100 * float64(time.Second))
	for name, data := range map[string][]byte{
		"bare":       stream,
		"tagged":     slices.Concat(testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "T")), stream, testfile.ID3v1("V1", "", "", "", "", 255)),
		"junk after": slices.Concat(stream, bytes.Repeat([]byte{0xA5}, 100<<10)),
	} {
		tr := mustParseBytes(t, data).Properties().First()
		if tr.TotalSamples != frames*1152 || tr.Duration != wantDur {
			t.Errorf("%s: TotalSamples %d, duration %v; want %d and %v", name, tr.TotalSamples, tr.Duration, frames*1152, wantDur)
		}
		if avg := int(float64(len(stream)) * 8 / wantDur.Seconds()); tr.Bitrate != avg {
			t.Errorf("%s: bitrate %d, want the average %d", name, tr.Bitrate, avg)
		}
	}
	late := slices.Concat(mp3Frames(frames/2), mp3MixedStream(frames/2))
	if tr, avg := mustParseBytes(t, late).Properties().First(), int(float64(len(late))*8/wantDur.Seconds()); tr.TotalSamples != frames*1152 || tr.Bitrate != avg {
		t.Errorf("one bitrate for the first half: TotalSamples %d, bitrate %d; want %d and %d", tr.TotalSamples, tr.Bitrate, frames*1152, avg)
	}
}

// A stream whose first header is free-format, its frame length unstated, and whose frames after it
// state a bitrate: those frames, each of another bitrate than the first, are counted, at the bitrate
// they share, and the free-format one, a length for which nothing shows, is none of them. A stream
// free-format throughout is as many frames as are counted, of the length they are found to share,
// padded or not, at the bitrate that length gives.
func TestMP3FramesBehindAFreeFormatHeaderAreWalked(t *testing.T) {
	free := slices.Concat([]byte{0xFF, 0xFB, 0x00, 0x00}, make([]byte, 400)) // bitrate index 0
	n := 300
	samples := uint64(n * 1152)
	want := time.Duration(float64(samples) / 44100 * float64(time.Second))
	if tr := mustParseBytes(t, slices.Concat(free, mp3Frames(n))).Properties().First(); tr.TotalSamples != samples || tr.Duration != want ||
		tr.Bitrate != 128000 {
		t.Errorf("free-format, then frames: %d samples, %v, bitrate %d; want %d, %v, the frames' 128000", tr.TotalSamples, tr.Duration, tr.Bitrate, samples, want)
	}
	const frames, rate = 10000, 404 * 8 * 44100 / 1152
	for name, data := range map[string][]byte{"never padded": mp3FreeFrames(frames, 404, false), "padded": mp3FreeFrames(frames, 404, true)} {
		doc := mustParseBytes(t, data)
		if tr := doc.Properties().First(); tr.TotalSamples != frames*1152 || tr.Bitrate != rate || len(doc.Warnings()) != 0 {
			t.Errorf("free-format throughout, %s: %d samples, bitrate %d, warnings %v; want %d, %d", name,
				tr.TotalSamples, tr.Bitrate, doc.Warnings(), frames*1152, rate)
		}
	}
}

// No tag starts inside the first frame: what its body spells, an APE tag here, is audio, in a stream
// whose first frame states its bitrate and in a free-format one, whose length the stream gives.
func TestMP3TagSpelledInTheFirstFrameIsAudio(t *testing.T) {
	spelled := headedAPETag(t, "Title", "In the frame")
	for name, stream := range map[string][]byte{"128 kbps": mp3Frames(5), "free-format": mp3FreeFrames(5, 404, false)} {
		data := slices.Clone(stream)
		copy(data[100:], spelled)
		doc := mustParseBytes(t, data)
		if n := nativeSize(doc, "MPEG audio"); n != len(data) || doc.Properties().First().TotalSamples != 5*1152 || len(doc.Warnings()) != 0 ||
			len(doc.Native().Describe()) != 1 {
			t.Errorf("%s: MPEG audio of %d bytes in a file of %d, %d samples, warnings %v; want the whole file as its 5 frames", name, n, len(data),
				doc.Properties().First().TotalSamples, doc.Warnings())
		}
	}
}

// The bytes an MP3's frames go on past are reported wherever in the file they lie, far ahead of its
// end too: where a rip lost some, where a chapter was cut, its last frame among them, and the APE tag
// of a chapter that ends with one. ID3 tags between the chapters have their own warning, and what
// follows the last frame is none the stream goes on past.
func TestMP3ReportsTheBytesItsFramesGoOnPast(t *testing.T) {
	stream := mp3Frames(700) // 285 KiB
	headed := mp3InfoStream(300, 128, 576, 1080)
	ape := apeTag(map[string]string{"Title": "Part"})
	for _, c := range []struct {
		name string
		data []byte
		gap  int
	}{
		{"none", stream, 0},
		{"777 bytes lost", slices.Concat(stream[:100_000], stream[100_777:]), 2*417 - 777}, // the torn frame counts
		{"in two places", slices.Concat(stream[:100_000], stream[100_100:200_000], stream[200_050:]), 2*417 - 150},
		{"a cut chapter ahead of a tag", slices.Concat(headed[:200*417+90], ffmpegTag(), headed), 90},
		{"a cut chapter ahead of a header", slices.Concat(headed[:200*417+90], headed), 90},
		{"a cut chapter ahead of frames alone", slices.Concat(headed[:200*417+90], stream), 90},
		{"APE tags between chapters", slices.Concat(stream, ape, stream, ape, stream), 2 * len(ape)},
		{"ID3 tags between chapters", slices.Concat(stream, id3v1Tag(), ffmpegTag(), stream), 0},
		{"a cut last frame", stream[:len(stream)-100], 0},
	} {
		gap := 0
		for _, w := range mustParseBytes(t, c.data).Warnings() {
			if w.Code == wl.WarnTrailingBytes && strings.Contains(w.Message, "between the MPEG frames") {
				fmt.Sscanf(w.Message, "%d", &gap)
			}
		}
		if gap != c.gap {
			t.Errorf("%s: %d bytes reported between the frames, want %d", c.name, gap, c.gap)
		}
	}
}

// Bytes that are no frame among the frames of a free-format stream are passed as among the frames
// of any other, however long they are: the frames around them keep the stream's length, the bytes
// are reported, and the bitrate is the frames'. A whole number of frame lengths is no exception,
// though a header then stands where a longer frame would end, nor is a frame whose header is
// damaged.
func TestMP3FreeFormatStreamPassesBytesThatAreNoFrame(t *testing.T) {
	const freeRate = 653 * 8 * 44100 / 1152
	gap := func(doc *wl.Document) bool {
		return slices.ContainsFunc(doc.Warnings(), func(w wl.Warning) bool {
			return w.Code == wl.WarnTrailingBytes && strings.Contains(w.Message, "between the MPEG frames")
		})
	}
	free, plain := mp3FreeFrames(20, 653, false), mp3Frames(20)
	damaged := mp3FreeFrames(40, 653, false)
	damaged[9*653] = 0
	for _, c := range []struct {
		name   string
		data   []byte
		frames uint64
		rate   int
	}{
		{"a frame length of them", slices.Concat(free, trailerJunk(653), free), 40, freeRate},
		{"a byte more", slices.Concat(free, trailerJunk(654), free), 40, freeRate},
		{"two frame lengths", slices.Concat(free, trailerJunk(2*653), free), 40, freeRate},
		{"three frame lengths", slices.Concat(free, trailerJunk(3*653), free), 40, freeRate},
		{"a frame whose header is damaged", damaged, 39, freeRate},
		{"a frame length of them in a stream that states its bitrate", slices.Concat(plain, trailerJunk(417), plain), 40, 128000},
		{"a byte more in such a stream", slices.Concat(plain, trailerJunk(418), plain), 40, 128000},
	} {
		doc := mustParseBytes(t, c.data)
		if tr := doc.Properties().First(); tr.TotalSamples != c.frames*1152 || tr.Bitrate != c.rate || !gap(doc) {
			t.Errorf("%s: %d samples at %d bps, warnings %v; want %d frames' at %d and the bytes reported", c.name, tr.TotalSamples, tr.Bitrate,
				doc.Warnings(), c.frames, c.rate)
		}
	}
}

// A damaged header among the first frames of a stream or ahead of its last costs no sound frame, at
// the head of a file, behind frames that state their bitrate and behind a headed stream: the frames
// around it show the length of a free-format stream, the frame behind a damaged second one of a
// stream that states its bitrate bears out the first, as two frames of that bitrate end where it
// opens, and a last frame ends the stream as a frame behind it would bear it out.
func TestMP3StreamWithADamagedHeaderNearItsEnds(t *testing.T) {
	frames := func(b []byte) uint64 { return mustParseBytes(t, b).Properties().First().TotalSamples / 1152 }
	headed := mp3InfoStream(20, 128, 576, 1080) // 18 frames and a part of one, less its delay and padding
	// Two frames of 2000 bytes run past the longest free-format length tried; 417 and 1044 bytes are
	// frames at 128 and 320 kbps, three of the latter more than a first look at a joint reads.
	for _, size := range []int{653, 2000, 417, 1044} {
		const n = 30
		for _, damaged := range []int{1, 2, 3, n - 2} {
			stream := mp3FreeFrames(n, size, false)
			switch size {
			case 417:
				stream = mp3Frames(n)
			case 1044:
				stream = bytes.Repeat(slices.Concat([]byte{0xFF, 0xFB, 0xE0, 0x00}, make([]byte, 1040)), n)
			}
			stream[damaged*size] = 0
			for name, c := range map[string]struct {
				data []byte
				want uint64
			}{
				"at the head of a file":           {stream, n - 1},
				"behind frames at 128 kbps":       {slices.Concat(mp3Frames(3), stream), 3 + n - 1},
				"behind a headed stream":          {slices.Concat(headed, stream), 18 + n - 1},
				"behind a headed stream and tags": {slices.Concat(headed, testfile.ID3v1("V1", "", "", "", "", 255), ffmpegTag(), stream), 18 + n - 1},
			} {
				if got := frames(c.data); got != c.want {
					t.Errorf("frames of %d bytes %s, header %d damaged: %d frames, want the %d sound ones", size, name, damaged+1, got, c.want)
				}
			}
		}
	}
	// Four free-format frames ending the file, the second header damaged: two frames of twice their
	// length would run past the longest free-format frame, so the bytes hold no other stream.
	short := mp3FreeFrames(4, 2000, false)
	short[2000] = 0
	for name, c := range map[string]struct {
		data []byte
		want uint64
	}{"at the head of a file": {short, 3}, "behind frames at 128 kbps": {slices.Concat(mp3Frames(3), short), 6}} {
		if got := frames(c.data); got != c.want {
			t.Errorf("four frames of 2000 bytes %s, header 2 damaged: %d frames, want the %d sound ones", name, got, c.want)
		}
	}
}

// A header of a free-format stream that a frame's body spells, at a third of the frame, its middle
// or two thirds of it, either padding bit set, is passed over: the stream reads as it does without
// it, in its first frames, among them and in its last, its frames counted or not.
func TestMP3FreeFormatStreamWithAHeaderSpelledInABody(t *testing.T) {
	for _, c := range []struct {
		size, n int
		pads    bool
	}{{653, 40, false}, {654, 40, false}, {653, 42, true}, {2000, 12, false}} {
		clean := mp3FreeFrames(c.n, c.size, c.pads)
		want := mustParseBytes(t, clean).Properties().First()
		if want.TotalSamples != uint64(c.n*1152) {
			t.Fatalf("frames of %d bytes, padded %v: %d samples, want %d", c.size, c.pads, want.TotalSamples, c.n*1152)
		}
		for _, k := range []int{0, 1, 9, c.n - 2, c.n - 1} {
			open := k * c.size
			if c.pads {
				open += k / 3 // a slot behind every third frame
			}
			for name, at := range map[string]int{"a third": c.size / 3, "the middle": c.size / 2, "two thirds": 2 * c.size / 3} {
				for d := at - 1; d <= at+1; d++ {
					for _, pad := range []byte{0, 2} {
						data := slices.Clone(clean)
						copy(data[open+d:], []byte{0xFF, 0xFB, pad, 0x00})
						doc := mustParseBytes(t, data)
						if tr := doc.Properties().First(); tr.TotalSamples != want.TotalSamples || tr.Bitrate != want.Bitrate || len(doc.Warnings()) != 0 {
							t.Errorf("frames of %d bytes, padded %v, a header at %s of frame %d (+%d, padding bit %d): %d frames at %d bps, warnings %v; want %d at %d",
								c.size, c.pads, name, k, d, pad>>1, tr.TotalSamples/1152, tr.Bitrate, doc.Warnings(), c.n, want.Bitrate)
						}
					}
				}
			}
		}
	}
}

// A free-format header frame need not be of the length of the frames it fronts: a Xing frame four
// times as long is left out of the bitrate whole, so the stream reports its frames'.
func TestMP3FreeFormatHeaderFrameOfItsOwnLength(t *testing.T) {
	head := mp3FreeFrames(1, 240, false)
	copy(head[36:], "Xing")
	head[43] = 3 // flags: frame count and byte count present
	audio := mp3FreeFrames(300, 60, false)
	binary.BigEndian.PutUint32(head[44:], 300)
	binary.BigEndian.PutUint32(head[48:], uint32(len(head)+len(audio)))
	stream := slices.Concat(head, audio)
	for name, data := range map[string][]byte{"alone": stream, "twice": slices.Concat(stream, stream)} {
		tr := mustParseBytes(t, data).Properties().First()
		if want := uint64(len(data) / len(stream) * 300 * 1152); tr.TotalSamples != want || tr.Bitrate != 60*8*44100/1152 {
			t.Errorf("%s: %d samples at %d bps, want %d at the %d of 60-byte frames", name, tr.TotalSamples, tr.Bitrate, want, 60*8*44100/1152)
		}
	}
}

// A VBR MP3 whose Xing header survives but whose frames are mostly gone (a head -c truncation):
// the declared frame count implies minutes of audio while only ~48 bytes are present, so the
// average bitrate collapses below the MPEG floor and truncated-audio fires.
func TestMP3TruncatedAfterXingWarns(t *testing.T) {
	t.Run("frames missing after Xing", func(t *testing.T) {
		data := append(testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "X")), mp3XingFrame(10000)...)
		doc := mustParseBytes(t, data)
		if doc.Format() != wl.FormatMP3 {
			t.Fatalf("format = %v, want MP3", doc.Format())
		}
		if !hasWarning(doc, wl.WarnTruncatedAudio) {
			t.Errorf("expected truncated-audio warning; got %v", doc.Warnings())
		}
	})
	t.Run("extreme truncation collapses bitrate to zero", func(t *testing.T) {
		// A multi-minute declared duration with only the ~48-byte header present drives the integer average
		// bitrate to exactly 0; the warning must still fire (the signal is "< 8000", not "> 0 && < 8000").
		data := append(testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "X")), mp3XingFrame(50000)...)
		if doc := mustParseBytes(t, data); !hasWarning(doc, wl.WarnTruncatedAudio) {
			t.Errorf("expected truncated-audio warning on an extreme truncation; got %v", doc.Warnings())
		}
	})
	t.Run("frames missing behind an Info header", func(t *testing.T) {
		// The bitrate reported is that of the frames behind the header, which says nothing of how
		// many there are: the bytes over the frames counted still do.
		data := mp3VBRStream(3, 10000)
		copy(data[36:], "Info")
		doc := mustParseBytes(t, data)
		if got := doc.Properties().First().Bitrate; got != 128000 || !hasWarning(doc, wl.WarnTruncatedAudio) {
			t.Errorf("bitrate %d, warnings %v; want the frames' 128000 and a truncated-audio warning", got, doc.Warnings())
		}
	})
	t.Run("intact VBR stream not flagged", func(t *testing.T) {
		// Two full frames whose Xing count matches the frames present: the average
		// bitrate is ~128 kbps, so the "< 8000" branch runs and no warning fires. The
		// codec check rules out the vacuous case, where a stub that fails parseMPEG
		// never reaches the check.
		data := append(testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "X")), mp3VBRStream(2, 2)...)
		doc := mustParseBytes(t, data)
		if got := doc.Properties().First().Codec; got != "MP3" {
			t.Fatalf("setup: codec = %q, want MP3 (parseMPEG must succeed for this test to mean anything)", got)
		}
		if hasWarning(doc, wl.WarnTruncatedAudio) {
			t.Errorf("an intact VBR stream must not be flagged truncated; got %v", doc.Warnings())
		}
	})
}

// MPEG audio behind an ID3v2 tag and a gap stays MP3 with the plain stream's geometry: no other
// codec confirms a stream there, not even a lone ADTS header inside the gap, a free-format header
// there does not stand in for the confirmed stream behind it, and frames no second frame confirms,
// free-format ones or a lone frame at the end of the file or before the tags there, are found as in
// a file without the tag, those tags read as there. The gap is reported, is not legacy, and is left
// out of the essence, whose digest is the plain stream's, and an edit keeps it after the tag.
func TestMP3BehindID3WithGapStaysMP3(t *testing.T) {
	notags := mp3Audio(t)
	free := bytes.Repeat(slices.Concat([]byte{0xFF, 0xFB, 0x00, 0x00}, make([]byte, 1040)), 200) // bitrate index 0
	lead := testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "Gap"))
	for _, c := range []struct {
		name       string
		gap, audio []byte
	}{
		{"ten zero bytes", make([]byte, 10), notags},
		{"three bytes", []byte{1, 2, 3}, notags},
		{"a lone ADTS header", slices.Concat([]byte{1, 2, 3}, adtsStream(2, 1, 0)), notags},
		{"a free-format header", slices.Concat([]byte{1, 2, 3}, free[:4], []byte{5, 6, 7}), notags},
		{"free-format frames", []byte{1, 2, 3}, free},
		{"a single frame", []byte{1, 2, 3}, mp3Frames(1)},
		{"a single frame and an ID3v1 tag", []byte{1, 2, 3}, slices.Concat(mp3Frames(1), testfile.ID3v1("V1", "", "", "", "", 255))},
		{"a single frame and an APE tag", []byte{1, 2, 3}, slices.Concat(mp3Frames(1), apeTag(map[string]string{"Title": "APE"}))},
	} {
		t.Run(c.name, func(t *testing.T) {
			plain := mustParseBytes(t, c.audio)
			want := plain.Properties().First()
			if want.SampleRate == 0 {
				t.Fatalf("setup: the plain stream reads no audio: %+v", want)
			}
			essence := essenceOf(t, c.audio)
			src := slices.Concat(lead, c.gap, c.audio)
			doc := mustParseBytes(t, src)
			if doc.Format() != wl.FormatMP3 {
				t.Fatalf("detected as %v, want MP3", doc.Format())
			}
			got := doc.Properties().First()
			if hasWarning(doc, wl.WarnNoAudioFrames) || got.Codec != want.Codec || got.SampleRate != want.SampleRate ||
				got.Channels != want.Channels || got.TotalSamples != want.TotalSamples {
				t.Errorf("track = %+v, warnings %v; want the plain stream's %+v", got, doc.Warnings(), want)
			}
			if codes := slices.DeleteFunc(warningCodes(doc), func(code wl.WarningCode) bool { return code == wl.WarnLeadingBytes }); !slices.Equal(codes, warningCodes(plain)) {
				t.Errorf("warnings %v besides the gap's; want the plain stream's %v", codes, warningCodes(plain))
			}
			if !hasWarning(doc, wl.WarnLeadingBytes) || !essenceOf(t, src).Equal(essence) {
				t.Errorf("warnings %v; want the gap reported and the plain stream's digest", doc.Warnings())
			}
			if doc.HasOpaqueLegacyContent() {
				t.Error("the gap counts as legacy content, though it goes with the native tag")
			}
			plan, err := doc.Edit().Set(tag.Album, "X").Prepare()
			if err != nil {
				t.Fatal(err)
			}
			out := applyToBytes(t, src, plan)
			if !bytes.HasSuffix(out, slices.Concat(c.gap, c.audio)) || !essenceOf(t, out).Equal(essence) {
				t.Error("the edit did not keep the gap ahead of the frames, or changed the digest")
			}
		})
	}
}

// emptiedTagCase runs the last-frame clear on lead + gap + stream for gaps no recording that opens
// inside a frame has ahead of its first whole one, longest being the longest frame of the stream:
// the output keeps an empty tag ahead of the gap, padded as the policy sizes any front tag (the old
// tag's room by default), reads as the same format with the bare stream's digest, and a second clear
// is a no-op. With a shorter gap or none the tag goes.
func emptiedTagCase(t *testing.T, format wl.Format, stream []byte, longest int) {
	t.Helper()
	lead := testfile.ID3v2(4, testfile.TextFrame(4, "TIT2", "Old Title"))
	essence := essenceOf(t, stream)
	for _, n := range []int{longest, longest + 1, longest + 64} {
		gap := bytes.Repeat([]byte{1}, n)
		src := slices.Concat(lead, gap, stream)
		plan, err := mustParseBytes(t, src).Edit().Clear(tag.Title).Prepare()
		if err != nil {
			t.Fatal(err)
		}
		op := fmt.Sprintf("ID3v2 emptied (kept: %d byte(s) precede the first frame)", n)
		if ops := plan.Report().Operations; !slices.Equal(ops, []string{op}) {
			t.Errorf("gap %d: operations %v, want %q", n, ops, op)
		}
		out := applyToBytes(t, src, plan)
		if !bytes.Equal(out, slices.Concat(testfile.ID3v2(4, make([]byte, len(lead)-10)), gap, stream)) {
			t.Fatalf("gap %d: output is not an empty tag of the old one's size, the gap and the stream", n)
		}
		re := mustParseBytes(t, out)
		if re.Format() != format || !hasWarning(re, wl.WarnLeadingBytes) || re.Tags().Len() != 0 || !essenceOf(t, out).Equal(essence) {
			t.Errorf("gap %d: format %v, warnings %v, %d key(s); want %v, the gap reported, no tags and the stream's digest",
				n, re.Format(), re.Warnings(), re.Tags().Len(), format)
		}
		if again, err := re.Edit().Clear(tag.Title).Prepare(); err != nil || !again.IsNoOp() {
			t.Errorf("gap %d: a second clear is not a no-op (err %v)", n, err)
		}
	}
	gap := bytes.Repeat([]byte{1, 2, 3}, longest)
	src := slices.Concat(lead, gap, stream)
	for name, c := range map[string]struct {
		policy wl.PaddingPolicy
		pad    int
	}{
		"no padding asked for": {wl.PaddingPolicy{}, 0},
		"padding asked for":    {wl.PaddingPolicy{Target: 100, Min: 100, ReuseInPlace: true}, 100},
	} {
		plan, err := mustParseBytes(t, src).Edit().Clear(tag.Title).Prepare(wl.WithPadding(c.policy))
		if err != nil {
			t.Fatal(err)
		}
		if out := applyToBytes(t, src, plan); !bytes.Equal(out, slices.Concat(testfile.ID3v2(4, make([]byte, c.pad)), gap, stream)) || plan.Report().PaddingAfter != int64(c.pad) {
			t.Errorf("%s: want an empty tag with %d bytes of padding, reported %d", name, c.pad, plan.Report().PaddingAfter)
		}
	}
	// A tag already empty keeps its padding through a strip of the tags behind the stream.
	padded := slices.Concat(testfile.ID3v2(4, make([]byte, 1024)), gap, stream)
	strip, err := mustParseBytes(t, slices.Concat(padded, testfile.ID3v1("V1", "", "", "", "", 255))).Edit().Prepare(wl.WithLegacyPolicy(wl.LegacyStrip))
	if err != nil {
		t.Fatal(err)
	}
	if out := applyToBytes(t, slices.Concat(padded, testfile.ID3v1("V1", "", "", "", "", 255)), strip); !bytes.Equal(out, padded) {
		t.Error("the strip did not leave the empty padded tag, the gap and the stream as they were")
	}
	for _, gap := range [][]byte{nil, {1}, bytes.Repeat([]byte{1}, longest-1)} {
		bare := slices.Concat(gap, stream)
		src = slices.Concat(lead, bare)
		plan, err := mustParseBytes(t, src).Edit().Clear(tag.Title).Prepare()
		if err != nil {
			t.Fatal(err)
		}
		if out := applyToBytes(t, src, plan); !bytes.Equal(out, bare) || !slices.Equal(plan.Report().Operations, []string{"ID3v2 removal"}) {
			t.Errorf("gap %d: the emptied tag should be removed; operations %v", len(gap), plan.Report().Operations)
		}
	}
}

// Clearing the last frame of an ID3v2 tag that bytes separate from the first MPEG frame keeps an
// empty tag where the file would open with those bytes and no longer read as MP3.
func TestMP3ClearingTheLastFrameKeepsAHeaderAheadOfLeadingBytes(t *testing.T) {
	emptiedTagCase(t, wl.FormatMP3, mp3Audio(t), 1045)
}

// coverWithFrameHeader is a cover item's value, a file name and a JPEG whose comment segment opens
// FF FE 00 10: a free-format MPEG-1 Layer I header, which the parser's own scan accepts alone.
func coverWithFrameHeader() []byte {
	jpeg := testfile.JPEG()
	return slices.Concat([]byte("cover.jpg\x00"), jpeg[:2], []byte{0xFF, 0xFE, 0x00, 0x10}, []byte("made by camera"), jpeg[2:])
}

// Behind an ID3v2 tag and a gap with no frame a second one confirms, frames are looked for only up
// to the tags at the end of the file, and within 64 KiB of the tag: bytes inside those tags that open
// like a frame header, a JPEG cover's comment marker or an ID3v1 title opening FF FB, are no stream,
// so a file without frames stays no-audio with its tags read and refuses a write and a strip, while a
// lone frame before the tags is the stream, the tags read after it and kept by an edit. A lone frame
// before an APE tag that junk keeps from the end of the file is no stream either, as the parse reads
// on through that tag, and no gap is reported before it.
func TestMP3FramesNotLookedForInsideTrailingTags(t *testing.T) {
	lead := testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "Gap"))
	gap := []byte{1, 2, 3}
	cover := coverWithFrameHeader()
	headed, err := ape.Render([]ape.Item{{Key: "Title", Value: "APE title"}, {Key: "Cover Art (Front)", Data: cover, Flags: 2}}, 2000, true, 0)
	if err != nil {
		t.Fatal(err)
	}
	v1 := testfile.ID3v1("V1 title", "V1 artist", "", "2001", "", 12)
	const (
		leading   = wl.WarnLeadingBytes
		trailing  = wl.WarnTrailingBytes
		id3v1     = wl.WarnTrailingID3v1
		legacyAPE = wl.WarnLegacyAPE
		noAudio   = wl.WarnNoAudioFrames
	)
	for _, c := range []struct {
		name     string
		data     []byte
		audio    bool
		warns    []wl.WarningCode
		titles   []wl.Family // the legacy families holding a title
		opaque   bool
		trailing []byte // the tags after the stream, which an edit keeps
	}{
		{"a JPEG cover in an APE tag", slices.Concat(lead, gap, apeTagBinaryItem("Cover Art (Front)", cover)), false,
			[]wl.WarningCode{legacyAPE, noAudio}, nil, true, nil},
		{"a JPEG cover and a title in an APE tag, then an ID3v1 tag", slices.Concat(lead, gap, headed, v1), false,
			[]wl.WarningCode{id3v1, legacyAPE, noAudio}, []wl.Family{wl.FamilyAPEv2, wl.FamilyID3v1}, true, nil},
		{"an ID3v1 title opening like a frame header", slices.Concat(lead, gap, testfile.ID3v1("\xff\xfbAB title", "", "", "", "", 12)), false,
			[]wl.WarningCode{id3v1, noAudio}, []wl.Family{wl.FamilyID3v1}, false, nil},
		{"a frame, then that APE tag and an ID3v1 tag", slices.Concat(lead, gap, mp3Frames(1), headed, v1), true,
			[]wl.WarningCode{leading, id3v1, legacyAPE}, []wl.Family{wl.FamilyAPEv2, wl.FamilyID3v1}, true, slices.Concat(headed, v1)},
		{"a frame more than 64 KiB past the tag", slices.Concat(lead, trailerJunk(70<<10), mp3Frames(1), v1), false,
			[]wl.WarningCode{id3v1, noAudio}, []wl.Family{wl.FamilyID3v1}, false, nil},
		{"a frame, then an APE tag, junk and an ID3v1 tag", slices.Concat(lead, gap, mp3Frames(1), apeTag(map[string]string{"Title": "APE title"}), trailerJunk(100), v1), false,
			[]wl.WarningCode{trailing, id3v1, legacyAPE, noAudio}, []wl.Family{wl.FamilyAPEv2, wl.FamilyID3v1}, false, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			doc := mustParseBytes(t, c.data)
			if got := warningCodes(doc); !slices.Equal(got, c.warns) {
				t.Errorf("warnings %v, want the codes %v", doc.Warnings(), c.warns)
			}
			for _, f := range c.titles {
				if !hasFamily(doc, f, tag.Title) {
					t.Errorf("no %v title in the family view %+v", f, doc.Families())
				}
			}
			if doc.HasOpaqueLegacyContent() != c.opaque {
				t.Errorf("opaque legacy content = %v, want %v", doc.HasOpaqueLegacyContent(), c.opaque)
			}
			plan, err := doc.Edit().Set(tag.Album, "X").Prepare()
			if !c.audio {
				if slices.ContainsFunc(doc.Native().Describe(), func(e wl.NativeEntry) bool { return e.Kind == "leading bytes" }) {
					t.Errorf("a file without audio lists leading bytes: %+v", doc.Native().Describe())
				}
				_, stripErr := doc.Edit().Prepare(wl.WithLegacyPolicy(wl.LegacyStrip))
				if err == nil || stripErr == nil {
					t.Errorf("a file without frames accepted an edit (%v) or a strip (%v)", err, stripErr)
				}
				return
			}
			if tr := doc.Properties().First(); tr.Codec != "MP3" || tr.Bitrate != 128000 {
				t.Errorf("track %+v, want MP3 at 128 kbps", tr)
			}
			if err != nil {
				t.Fatal(err)
			}
			if out := applyToBytes(t, c.data, plan); !bytes.HasSuffix(out, c.trailing) {
				t.Error("the edit did not keep the tags after the frame")
			}
		})
	}
}

// An MP3 behind its ID3v2 tag and a second tag longer than a resync window has audio: the stream
// starts behind every chained tag, and the second tag is a duplicate, out of the essence.
func TestMP3BehindALargeSecondTag(t *testing.T) {
	audio := mp3Audio(t)
	second := testfile.ID3v2(4, txxxFrame(4, "Filler", strings.Repeat("x", 100<<10)))
	src := slices.Concat(testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "Front")), second, audio)
	doc := mustParseBytes(t, src)
	if hasWarning(doc, wl.WarnNoAudioFrames) || !hasWarning(doc, wl.WarnDuplicateTagBlock) || hasWarning(doc, wl.WarnLeadingBytes) {
		t.Errorf("warnings %v; want audio, the second tag reported as a duplicate", doc.Warnings())
	}
	if want := mustParseBytes(t, audio); !reflect.DeepEqual(doc.Properties(), want.Properties()) {
		t.Errorf("properties %+v, want the plain stream's %+v", doc.Properties(), want.Properties())
	}
	if !essenceOf(t, src).Equal(essenceOf(t, audio)) {
		t.Error("the digest differs from the plain stream's")
	}
}

// Two MP3 streams one after the other, the first with an Info header counting only its own bytes,
// read as one stream: the count ends where frames of the same stream go on, so the frames decide
// where the audio ends, and the second stream is not junk.
func TestMP3ConcatenatedStreamsStayAudio(t *testing.T) {
	audio := mp3Audio(t)
	doc := mustParseBytes(t, slices.Concat(audio, audio, testfile.ID3v1("V1", "", "", "", "", 255)))
	size := -1
	for _, e := range doc.Native().Describe() {
		if e.Kind == "MPEG audio" {
			size = e.Size
		}
	}
	if size != 2*len(audio) || hasWarning(doc, wl.WarnTrailingBytes) {
		t.Errorf("MPEG audio of %d bytes, warnings %v; want both streams, %d bytes, and no junk", size, doc.Warnings(), 2*len(audio))
	}
}

// ffmpegTag is the ID3v2.4 tag ffmpeg writes ahead of an MP3 it makes, an encoder frame alone.
func ffmpegTag() []byte { return testfile.ID3v2(4, testfile.TextFrame(4, "TSSE", "Lavf61.7.100")) }

// A VBR header's byte count a byte short of the frames, or a byte past them, ends no frame and counts
// none the file lacks, so the frames place the end: the file reads whole, nothing junk or cut.
func TestMP3ByteCountOffByAByte(t *testing.T) {
	audio := mp3Audio(t)
	if string(audio[21:25]) != "Info" {
		t.Fatal("setup: notags.mp3 should carry an Info header 21 bytes in")
	}
	const count = 21 + 12 // past the Info tag, its flags and its frame count
	for _, delta := range []int{-1, 1} {
		data := slices.Clone(audio)
		binary.BigEndian.PutUint32(data[count:], binary.BigEndian.Uint32(data[count:])+uint32(delta))
		doc := mustParseBytes(t, data)
		if ws := doc.Warnings(); len(ws) != 0 {
			t.Errorf("count off by %d: warnings %v, want none", delta, ws)
		}
		if es := doc.Native().Describe(); len(es) != 1 || es[0].Size != len(data) {
			t.Errorf("count off by %d: native entries %+v, want the whole file as audio", delta, es)
		}
	}
}

// A file of streams joined end to end holds the audio of each, so its length is the sum of what the
// streams read alone: the frames a header counts less the delay and padding it states, its own frame
// no audio, and a headerless stream's frames. The tags the joined files bring change nothing, a tag
// between two streams whose size is wrong hides no frame behind it, and a join is no truncation.
func TestMP3JoinedStreamsAddUp(t *testing.T) {
	audio := mp3Audio(t) // an Info frame of another bitrate than the frames it counts
	if string(audio[21:25]) != "Info" {
		t.Fatal("setup: notags.mp3 should carry an Info header 21 bytes in")
	}
	samples := func(b []byte) uint64 { return mustParseBytes(t, b).Properties().First().TotalSamples }
	a, b, third := mp3InfoStream(300, 128, 576, 1080), mp3InfoStream(200, 128, 1105, 700), mp3InfoStream(250, 128, 576, 0)
	other := mp3InfoStream(150, 192, 576, 1000)
	bare := mp3Frames(180)
	if got := []uint64{samples(a), samples(other), samples(bare)}; !slices.Equal(got, []uint64{300*1152 - 576 - 1080, 150*1152 - 576 - 1000, 180 * 1152}) {
		t.Fatalf("setup: the streams alone read %d samples; want their frames less the delay and padding", got)
	}
	ape := headedAPETag(t, "Title", "Coda")
	lead, v1 := ffmpegTag(), testfile.ID3v1("V1", "", "", "", "", 255)
	long := testfile.ID3v2(4, testfile.TextFrame(4, "TIT2", strings.Repeat("t", 2000)))
	tiny := mp3InfoStream(2, 128, 576, 700)
	// An ID3v2 tag of 100 bytes whose header declares 1000 more, which end inside a frame, or 60
	// fewer, or 10 MiB, more than the file holds.
	over, under, huge := testfile.ID3v2(4, make([]byte, 90)), testfile.ID3v2(4, make([]byte, 90)), testfile.ID3v2(4, make([]byte, 90))
	copy(over[6:10], testfile.Syncsafe(1090))
	copy(under[6:10], testfile.Syncsafe(30))
	copy(huge[6:10], testfile.Syncsafe(10<<20))
	// One that declares a byte more than the file holds behind it.
	past := slices.Clone(huge)
	copy(past[6:10], testfile.Syncsafe(90+len(b)+1))
	// A tag whose frame spells frames: searched for frames, it would count as 400 of them. Lying raw
	// in a tag's body, outside its frames, they are the stream's where they run on to where its size
	// lands.
	framed, raw := testfile.ID3v2(4, testfile.ID3Frame(4, "PRIV", slices.Concat([]byte("o\x00"), mp3Frames(400)))), testfile.ID3v2(4, mp3Frames(400))
	// A free-format stream, its Info frame free-format too: 500 frames of 60 bytes, shorter than
	// any bitrate a header can state gives.
	short := slices.Concat([]byte{0xFF, 0xFB, 0x00, 0x00}, make([]byte, 56))
	free := slices.Concat(short, make([]byte, 140), bytes.Repeat(short, 500))
	copy(free[36:], "Info")
	free[43] = 3
	binary.BigEndian.PutUint32(free[44:], 500)
	binary.BigEndian.PutUint32(free[48:], uint32(len(free)))
	if got := samples(free); got != 500*1152 {
		t.Fatalf("setup: the free-format stream alone reads %d samples, want the 500 frames its header counts", got)
	}
	// Free-format streams as an encoder writes them, the Info frame of the length of its frames,
	// and without one: 653 bytes a frame is 200 kbps, which pads.
	freeInfo, freePads := mp3FreeInfoStream(500, 653, 576, 1080, false), mp3FreeInfoStream(500, 653, 576, 1080, true)
	freeBare, freeBarePads, freeShort := mp3FreeFrames(400, 653, false), mp3FreeFrames(400, 653, true), mp3FreeInfoStream(300, 500, 1105, 700, true)
	if got := []uint64{samples(b), samples(freeInfo), samples(freePads), samples(freeBare), samples(freeBarePads), samples(freeShort)}; !slices.Equal(got,
		[]uint64{228595, 574344, 574344, 400 * 1152, 400 * 1152, 300*1152 - 1105 - 700}) {
		t.Errorf("setup: a stream of 200 frames and the free-format streams alone read %d samples", got)
	}
	for _, c := range []struct {
		name  string
		parts [][]byte
		data  []byte
	}{
		{"two streams", [][]byte{audio, audio}, slices.Concat(audio, audio)},
		{"two streams, a tag between", [][]byte{audio, audio}, slices.Concat(audio, ape, audio, v1)},
		{"two ffmpeg-made files", [][]byte{audio, audio}, slices.Concat(lead, audio, lead, audio)},
		{"one bitrate", [][]byte{a, b}, slices.Concat(a, b)},
		{"one bitrate, each file's tags kept", [][]byte{a, b}, slices.Concat(lead, a, v1, lead, b, v1)},
		{"three streams", [][]byte{a, b, third}, slices.Concat(a, b, third)},
		{"three streams, tags between", [][]byte{a, b, third}, slices.Concat(a, v1, lead, b, lead, third)},
		{"a stream of another bitrate after", [][]byte{a, other}, slices.Concat(a, other)},
		{"a headerless stream after a headed one", [][]byte{a, bare}, slices.Concat(a, bare)},
		{"a headerless stream ahead of a headed one of another bitrate, behind a headed one", [][]byte{a, bare, other}, slices.Concat(a, bare, other)},
		{"a headerless stream before a headed one of another bitrate", [][]byte{bare, other}, slices.Concat(bare, other)},
		// The joint lies past the first and last 64 KiB, where nothing but the frames shows it.
		{"a headerless stream before a headed one of its bitrate", [][]byte{bare, a}, slices.Concat(bare, a)},
		{"a headerless stream before a headed one of its bitrate, each file's tags kept", [][]byte{bare, a}, slices.Concat(bare, v1, lead, a, v1)},
		{"a headerless stream between headed ones of its bitrate", [][]byte{a, bare, b}, slices.Concat(a, bare, b)},
		// The frames counted lie past an APE tag the audio is read without.
		{"a headerless stream behind an APE tag", [][]byte{a, bare}, slices.Concat(a, ape, bare, v1)},
		{"APE tags around a headerless stream between headed ones", [][]byte{a, bare, other}, slices.Concat(lead, a, v1, ape, lead, bare, ape, other)},
		// A tag or other bytes among the last frames of a headerless stream, which hold no frame.
		{"headerless streams around a tag", [][]byte{bare, bare[:100*417]}, slices.Concat(bare, long, bare[:100*417])},
		{"a headerless stream, then a tag and a headed one of its bitrate", [][]byte{bare, tiny}, slices.Concat(bare, long, tiny)},
		{"headerless streams around bytes that are no frame", [][]byte{bare, bare[:100*417]}, slices.Concat(bare, trailerJunk(2000), bare[:100*417])},
		{"a tag whose size overstates", [][]byte{a, b}, slices.Concat(a, over, b)},
		{"a tag whose size overstates, between the last two of three", [][]byte{a, b, third}, slices.Concat(a, b, over, third)},
		{"a tag whose size understates", [][]byte{a, b}, slices.Concat(a, under, b)},
		{"a tag whose size overstates, behind a headerless stream", [][]byte{bare, other}, slices.Concat(bare, over, other)},
		{"a tag that declares more than the file holds", [][]byte{a, b}, slices.Concat(a, huge, b)},
		{"a tag that declares a byte more than the file holds", [][]byte{a, b}, slices.Concat(a, past, b)},
		{"a tag that declares more than the file holds, a tag after the last stream", [][]byte{a, b}, slices.Concat(a, huge, b, v1)},
		{"a tag that declares more than the file holds, ahead of two streams", [][]byte{a, b, third}, slices.Concat(a, huge, b, third)},
		{"a tag that declares more than the file holds, between the last two of three", [][]byte{a, b, third}, slices.Concat(a, b, huge, third)},
		{"a tag that declares more than the file holds, behind a headerless stream", [][]byte{bare, other}, slices.Concat(bare, huge, other)},
		{"true tags behind a tag whose size overstates", [][]byte{a, b}, slices.Concat(a, over, v1, framed, b)},
		{"true tags behind a tag whose size overstates, frames lying raw in one", [][]byte{a, mp3Frames(400), b}, slices.Concat(a, over, v1, raw, b)},
		{"a free-format stream ahead of one that states its bitrate", [][]byte{free, b}, slices.Concat(free, b)},
		{"a free-format Info stream behind an ordinary one", [][]byte{b, freeInfo}, slices.Concat(b, freeInfo)},
		{"a free-format Info stream that pads behind notags.mp3", [][]byte{audio, freePads}, slices.Concat(audio, freePads)},
		{"a free-format Info stream behind an ordinary one, each file's tags kept", [][]byte{a, freePads}, slices.Concat(lead, a, v1, lead, freePads, v1)},
		{"a headerless free-format stream behind an ordinary one", [][]byte{a, freeBare}, slices.Concat(a, freeBare)},
		{"a headerless free-format stream that pads behind an ordinary one", [][]byte{a, freeBarePads}, slices.Concat(a, freeBarePads)},
		{"a headerless free-format stream behind an APE tag", [][]byte{a, freeBare}, slices.Concat(a, ape, freeBare, v1)},
		{"a free-format Info stream between two ordinary ones", [][]byte{a, freePads, b}, slices.Concat(a, freePads, b)},
		{"a headerless free-format stream between two ordinary ones", [][]byte{a, freeBare, other}, slices.Concat(a, freeBare, other)},
		{"a headerless free-format stream that pads between two ordinary ones", [][]byte{a, freeBarePads, b}, slices.Concat(a, freeBarePads, b)},
		{"an ordinary stream behind a free-format one", [][]byte{freeInfo, b}, slices.Concat(freeInfo, b)},
		{"an ordinary stream behind a headerless free-format one", [][]byte{freeBare, other}, slices.Concat(freeBare, other)},
		{"free-format streams of two lengths", [][]byte{freePads, freeShort, freeInfo}, slices.Concat(freePads, freeShort, freeInfo)},
		{"a headerless free-format stream behind one of another length", [][]byte{freeShort, freeBare}, slices.Concat(freeShort, freeBare)},
		{"a tag whose size overstates ahead of a free-format stream", [][]byte{a, freePads}, slices.Concat(a, over, freePads)},
		// The tag is as long as a frame of the streams around it, so a header follows the frame
		// ahead of it at twice that length, and a third at that distance.
		{"headerless free-format streams around an ID3v1 tag of their frame length", [][]byte{mp3FreeFrames(400, 128, false), mp3FreeFrames(300, 128, false)},
			slices.Concat(mp3FreeFrames(400, 128, false), v1, mp3FreeFrames(300, 128, false))},
	} {
		var want uint64
		for _, p := range c.parts {
			want += samples(p)
		}
		doc := mustParseBytes(t, c.data)
		if tr := doc.Properties().First(); tr.TotalSamples != want || tr.Duration != time.Duration(float64(want)/44100*float64(time.Second)) {
			t.Errorf("%s: %d samples, %v; want the %d its streams hold alone", c.name, tr.TotalSamples, tr.Duration, want)
		}
		if hasWarning(doc, wl.WarnTruncatedAudio) {
			t.Errorf("%s: a joined stream reads as truncated", c.name)
		}
	}
	// The stream of 228595 samples and the free-format one of 500 frames hold 802939.
	if got := samples(slices.Concat(b, freeInfo)); got != 802939 {
		t.Errorf("a stream of 200 frames and a free-format one of 500: %d samples, want 802939", got)
	}
	// A free-format stream joined behind another is audio, not bytes behind it, and the essence
	// covers it: a byte of it is a byte of the essence.
	for name, parts := range map[string][][]byte{
		"an Info stream behind notags.mp3": {audio, freeInfo}, "an Info stream that pads": {a, freePads},
		"a headerless stream": {a, freeBare}, "a headerless stream that pads": {a, freeBarePads},
		"between two streams": {a, freeBare, other},
	} {
		joined := slices.Concat(parts...)
		doc := mustParseBytes(t, joined)
		changed := slices.Clone(joined)
		changed[len(parts[0])+len(parts[1])-100] ^= 0xFF // in the free-format stream's last frame
		if n := nativeSize(doc, "MPEG audio"); n != len(joined) || hasWarning(doc, wl.WarnTrailingBytes) || essenceOf(t, joined).Equal(essenceOf(t, changed)) {
			t.Errorf("free-format, %s: MPEG audio of %d bytes in a file of %d, warnings %v; want the whole file, a byte of the stream changing the digest",
				name, n, len(joined), doc.Warnings())
		}
	}
	// Streams of one bitrate report it, whatever measures them: their Info headers, their bytes
	// or their frames.
	for name, data := range map[string][]byte{"their headers": slices.Concat(a, b), "a header, then its bytes": slices.Concat(a, bare),
		"a header, then its frames": slices.Concat(a, bare, trailerJunk(2000), bare[:100*417])} {
		if got := mustParseBytes(t, data).Properties().First().Bitrate; got != 128000 {
			t.Errorf("streams measured by %s: bitrate %d, want the frames' 128000", name, got)
		}
	}
	// Past the streams measured by their headers the frames are counted, to the same sum.
	if got, want := samples(bytes.Repeat(tiny, 1100)), 1100*samples(tiny); got != want || want != 1100*(2*1152-576-700) {
		t.Errorf("1100 streams: %d samples, want %d", got, want)
	}
}

// Headed streams, the last of them or a headerless one behind them, add up wherever the joints fall
// among the bytes a parse reads: streams of either bitrate, between them the joined files' tags or a
// tag of a wrong size.
func TestMP3JoinsBehindAHeadedStreamAddUp(t *testing.T) {
	rng := rand.New(rand.NewPCG(7, 9))
	samples := func(b []byte) uint64 { return mustParseBytes(t, b).Properties().First().TotalSamples }
	lead, v1 := ffmpegTag(), testfile.ID3v1("V1", "", "", "", "", 255)
	over, under := testfile.ID3v2(4, make([]byte, 90)), testfile.ID3v2(4, make([]byte, 90))
	copy(over[6:10], testfile.Syncsafe(1090)) // ends inside the third frame after it
	copy(under[6:10], testfile.Syncsafe(30))
	between := [][]byte{nil, nil, v1, lead, slices.Concat(v1, lead), over, slices.Concat(v1, under)}
	for range 300 {
		var data []byte
		var want uint64
		var shape []string
		for i, streams := 0, 2+rng.IntN(4); i < streams; i++ {
			n, kbps, headed := 3+rng.IntN(400), 128+64*rng.IntN(2), i < streams-1 || rng.IntN(2) == 0
			stream := mp3InfoStream(n, kbps, rng.IntN(1200), rng.IntN(1200))
			if !headed {
				stream = stream[len(stream)/(n+1):] // without the Info frame
			}
			if i > 0 {
				data = append(data, between[rng.IntN(len(between))]...)
			}
			data, want = append(data, stream...), want+samples(stream)
			shape = append(shape, fmt.Sprintf("%d frames at %d, headed %v, from %d", n, kbps, headed, len(data)-len(stream)))
		}
		if got := samples(data); got != want {
			t.Fatalf("%d samples, want the streams' %d: %s", got, want, strings.Join(shape, "; "))
		}
	}
}

// A tag between joined streams whose size overstates by whole frames of the headed stream behind
// it, so that it ends on one of them, ends where its padding does, where that stream's header frame
// opens, as it would at the head of the file: the stream counts whole, its header frame and first
// frames too. The streams are measured by their headers, or counted frame by frame behind a
// headerless one, the tag inside the bytes the walk reads at a time or running on past them.
func TestMP3JointTagOverstatingByWholeFramesHidesNone(t *testing.T) {
	samples := func(b []byte) uint64 { return mustParseBytes(t, b).Properties().First().TotalSamples }
	a, b, small := mp3InfoStream(300, 128, 576, 1080), mp3InfoStream(200, 128, 1105, 700), mp3InfoStream(20, 128, 1105, 700)
	for _, k := range []int{1, 3, 10} {
		over := testfile.ID3v2(4, make([]byte, 90))
		copy(over[6:10], testfile.Syncsafe(90+417*k))
		for _, c := range []struct {
			name          string
			ahead, behind []byte
		}{
			{"by their headers", a, b},
			{"frame by frame", mp3Frames(20), small},
			// The tag opens 1318 bytes short of the end of the walk's first 64 KiB.
			{"frame by frame, the tag running on past a read", mp3Frames(154), small},
		} {
			if got, want := samples(slices.Concat(c.ahead, over, c.behind)), samples(c.ahead)+samples(c.behind); got != want {
				t.Errorf("%s, the tag %d frames over: %d samples, want %d", c.name, k, got, want)
			}
		}
	}
}

// A v2.4 tag between joined streams that reads two ways is as long as it declares where either
// reading reaches that, as a leading tag is, though the likelier ends at a header frame: a title
// whose size reads 128 sync-safe, stepping on over an album to an Info frame in the tag's own body,
// and 256 plain, whose end that frame's zeros pad on to the headerless stream behind the tag. The
// Info frame opens no stream.
func TestMP3JointTagReadTwoWaysReachingItsSizeIsWhole(t *testing.T) {
	samples := func(b []byte) uint64 { return mustParseBytes(t, b).Properties().First().TotalSamples }
	a, bare := mp3InfoStream(300, 128, 576, 1080), mp3Frames(100)
	title := slices.Concat([]byte("TIT2"), []byte{0, 0, 1, 0, 0, 0, 3}, bytes.Repeat([]byte("x"), 127))
	tg := testfile.ID3v2(4, title, testfile.ID3Frame(4, "TALB", []byte("\x03Tag Album")), mp3InfoStream(100, 128, 576, 1080)[:417])
	if got, want := samples(slices.Concat(a, tg, bare)), samples(a)+samples(bare); got != want {
		t.Errorf("%d samples, want %d", got, want)
	}
}

// A v2.4 tag between joined streams whose last frame's size reads two ways, the sync-safe reading
// ending where the next stream's Info frame opens, ends there though the plain reading reaches its
// declared end through that frame's zeros, nothing opening there: the stream behind counts whole,
// its Info frame too, of 128 kbps or free-format.
func TestMP3JointTagReadingThroughTheNextStreamsZerosEndsAtItsHeader(t *testing.T) {
	samples := func(b []byte) uint64 { return mustParseBytes(t, b).Properties().First().TotalSamples }
	a := mp3InfoStream(300, 128, 576, 1080)
	comment := testfile.ID3Frame(4, "COMM", append([]byte("\x00eng\x00"), bytes.Repeat([]byte("c"), 295)...)) // 300 bytes: 556 read plain
	tg := testfile.ID3v2(4, testfile.TextFrame(4, "TIT2", "Joint"), comment)
	for _, c := range []struct {
		name   string
		behind []byte
		overs  []int
	}{
		{"128 kbps", mp3InfoStream(200, 128, 1105, 700), []int{260, 300, 350, 400}},
		{"free-format", readFixture(t, freeformatMP3), []int{300, 400, 600}},
	} {
		for _, over := range c.overs {
			joint := slices.Clone(tg)
			copy(joint[6:10], testfile.Syncsafe(len(tg)-10+over))
			if got, want := samples(slices.Concat(a, joint, c.behind)), samples(a)+samples(c.behind); got != want {
				t.Errorf("%s, the tag %d over: %d samples, want %d", c.name, over, got, want)
			}
		}
	}
}

// overBy is an ID3v2 tag of 100 bytes, 90 of them zero padding, whose header declares n more.
func overBy(n int) []byte {
	tg := testfile.ID3v2(4, make([]byte, 90))
	copy(tg[6:10], testfile.Syncsafe(90+n))
	return tg
}

// A tag between joined streams ends where its frames and padding end, as a leading tag does, where
// frames of the stream open there and run on, frame by frame, to where its size lands, or where a
// header frame opens there whatever the size lands on: 180 frames of a stream with no header behind
// a tag three frames over read 180, and a tag over a whole headed stream, landing on the header
// frame of the next, hides none of it. The streams are measured by their headers, or counted frame
// by frame behind frames of two bitrates, the tag inside the bytes the walk reads at a time or
// running on past them.
func TestMP3JointTagOverstatingHidesNoStream(t *testing.T) {
	samples := func(b []byte) uint64 { return mustParseBytes(t, b).Properties().First().TotalSamples }
	bare, b, small, third := mp3Frames(180), mp3InfoStream(200, 128, 1105, 700), mp3InfoStream(20, 128, 1105, 700), mp3InfoStream(25, 128, 576, 0)
	// mixed is n frames, the last of 192 kbps: a stream whose frames are counted.
	mixed := func(n int) []byte { return slices.Concat(mp3Frames(n-1), mp3InfoStream(1, 192, 0, 0)[626:]) }
	for _, ahead := range []struct {
		name string
		data []byte
		over []byte // a headed stream the tag runs over
	}{
		{"by their headers", mp3InfoStream(300, 128, 576, 1080), b},
		{"frame by frame", mixed(20), small},
		// The tag opens 1109 bytes short of the end of the walk's first 64 KiB.
		{"frame by frame, the tag running on past a read", mixed(154), small},
	} {
		for _, c := range []struct {
			name   string
			tag    []byte
			behind [][]byte
		}{
			{"180 frames behind a tag three frames over", overBy(3 * 417), [][]byte{bare}},
			{"a tag over a whole headed stream", overBy(len(ahead.over)), [][]byte{ahead.over, third}},
		} {
			want := samples(ahead.data)
			for _, p := range c.behind {
				want += samples(p)
			}
			if got := samples(slices.Concat(ahead.data, c.tag, slices.Concat(c.behind...))); got != want {
				t.Errorf("%s, %s: %d samples, want %d", ahead.name, c.name, got, want)
			}
		}
	}
}

// A v2.4 tag between joined streams whose frame sizes read two ways ends short of its size by the
// likelier reading where the bytes settle which that is: a size byte of 0x80 or more ahead of where
// the readings part reads the tag plain, its end where 180 frames of a stream with no header open
// and run on three frames to where the size lands. Where nothing settles them, the tag is as long as
// it declares: a comment of 200 zero bytes whose sync-safe end is where a header frame of 128-byte
// frames opens and whose plain end is that stream's next frame is read as a tag four frames into the
// stream, which goes on from there.
func TestMP3JointTagReadTwoWaysEndsByTheReadingTheBytesSettle(t *testing.T) {
	samples := func(b []byte) uint64 { return mustParseBytes(t, b).Properties().First().TotalSamples }
	a, bare := mp3InfoStream(300, 128, 576, 1080), mp3Frames(180)
	title := testfile.TextFrame(4, "TIT2", "Title")
	latin1 := func(n int) []byte { return slices.Concat([]byte("\x00eng\x00"), bytes.Repeat([]byte("c"), n-5)) }
	plainFrame := func(body []byte) []byte {
		return slices.Concat([]byte("COMM"), testfile.BE32(len(body)), []byte{0, 0}, body)
	}
	settled := testfile.ID3v2(4, title, plainFrame(latin1(200)), plainFrame(latin1(300)))
	copy(settled[6:10], testfile.Syncsafe(len(settled)-10+3*417))
	if got, want := samples(slices.Concat(a, settled, bare)), samples(a)+samples(bare); got != want {
		t.Errorf("settled: %d samples, want %d", got, want)
	}
	free := mp3FreeInfoStream(100, 128, 0, 0, false)
	tied := testfile.ID3v2(4, title, testfile.ID3Frame(4, "COMM", make([]byte, 200)))
	copy(tied[6:10], testfile.Syncsafe(len(tied)-10+5*128))
	if got, want := samples(slices.Concat(a, tied, free)), samples(a)+samples(free[5*128:]); got != want {
		t.Errorf("tied: %d samples, want %d", got, want)
	}
}

// A tag between joined streams of more frames than the limits allow is not stepped over, so it is
// as long as it declares: over a whole headed stream and three frames of the next, it hides them,
// as no end of its frames is read.
func TestMP3JointTagOfMoreFramesThanTheLimitStandsAsDeclared(t *testing.T) {
	samples := func(b []byte) uint64 { return mustParseBytes(t, b).Properties().First().TotalSamples }
	a, b, third := mp3InfoStream(300, 128, 576, 1080), mp3InfoStream(200, 128, 1105, 700), mp3InfoStream(25, 128, 576, 0)
	var many [][]byte
	for range 1500 {
		many = append(many, testfile.TextFrame(4, "TXXX", "x"))
	}
	tg := testfile.ID3v2(4, many...)
	copy(tg[6:10], testfile.Syncsafe(len(tg)-10+len(b)+3*417))
	data := slices.Concat(a, tg, b, third)
	for _, c := range []struct {
		name   string
		limits wl.Limits
		want   uint64
	}{
		{"within the limits", wl.Limits{}, samples(a) + samples(b) + samples(third)},
		{"past them", wl.Limits{MaxElements: 1000}, samples(a) + samples(third[3*417:])},
	} {
		doc, err := wl.Parse(context.Background(), wl.BytesSource(data), wl.WithLimits(c.limits))
		if err != nil {
			t.Fatal(err)
		}
		if got := doc.Properties().First().TotalSamples; got != c.want {
			t.Errorf("%s: %d samples, want %d", c.name, got, c.want)
		}
	}
}

// A tag between joined streams whose frames are counted, holding frames of the stream in a frame of it
// and more padding than the walk reads past its buffer, is as long as it declares where its size
// lands on a frame: the frames it holds are none of the stream's, and it is reported among the tags
// between the streams, alone or behind the ID3v1 tag the file ahead of it ends with.
func TestMP3JointTagWithLongPaddingIsAsLongAsItDeclares(t *testing.T) {
	mixed := slices.Concat(mp3Frames(19), mp3InfoStream(1, 192, 0, 0)[626:])
	tg := testfile.ID3v2(4, testfile.ID3Frame(4, "PRIV", slices.Concat([]byte("o\x00"), mp3Frames(4))), make([]byte, 300<<10))
	v1 := testfile.ID3v1("V1", "", "", "", "", 255)
	for _, c := range []struct {
		name    string
		opening []byte
		tags    int
	}{
		{"alone", nil, 1},
		{"behind an ID3v1 tag", v1, 2},
	} {
		doc := mustParseBytes(t, slices.Concat(mixed, c.opening, tg, mp3Frames(10)))
		if got := doc.Properties().First().TotalSamples; got != 30*1152 {
			t.Errorf("%s: %d samples, want the 30 frames' %d", c.name, got, 30*1152)
		}
		if w, ok := docWarning(doc, wl.WarnTrailingBytes); !ok || !strings.HasPrefix(w.Message, fmt.Sprintf("%d ID3 tag(s) between joined MPEG streams", c.tags)) {
			t.Errorf("%s: warnings %v, want %d ID3 tags between joined MPEG streams", c.name, doc.Warnings(), c.tags)
		}
	}
}

// Frames that lie raw in a tag between joined streams, outside any frame of the tag, and run on to
// where its size ends it are the stream's: behind a stream with no header and behind a headed one,
// with nothing behind them but the tags at the end of the file, they are audio, read and in the
// essence, the tag's header among the tags between the streams. Inside a frame of the tag they are
// none of the stream's.
func TestMP3RawFramesInAJointTagRunningToTheTagsAreAudio(t *testing.T) {
	v1 := testfile.ID3v1("V1", "", "", "", "", 255)
	inTag := mp3Frames(4)
	raw := testfile.ID3v2(4, inTag)
	held := testfile.ID3v2(4, testfile.ID3Frame(4, "PRIV", slices.Concat([]byte("o\x00"), inTag)))
	for _, ahead := range [][]byte{mp3Frames(100), mp3InfoStream(100, 128, 576, 1080)} {
		alone := mustParseBytes(t, ahead).Properties().First().TotalSamples
		for _, c := range []struct {
			name  string
			tag   []byte
			audio int    // the bytes of MPEG audio
			want  uint64 // the samples
		}{
			{"raw", raw, len(ahead) + len(raw), alone + 4*1152},
			{"in a frame", held, len(ahead), alone},
		} {
			data := slices.Concat(ahead, c.tag, v1)
			doc := mustParseBytes(t, data)
			if n, got := nativeSize(doc, "MPEG audio"), doc.Properties().First().TotalSamples; n != c.audio || got != c.want {
				t.Errorf("%s, behind %d bytes: MPEG audio of %d bytes, %d samples; want %d, %d", c.name, len(ahead), n, got, c.audio, c.want)
			}
			changed := slices.Clone(data)
			changed[len(ahead)+len(c.tag)-100] ^= 0xFF // in the last frame the tag holds
			if moved := !essenceOf(t, data).Equal(essenceOf(t, changed)); moved != (c.audio > len(ahead)) {
				t.Errorf("%s, behind %d bytes: a byte of the frames in the tag moves the digest: %v", c.name, len(ahead), moved)
			}
		}
	}
}

// A stream an Info header fronts is of one bitrate, that of the frame behind the header's, and
// reports it, as ffprobe does: alone, where the header's own frame is not counted into it, and as a
// part of a join. A free-format one reports the bitrate the length of its frames gives. A stream a
// Xing header fronts reports its audio frames' bytes over their length, the same figure alone and
// joined.
func TestMP3HeadedStreamReportsItsFramesBitrate(t *testing.T) {
	audio := mp3Audio(t) // an Info frame at 56 kbps over frames at 64
	info, short, other := mp3InfoStream(300, 128, 576, 1080), mp3InfoStream(6, 128, 576, 1080), mp3InfoStream(150, 192, 576, 1000)
	xing := slices.Clone(info)
	copy(xing[36:], "Xing")
	// An Info frame at 128 kbps that counts frames at 192, as ffmpeg's header frame need not be of
	// the audio's bitrate.
	odd := slices.Concat(mp3InfoStream(0, 128, 576, 1080), mp3InfoStream(100, 192, 0, 0)[626:])
	mp3Recount(odd, 100, len(odd))
	free, freePads := mp3FreeInfoStream(500, 653, 576, 1080, false), mp3FreeInfoStream(500, 653, 576, 1080, true)
	lead, v1 := ffmpegTag(), testfile.ID3v1("V1", "", "", "", "", 255)
	const xingRate, freeRate = 417 * 8 * 44100 / 1152, 653 * 8 * 44100 / 1152
	for _, c := range []struct {
		name string
		data []byte
		want int
	}{
		{"notags.mp3", audio, 64000},
		{"notags.mp3 twice", slices.Concat(audio, audio), 64000},
		{"notags.mp3 twice, tags between", slices.Concat(lead, audio, v1, lead, audio, v1), 64000},
		{"an Info stream", info, 128000},
		{"an Info stream of six frames", short, 128000},
		{"two Info streams", slices.Concat(info, short), 128000},
		{"an Info stream of another bitrate than its header's frame", odd, 192000},
		{"Info streams of two bitrates", slices.Concat(info, other), (300*417 + 150*626) * 8 * 44100 / (450 * 1152)},
		{"a Xing stream", xing, xingRate},
		{"two Xing streams", slices.Concat(xing, xing), xingRate},
		{"a Xing stream behind tags", slices.Concat(lead, xing, v1), xingRate},
		{"a free-format Info stream", free, freeRate},
		{"a free-format Info stream that pads", freePads, freeRate},
		{"two free-format Info streams", slices.Concat(freePads, free), freeRate},
	} {
		if got := mustParseBytes(t, c.data).Properties().First().Bitrate; got != c.want {
			t.Errorf("%s: bitrate %d, want %d", c.name, got, c.want)
		}
	}
}

// A stream of one bitrate reports that bitrate however its length is found: from its bytes, or from
// its frames, counted because bytes among its last ones are no frame. Only frames of more than one
// bitrate report their bytes over their length.
func TestMP3CountedFramesOfOneBitrateReportIt(t *testing.T) {
	for name, c := range map[string]struct {
		data []byte
		trim int // the decoder's 529 samples behind a header that carries the encoder's extension
	}{
		"frames alone":                     {mp3Frames(400), 0},
		"bytes that are no frame":          {slices.Concat(mp3Frames(300), trailerJunk(2000), mp3Frames(100)), 0},
		"a tag among the frames":           {slices.Concat(mp3Frames(300), ffmpegTag(), mp3Frames(100)), 0},
		"behind a header that counts none": {slices.Concat(mp3InfoStream(0, 192, 0, 0), mp3Frames(400)), 529},
	} {
		if tr := mustParseBytes(t, c.data).Properties().First(); tr.TotalSamples != uint64(400*1152-c.trim) || tr.Bitrate != 128000 {
			t.Errorf("%s: %d samples at %d bps; want %d at the frames' 128000", name, tr.TotalSamples, tr.Bitrate, 400*1152-c.trim)
		}
	}
	mixed := slices.Concat(mp3Frames(300), trailerJunk(2000), mp3MixedStream(100))
	if tr, avg := mustParseBytes(t, mixed).Properties().First(), int(int64(len(mixed)-2000)*8*44100/(400*1152)); tr.TotalSamples != 400*1152 || tr.Bitrate != avg {
		t.Errorf("frames of two bitrates: %d samples at %d bps; want %d at their average %d", tr.TotalSamples, tr.Bitrate, 400*1152, avg)
	}
}

// A headerless stream joined behind headed ones is measured as it is alone, its frames counted,
// padded or not, cut last frame, trailing junk and tags aside.
func TestMP3HeaderlessStreamBehindHeadedOnesCountsItsFrames(t *testing.T) {
	const n = 10000
	headed := mp3InfoStream(300, 128, 576, 1080)
	lead, v1 := ffmpegTag(), testfile.ID3v1("V1", "", "", "", "", 255)
	for _, bare := range [][]byte{mp3Frames(n), mp3PaddedFrames(n)} {
		for _, c := range []struct {
			name   string
			headed int
			data   []byte
		}{
			{"one headed stream", 1, slices.Concat(headed, bare)},
			{"each file's tags kept", 1, slices.Concat(lead, headed, v1, lead, bare, v1)},
			{"two headed streams", 2, slices.Concat(headed, headed, bare)},
			{"a cut last frame", 1, slices.Concat(headed, bare, mp3Frames(1)[:200], v1)},
			{"bytes that are no tag last", 1, slices.Concat(headed, v1, bare, trailerJunk(500))},
		} {
			want := uint64(c.headed*(300*1152-576-1080) + n*1152)
			if got := mustParseBytes(t, c.data).Properties().First().TotalSamples; got != want {
				t.Errorf("%s, %d bytes headerless: %d samples, want %d", c.name, len(bare), got, want)
			}
		}
	}
	// Two frames run into junk ahead of padded ones, and padded ones ahead of 160 that are not.
	padded := mp3PaddedFrames(1000)
	for name, c := range map[string]struct {
		bare   []byte
		frames int
	}{
		"padded where only its end shows it":  {slices.Concat(mp3Frames(2), trailerJunk(50), padded), 1002},
		"padded where only its head shows it": {slices.Concat(padded, mp3Frames(160)), 1160},
	} {
		if got, want := mustParseBytes(t, slices.Concat(headed, c.bare)).Properties().First().TotalSamples, uint64(300*1152-576-1080+c.frames*1152); got != want {
			t.Errorf("%s: %d samples, want %d", name, got, want)
		}
	}
	// Frames of another bitrate among its first or last ones, as a stream alone shows them, are counted.
	for name, bare := range map[string][]byte{"first": slices.Concat(mp3MixedStream(100), mp3Frames(n)), "last": slices.Concat(mp3Frames(n), mp3MixedStream(100))} {
		if got, want := mustParseBytes(t, slices.Concat(headed, bare)).Properties().First().TotalSamples, uint64(300*1152-576-1080+(n+100)*1152); got != want {
			t.Errorf("another bitrate among the %s frames: %d samples, want %d", name, got, want)
		}
	}
}

// Every ID3 tag between joined streams is reported, at whichever joint it lies and however the
// streams on either side of it are measured.
func TestMP3TagsBetweenJoinedStreamsAreAllCounted(t *testing.T) {
	a, b, third := mp3InfoStream(300, 128, 576, 1080), mp3InfoStream(200, 128, 1105, 700), mp3InfoStream(250, 128, 576, 0)
	other, bare := mp3InfoStream(150, 192, 576, 1000), mp3Frames(180)
	lead, v1 := ffmpegTag(), testfile.ID3v1("V1", "", "", "", "", 255)
	for _, c := range []struct {
		name string
		data []byte
		tags int
	}{
		{"streams measured by their headers", slices.Concat(lead, a, v1, lead, b, v1, lead, third, v1), 4},
		{"the last one headerless", slices.Concat(a, v1, lead, b, lead, bare), 3},
		{"streams counted frame by frame", slices.Concat(bare, lead, other, v1, lead, other), 3},
		{"the last ones counted frame by frame", slices.Concat(a, lead, b, v1, lead, bare, lead, other), 4},
	} {
		var got []string
		for _, w := range mustParseBytes(t, c.data).Warnings() {
			if strings.Contains(w.Message, "between joined MPEG streams") {
				got = append(got, w.Message)
			}
		}
		if want := fmt.Sprintf("%d ID3 tag(s) between joined MPEG streams", c.tags); len(got) != 1 || !strings.HasPrefix(got[0], want) {
			t.Errorf("%s: warnings %q, want one that begins %q", c.name, got, want)
		}
	}
}

// A header whose byte count is too small for the frames it states with it does not say where its
// stream ends: the frames past the count are that stream's own, not a stream joined to it, so they
// are counted with it, once. A true count leads on to the header behind it, whatever bitrate the
// header's own frame is of and whether its frames share one.
func TestMP3ByteCountTooSmallForItsFramesIsNoJoin(t *testing.T) {
	samples := func(b []byte) uint64 { return mustParseBytes(t, b).Properties().First().TotalSamples }
	const n, held = 300, 300*1152 - 576 - 1080
	short := mp3InfoStream(n, 128, 576, 1080)
	mp3Recount(short, n, (n+1-20)*417) // 20 frames short of the stream
	b := mp3InfoStream(200, 128, 1105, 700)
	for name, c := range map[string]struct {
		data []byte
		want uint64
	}{
		"alone":                 {short, held},
		"ahead of an ID3v1 tag": {slices.Concat(short, testfile.ID3v1("V1", "", "", "", "", 255)), held},
		"ahead of a stream":     {slices.Concat(short, b), held + samples(b)},
		"behind a stream":       {slices.Concat(b, short), samples(b) + held},
	} {
		if got := samples(c.data); got != c.want {
			t.Errorf("a byte count 20 frames short, %s: %d samples, want %d", name, got, c.want)
		}
	}
	const hour = 3600 * 44100 / 1152
	padded := slices.Concat(mp3InfoStream(0, 128, 576, 1080), mp3PaddedFrames(hour))
	count := 417
	for range hour - 20 {
		count += 417 + int(padded[count+2]>>1&1)
	}
	mp3Recount(padded, hour, count)
	if got, want := samples(padded), uint64(hour*1152-576-1080); got != want {
		t.Errorf("an hour of frames that pad, the byte count 20 frames short: %d samples, want %d", got, want)
	}
	// True headers: an Info frame of a higher bitrate than the frames it counts, as ffmpeg writes
	// one below 64 kbps, a Xing frame over frames of two bitrates, and an Info frame over frames
	// that pad. Each leads to the next stream, so a join of them is not read whole.
	const long = 5000
	info := slices.Concat(mp3InfoStream(0, 192, 576, 1080), mp3Frames(long))
	mp3Recount(info, long, len(info))
	xing := slices.Concat(mp3InfoStream(0, 128, 576, 1080), mp3MixedStream(long))
	copy(xing[36:], "Xing")
	mp3Recount(xing, long, len(xing))
	pads := slices.Concat(mp3InfoStream(0, 128, 576, 1080), mp3PaddedFrames(long))
	mp3Recount(pads, long, len(pads))
	for name, stream := range map[string][]byte{"an Info frame of a higher bitrate": info, "a Xing frame over two bitrates": xing, "an Info frame over frames that pad": pads} {
		src := &byteCounter{ReaderAtSized: wl.BytesSource(slices.Concat(stream, stream, stream))}
		doc, err := wl.Parse(context.Background(), src)
		if err != nil {
			t.Fatal(err)
		}
		if got := doc.Properties().First().TotalSamples; got != 3*(long*1152-576-1080) {
			t.Errorf("%s: %d samples, want %d", name, got, 3*(long*1152-576-1080))
		}
		if bound := int64(5 * 64 << 10); src.n > bound {
			t.Errorf("%s: read %d bytes of a %d-byte file, want at most %d", name, src.n, src.Size(), bound)
		}
	}
}

// A download that broke off, joined with whole chapters, costs the join the frames it lacks and no
// more: each chapter is as long as it reads alone, wherever in a frame the cut fell and whichever
// chapter it is, the last frame of it no frame. The tag and the header frame of the chapter behind it,
// which that frame's length runs over, are read all the same.
func TestMP3CutChapterInAJoin(t *testing.T) {
	samples := func(b []byte) uint64 { return mustParseBytes(t, b).Properties().First().TotalSamples }
	vbr := slices.Concat(mp3InfoStream(0, 128, 576, 1080), mp3MixedStream(300))
	copy(vbr[36:], "Xing")
	mp3Recount(vbr, 300, len(vbr))
	cover := testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "T"), testfile.FrontCover("image/png", bytes.Repeat([]byte{0x42}, 100_000)))
	for _, stream := range []struct {
		name string
		data []byte
	}{{"cbr", mp3InfoStream(300, 128, 576, 1080)}, {"vbr", vbr}} {
		starts := mpegFrameStarts(stream.data)
		for _, tag := range []struct {
			name string
			data []byte
		}{{"no tag", nil}, {"a short tag", ffmpegTag()}, {"a tag with a cover", cover}} {
			for _, frame := range []int{2, 165, 299} {
				size := starts[frame+1] - starts[frame]
				for _, inside := range []int{0, 1, 4, 5, size / 2, size - 1} {
					whole := slices.Concat(tag.data, stream.data)
					cut := whole[:len(tag.data)+starts[frame]+inside]
					if got := samples(cut); got != uint64(frame-1)*1152-576-529 {
						t.Fatalf("setup, %s cut %d bytes into frame %d: %d samples alone", stream.name, inside, frame, got)
					}
					for _, at := range []int{0, 2, 3} { // of five chapters: the first, a middle one, the last but one
						chapters := slices.Repeat([][]byte{whole}, 5)
						chapters[at] = cut
						if got, want := samples(slices.Concat(chapters...)), 4*samples(whole)+samples(cut); got != want {
							t.Errorf("%s, %s, chapter %d cut %d bytes into frame %d: %d samples, want the parts' %d (%+d)",
								stream.name, tag.name, at+1, inside, frame, got, want, int64(got-want))
						}
					}
				}
			}
		}
	}
}

// So it is at every byte of a frame ahead of a chapter of a lower bitrate, whose tag, header frame or
// first frame of audio stands just where the length of the cut frame runs to, also where a tagger ended
// the cut file with tags of its own, and where the next file has neither tag nor header, as a speech
// service sends one: its first frame refers to none ahead of it.
func TestMP3CutChapterAtEveryByteOfAFrame(t *testing.T) {
	samples := func(b []byte) uint64 {
		tr := mustParseBytes(t, b).Properties().First()
		return core.SamplesAtRate(tr.TotalSamples, tr.SampleRate, 44100)
	}
	const size = 626
	high, low := mp3InfoStream(20, 192, 576, 1080), mp3InfoStream(10, 128, 1105, 700)
	for name, c := range map[string]struct{ end, next []byte }{
		"no tag":                          {nil, low},
		"a short tag":                     {nil, slices.Concat(ffmpegTag(), low)},
		"an ID3v1 tag, then a short tag":  {id3v1Tag(), slices.Concat(ffmpegTag(), low)},
		"an APE tag, then a short tag":    {apeTag(map[string]string{"Title": "Cut"}), slices.Concat(ffmpegTag(), low)},
		"an APE and an ID3v1 tag, no tag": {slices.Concat(apeTag(map[string]string{"Title": "Cut"}), id3v1Tag()), low},
		"no tag or header":                {nil, mp3Frames(10)},
		"no tag or header, 24 kHz":        {nil, mp3Frames24(10)},
	} {
		next := c.next
		behind := samples(slices.Concat(next, next))
		for inside := range size {
			if inside == 0 && strings.HasPrefix(name, "no tag or header") {
				continue // a cut between two frames leaves nothing that tells the next file's from the same one's
			}
			cut := slices.Concat(high[:15*size+inside], c.end)
			if got, want := samples(slices.Concat(cut, next, next)), 14*1152-576-529+behind; got != want {
				t.Errorf("%s, cut %d bytes into a frame: %d samples, want the parts' %d (%+d)", name, inside, got, want, int64(got-want))
			}
		}
	}
}

// Where a cut chapter and a headerless one behind it come to what the first one's header counts, but for
// a part of the last frame, the count is not believed: the cut or the other rate shows it is none of
// theirs.
func TestMP3CountEndingInTheLastFrameOfTheNextFile(t *testing.T) {
	cut := mp3InfoStream(20, 192, 576, 1080)[:15*626+100] // 3656 bytes short
	for name, c := range map[string]struct {
		next []byte
		want uint64
	}{
		"of its own rate": {mp3Frames(9), 9 * 1152},
		"at 24 kHz":       {mp3Frames24(20), core.SamplesAtRate(20*576, 24000, 44100)},
	} {
		if got, want := mustParseBytes(t, slices.Concat(cut, c.next)).Properties().First().TotalSamples, 14*1152-576-529+c.want; got != want {
			t.Errorf("%s: %d samples, want the parts' %d (%+d)", name, got, want, int64(got-want))
		}
	}
}

// A byte count that ends at a frame of its own stream, as a header kept over a longer stream has it,
// or at one of a chapter behind the cut one it belongs to, leads nowhere: only a tag or a header frame
// opens another file, so the stream is counted once.
func TestMP3CountEndingAtAPlainFrameReadsOnce(t *testing.T) {
	samples := func(b []byte) uint64 { return mustParseBytes(t, b).Properties().First().TotalSamples }
	// The header of 100 frames over 300, of one bitrate and of two.
	short := slices.Concat(mp3InfoStream(100, 128, 576, 1080), mp3Frames(200))
	mixed := slices.Concat(mp3InfoStream(0, 128, 576, 1080), mp3MixedStream(300))
	copy(mixed[36:], "Xing")
	mp3Recount(mixed, 100, len(mp3InfoStream(0, 128, 0, 0))+len(mp3MixedStream(100)))
	whole := mp3InfoStream(200, 128, 1105, 700)
	const held = 300*1152 - 576 - 1080
	for name, c := range map[string]struct {
		data []byte
		want uint64
	}{
		"one bitrate":         {short, held},
		"two bitrates":        {mixed, held},
		"ahead of a stream":   {slices.Concat(short, whole), held + samples(whole)},
		"behind a stream":     {slices.Concat(whole, short), samples(whole) + held},
		"a headerless stream": {slices.Concat(whole, mp3Frames(100)), samples(whole) + 100*1152},
		// 250 of the 300 frames counted, a chapter of 200 behind them: the count ends at its frame 50.
		"in the chapter behind a cut one": {slices.Concat(mp3InfoStream(300, 128, 576, 1080)[:251*417], whole), 250*1152 - 576 - 529 + samples(whole)},
	} {
		if got := samples(c.data); got != c.want {
			t.Errorf("%s: %d samples, want %d", name, got, c.want)
		}
	}
}

// mp3Frames24 is n MPEG-2 Layer III frames at 64 kbps and 24 kHz, of 576 samples each, their bodies zero.
func mp3Frames24(n int) []byte {
	return bytes.Repeat(slices.Concat([]byte{0xFF, 0xF3, 0x84, 0x00}, make([]byte, 188)), n)
}

// Streams of another sample rate joined to the first are audio: the length is that of all of them,
// the rate, channels and codec the first one's, and a warning says so. The file is written as any
// other, and its digest, which covers every stream, holds across an edit and a strip.
func TestMP3JoinOfSeveralRates(t *testing.T) {
	first, second := mp3InfoStream(300, 128, 576, 1080), mp3Frames24(400)
	alone := mustParseBytes(t, first).Properties().First()
	v1 := testfile.ID3v1("V1", "", "", "", "", 255)
	data := slices.Concat(ffmpegTag(), first, v1, ffmpegTag(), second, v1, ffmpegTag(), first, v1)
	doc := mustParseBytes(t, data)
	tr := doc.Properties().First()
	want := 2*alone.TotalSamples + (400*576*44100+24000-1)/24000
	if tr.TotalSamples != want || tr.SampleRate != 44100 || tr.Codec != alone.Codec || tr.Channels != alone.Channels {
		t.Errorf("%+v; want %d samples of the first stream's kind, %+v", tr, want, alone)
	}
	const encoded = 2*300*1152 + 400*576*44100/24000 // at the first rate, delay and padding included
	if rate := (2*300*417 + 400*192) * 8 * 44100 / encoded; tr.Bitrate < rate-1 || tr.Bitrate > rate+1 {
		t.Errorf("%d bps, want the %d of all three streams", tr.Bitrate, rate)
	}
	if n := nativeSize(doc, "MPEG audio"); n != len(data)-len(ffmpegTag())-len(v1) {
		t.Errorf("MPEG audio of %d bytes, want all but the first tag and the last", n)
	}
	w, ok := docWarning(doc, wl.WarnChainedStream)
	if !ok || countWarnings(doc, wl.WarnTrailingBytes) != 1 || !strings.Contains(w.Message, "sample rate") {
		t.Errorf("warnings %v; want chained-stream and the tags between the streams", doc.Warnings())
	}
	changed := slices.Clone(data)
	changed[len(ffmpegTag())+len(first)+len(v1)+len(ffmpegTag())+1000] ^= 0xFF // a byte of the second stream
	if essenceOf(t, data).Equal(essenceOf(t, changed)) {
		t.Error("the digest does not cover the second stream")
	}
	for name, opts := range map[string][]wl.WriteOption{"an edit": nil, "a strip": {wl.WithLegacyPolicy(wl.LegacyStrip)}} {
		plan, err := doc.Edit().Set(tag.Album, "x").Prepare(append(opts, wl.WithVerifyEssence())...)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		out := applyToBytes(t, data, plan)
		if !essenceOf(t, out).Equal(essenceOf(t, data)) || mustParseBytes(t, out).Properties().First() != tr {
			t.Errorf("%s changed the digest or the length", name)
		}
	}
	if _, lost := checkUnmeasured(t, data); !slices.Contains(lost, wl.WarnChainedStream.String()) {
		t.Errorf("unmeasured, the join is reported: lost %v", lost)
	}
}

// A join whose frames are counted steps over every tag between its streams, however many there are
// and though each ends outside the bytes held: looking where tags land and what they hold is paid for
// out of the bytes walked, and those grow with the tags. Frames lying raw in such a tag, outside its
// frames, run on to where its size lands, so they count.
func TestMP3CountedJoinStepsOverEveryTag(t *testing.T) {
	const n = 150
	part := mp3InfoStream(40, 128, 576, 1080)
	// A size nothing bears out at the first joint, and bytes no frame holds where its frames end, so
	// no header leads past the first stream.
	over := testfile.ID3v2(4, trailerJunk(90))
	copy(over[6:10], testfile.Syncsafe(1090))
	v1 := testfile.ID3v1("V1", "", "", "", "", 255)
	for _, c := range []struct {
		name string
		tag  []byte
		raw  uint64 // the frames counted in each tag
	}{
		// A tag longer than a read, whose frame spells frames: searched, it would count as 170 of them.
		{"frames in a frame of each", testfile.ID3v2(4, testfile.ID3Frame(4, "PRIV", slices.Concat([]byte("o\x00"), mp3Frames(170)))), 0},
		{"frames lying raw in each", testfile.ID3v2(4, mp3Frames(170)), 170},
	} {
		tags := slices.Concat(v1, c.tag)
		data := slices.Concat(part, over, part, bytes.Repeat(slices.Concat(tags, part), n-2))
		if got, want := mustParseBytes(t, data).Properties().First().TotalSamples, uint64(n*(40*1152-576-1080))+(n-2)*c.raw*1152; got != want {
			t.Errorf("%s: %d streams, %d bytes of tags between each two: %d samples, want %d", c.name, n, len(tags), got, want)
		}
	}
}

// A join of headed streams is measured from header to header, a few reads a stream however long the
// streams are, where counting its frames would read the file.
func TestMP3JoinedHeadedStreamsAreNotReadWhole(t *testing.T) {
	// An Info frame at 128 kbps that counts frames at 192: ffmpeg's header frame need not be of the
	// audio's bitrate, and counting such a stream's frames read all of it.
	const n = 10000
	stream := slices.Concat(mp3InfoStream(0, 128, 576, 1080), bytes.Repeat(mp3InfoStream(1, 192, 0, 0)[626:], n))
	mp3Recount(stream, n, len(stream))
	one := mustParseBytes(t, stream).Properties().First().TotalSamples
	if one != n*1152-576-1080 {
		t.Fatalf("setup: one stream reads %d samples", one)
	}
	v1 := testfile.ID3v1("V1", "", "", "", "", 255)
	for _, lead := range []struct {
		name  string
		tag   []byte
		reads int // the reads a stream more costs
	}{
		// The headers of the two tags before it, the bytes after them and its first frames: ffmpeg's
		// tag lies inside the bytes its header is read with, so its frames cost no read.
		{"ffmpeg's tag", ffmpegTag(), 4},
		// The frames of a tag past those bytes cost one read more, of 64 KiB at most.
		{"a tag of 2 KB", testfile.ID3v2(4, testfile.TextFrame(4, "TIT2", strings.Repeat("t", 2000))), 5},
		{"a tag of 100 KB", testfile.ID3v2(4, testfile.TextFrame(4, "TIT2", strings.Repeat("t", 100000))), 5},
	} {
		// Bytes that are no tag after the last stream leave its ID3v1 tag unpeeled: the audio ends
		// before both, where the last header's byte count does.
		for _, after := range [][]byte{nil, trailerJunk(500)} {
			var reads [5]int
			for streams := 2; streams <= 4; streams++ {
				bytesRead := &byteCounter{ReaderAtSized: wl.BytesSource(slices.Concat(bytes.Repeat(slices.Concat(lead.tag, stream, v1), streams), after))}
				src := &countingSource{ReaderAtSized: bytesRead}
				doc, err := wl.Parse(context.Background(), src)
				if err != nil {
					t.Fatal(err)
				}
				if got := doc.Properties().First().TotalSamples; got != uint64(streams)*one {
					t.Errorf("%s, %d streams, %d bytes after: %d samples, want %d", lead.name, streams, len(after), got, uint64(streams)*one)
				}
				// Reading the tag a file opens with costs a few times its length, and a joint tag's frames
				// are read with a KiB past them, 64 KiB at most.
				if bound := int64(4*64<<10 + 3*len(lead.tag) + streams*(4<<10+min(len(lead.tag)+1<<10, 64<<10))); bytesRead.n > bound {
					t.Errorf("%s, %d streams, %d bytes after: read %d bytes of a %d-byte file, want at most %d", lead.name, streams, len(after), bytesRead.n,
						src.Size(), bound)
				}
				reads[streams] = src.reads
				if more := reads[streams] - reads[streams-1]; streams > 2 && more > lead.reads {
					t.Errorf("%s, %d streams, %d bytes after: %d reads more than for one fewer, want %d", lead.name, streams, len(after), more, lead.reads)
				}
			}
		}
	}
}

// A joined file's length is the audio it holds. A decoder that trims by the first header alone plays
// on past it, each later header's frame and the delay and padding between the streams as sound, and a
// chapter that starts in that margin starts past the end: setting it warns, lint reports it in the
// written file, and the ID3 writer ends it where it starts, which reads back open. A last chapter
// that starts before the end ends at the length the streams add up to.
func TestMP3ChaptersAgainstAJoinedLength(t *testing.T) {
	const frames, delay, padding = 300, 576, 1080
	stream := mp3InfoStream(frames, 128, delay, padding)
	src := slices.Concat(stream, stream, stream)
	doc := mustParseBytes(t, src)
	seconds := func(samples int) time.Duration { return time.Duration(float64(samples) / 44100 * float64(time.Second)) }
	held := seconds(3 * (frames*1152 - delay - padding))
	if got := doc.Properties().Duration(); got != held {
		t.Fatalf("duration %v, want the %v the three streams hold", got, held)
	}
	played := seconds(3*frames*1152 + 2*1152 - delay - padding)
	late := (held + (played-held)/2).Truncate(time.Millisecond)
	plan, err := doc.Edit().SetChapters(wl.Chapter{Start: 0, Title: "A"}, wl.Chapter{Start: late, Title: "B"}).Prepare()
	if err != nil {
		t.Fatal(err)
	}
	if !reportHasWarning(plan.Report().Warnings, wl.WarnChapterPastDuration) {
		t.Errorf("a chapter at %v of %v held, %v played by the first header: warnings %v, want chapter-past-duration", late, held, played,
			plan.Report().Warnings)
	}
	written := mustParseBytes(t, applyToBytes(t, src, plan))
	if chs := written.Chapters(); len(chs) != 2 || chs[1].Start != late || chs[1].End != 0 {
		t.Errorf("chapters %+v, want the last to start at %v and read back open", chs, late)
	}
	if !slices.ContainsFunc(written.Lint(), func(f wl.Finding) bool { return f.Code == "chapter-past-duration" }) {
		t.Errorf("lint findings %v, want chapter-past-duration", written.Lint())
	}

	plan, err = doc.Edit().SetChapters(wl.Chapter{Start: 0, Title: "A"}, wl.Chapter{Start: time.Second, Title: "B"}).Prepare()
	if err != nil {
		t.Fatal(err)
	}
	if reportHasWarning(plan.Report().Warnings, wl.WarnChapterPastDuration) {
		t.Errorf("a chapter a second in: warnings %v, want none past the end", plan.Report().Warnings)
	}
	if chs := mustParseBytes(t, applyToBytes(t, src, plan)).Chapters(); len(chs) != 2 || chs[1].End != held.Truncate(time.Millisecond) {
		t.Errorf("chapters %+v, want the last to end at the %v the streams hold", chs, held.Truncate(time.Millisecond))
	}
}

// A VBR byte count that runs past the tags by a frame or more is a truncation: the stream reads as the
// whole frames it holds less the head's trim, the encoder's delay and the decoder's 529 samples, and
// the file is reported truncated by the audio bytes the header declares past the audio it holds. The
// cut frame, however few of its bytes are left, stays audio but adds no length; junk after the last
// whole frame does not, and counts toward the cut.
func TestMP3ByteCountPastTheTagsIsTruncation(t *testing.T) {
	audio := mp3Audio(t)
	// played is what n bytes of the stream play: their whole frames, the header's not one of them.
	played := func(n int) uint64 { return uint64(wholeMPEGFrames(audio, n)-1)*1152 - 576 - 529 }
	v1 := testfile.ID3v1("V1", "", "", "", "", 255)
	starts := mpegFrameStarts(audio)
	cut := audio[:starts[len(starts)-5]] // five frames cut off, at a frame boundary
	for _, c := range []struct {
		name  string
		data  []byte
		audio int // the bytes of MPEG audio
		junk  int // trailing bytes reported
	}{
		{"cut to a tenth", audio[:len(audio)/10], len(audio) / 10, 0},
		{"cut to half", audio[:len(audio)/2], len(audio) / 2, 0},
		{"cut by one frame's worth, tagged", slices.Concat(audio[:len(audio)-417], v1), len(audio) - 417, 0},
		{"cut to a tenth, an APE tag after", slices.Concat(audio[:len(audio)/10], apeTag(map[string]string{"Title": "T"})), len(audio) / 10, 0},
		{"cut on a frame, junk after", slices.Concat(cut, trailerJunk(10)), len(cut), 10},
		{"cut on a frame, a tag and junk after", slices.Concat(cut, headedAPETag(t, "Title", "Coda"), trailerJunk(10)), len(cut), 10},
	} {
		doc := mustParseBytes(t, c.data)
		if got, want := doc.Properties().First().TotalSamples, played(c.audio); got != want {
			t.Errorf("%s: %d samples; want the %d of its whole frames", c.name, got, want)
		}
		w, ok := docWarning(doc, wl.WarnTruncatedAudio)
		if want := fmt.Sprintf("by %d byte(s), declares more audio than the file holds", len(audio)-c.audio); !ok || !strings.Contains(w.Message, want) {
			t.Errorf("%s: truncated-audio warning %q (present %v), want it to say the header, %s", c.name, w.Message, ok, want)
		}
		junk, found := docWarning(doc, wl.WarnTrailingBytes)
		if size := nativeSize(doc, "MPEG audio"); size != c.audio || found != (c.junk > 0) ||
			found && !strings.HasPrefix(junk.Message, fmt.Sprintf("%d byte(s) after the MPEG stream belong to no tag", c.junk)) {
			t.Errorf("%s: %d bytes of MPEG audio, warnings %v; want %d, the cut frame among them, and %d junk bytes", c.name, size, doc.Warnings(), c.audio, c.junk)
		}
	}
	if hasWarning(mustParseBytes(t, audio), wl.WarnTruncatedAudio) {
		t.Error("the whole stream reads as truncated")
	}
	// A byte count the stream fills says it is whole, whatever its frame count claims.
	whole := mp3VBRStream(2, 10000)
	whole[43] = 3 // frame count and byte count present
	binary.BigEndian.PutUint32(whole[48:52], uint32(len(whole)))
	if doc := mustParseBytes(t, whole); hasWarning(doc, wl.WarnTruncatedAudio) {
		t.Errorf("a stream its byte count covers reads as truncated: %v", doc.Warnings())
	}
	// A byte count shorter than its own frame counts nothing, so the frame count's average bitrate
	// still shows the truncation, as with no byte count at all.
	short := mp3VBRStream(2, 10000)
	short[43] = 3
	binary.BigEndian.PutUint32(short[48:52], 100)
	if doc := mustParseBytes(t, short); !hasWarning(doc, wl.WarnTruncatedAudio) {
		t.Errorf("a byte count shorter than a frame hid the truncation: %v", doc.Warnings())
	}
}

// A stream cut short, by a download that stopped, plays the whole frames it holds less the head's trim,
// the encoder's delay and the decoder's 529 samples, and less what those frames hold of the padding
// a decoder drops past those 529, none where the cut lies before it. The header's byte count runs past
// the file, at a frame or inside one, at one bitrate or several, so it is what reads truncated, once.
// A stream with no header warns of its last frame instead, once the cut leaves that frame's header,
// and of the header the file ends inside where it leaves fewer bytes.
func TestMP3CutStreamReadsItsWholeFrames(t *testing.T) {
	lame, copied := mp3InfoStream(300, 128, 576, 1080), mp3InfoStream(300, 128, 0, 0) // 301 frames of 417 bytes
	// The lame command line pads up to 2802 samples.
	cli := mp3InfoStream(300, 128, 576, 2604)
	xing := slices.Concat(mp3InfoStream(0, 128, 576, 1080), mp3MixedStream(300))
	copy(xing[36:], "Xing")
	mp3Recount(xing, 300, len(xing))
	bare := slices.Clone(xing)
	copy(bare[52:], "Gogo3.13 ") // an encoder whose delays no decoder trims by
	mixedAt := func(frames int) int { return 417 + len(mp3MixedStream(frames)) }
	for _, c := range []struct {
		name     string
		stream   []byte
		keep     int // the bytes left
		frames   int // the whole frames among them, the header's not one of them
		trim     int
		declared int
	}{
		{"LAME, cut at a frame", lame, 201 * 417, 200, 576 + 529, len(lame)},
		{"LAME, cut inside a frame", lame, 201*417 + 100, 200, 576 + 529, len(lame)},
		{"ffmpeg's copy, cut inside a frame", copied, 101*417 + 50, 100, 529, len(copied)},
		{"VBR, cut at a frame", xing, mixedAt(150), 150, 576 + 529, len(xing)},
		{"VBR, cut inside a frame", xing, mixedAt(150) + 300, 150, 576 + 529, len(xing)},
		{"no extension, cut at a frame", bare, mixedAt(150), 150, 0, len(bare)},
		// Padding over the last frame and the decoder's 529 samples: what the frames held of it comes off.
		{"lame CLI, cut at its last frame", cli, 300 * 417, 299, 576 + 529 + 2604 - 529 - 1152, len(cli)},
		{"lame CLI, cut inside its last frame", cli, 300*417 + 100, 299, 576 + 529 + 2604 - 529 - 1152, len(cli)},
		{"lame CLI, cut a frame earlier", cli, 299 * 417, 298, 576 + 529, len(cli)},
	} {
		doc := mustParseBytes(t, c.stream[:c.keep])
		if got, want := doc.Properties().First().TotalSamples, uint64(c.frames*1152-c.trim); got != want {
			t.Errorf("%s: %d samples, want the %d of its whole frames", c.name, got, want)
		}
		w, _ := docWarning(doc, wl.WarnTruncatedAudio)
		if want := fmt.Sprintf("the VBR header, by %d byte(s), declares more audio", c.declared-c.keep); countWarnings(doc, wl.WarnTruncatedAudio) != 1 ||
			!strings.Contains(w.Message, want) {
			t.Errorf("%s: warnings %v, want one truncated-audio warning that %s", c.name, doc.Warnings(), want)
		}
	}
	for _, keep := range []int{1, 3, 4, 100, 416} {
		doc := mustParseBytes(t, slices.Concat(mp3Frames(300), mp3Frames(1)[:keep]))
		if got := doc.Properties().First().TotalSamples; got != 300*1152 {
			t.Errorf("no header, %d bytes of the last frame left: %d samples, want the 300 whole frames' %d", keep, got, 300*1152)
		}
		w, _ := docWarning(doc, wl.WarnTruncatedAudio)
		want := fmt.Sprintf("the last MPEG frame, by %d byte(s), declares more audio", 417-keep)
		if keep < 4 {
			want = fmt.Sprintf("the audio ends %d byte(s) into the header of the last MPEG frame", keep)
		}
		if countWarnings(doc, wl.WarnTruncatedAudio) != 1 || !strings.Contains(w.Message, want) {
			t.Errorf("no header, %d bytes of the last frame left: warnings %v, want one truncated-audio warning that %s", keep, doc.Warnings(), want)
		}
	}
}

// Streams joined end to end each lose what a decoder skips of them alone, the 529 samples of one
// ffmpeg copied among them, and a last stream cut short its head's trim, its padding gone with its
// last frames, its header reading truncated once.
func TestMP3JoinedStreamsTrimEachAsDecoders(t *testing.T) {
	lame, copied := mp3InfoStream(300, 128, 576, 1080), mp3InfoStream(300, 128, 0, 0)
	lameLen, copyLen := 300*1152-576-1080, 300*1152-529
	for _, c := range []struct {
		name    string
		data    []byte
		want    int
		warning string // what the one truncated-audio warning says; none where empty
	}{
		{"three copies", slices.Concat(copied, copied, copied), 3 * copyLen, ""},
		{"a copy behind a LAME stream", slices.Concat(lame, copied), lameLen + copyLen, ""},
		{"a copy cut inside a frame behind a LAME stream", slices.Concat(lame, copied[:201*417+100]), lameLen + 200*1152 - 529,
			fmt.Sprintf("the VBR header, by %d byte(s),", 100*417-100)},
		{"a LAME stream cut at a frame behind another", slices.Concat(lame, lame[:201*417]), lameLen + 200*1152 - 576 - 529,
			fmt.Sprintf("the VBR header, by %d byte(s),", 100*417)},
	} {
		doc := mustParseBytes(t, c.data)
		if got := doc.Properties().First().TotalSamples; got != uint64(c.want) {
			t.Errorf("%s: %d samples, want %d", c.name, got, c.want)
		}
		w, _ := docWarning(doc, wl.WarnTruncatedAudio)
		if n := countWarnings(doc, wl.WarnTruncatedAudio); c.warning == "" && n != 0 || c.warning != "" && (n != 1 || !strings.Contains(w.Message, c.warning)) {
			t.Errorf("%s: warnings %v, want truncated-audio %q alone", c.name, doc.Warnings(), c.warning)
		}
	}
}

// An MP3 truncated on a frame boundary, then an APE tag with less junk around it than the cut: the
// tag is found, read and removed by a legacy strip, which keeps the junk out of the essence and the
// truncation reported as before, by the bytes cut from the frames, and the digest is the frames'
// throughout. As much junk as the cut or more would hold the byte count's end and read as audio.
func TestMP3TagAfterATruncationIsFound(t *testing.T) {
	audio := mp3Audio(t)
	starts := mpegFrameStarts(audio)
	cut := audio[:starts[len(starts)-5]] // five frames cut off, at a frame boundary
	synth := mp3VBRStream(300, 300)
	synth[43] = 3 // frame count and byte count present
	binary.BigEndian.PutUint32(synth[48:52], uint32(len(synth)))
	headed, footed := headedAPETag(t, "Title", "Coda"), apeTag(map[string]string{"Title": "Coda"})
	for _, c := range []struct {
		name          string
		audio         []byte
		declared      int    // the bytes the VBR header counts
		before, after []byte // the junk around the tag
		tag           []byte
		native        []string
	}{
		{"notags.mp3 cut by five frames, a tag, junk", cut, len(audio), nil, trailerJunk(10), headed,
			[]string{"MPEG audio", "APEv2", "trailing bytes"}},
		{"notags.mp3 cut by five frames, junk, a footer-only tag, junk", cut, len(audio), trailerJunk(10), trailerJunk(10), footed,
			[]string{"MPEG audio", "trailing bytes", "APEv2", "trailing bytes"}},
		{"200 frames of 300, a tag, junk", synth[:200*417], len(synth), nil, trailerJunk(10), headed,
			[]string{"MPEG audio", "APEv2", "trailing bytes"}},
		{"200 frames of 300, junk, a footer-only tag, junk", synth[:200*417], len(synth), trailerJunk(300), trailerJunk(10), footed,
			[]string{"MPEG audio", "trailing bytes", "APEv2", "trailing bytes"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			data := slices.Concat(c.audio, c.before, c.tag, c.after)
			doc := mustParseBytes(t, data)
			var native []string
			for _, e := range doc.Native().Describe() {
				if !strings.HasPrefix(e.Kind, " ") {
					native = append(native, e.Kind)
				}
			}
			if !slices.Equal(native, c.native) || nativeSize(doc, "MPEG audio") != len(c.audio) {
				t.Errorf("native view %q with %d bytes of MPEG audio; want %q with %d", native, nativeSize(doc, "MPEG audio"), c.native, len(c.audio))
			}
			if !hasWarning(doc, wl.WarnLegacyAPE) || !hasFamily(doc, wl.FamilyAPEv2, tag.Title) {
				t.Errorf("the APE tag was not read: warnings %v", doc.Warnings())
			}
			truncated, ok := docWarning(doc, wl.WarnTruncatedAudio)
			if want := fmt.Sprintf("by %d byte(s),", c.declared-len(c.audio)); !ok || !strings.Contains(truncated.Message, want) {
				t.Errorf("truncated-audio warning %q (present %v), want it %s", truncated.Message, ok, want)
			}
			essence := essenceOf(t, c.audio)
			if !essenceOf(t, data).Equal(essence) {
				t.Error("the digest is not the frames'")
			}
			plan, err := doc.Edit().Prepare(wl.WithLegacyPolicy(wl.LegacyStrip), wl.WithVerifyEssence())
			if err != nil {
				t.Fatal(err)
			}
			var w writerTo
			if _, _, err := plan.Execute(context.Background(), wl.WriteTo(&w, wl.BytesSource(data))); err != nil {
				t.Fatalf("strip under the essence check: %v", err)
			}
			if !bytes.Equal(w.b, slices.Concat(c.audio, c.before, c.after)) {
				t.Errorf("the strip left %d bytes with %d APETAGEX markers; want the frames and the junk alone", len(w.b), bytes.Count(w.b, []byte("APETAGEX")))
			}
			re := mustParseBytes(t, w.b)
			if got, _ := docWarning(re, wl.WarnTruncatedAudio); got.Message != truncated.Message ||
				!reflect.DeepEqual(re.Properties(), doc.Properties()) || !essenceOf(t, w.b).Equal(essence) {
				t.Errorf("after the strip: %q, %+v; want %q, %+v and the same digest", got.Message, re.Properties(), truncated.Message, doc.Properties())
			}
		})
	}
}

// An APE tag that holds together wins over the audio the frames or the VBR header's byte count claim
// past its start: the audio ends at the tag, which is read and removed by a strip. The claim is
// reported truncated by the bytes it runs past the audio unless the stream goes on after the tag:
// junk after the tag at least as long as a cut frame's rest completes that frame once a strip cuts
// the tag out, so the junk up to its end reads as the stream going on, and a byte count is then
// truncated only by what it claims past that. A byte count ending in that junk, where no frame ends,
// places nothing, so the junk stays junk. A cut frame that keeps its header and nothing that
// completes it leaves the stripped file's end unknown, so the junk after the tag stays in the
// essence, before the strip as after it.
func TestMP3TagTheClaimRunsIntoEndsTheAudio(t *testing.T) {
	audio := mp3Audio(t)
	starts := mpegFrameStarts(audio)
	cut := starts[len(starts)-5] // five frames from the end
	synth := mp3VBRStream(300, 300)
	synth[43] = 3 // frame count and byte count present
	binary.BigEndian.PutUint32(synth[48:52], uint32(len(synth)))
	short := headedAPETag(t, "Title", "Coda")                                      // shorter than the cut frame's rest
	big := headedAPETag(t, "Title", "Coda", "Comment", strings.Repeat("c", 600))   // longer than the cut frame's rest
	huge := headedAPETag(t, "Title", "Coda", "Comment", strings.Repeat("c", 2000)) // longer than the cut
	tagged := []string{"MPEG audio", "APEv2", "trailing bytes"}
	goesOn := []string{"MPEG audio", "APEv2", "MPEG audio"}
	for _, c := range []struct {
		name    string
		audio   []byte // the stream up to the tag
		tag     []byte
		junk    int // after the tag
		native  []string
		kept    bool   // the junk after the tag stays in the essence
		warning string // how the truncated-audio warning begins, empty for none
	}{
		{"a cut keeping the frame's header, then a tag", synth[:200*417+300], big, 10, tagged, true, "the VBR header, by 41400 byte(s),"},
		{"a cut keeping the frame's header, then a tag shorter than its rest", synth[:200*417+300], short, 10, tagged, true, "the VBR header, by 41400 byte(s),"},
		{"a cut keeping the frame's header, then a tag and junk completing the frame", synth[:200*417+300], big, 1000,
			append(goesOn, "trailing bytes"), true, "the VBR header, by 41283 byte(s),"},
		{"notags.mp3 cut inside a frame, then a tag", audio[:cut+100], big, 10, tagged, true, fmt.Sprintf("the VBR header, by %d byte(s),", len(audio)-cut-100)},
		{"a byte count ending inside a longer tag", audio[:cut], huge, 10, tagged, false, fmt.Sprintf("the VBR header, by %d byte(s),", len(audio)-cut)},
		{"a byte count ending in the junk after a longer tag", audio[:cut], huge, 2000, tagged, false, ""},
		{"a stream with no VBR header cut keeping the frame's header, then a tag", mp3Frames(300)[:200*417+300], big, 10, tagged, true,
			"the last MPEG frame, by 117 byte(s),"},
		{"a stream with no VBR header cut keeping the frame's header, then a tag shorter than its rest", mp3Frames(300)[:200*417+300], short, 10,
			tagged, true, "the last MPEG frame, by 117 byte(s),"},
		{"a stream with no VBR header cut keeping the frame's header, then a tag and junk completing the frame", mp3Frames(300)[:200*417+300], big, 117,
			goesOn, true, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			data := slices.Concat(c.audio, c.tag, trailerJunk(c.junk))
			doc := mustParseBytes(t, data)
			var native []string
			for _, e := range doc.Native().Describe() {
				if !strings.HasPrefix(e.Kind, " ") {
					native = append(native, e.Kind)
				}
			}
			if !slices.Equal(native, c.native) || nativeSize(doc, "MPEG audio") != len(c.audio) {
				t.Errorf("native view %q with %d bytes of MPEG audio; want %q with %d", native, nativeSize(doc, "MPEG audio"), c.native, len(c.audio))
			}
			if !hasWarning(doc, wl.WarnLegacyAPE) || !hasFamily(doc, wl.FamilyAPEv2, tag.Title) {
				t.Errorf("the APE tag was not read: warnings %v", doc.Warnings())
			}
			if tw, ok := docWarning(doc, wl.WarnTruncatedAudio); ok != (c.warning != "") || !strings.HasPrefix(tw.Message, c.warning) {
				t.Errorf("truncated-audio warning %q (present %v), want it to begin %q (none when empty)", tw.Message, ok, c.warning)
			}
			stripped := slices.Concat(c.audio, trailerJunk(c.junk))
			essence := essenceOf(t, c.audio)
			if c.kept {
				essence = essenceOf(t, stripped)
			}
			if !essenceOf(t, data).Equal(essence) {
				t.Error("the digest is not the one the audio and the junk it keeps give")
			}
			plan, err := doc.Edit().Prepare(wl.WithLegacyPolicy(wl.LegacyStrip), wl.WithVerifyEssence())
			if err != nil {
				t.Fatal(err)
			}
			var w writerTo
			if _, _, err := plan.Execute(context.Background(), wl.WriteTo(&w, wl.BytesSource(data))); err != nil {
				t.Fatalf("strip under the essence check: %v", err)
			}
			if !bytes.Equal(w.b, stripped) || !essenceOf(t, w.b).Equal(essence) {
				t.Errorf("the strip left %d bytes with %d APETAGEX markers, or another digest; want the stream and the junk alone",
					len(w.b), bytes.Count(w.b, []byte("APETAGEX")))
			}
		})
	}
}

// A VBR byte count that a tag found before the tags at the end interrupts, no frames following the
// tag, stays truncated by what it claims past the audio as a strip leaves the file, whatever the
// junk after the tag adds to the audio: a frame it completes, or fewer bytes than a header, which
// stay with the frame they follow. The amount reads the same before and after the strip.
func TestMP3TruncationWithNoFramesAfterTheTag(t *testing.T) {
	audio := mp3Audio(t)
	starts := mpegFrameStarts(audio)
	five, one := starts[len(starts)-5], starts[len(starts)-1]
	short := headedAPETag(t, "Title", "Coda")
	big := headedAPETag(t, "Title", "Coda", "Comment", strings.Repeat("c", 600))
	huge := headedAPETag(t, "Title", "Coda", "Comment", strings.Repeat("c", 2000))
	footed := apeTag(map[string]string{"Title": "Coda", "Comment": strings.Repeat("c", 2000)})
	v1 := testfile.ID3v1("V1", "", "", "", "", 255)
	synth := mp3VBRStream(300, 300)
	synth[43] = 3                                             // frame count and byte count present
	binary.BigEndian.PutUint32(synth[48:52], uint32(203*417)) // two frames past the one the tag cuts
	whole := mp3VBRStream(300, 300)
	whole[43] = 3
	binary.BigEndian.PutUint32(whole[48:52], uint32(len(whole))) // the whole stream
	type shape struct {
		name   string
		audio  []byte // the stream up to the tag
		tag    []byte
		junk   int
		tail   []byte // tags peeled from the end
		amount int    // the bytes the count claims past the audio
	}
	shapes := []shape{{"one frame cut, then a tag and a junk byte", audio[:one], big, 1, nil, len(audio) - one - 1}}
	for j := 1; j <= 3; j++ {
		for _, tg := range []struct {
			name string
			b    []byte
		}{{"a tag", huge}, {"a footer-only tag", footed}} {
			for _, tl := range []struct {
				name string
				b    []byte
			}{{"", nil}, {", an ID3v1 tag after", v1}} {
				shapes = append(shapes, shape{fmt.Sprintf("five frames cut, then %s and %d junk byte(s)%s", tg.name, j, tl.name),
					audio[:five], tg.b, j, tl.b, len(audio) - five - j})
			}
		}
	}
	for _, j := range []int{109, 500, 944} { // the frame the tag cuts lacks 109 bytes
		shapes = append(shapes, shape{fmt.Sprintf("cut inside a frame, then a tag and %d junk bytes completing it", j),
			audio[:five+100], huge, j, nil, len(audio) - starts[len(starts)-4]})
	}
	for _, j := range []int{117, 500, 835} { // the frame the tag cuts lacks 117 bytes
		shapes = append(shapes, shape{fmt.Sprintf("a count of 203 frames cut inside the 201st, then a tag and %d junk bytes", j),
			synth[:200*417+300], huge, j, nil, 2 * 417})
	}
	// A count that runs past the tags, and one whose junk completes the frame the tag cuts and adds a
	// byte, which stays with that frame.
	shapes = append(shapes, shape{"five frames cut, then a short tag and 2 junk bytes", audio[:five], short, 2, nil, len(audio) - five - 2},
		shape{"a count of the whole stream cut inside the 201st frame, then a tag and 118 junk bytes", whole[:200*417+300], big, 118, nil,
			len(whole) - 201*417 - 1})
	for _, c := range shapes {
		t.Run(c.name, func(t *testing.T) {
			data := slices.Concat(c.audio, c.tag, trailerJunk(c.junk), c.tail)
			doc := mustParseBytes(t, data)
			want := fmt.Sprintf("the VBR header, by %d byte(s),", c.amount)
			if tw, ok := docWarning(doc, wl.WarnTruncatedAudio); !ok || !strings.HasPrefix(tw.Message, want) {
				t.Errorf("truncated-audio warning %q (present %v), want it to begin %q", tw.Message, ok, want)
			}
			plan, err := doc.Edit().Prepare(wl.WithLegacyPolicy(wl.LegacyStrip), wl.WithVerifyEssence())
			if err != nil {
				t.Fatal(err)
			}
			var w writerTo
			if _, _, err := plan.Execute(context.Background(), wl.WriteTo(&w, wl.BytesSource(data))); err != nil {
				t.Fatalf("strip under the essence check: %v", err)
			}
			re := mustParseBytes(t, w.b)
			if tw, ok := docWarning(re, wl.WarnTruncatedAudio); !ok || !strings.HasPrefix(tw.Message, want) || bytes.Contains(w.b, []byte("APETAGEX")) {
				t.Errorf("after the strip: truncated-audio warning %q (present %v), want it to begin %q, the tag gone", tw.Message, ok, want)
			}
			if !essenceOf(t, w.b).Equal(essenceOf(t, data)) {
				t.Error("the strip changed the digest")
			}
		})
	}
}

// A VBR header's byte count that covers an APE tag between two runs of frames counts the tag's bytes
// as stream when the frame chain, the tag cut out, goes on from the first run into the second and to
// the end of the file: the count the tag interrupts is then no truncation, and only a count that runs
// past the file is, by the bytes it runs past it. The tag is read and removed by a strip. A second run
// whose last frame is cut leaves the end unknown without the tag, and the count is then measured to
// the tag.
func TestMP3ByteCountOverATagBetweenRuns(t *testing.T) {
	big := headedAPETag(t, "Title", "Coda", "Comment", strings.Repeat("c", 600))
	runs := mp3VBRStream(80, 80)
	runs[43] = 3 // frame count and byte count present
	for _, c := range []struct {
		name    string
		after   int    // the frames of the second run
		count   int    // the bytes the header counts
		warning string // how the truncated-audio warning begins, empty for none
	}{
		{"a count covering both runs and the tag", 40, 80*417 + len(big), ""},
		{"a count covering both runs alone", 40, 80 * 417, ""},
		{"a count one frame past the file", 40, 81*417 + len(big), "the VBR header, by 417 byte(s),"},
		{"a count covering a run, the tag and the one frame after it", 1, 41*417 + len(big), ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			data := slices.Concat(runs[:40*417], big, runs[40*417:(40+c.after)*417])
			binary.BigEndian.PutUint32(data[48:52], uint32(c.count))
			doc := mustParseBytes(t, data)
			var native []string
			for _, e := range doc.Native().Describe() {
				if !strings.HasPrefix(e.Kind, " ") {
					native = append(native, e.Kind)
				}
			}
			if want := []string{"MPEG audio", "APEv2", "MPEG audio"}; !slices.Equal(native, want) || !hasFamily(doc, wl.FamilyAPEv2, tag.Title) {
				t.Errorf("native view %q, APE title read %v; want %q and the tag read", native, hasFamily(doc, wl.FamilyAPEv2, tag.Title), want)
			}
			if tw, ok := docWarning(doc, wl.WarnTruncatedAudio); ok != (c.warning != "") || !strings.HasPrefix(tw.Message, c.warning) {
				t.Errorf("truncated-audio warning %q (present %v), want it to begin %q (none when empty)", tw.Message, ok, c.warning)
			}
			stripped := slices.Concat(data[:40*417], data[40*417+len(big):])
			plan, err := doc.Edit().Prepare(wl.WithLegacyPolicy(wl.LegacyStrip), wl.WithVerifyEssence())
			if err != nil {
				t.Fatal(err)
			}
			var w writerTo
			if _, _, err := plan.Execute(context.Background(), wl.WriteTo(&w, wl.BytesSource(data))); err != nil {
				t.Fatalf("strip under the essence check: %v", err)
			}
			if !bytes.Equal(w.b, stripped) || !essenceOf(t, data).Equal(essenceOf(t, stripped)) {
				t.Errorf("the strip left %d bytes, or another digest; want the two runs alone", len(w.b))
			}
		})
	}
}

// mpegFrameStarts lists where the frames of an MPEG-1 Layer III stream start, from its first byte to
// the first position that opens no frame.
func mpegFrameStarts(b []byte) []int {
	kbps := [16]int{0, 32, 40, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320}
	rates := [4]int{44100, 48000, 32000}
	var starts []int
	for p := 0; p+4 <= len(b) && b[p] == 0xFF && b[p+1]&0xFE == 0xFA; {
		n := 0
		if rate := rates[b[p+2]>>2&3]; rate > 0 {
			n = 144*kbps[b[p+2]>>4]*1000/rate + int(b[p+2]>>1&1)
		}
		if n == 0 {
			break
		}
		starts = append(starts, p)
		p += n
	}
	return starts
}

// wholeMPEGFrames counts the frames of the stream b opens with that end within its first n bytes.
func wholeMPEGFrames(b []byte, n int) int {
	starts := append(mpegFrameStarts(b), len(b))
	whole := 0
	for _, end := range starts[1:] {
		if end <= n {
			whole++
		}
	}
	return whole
}

// nativeSize is the size of the first native-view entry of the given kind, or -1.
func nativeSize(doc *wl.Document, kind string) int {
	for _, e := range doc.Native().Describe() {
		if e.Kind == kind {
			return e.Size
		}
	}
	return -1
}

// mp3Frames is n MPEG-1 Layer III frames at 128 kbps and 44.1 kHz with no VBR header, their bodies
// zero.
func mp3Frames(n int) []byte {
	return bytes.Repeat(slices.Concat([]byte{0xFF, 0xFB, 0x90, 0x00}, make([]byte, 413)), n)
}

// mp3PaddedFrames is mp3Frames padded as LAME pads them, a frame one byte longer wherever that keeps
// the stream within a byte of 417.96 bytes a frame, the first frame unpadded.
func mp3PaddedFrames(n int) []byte {
	const owed = 144 * 128000 % 44100 // of a byte a frame owes past 417, in 44100ths
	var out []byte
	for i, lag := 0, owed; i < n; i++ {
		if lag -= owed; lag < 0 {
			lag += 44100
			out = append(out, slices.Concat([]byte{0xFF, 0xFB, 0x92, 0x00}, make([]byte, 414))...)
			continue
		}
		out = append(out, mp3Frames(1)...)
	}
	return out
}

// byteCounter counts the bytes a parse reads from its source.
type byteCounter struct {
	wl.ReaderAtSized
	n int64
}

func (c *byteCounter) ReadAt(p []byte, off int64) (int, error) {
	n, err := c.ReaderAtSized.ReadAt(p, off)
	c.n += int64(n)
	return n, err
}

// An MP3 without a VBR header whose last frame the tags cut keeps that frame as audio.
func TestMP3CutLastFrameStaysAudio(t *testing.T) {
	stream := slices.Concat(mp3Frames(10000), mp3Frames(1)[:200])
	src := wl.BytesSource(slices.Concat(stream, testfile.ID3v1("V1", "", "", "", "", 255)))
	doc, err := wl.Parse(context.Background(), src)
	if err != nil {
		t.Fatal(err)
	}
	if hasWarning(doc, wl.WarnTrailingBytes) || !hasWarning(doc, wl.WarnTrailingID3v1) {
		t.Errorf("warnings %v; want the ID3v1 tag and no trailing bytes", doc.Warnings())
	}
	got, err := doc.HashAudioEssence(context.Background(), wl.WithHashSource(src))
	if err != nil {
		t.Fatal(err)
	}
	if !got.Equal(essenceOf(t, stream)) {
		t.Error("the digest is not the stream's, cut frame included")
	}
}

// A headerless stream whose last frame is cut plays the whole frames before it, however much of the
// cut one is left and whether or not a tag follows: its bytes from its first frame at the stream's
// bitrate, counted in frames of the nominal length when a frame at its head or end is padded, and of
// their unpadded length when none is.
func TestMP3HeaderlessCutStreamPlaysItsWholeFrames(t *testing.T) {
	const n = 1000
	padded := mp3PaddedFrames(n)
	last := mpegFrameStarts(padded)[n-1]
	// Two frames run into junk, so the head of the stream shows no padding; its end does.
	lead := slices.Concat(mp3Frames(2), trailerJunk(50))
	// The stream opens with a header no frame follows, then junk: no frame until the first one another
	// confirms.
	unfollowed := slices.Concat(mp3Frames(1)[:4], trailerJunk(400))
	for _, c := range []struct {
		name   string
		stream []byte
		last   int // where the last frame starts
		frames int // the whole frames ahead of it
	}{
		{"never padded", mp3Frames(n), (n - 1) * 417, n - 1},
		{"padded", padded, last, n - 1},
		{"padded where only its end shows it", slices.Concat(lead, padded), len(lead) + last, n + 1},
		// Its last 160 frames are unpadded: they fill the window before the tags, so only its head
		// shows padding, and are too few for the nominal length to miscount them.
		{"padded where only its head shows it", slices.Concat(padded, mp3Frames(160)), len(padded) + 159*417, n + 159},
		{"behind a header no frame follows", slices.Concat(unfollowed, mp3Frames(n)), len(unfollowed) + (n-1)*417, n - 1},
	} {
		for _, keep := range []int{1, 3, 4, 200, len(c.stream) - c.last - 1} {
			for _, tag := range [][]byte{nil, testfile.ID3v1("V1", "", "", "", "", 255)} {
				tr := mustParseBytes(t, slices.Concat(c.stream[:c.last+keep], tag)).Properties().First()
				want := uint64(c.frames * 1152)
				if tr.TotalSamples != want || tr.Duration != time.Duration(float64(want)/44100*float64(time.Second)) {
					t.Errorf("%s, %d bytes of the last frame left, tagged %v: %d samples, %v; want %d", c.name, keep, tag != nil,
						tr.TotalSamples, tr.Duration, want)
				}
			}
		}
	}
}

// Junk after an APE tag behind a stream whose end is unknown stays in the essence, so stripping the
// tags, which leaves the junk right after the frames, keeps the digest. It holds no frame, so it adds
// nothing to the length: with no frame before the tags to end the audio, the frames are counted.
func TestMP3JunkAfterATagWithAnUnknownEnd(t *testing.T) {
	stream := slices.Concat(mp3Frames(40), trailerJunk(70000)) // no frame chain before the tags
	src := slices.Concat(stream, apeTag(map[string]string{"Title": "APE Title"}), trailerJunk(300),
		testfile.ID3v1("V1", "", "", "", "", 255))
	doc := mustParseBytes(t, src)
	if tr := doc.Properties().First(); tr.TotalSamples != 40*1152 {
		t.Errorf("TotalSamples %d, want the 40 frames' %d", tr.TotalSamples, 40*1152)
	}
	w, ok := docWarning(doc, wl.WarnTrailingBytes)
	if !ok || !strings.Contains(w.Message, "stay in the audio essence") || !hasWarning(doc, wl.WarnLegacyAPE) {
		t.Errorf("warnings %v; want the APE tag and the junk after it, kept in the essence", doc.Warnings())
	}
	essence := essenceOf(t, slices.Concat(stream, trailerJunk(300)))
	if !essenceOf(t, src).Equal(essence) {
		t.Error("the digest is not the frames' and the junk's")
	}
	plan, err := doc.Edit().Prepare(wl.WithLegacyPolicy(wl.LegacyStrip))
	if err != nil {
		t.Fatal(err)
	}
	stripped := applyToBytes(t, src, plan)
	if !bytes.Equal(stripped, slices.Concat(stream, trailerJunk(300))) || !essenceOf(t, stripped).Equal(essence) {
		t.Error("the strip did not leave the frames and the junk, or changed the digest")
	}
}

// An MP3 selected by a leading ID3v2 tag but carrying non-MPEG bytes after it reports
// WarnNoAudioFrames once: the non-empty essence range triggers the MP3 warning path, and the
// root zero-essence path does not fire.
func TestMP3NonAudioWarnsNoAudio(t *testing.T) {
	t.Parallel()
	data := append(testfile.ID3v2(4, testfile.TextFrame(4, "TIT2", "x")), []byte("this is text, not audio\n")...)
	path := writeTempFile(t, "fake.mp3", data)
	doc := mustParseFile(t, path)
	if doc.Format() != wl.FormatMP3 {
		t.Fatalf("format = %v, want MP3 (the leading ID3 tag must route it to the MP3 codec)", doc.Format())
	}
	if !hasWarning(doc, wl.WarnNoAudioFrames) {
		t.Errorf("a non-MPEG .mp3 should warn no-audio; got %v", doc.Warnings())
	}
	n := 0
	for _, w := range doc.Warnings() {
		if w.Code == wl.WarnNoAudioFrames {
			n++
		}
	}
	if n != 1 {
		t.Errorf("no-audio warnings = %d, want exactly 1 (the mp3 and root paths must not both fire); got %v", n, doc.Warnings())
	}
}

// An MP3 whose ID3v2 tag holds a frame with a lowercase ID reads the frames after it and reports the
// frame; an edit keeps it byte for byte, and ffmpeg still reads all four frames after the edit.
func TestMP3NonStandardFrameIDKeepsLaterFrames(t *testing.T) {
	low := testfile.ID3Frame(3, "Tlow", []byte("\x00odd"))
	src := slices.Concat(testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "Title"), low,
		testfile.TextFrame(3, "TPE1", "Artist"), testfile.TextFrame(3, "TALB", "Album")), mp3Audio(t))
	doc := mustParseBytes(t, src)
	if f := doc.Fields(); f.Title != "Title" || !slices.Equal(f.Artists, []string{"Artist"}) || f.Album != "Album" {
		t.Errorf("fields %+v, want the three standard frames", f)
	}
	if !slices.ContainsFunc(doc.Warnings(), func(w wl.Warning) bool {
		return w.Code == wl.WarnMalformedTagEntry && strings.Contains(w.Message, "Tlow")
	}) {
		t.Errorf("warnings %v, want malformed-tag-entry naming Tlow", doc.Warnings())
	}
	plan, err := doc.Edit().Set(tag.Comment, "Note").Prepare()
	if err != nil {
		t.Fatal(err)
	}
	out := applyToBytes(t, src, plan)
	if !bytes.Contains(out, low) {
		t.Error("the edit did not keep the Tlow frame byte for byte")
	}
	if f := mustParseBytes(t, out).Fields(); !slices.Equal(f.Artists, []string{"Artist"}) || f.Album != "Album" {
		t.Errorf("after the edit fields %+v, want ARTIST and ALBUM kept", f)
	}
	requireTool(t, "ffprobe")
	got := ffprobeFormatTags(t, writeTempFile(t, "edited.mp3", out))
	for k, want := range map[string]string{"title": "Title", "artist": "Artist", "album": "Album", "Tlow": "odd"} {
		if got[k] != want {
			t.Errorf("ffprobe %s = %q, want %q (tags %v)", k, got[k], want, got)
		}
	}
}

// A frame ID with a control byte ends the frame walk: the frames after it are reported unreadable,
// not taken for padding, and an edit says it does not carry them.
func TestMP3ControlByteFrameIDIsAnUnreadableTail(t *testing.T) {
	src := slices.Concat(testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "Title"),
		testfile.TextFrame(3, "T\x01LW", "junk"), testfile.TextFrame(3, "TPE1", "Artist")), mp3Audio(t))
	doc := mustParseBytes(t, src)
	if !hasWarning(doc, wl.WarnMalformedTagEntry) || doc.Padding() != 0 {
		t.Errorf("warnings %v, padding %d; want malformed-tag-entry and no padding", doc.Warnings(), doc.Padding())
	}
	plan, err := doc.Edit().Set(tag.Album, "X").Prepare()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(plan.Report().Warnings, func(w wl.Warning) bool { return w.Code == wl.WarnMalformedTagEntryDropped }) {
		t.Errorf("plan warnings %v, want malformed-tag-entry-dropped", plan.Report().Warnings)
	}
}

// png16 is a real 16x16 PNG that ffmpeg can decode.
func png16(t *testing.T) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := png.Encode(&b, image.NewRGBA(image.Rect(0, 0, 16, 16))); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// A chapter's sub-frames are sized as the writer sized the rest: plain in a tag whose frame sizes are
// plain, so a long chapter title reads whole, and they are sized the same way in a tag otherwise
// sync-safe. A rewrite writes them sync-safe, as it writes the frames around them.
func TestMP3PlainSizeChapterTitleReadsWhole(t *testing.T) {
	title := strings.Repeat("T", 200)
	plain := func(id string, body []byte) []byte {
		return slices.Concat([]byte(id), testfile.BE32(len(body)), []byte{0, 0}, body)
	}
	unused := []byte{0xFF, 0xFF, 0xFF, 0xFF}
	syncSafe := func(id string, body []byte) []byte { return testfile.ID3Frame(4, id, body) }
	chap := func(frame, sub func(string, []byte) []byte) []byte {
		return frame("CHAP", slices.Concat([]byte("ch0\x00"), testfile.BE32(0), testfile.BE32(1000), unused, unused,
			sub("TIT2", slices.Concat([]byte{3}, []byte(title)))))
	}
	for name, frames := range map[string][][]byte{
		"a plain-size tag": {plain("TIT2", []byte("\x03Plain")), chap(plain, plain), plain("CTOC", []byte("toc\x00\x03\x01ch0\x00"))},
		"a sync-safe tag":  {syncSafe("TIT2", []byte("\x03Safe")), chap(syncSafe, plain), syncSafe("CTOC", []byte("toc\x00\x03\x01ch0\x00"))},
		"a conformant tag": {syncSafe("TIT2", []byte("\x03Safe")), chap(syncSafe, syncSafe), syncSafe("CTOC", []byte("toc\x00\x03\x01ch0\x00"))},
		// The title's sync-safe size read plain (329) lands on a frame ID inside the TXXX behind it.
		"a conformant tag with a decoy": {syncSafe("TIT2", []byte("\x03Safe")), syncSafe("CHAP", slices.Concat([]byte("ch0\x00"),
			testfile.BE32(0), testfile.BE32(1000), unused, unused, syncSafe("TIT2", slices.Concat([]byte{3}, []byte(title))),
			syncSafe("TXXX", slices.Concat([]byte("\x03x\x00"), bytes.Repeat([]byte("v"), 115), []byte("TIT3\x00\x00\x00\x05\x00\x00"),
				bytes.Repeat([]byte("w"), 40))))), syncSafe("CTOC", []byte("toc\x00\x03\x01ch0\x00"))},
	} {
		t.Run(name, func(t *testing.T) {
			src := slices.Concat(testfile.ID3v2(4, append(frames, make([]byte, 64))...), mp3Audio(t))
			doc := mustParseBytes(t, src)
			if chs := doc.Chapters(); len(chs) != 1 || chs[0].Title != title {
				t.Fatalf("chapters %+v, want one titled with all 200 characters", chs)
			}
			plan, err := doc.Edit().Set(tag.Album, "Album").Prepare()
			if err != nil {
				t.Fatal(err)
			}
			out := applyToBytes(t, src, plan)
			if chs := mustParseBytes(t, out).Chapters(); len(chs) != 1 || chs[0].Title != title {
				t.Errorf("after the edit chapters %+v, want the title kept whole", chs)
			}
			if !bytes.Contains(out, []byte("TIT2\x00\x00\x01\x49")) || bytes.Contains(out, []byte("TIT2\x00\x00\x00\xC9")) {
				t.Errorf("the rewritten chapter's title sub-frame is not sized sync-safe")
			}
		})
	}
}

// An MP3 whose ID3v2.4 frame sizes are plain integers, as iTunes writes them, reads every frame and
// its cover with only a native-view note, and an unrelated edit keeps the cover, which ffmpeg then
// decodes.
func TestMP3PlainSizeV24TagKeepsTheCover(t *testing.T) {
	img := png16(t)
	head := slices.Concat([]byte{0}, []byte("image/png\x00"), []byte{3})
	apic := slices.Concat(head, bytes.Repeat([]byte("d"), 201-len(head)-1-len(img)), []byte{0}, img)
	plainAPIC := slices.Concat([]byte("APIC"), testfile.BE32(len(apic)), []byte{0, 0}, apic)
	src := slices.Concat(testfile.ID3v2(4, testfile.TextFrame(4, "TIT2", "Title"), plainAPIC,
		testfile.TextFrame(4, "TPE1", "Artist"), make([]byte, 64)), mp3Audio(t))
	doc := mustParseBytes(t, src)
	if pics := doc.Pictures(); len(pics) != 1 || !bytes.Equal(pics[0].Data, img) || doc.Fields().Title != "Title" ||
		!slices.Equal(doc.Fields().Artists, []string{"Artist"}) || doc.Padding() != 64 {
		t.Errorf("pictures %d, fields %+v, padding %d; want the cover, both frames and 64 bytes of padding",
			len(doc.Pictures()), doc.Fields(), doc.Padding())
	}
	if hasWarning(doc, wl.WarnMalformedTagEntry) {
		t.Errorf("warnings %v; plain sizes are a native note, not a read warning", doc.Warnings())
	}
	if note := nativeNote(doc, "ID3v2.4"); !strings.Contains(note, "non-sync-safe frame sizes") {
		t.Errorf("native note %q, want it to name the plain frame sizes", note)
	}
	plan, err := doc.Edit().Set(tag.Album, "Album").Prepare()
	if err != nil {
		t.Fatal(err)
	}
	out := applyToBytes(t, src, plan)
	re := mustParseBytes(t, out)
	if pics := re.Pictures(); len(pics) != 1 || !bytes.Equal(pics[0].Data, img) {
		t.Fatalf("after the edit pictures %d, want the cover kept", len(pics))
	}
	if note := nativeNote(re, "ID3v2.4"); strings.Contains(note, "non-sync-safe") {
		t.Errorf("the rewritten tag still notes plain sizes: %q", note)
	}
	requireTool(t, "ffprobe")
	width, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "v:0", "-show_entries", "stream=width",
		"-of", "csv=p=0", writeTempFile(t, "edited.mp3", out)).Output()
	if err != nil || strings.TrimSpace(string(width)) != "16" {
		t.Errorf("ffprobe cover width %q (%v), want 16", width, err)
	}
}

// nativeNote is the note of the first native-view entry of the given kind.
func nativeNote(doc *wl.Document, kind string) string {
	for _, e := range doc.Native().Describe() {
		if e.Kind == kind {
			return e.Note
		}
	}
	return ""
}

// Custom keys spelled like ID3 frame IDs are stored as TXXX frames and read back as themselves; the
// edit leaves the file's own frames alone. ffmpeg reads the TXXX descriptions through its ID3 name
// table, so TCON reaches it as the genre and TBPM under its own name.
func TestMP3FrameIDSpelledCustomKeysRoundTrip(t *testing.T) {
	src := slices.Concat(testfile.ID3v2(4, testfile.TextFrame(4, "TIT2", "Title")), mp3Audio(t))
	doc := mustParseBytes(t, src)
	plan, err := doc.Edit().Set("TCON", "Rock").Set("TBPM", "128").Set("TIT2", "Custom").Prepare()
	if err != nil {
		t.Fatal(err)
	}
	out := applyToBytes(t, src, plan)
	re := mustParseBytes(t, out)
	for key, want := range map[tag.Key]string{"TCON": "Rock", "TBPM": "128", "TIT2": "Custom", tag.Title: "Title"} {
		if v, _ := re.Get(key); !slices.Equal(v, []string{want}) {
			t.Errorf("%s = %v, want [%s]", key, v, want)
		}
	}
	if re.Fields().BPM != "" || len(re.Fields().Genres) != 0 {
		t.Errorf("BPM %q, genres %v; the custom keys must not read back as the canonical ones", re.Fields().BPM, re.Fields().Genres)
	}
	requireTool(t, "ffprobe")
	got := ffprobeFormatTags(t, writeTempFile(t, "custom.mp3", out))
	if got["genre"] != "Rock" || got["TBPM"] != "128" {
		t.Errorf("ffprobe tags %v, want genre=Rock and TBPM=128", got)
	}
}

// A second ID3v2 tag chained behind an MP3's front tag is a duplicate: the first wins and the second
// is reported, kept out of the essence and not counted as leading bytes. An edit drops it, warning
// that it held a value no other tag does; the output reads as the edit says, with the clean digest.
func TestMP3DuplicateLeadingTag(t *testing.T) {
	audio := mp3Audio(t)
	first := testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "First"))
	second := testfile.ID3v2(4, testfile.TextFrame(4, "TALB", "Second Album"))
	src := slices.Concat(first, second, audio)
	doc := mustParseBytes(t, src)
	if !hasWarning(doc, wl.WarnDuplicateTagBlock) || hasWarning(doc, wl.WarnLeadingBytes) {
		t.Errorf("warnings %v, want duplicate-tag-block and no leading-bytes", doc.Warnings())
	}
	if f := doc.Fields(); f.Title != "First" || f.Album != "" {
		t.Errorf("title %q, album %q; want the first tag's alone", f.Title, f.Album)
	}
	if got := nativeSize(doc, "MPEG audio"); got != len(audio) || nativeNote(doc, "ID3v2.4") != "duplicate, dropped on rewrite" {
		t.Errorf("MPEG audio %d bytes, duplicate note %q; want %d and the duplicate marked", got, nativeNote(doc, "ID3v2.4"), len(audio))
	}
	clean := essenceOf(t, audio)
	if !essenceOf(t, src).Equal(clean) {
		t.Error("the digest is not the clean file's")
	}
	plan, err := doc.Edit().Clear(tag.Title).Prepare()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(plan.Report().Warnings, func(w wl.Warning) bool {
		return w.Code == wl.WarnDuplicateTagBlockDropped && slices.Equal(w.Keys, []tag.Key{tag.Album})
	}) {
		t.Errorf("plan warnings %v, want duplicate-tag-block-dropped naming ALBUM", plan.Report().Warnings)
	}
	if !slices.Contains(plan.Report().Operations, "duplicate ID3v2 drop") {
		t.Errorf("operations %v, want the duplicate drop", plan.Report().Operations)
	}
	out := applyToBytes(t, src, plan)
	if !bytes.Equal(out, audio) {
		t.Errorf("output is %d bytes, want the %d bytes of the bare stream", len(out), len(audio))
	}
	re := mustParseBytes(t, out)
	if hasWarning(re, wl.WarnDuplicateTagBlock) || !essenceOf(t, out).Equal(clean) {
		t.Errorf("after the edit warnings %v; want no duplicate and the clean digest", re.Warnings())
	}
}

// Editing one half of a number pair re-renders the frame that holds both halves, so a total kept
// in a TXXX frame (ffmpeg passes a FLAC's TOTALTRACKS through as one) is not left beside it as a
// second copy, and neither is a credit an involved-people edit re-renders; a total the re-rendered
// frame cannot hold, a second and different one, stays where it is.
func TestMP3NumberEditKeepsOneTotal(t *testing.T) {
	trck := func(v string) []byte { return testfile.TextFrame(3, "TRCK", v) }
	for _, c := range []struct {
		name   string
		frames [][]byte
		key    tag.Key
		value  string
		check  tag.Key
		want   []string
	}{
		{"TOTALTRACKS", [][]byte{trck("3"), txxxFrame(3, "TOTALTRACKS", "12")}, tag.TrackNumber, "4", tag.TrackTotal, []string{"12"}},
		{"TRACKTOTAL", [][]byte{trck("3"), txxxFrame(3, "TRACKTOTAL", "12")}, tag.TrackNumber, "4", tag.TrackTotal, []string{"12"}},
		{"TOTALDISCS", [][]byte{testfile.TextFrame(3, "TPOS", "1"), txxxFrame(3, "TOTALDISCS", "2")}, tag.DiscNumber, "2", tag.DiscTotal, []string{"2"}},
		{"a total ahead of the number", [][]byte{txxxFrame(3, "TOTALTRACKS", "12"), trck("3")}, tag.TrackNumber, "4", tag.TrackTotal, []string{"12"}},
		{"a credit", [][]byte{testfile.ID3Frame(3, "IPLS", []byte("\x00producer\x00Pro")), txxxFrame(3, "ENGINEER", "Eng")}, tag.Producer, "Other", tag.Engineer, []string{"Eng"}},
		{"a conflicting total", [][]byte{trck("3/10"), txxxFrame(3, "TOTALTRACKS", "12")}, tag.TrackNumber, "4", tag.TrackTotal, []string{"10", "12"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			src := slices.Concat(testfile.ID3v2(3, c.frames...), mp3Audio(t))
			plan, err := mustParseBytes(t, src).Edit().Set(c.key, c.value).Prepare()
			if err != nil {
				t.Fatal(err)
			}
			after := mustParseBytes(t, applyPlan(t, plan, src))
			if got, _ := after.Tags().Get(c.check); !slices.Equal(got, c.want) {
				t.Errorf("%s after the edit = %q, want %q", c.check, got, c.want)
			}
			if got, _ := after.Tags().Get(c.key); !slices.Equal(got, []string{c.value}) {
				t.Errorf("%s after the edit = %q, want [%q]", c.key, got, c.value)
			}
		})
	}
}

// TXXX descriptions spelled as aliases read as their canonical keys, as ffmpeg leaves a FLAC's own
// field names: TOTALTRACKS is the track total, which a clear removes and a set keeps in one home,
// TXXX:USLT is the lyrics, and ALBUM ARTIST the album artist, whose edits reach every home it has.
func TestMP3TXXXAliasSpellingsFold(t *testing.T) {
	audio := mp3Audio(t)
	src := slices.Concat(testfile.ID3v2(4, testfile.TextFrame(4, "TRCK", "3"), txxxFrame(4, "TOTALTRACKS", "12"),
		txxxFrame(4, "USLT", "la la"), testfile.TextFrame(4, "TPE2", "Real AA"), txxxFrame(4, "ALBUM ARTIST", "Alias AA")), audio)
	doc := mustParseBytes(t, src)
	if f := doc.Fields(); f.TrackNumber != 3 || f.TrackTotal != 12 || f.Lyrics != "la la" {
		t.Errorf("track %d/%d, lyrics %q; want 3/12 and the TXXX:USLT lyrics", f.TrackNumber, f.TrackTotal, f.Lyrics)
	}
	if v, _ := doc.Get(tag.AlbumArtist); !slices.Equal(v, []string{"Real AA", "Alias AA"}) {
		t.Errorf("ALBUMARTIST = %v, want both spellings' values", v)
	}
	for _, c := range []struct {
		name  string
		edit  func(*wl.Editor) *wl.Editor
		check func(t *testing.T, out []byte, re *wl.Document)
	}{
		{"clear the total", func(e *wl.Editor) *wl.Editor { return e.Clear(tag.TrackTotal) }, func(t *testing.T, out []byte, re *wl.Document) {
			if bytes.Contains(out, []byte("TOTALTRACKS")) || re.Fields().TrackTotal != 0 || re.Fields().TrackNumber != 3 {
				t.Errorf("total %d, track %d, TOTALTRACKS kept %v; want the total gone and the track kept",
					re.Fields().TrackTotal, re.Fields().TrackNumber, bytes.Contains(out, []byte("TOTALTRACKS")))
			}
		}},
		{"set the total", func(e *wl.Editor) *wl.Editor { return e.Set(tag.TrackTotal, "20") }, func(t *testing.T, out []byte, re *wl.Document) {
			if v, _ := re.Get(tag.TrackTotal); !slices.Equal(v, []string{"20"}) || bytes.Contains(out, []byte("TOTALTRACKS")) {
				t.Errorf("TRACKTOTAL = %v, want [20] in one home", v)
			}
		}},
		{"clear the album artist", func(e *wl.Editor) *wl.Editor { return e.Clear("ALBUM ARTIST") }, func(t *testing.T, out []byte, re *wl.Document) {
			if _, has := re.Get(tag.AlbumArtist); has || bytes.Contains(out, []byte("ALBUM ARTIST")) || bytes.Contains(out, []byte("TPE2")) {
				t.Errorf("ALBUMARTIST still has a home after the clear")
			}
		}},
		{"set the album artist", func(e *wl.Editor) *wl.Editor { return e.Set("ALBUM ARTIST", "New AA") }, func(t *testing.T, out []byte, re *wl.Document) {
			if v, _ := re.Get(tag.AlbumArtist); !slices.Equal(v, []string{"New AA"}) || bytes.Contains(out, []byte("ALBUM ARTIST")) {
				t.Errorf("ALBUMARTIST = %v, want [New AA] in TPE2 alone", v)
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			plan, err := c.edit(doc.Edit()).Prepare()
			if err != nil {
				t.Fatal(err)
			}
			out := applyToBytes(t, src, plan)
			c.check(t, out, mustParseBytes(t, out))
		})
	}
}

// What ffmpeg makes of a FLAC reads back: field names it passes through as TXXX descriptions read as
// the canonical keys they spell, and its TXXX:USLT for the lyrics as LYRICS.
func TestMP3FFmpegTXXXSpellingsRead(t *testing.T) {
	requireTool(t, "ffmpeg")
	dir := t.TempDir()
	for _, c := range []struct {
		name string
		meta []string
		want map[tag.Key]string
	}{
		{"aliases", []string{"TOTALTRACKS=12", "ALBUM ARTIST=Alias AA", "UNSYNCEDLYRICS=un sync"},
			map[tag.Key]string{tag.TrackTotal: "12", tag.AlbumArtist: "Alias AA", tag.Lyrics: "un sync"}},
		{"lyrics", []string{"LYRICS=la la"}, map[tag.Key]string{tag.Lyrics: "la la"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			args := []string{"-i", "../testdata/notags.flac"}
			for _, m := range c.meta {
				args = append(args, "-metadata", m)
			}
			flac := ffmpegEncode(t, dir+"/"+c.name+".flac", args...)
			mp3 := ffmpegEncode(t, dir+"/"+c.name+".mp3", "-i", flac, "-c:a", "libmp3lame", "-b:a", "64k")
			doc := mustParseFile(t, mp3)
			for k, want := range c.want {
				if v, _ := doc.Get(k); !slices.Equal(v, []string{want}) {
					t.Errorf("%s = %v, want [%s] (tags %v)", k, v, want, doc.Tags().Keys())
				}
			}
		})
	}
}

// An ID3v2.2 PIC link (format "-->") reads as a URL link, not a broken JPEG, and the v2.3 tag an
// unrelated edit writes keeps it a link.
func TestMP3V22PICLink(t *testing.T) {
	pic := frame22("PIC", slices.Concat([]byte{0}, []byte("-->"), []byte{3}, []byte("\x00"), []byte("http://example.com/c.jpg")))
	src := slices.Concat(testfile.ID3v2(2, textFrame22("TT2", "Linked"), pic), mp3Audio(t))
	doc := mustParseBytes(t, src)
	if pics := doc.Pictures(); len(pics) != 1 || pics[0].MIME != wl.LinkMIME || string(pics[0].Data) != "http://example.com/c.jpg" {
		t.Fatalf("pictures %+v, want the link", pics)
	}
	if hasWarning(doc, wl.WarnInvalidPicture) || slices.ContainsFunc(doc.Lint(), func(f wl.Finding) bool { return f.Code == "invalid-picture" }) {
		t.Errorf("warnings %v, lint %v; want no invalid-picture", doc.Warnings(), doc.Lint())
	}
	plan, err := doc.Edit().Set(tag.Album, "X").Prepare()
	if err != nil {
		t.Fatal(err)
	}
	out := applyToBytes(t, src, plan)
	if !bytes.Contains(out, []byte("\x00-->\x00\x03")) {
		t.Error("the rewritten APIC does not declare the --> link MIME")
	}
	if pics := mustParseBytes(t, out).Pictures(); len(pics) != 1 || pics[0].MIME != wl.LinkMIME {
		t.Errorf("after the edit pictures %+v, want the link", pics)
	}
}

// An ID3v1 tag holding what it can of the ID3v2 values, a title cut at 30 bytes and the year of a
// full date, agrees with them: no conflicting-families, and lint --fix may strip it. A different
// value still conflicts. ffmpeg's own ID3v1 writes the same cut.
func TestMP3ID3v1TruncationIsNotAConflict(t *testing.T) {
	long := "A Title Far Longer Than Thirty Characters"
	v2 := testfile.ID3v2(4, testfile.TextFrame(4, "TIT2", long), testfile.TextFrame(4, "TDRC", "2001-05-06"))
	lintOf := func(src []byte) []wl.Finding { return mustParseBytes(t, src).Lint() }
	findings := lintOf(slices.Concat(v2, mp3Audio(t), testfile.ID3v1(long[:30], "", "", "2001", "", 255)))
	if slices.ContainsFunc(findings, func(f wl.Finding) bool { return f.Code == "conflicting-families" }) ||
		!slices.ContainsFunc(findings, func(f wl.Finding) bool { return f.Code == "trailing-id3v1" && f.Fixable }) {
		t.Errorf("findings %+v, want no conflict and a fixable trailing-id3v1", findings)
	}
	live := testfile.ID3v2(4, testfile.TextFrame(4, "TIT2", "Song (Live)"))
	if !slices.ContainsFunc(lintOf(slices.Concat(live, mp3Audio(t), testfile.ID3v1("Song", "", "", "", "", 255))),
		func(f wl.Finding) bool { return f.Code == "conflicting-families" && f.Key == tag.Title }) {
		t.Error("Song against Song (Live) no longer conflicts")
	}
	requireTool(t, "ffmpeg")
	out := ffmpegEncode(t, t.TempDir()+"/v1.mp3", "-i", "../testdata/notags.flac", "-metadata", "title="+long,
		"-metadata", "date=2001-05-06", "-write_id3v1", "1", "-c:a", "libmp3lame", "-b:a", "64k")
	doc := mustParseFile(t, out)
	if !hasWarning(doc, wl.WarnTrailingID3v1) || slices.ContainsFunc(doc.Lint(), func(f wl.Finding) bool { return f.Code == "conflicting-families" }) {
		t.Errorf("ffmpeg's ID3v1: warnings %v, lint %+v; want the tag found and no conflict", doc.Warnings(), doc.Lint())
	}
}

// An MP3 whose front tag is ID3v2.5, a version no specification defines, reads: the tag is ignored
// and reported, the audio starts behind it with the clean file's digest, and an edit replaces it
// with a tag at the format's default version, saying the old one is not carried.
func TestMP3UnknownID3Version(t *testing.T) {
	audio := mp3Audio(t)
	tagBytes := testfile.ID3v2(5, testfile.TextFrame(4, "TIT2", "Future"))
	src := slices.Concat(tagBytes, audio)
	doc := mustParseBytes(t, src)
	if !hasWarning(doc, wl.WarnMalformedTagEntry) || doc.Fields().Title != "" {
		t.Errorf("warnings %v, title %q; want the tag ignored and reported", doc.Warnings(), doc.Fields().Title)
	}
	if nativeSize(doc, "ID3v2.5") != len(tagBytes) || nativeSize(doc, "MPEG audio") != len(audio) || !essenceOf(t, src).Equal(essenceOf(t, audio)) {
		t.Errorf("native %+v; want the tag's %d bytes, then the audio with the clean digest", doc.Native().Describe(), len(tagBytes))
	}
	plan, err := doc.Edit().Set(tag.Album, "X").Prepare()
	if err != nil {
		t.Fatal(err)
	}
	if !planWarns(t, plan, wl.WarnMalformedTagEntryDropped) {
		t.Errorf("plan warnings %v, want malformed-tag-entry-dropped", plan.Report().Warnings)
	}
	out := applyToBytes(t, src, plan)
	if out[3] != 3 || mustParseBytes(t, out).Fields().Album != "X" || !bytes.HasSuffix(out, audio) {
		t.Errorf("output tag version %d; want an ID3v2.3 tag holding the album ahead of the audio", out[3])
	}
}

// An ignored front tag is no tag a rewrite updates: when it writes a tag the operations say one is
// created and the warning says the ignored tag is replaced, and when it writes none (all that held
// values was an ID3v1 tag a strip removes) the operations say the ID3v2 tag is removed and so does
// the warning.
func TestMP3IgnoredFrontTagReplacedOrRemoved(t *testing.T) {
	audio := mp3Audio(t)
	front := testfile.ID3v2(5, testfile.TextFrame(4, "TIT2", "Future")) // a version no specification defines
	plan, err := mustParseBytes(t, slices.Concat(front, audio)).Edit().Set(tag.Album, "X").Prepare()
	if err != nil {
		t.Fatal(err)
	}
	ops, msg := plan.Report().Operations, malformedDroppedMessage(plan)
	if !slices.Contains(ops, "ID3v2.3 tag creation") || !strings.Contains(msg, "is replaced by") {
		t.Errorf("writing a tag: operations %v, warning %q; want a tag creation and the ignored tag replaced", ops, msg)
	}
	stripped := slices.Concat(front, audio, testfile.ID3v1("V1 Title", "", "", "2001", "", 255))
	plan, err = mustParseBytes(t, stripped).Edit().Prepare(wl.WithLegacyPolicy(wl.LegacyStrip))
	if err != nil {
		t.Fatal(err)
	}
	ops, msg = plan.Report().Operations, malformedDroppedMessage(plan)
	if !slices.Contains(ops, "ID3v2 removal") || slices.ContainsFunc(ops, func(op string) bool { return strings.Contains(op, "creation") }) ||
		!strings.Contains(msg, "is removed") {
		t.Errorf("writing no tag: operations %v, warning %q; want the ID3v2 tag's removal and the ignored tag removed", ops, msg)
	}
	// A tag that reads no frame, only bytes it cannot read, goes whole with them when a strip leaves
	// it nothing to write.
	junk := testfile.ID3v2(3, []byte("\x01\x02\x03\x04junk"))
	plan, err = mustParseBytes(t, slices.Concat(junk, audio, testfile.ID3v1("V1 Title", "", "", "", "", 255))).Edit().
		Prepare(wl.WithLegacyPolicy(wl.LegacyStrip))
	if err != nil {
		t.Fatal(err)
	}
	if msg := malformedDroppedMessage(plan); !strings.Contains(msg, "are removed with the tag") {
		t.Errorf("an unreadable tag stripped: warning %q, want its bytes removed with the tag", msg)
	}
}

// malformedDroppedMessage is the message of plan's malformed-tag-entry-dropped warning, or "".
func malformedDroppedMessage(plan *wl.Plan) string {
	if w, ok := warningFor(plan, wl.WarnMalformedTagEntryDropped); ok {
		return w.Message
	}
	return ""
}

// Frames in a group or with status flags set, a read-only one included, keep those bytes through an
// unrelated edit, in ID3v2.3 and ID3v2.4, and still read; an edit of such a frame is not blocked.
func TestMP3FrameGroupAndStatusKept(t *testing.T) {
	for _, c := range []struct {
		version       byte
		group, status byte
	}{{3, 0x20, 0xE0}, {4, 0x40, 0x70}} {
		grouped := testfile.ID3FrameFlags(c.version, "TPE1", [2]byte{0, c.group}, []byte("\x07\x00Grouped"))
		flagged := testfile.ID3FrameFlags(c.version, "TALB", [2]byte{c.status, 0}, []byte("\x00Flagged"))
		src := slices.Concat(testfile.ID3v2(c.version, testfile.TextFrame(c.version, "TIT2", "Title"), grouped, flagged), mp3Audio(t))
		doc := mustParseBytes(t, src)
		plan, err := doc.Edit().Set(tag.Title, "New Title").Prepare()
		if err != nil {
			t.Fatal(err)
		}
		out := applyToBytes(t, src, plan)
		if !bytes.Contains(out, grouped) || !bytes.Contains(out, flagged) {
			t.Errorf("v2.%d: the edit did not keep the grouped and flagged frames byte for byte", c.version)
		}
		re := mustParseBytes(t, out)
		if f := re.Fields(); f.Title != "New Title" || !slices.Equal(f.Artists, []string{"Grouped"}) || f.Album != "Flagged" {
			t.Errorf("v2.%d: fields %+v after the edit", c.version, f)
		}
		plan, err = re.Edit().Set(tag.Album, "Edited").Prepare()
		if err != nil {
			t.Fatal(err)
		}
		if got := mustParseBytes(t, applyToBytes(t, out, plan)).Fields().Album; got != "Edited" {
			t.Errorf("v2.%d: the read-only frame's edit read back %q", c.version, got)
		}
	}
}

// A GENRE with whitespace around it reads the same from an MP3's TCON as from a FLAC's GENRE.
func TestMP3GenreWhitespaceMatchesFLAC(t *testing.T) {
	const genre = "  padded  "
	flac := testfile.TaggedFLAC("ref", "GENRE="+genre)
	mp3 := slices.Concat(testfile.ID3v2(4, testfile.TextFrame(4, "TCON", genre)), mp3Audio(t))
	want, _ := mustParseBytes(t, flac).Get(tag.Genre)
	if got, _ := mustParseBytes(t, mp3).Get(tag.Genre); !slices.Equal(got, want) || !slices.Equal(want, []string{genre}) {
		t.Errorf("MP3 GENRE %q, FLAC %q; want both %q", got, want, genre)
	}
}

// An MP3 whose front tag declares more bytes than the file holds is read up to where its frames end,
// as the audio is confirmed there: the size is reported, the tag is as long as it holds, the digest
// is the clean file's, and an edit keeps its other frames and its version and drops nothing.
func TestMP3FrontTagPastTheEnd(t *testing.T) {
	audio := mp3Audio(t)
	tagBytes := testfile.ID3v2(4, testfile.TextFrame(4, "TIT2", "Cut"), testfile.TextFrame(4, "TALB", "Lost"))
	copy(tagBytes[6:10], testfile.Syncsafe(len(audio)+1000))
	src := slices.Concat(tagBytes, audio)
	doc := mustParseBytes(t, src)
	if countWarning(doc.Warnings(), wl.WarnMalformedTagEntry) != 1 || hasWarning(doc, wl.WarnLeadingBytes) || hasWarning(doc, wl.WarnNoAudioFrames) {
		t.Errorf("warnings %v; want the declared size reported once and the audio found", doc.Warnings())
	}
	if f := doc.Fields(); f.Title != "Cut" || f.Album != "Lost" {
		t.Errorf("fields %+v, want the tag's frames read", f)
	}
	if nativeSize(doc, "ID3v2.4") != len(tagBytes) || nativeSize(doc, "MPEG audio") != len(audio) || !essenceOf(t, src).Equal(essenceOf(t, audio)) {
		t.Errorf("native %+v; want the tag's %d bytes, then the audio with the clean digest", doc.Native().Describe(), len(tagBytes))
	}
	plan, err := doc.Edit().Set(tag.Title, "New").Prepare(wl.WithVerifyEssence())
	if err != nil {
		t.Fatal(err)
	}
	if planWarns(t, plan, wl.WarnMalformedTagEntryDropped) {
		t.Errorf("plan warnings %v, want nothing dropped", plan.Report().Warnings)
	}
	out := applyToBytes(t, src, plan)
	re := mustParseBytes(t, out)
	if f := re.Fields(); f.Title != "New" || f.Album != "Lost" || !bytes.HasSuffix(out, audio) || out[3] != 4 {
		t.Errorf("after the edit: fields %+v, version %d; want the new title beside the kept album in an ID3v2.4 tag ahead of the audio", f, out[3])
	}
	// The rewrite states the size the tag has.
	if hasWarning(re, wl.WarnMalformedTagEntry) || nativeSize(re, "ID3v2.4")+len(audio) != len(out) {
		t.Errorf("after the edit: warnings %v, native %+v; want a tag that ends where it declares", re.Warnings(), re.Native().Describe())
	}
}

// Nine ID3v2 tags chained ahead of an MP3: the chain read stops at eight, the front tag and seven
// duplicates, and the ninth is no stream start but bytes before the first frame. The digest is the
// clean file's before an edit and after it, when the ninth becomes the chain's duplicate.
func TestMP3NineChainedTags(t *testing.T) {
	audio := mp3Audio(t)
	var parts [][]byte
	for i := range 9 {
		parts = append(parts, testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", fmt.Sprintf("Tag %d", i))))
	}
	src := slices.Concat(append(parts, audio)...)
	clean := essenceOf(t, audio)
	doc := mustParseBytes(t, src)
	if !essenceOf(t, src).Equal(clean) || !hasWarning(doc, wl.WarnLeadingBytes) || nativeSize(doc, "MPEG audio") != len(audio) {
		t.Errorf("warnings %v, native %+v; want the ninth tag before the first frame and the clean digest", doc.Warnings(), doc.Native().Describe())
	}
	plan, err := doc.Edit().Set(tag.Album, "X").Prepare()
	if err != nil {
		t.Fatal(err)
	}
	if out := applyToBytes(t, src, plan); !essenceOf(t, out).Equal(clean) {
		t.Error("the edit changed the digest")
	}
}

// dupDroppedNames is the duplicate-tag-block-dropped message of plan, or "" when it has none.
func dupDroppedNames(plan *wl.Plan) string {
	for _, w := range plan.Report().Warnings {
		if w.Code == wl.WarnDuplicateTagBlockDropped {
			return w.Message
		}
	}
	return ""
}

// A chapter edit rewrites the chapter frames from the flat chapter list, so it names what that list
// cannot hold: a chapter's image, a second title or unreadable bytes, a table of contents' title, and
// a nested table. Plain chapters under one table lose nothing, and --strict lets their edit through.
func TestMP3ChapterEditNamesDroppedChapterContent(t *testing.T) {
	unused := []byte{0xFF, 0xFF, 0xFF, 0xFF} // no byte offsets
	chap := func(sub ...[]byte) []byte {
		return testfile.ID3Frame(3, "CHAP", slices.Concat([]byte("ch0\x00"), testfile.BE32(0), testfile.BE32(1000),
			unused, unused, testfile.TextFrame(3, "TIT2", "One"), slices.Concat(sub...)))
	}
	ctoc := func(id string, flags byte, child string, sub ...[]byte) []byte {
		return testfile.ID3Frame(3, "CTOC", slices.Concat([]byte(id+"\x00"), []byte{flags, 1}, []byte(child+"\x00"), slices.Concat(sub...)))
	}
	const topOrdered, ordered = 3, 1
	toc := ctoc("toc", topOrdered, "ch0")
	for _, c := range []struct {
		name   string
		frames [][]byte
		lossy  bool
	}{
		{"plain chapters under one table", [][]byte{chap(), toc}, false},
		{"a lone table not flagged top-level", [][]byte{chap(), ctoc("toc", ordered, "ch0")}, false},
		{"a chapter's image", [][]byte{chap(testfile.FrontCover("image/png", testfile.PNG())), toc}, true},
		{"a chapter's second title", [][]byte{chap(testfile.TextFrame(3, "TIT2", "Two")), toc}, true},
		{"a chapter's unreadable sub-frame", [][]byte{chap(testfile.OverrunFrame("APIC")), toc}, true},
		{"a table of contents' title", [][]byte{chap(), ctoc("toc", topOrdered, "ch0", testfile.TextFrame(3, "TIT2", "Contents"))}, true},
		{"a nested table", [][]byte{chap(), ctoc("toc", topOrdered, "part"), ctoc("part", ordered, "ch0")}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			src := slices.Concat(testfile.ID3v2(3, slices.Concat([][]byte{testfile.TextFrame(3, "TIT2", "Front")}, c.frames)...), mp3Audio(t))
			doc := mustParseBytes(t, src)
			if len(doc.Chapters()) != 1 {
				t.Fatalf("setup: %d chapters, want 1", len(doc.Chapters()))
			}
			plan, err := doc.Edit().SetChapters(wl.Chapter{Start: 0, End: time.Second, Title: "Renamed"}).Prepare()
			if err != nil {
				t.Fatal(err)
			}
			if got := planWarns(t, plan, wl.WarnChapterMetadataDropped); got != c.lossy {
				t.Errorf("chapter-metadata-dropped warned %v, want %v: %v", got, c.lossy, plan.Report().Warnings)
			}
		})
	}
}

// A duplicate ID3v2 tag a rewrite drops loses more than values: the frames the canonical view does not
// carry (a rating, a URL, private data), a picture the written tag lacks, and, when the duplicate does
// not read at all, everything in it. The warning names each, so --strict refuses; a picture the
// written tag holds too is not a loss.
func TestMP3DroppedDuplicateNamesWhatItLoses(t *testing.T) {
	front := testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "Front"))
	popm := testfile.ID3Frame(3, "POPM", []byte("me@example.com\x00\xC8"))
	wxxx := testfile.ID3Frame(3, "WXXX", []byte("\x00\x00http://example.com"))
	priv := testfile.ID3Frame(3, "PRIV", []byte("owner\x00data"))
	cover := testfile.FrontCover("image/png", testfile.PNG())
	unknown := testfile.ID3v2(5, testfile.TextFrame(4, "TALB", "Future"))
	compressed := testfile.ID3v2(2, frame22("TT2", []byte("\x00Compressed")))
	compressed[5] = 0x40
	credit := testfile.ID3Frame(3, "TIPL", []byte("\x00photography\x00Some One"))
	chap := func(sub ...[]byte) []byte {
		unused := []byte{0xFF, 0xFF, 0xFF, 0xFF} // no byte offsets
		return testfile.ID3Frame(3, "CHAP", slices.Concat([]byte("ch0\x00"), testfile.BE32(0), testfile.BE32(1000),
			unused, unused, testfile.TextFrame(3, "TIT2", "One"), slices.Concat(sub...)))
	}
	chapterFront := testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "Front"), chap())
	for _, c := range []struct {
		name   string
		front  []byte
		second []byte
		want   []string // in the dropped warning; none means no warning
	}{
		{"unmodeled frames", front, testfile.ID3v2(3, popm, wxxx, priv), []string{"POPM", "WXXX", "PRIV"}},
		{"an unknown version", front, unknown, []string{"unreadable ID3v2.5 tag"}},
		{"a compressed v2.2 tag", front, compressed, []string{"unreadable ID3v2.2 tag"}},
		{"an unreadable tail", front, testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "Front"), testfile.OverrunFrame("TALB")),
			[]string{"unreadable byte(s)"}},
		{"the written tag's own picture", testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "Front"), cover),
			testfile.ID3v2(3, cover), nil},
		{"a picture the written tag lacks", front, testfile.ID3v2(3, cover), []string{"1 picture(s)"}},
		{"a credit the written tag lacks", front, testfile.ID3v2(3, credit), []string{"PERFORMER"}},
		{"a chapter's sub-frame", chapterFront, testfile.ID3v2(3, chap(wxxx)), []string{"CHAP"}},
		{"a chapter's second title", chapterFront, testfile.ID3v2(3, chap(testfile.TextFrame(3, "TIT2", "Two"))), []string{"CHAP"}},
		{"a chapter's unreadable sub-frame", chapterFront, testfile.ID3v2(3, chap(testfile.OverrunFrame("APIC"))), []string{"CHAP"}},
		{"a table of contents' title", chapterFront, testfile.ID3v2(3, chap(), testfile.ID3Frame(3, "CTOC",
			slices.Concat([]byte("toc\x00"), []byte{3, 1}, []byte("ch0\x00"), testfile.TextFrame(3, "TIT2", "Contents")))), []string{"CTOC"}},
		{"a lone table not flagged top-level", chapterFront, testfile.ID3v2(3, chap(), testfile.ID3Frame(3, "CTOC",
			slices.Concat([]byte("toc\x00"), []byte{1, 1}, []byte("ch0\x00")))), nil},
		{"a nested table of contents", chapterFront, testfile.ID3v2(3, chap(), testfile.ID3Frame(3, "CTOC",
			slices.Concat([]byte("toc\x00"), []byte{3, 1}, []byte("part\x00"))), testfile.ID3Frame(3, "CTOC",
			slices.Concat([]byte("part\x00"), []byte{1, 1}, []byte("ch0\x00")))), []string{`1 "CTOC" frame(s)`}},
		{"two frames of one kind", front, testfile.ID3v2(3, popm, testfile.ID3Frame(3, "POPM", []byte("you@example.com\x00\x40"))),
			[]string{`2 "POPM" frame(s)`}},
	} {
		t.Run(c.name, func(t *testing.T) {
			src := slices.Concat(c.front, c.second, mp3Audio(t))
			doc := mustParseBytes(t, src)
			if doc.Fields().Title != "Front" || !hasWarning(doc, wl.WarnDuplicateTagBlock) {
				t.Fatalf("title %q, warnings %v; want the front tag read and the second reported", doc.Fields().Title, doc.Warnings())
			}
			plan, err := doc.Edit().Set(tag.Artist, "X").Prepare()
			if err != nil {
				t.Fatal(err)
			}
			msg := dupDroppedNames(plan)
			if (msg != "") != (len(c.want) > 0) {
				t.Fatalf("dropped warning %q, want one naming %v", msg, c.want)
			}
			for _, w := range c.want {
				if !strings.Contains(msg, w) {
					t.Errorf("dropped warning %q does not name %s", msg, w)
				}
			}
		})
	}
}

// Of the tags a file opens with, the first that holds frames is the one read: an empty one ahead of
// it, or one that cannot be read, is a duplicate, and an edit keeps the real tag's values, dropping
// an empty duplicate without a word.
func TestMP3FirstTagHoldingFramesWins(t *testing.T) {
	tagged := readFixture(t, sampleMP324)
	for _, c := range []struct {
		name   string
		ahead  []byte
		silent bool // dropping the tag ahead loses nothing
	}{
		{"an empty tag", readFixture(t, "../testdata/empty.mp3"), true},
		{"an unknown version", testfile.ID3v2(5, testfile.TextFrame(4, "TIT2", "Future")), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			src := slices.Concat(c.ahead, tagged)
			doc := mustParseBytes(t, src)
			want := mustParseBytes(t, tagged).Tags()
			if !doc.Tags().Equal(want) || !hasWarning(doc, wl.WarnDuplicateTagBlock) {
				t.Fatalf("tags %v, warnings %v; want the second tag's eight values and the duplicate reported", doc.Tags().Keys(), doc.Warnings())
			}
			plan, err := doc.Edit().Set(tag.Comment, "Note").Prepare()
			if err != nil {
				t.Fatal(err)
			}
			if got := dupDroppedNames(plan) == ""; got != c.silent {
				t.Errorf("dropped warning %q, want one only when the tag ahead held something", dupDroppedNames(plan))
			}
			re := mustParseBytes(t, applyToBytes(t, src, plan))
			for _, k := range want.Keys() {
				if v, _ := re.Get(k); len(v) == 0 {
					t.Errorf("the edit lost %s", k)
				}
			}
		})
	}
}

// A tag written twice, its copy a duplicate, loses nothing when an edit drops the copy: the value the
// edit replaces or clears, the picture, chapter or synced lyrics it removes, and a credit list it
// re-renders were the file's own, so none is named and --strict lets the edit through. That holds
// for a chapter the read opens up, one starting past the end with its end at its start.
func TestMP3DuplicateOfTheSameTagLosesNothing(t *testing.T) {
	chapAt := func(id string, start, end int) []byte {
		return testfile.ID3Frame(3, "CHAP", slices.Concat([]byte(id+"\x00"), testfile.BE32(start), testfile.BE32(end),
			[]byte{0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF}, testfile.TextFrame(3, "TIT2", id)))
	}
	chap := slices.Concat(chapAt("ch0", 0, 1000), chapAt("ch1", 60000, 60000))
	sylt := testfile.ID3Frame(3, "SYLT", slices.Concat([]byte{0}, []byte("eng"), []byte{2, 1, 0}, []byte("line\x00"), testfile.BE32(1000)))
	ipls := testfile.ID3Frame(3, "IPLS", []byte("\x00producer\x00Pro\x00mastering\x00Mas"))
	tagBytes := testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "Title"), testfile.TextFrame(3, "TPE1", "Artist"),
		testfile.FrontCover("image/png", testfile.PNG()), chap, sylt, ipls)
	src := slices.Concat(tagBytes, tagBytes, mp3Audio(t))
	doc := mustParseBytes(t, src)
	if chs := doc.Chapters(); len(chs) != 2 || chs[1].End != 0 || len(doc.SyncedLyrics()) != 1 {
		t.Fatalf("setup: chapters %+v, %d synced lyric sets; want two, the last opened up, and one set", chs, len(doc.SyncedLyrics()))
	}
	for name, edit := range map[string]func(*wl.Editor) *wl.Editor{
		"replace the title":       func(e *wl.Editor) *wl.Editor { return e.Set(tag.Title, "New") },
		"clear the artist":        func(e *wl.Editor) *wl.Editor { return e.Clear(tag.Artist) },
		"remove the cover":        func(e *wl.Editor) *wl.Editor { return e.ClearPictures() },
		"clear the chapters":      func(e *wl.Editor) *wl.Editor { return e.ClearChapters() },
		"clear the synced lyrics": func(e *wl.Editor) *wl.Editor { return e.ClearSyncedLyrics() },
		"replace the producer":    func(e *wl.Editor) *wl.Editor { return e.Set(tag.Producer, "Other") },
	} {
		plan, err := edit(doc.Edit()).Prepare()
		if err != nil {
			t.Fatal(err)
		}
		if msg := dupDroppedNames(plan); msg != "" {
			t.Errorf("%s: dropped warning %q, want none", name, msg)
		}
	}
}

// A padding-only edit of a tag whose padding holds junk reports the padding it had, none, and says
// the unreadable bytes are not carried, instead of counting them as padding.
func TestMP3PaddingEditOfJunkPadding(t *testing.T) {
	pad := make([]byte, 1000)
	copy(pad[996:], "JUNK")
	src := slices.Concat(testfile.ID3v2(4, testfile.TextFrame(4, "TIT2", "Title"), pad), mp3Audio(t))
	plan, err := mustParseBytes(t, src).Edit().Prepare(wl.WithPadding(wl.PaddingPolicy{}))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(plan.Report().Operations, "padding 0 -> 0") || !planWarns(t, plan, wl.WarnMalformedTagEntryDropped) {
		t.Errorf("operations %v, warnings %v; want padding 0 -> 0 and the junk reported dropped", plan.Report().Operations, plan.Report().Warnings)
	}
}

// A headerless MP3 cut 1 to 3 bytes into the header of the frame after its last whole one, as a cut
// pipe output leaves it, reads its whole frames and warns truncated-audio once, those bytes kept in
// the audio. Bytes that open no header of the stream stay trailing.
func TestMP3CutInsideTheLastHeader(t *testing.T) {
	data := mp3Audio(t)
	bare := data[mpegFrameStarts(data)[1]:] // without its Info frame
	starts := mpegFrameStarts(bare)
	last := starts[len(starts)-1]
	whole, next := bare[:last], bare[last:last+4]
	want := uint64(len(starts)-1) * 1152
	for _, c := range []struct {
		name string
		tail []byte
		cut  bool
	}{
		{"1 byte of the header", next[:1], true},
		{"2 bytes of the header", next[:2], true},
		{"3 bytes of the header", next[:3], true},
		{"a zero byte", []byte{0}, false},
		{"2 zero bytes", []byte{0, 0}, false},
		{"3 zero bytes", []byte{0, 0, 0}, false},
		{"FF 00", []byte{0xFF, 0x00}, false},
		{"another rate index", []byte{next[0], next[1], next[2] ^ 0x04}, false},
		{"bitrate index 15", []byte{next[0], next[1], next[2] | 0xF0}, false},
		{"free format", []byte{next[0], next[1], next[2] & 0x0F}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			doc := mustParseBytes(t, slices.Concat(whole, c.tail))
			if got := doc.Properties().First().TotalSamples; got != want {
				t.Errorf("TotalSamples %d, want the %d of the whole frames", got, want)
			}
			truncated, trailing := countWarnings(doc, wl.WarnTruncatedAudio), countWarnings(doc, wl.WarnTrailingBytes)
			if c.cut {
				msg := fmt.Sprintf("the audio ends %d byte(s) into the header of the last MPEG frame; file may be truncated", len(c.tail))
				if truncated != 1 || trailing != 0 || !slices.ContainsFunc(doc.Warnings(), func(w wl.Warning) bool { return w.Message == msg }) {
					t.Errorf("warnings %v; want one truncated-audio %q and no trailing-bytes", doc.Warnings(), msg)
				}
			} else if truncated != 0 || trailing != 1 {
				t.Errorf("warnings %v; want trailing-bytes alone", doc.Warnings())
			}
		})
	}
}

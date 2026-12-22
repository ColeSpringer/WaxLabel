package waxlabel_test

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	wl "github.com/colespringer/waxlabel"
	"github.com/colespringer/waxlabel/internal/bits"
	"github.com/colespringer/waxlabel/internal/core"
	"github.com/colespringer/waxlabel/internal/id3"
	"github.com/colespringer/waxlabel/internal/testfile"
	"github.com/colespringer/waxlabel/tag"
	"github.com/colespringer/waxlabel/waxerr"
)

// adtsFrameStarts lists where the frames of an ADTS stream start, from its first byte to the first
// position that opens no frame.
func adtsFrameStarts(b []byte) []int {
	var starts []int
	for p := 0; p+7 <= len(b) && b[p] == 0xFF && b[p+1]&0xF6 == 0xF0; {
		starts = append(starts, p)
		p += int(b[p+3]&3)<<11 | int(b[p+4])<<3 | int(b[p+5])>>5
	}
	return starts
}

// midFrameStream is a stream of whole frames a recording can open inside, with no header frame.
type midFrameStream struct {
	name    string
	format  wl.Format
	unit    string // what the leading-bytes warning calls a frame
	samples uint64 // that a frame plays
	frames  [][]byte
}

func midFrameStreams(t testing.TB) []midFrameStream {
	t.Helper()
	split := func(b []byte, starts []int) (frames [][]byte) {
		for i, p := range append(starts[1:], len(b)) {
			frames = append(frames, b[starts[i]:p])
		}
		return frames
	}
	mp3, aac, he := readFixture(t, notagsMP3), readFixture(t, notagsAAC), readFixture(t, heaacAAC)
	return []midFrameStream{
		{"MP3", wl.FormatMP3, "MPEG frame", 1152, split(mp3, mpegFrameStarts(mp3))[1:]}, // past its Info frame
		{"AAC", wl.FormatAAC, "ADTS frame", 1024, split(aac, adtsFrameStarts(aac))},
		{"HE-AAC", wl.FormatAAC, "ADTS frame", 2048, split(he, adtsFrameStarts(he))},
	}
}

// opening is s as a recording that opens lead bytes ahead of its second frame and ends cut bytes
// into its last one, and the bytes of its whole frames' stream alone.
func (s midFrameStream) opening(lead, cut int) (file, stream []byte) {
	n := len(s.frames)
	first, last := s.frames[0], s.frames[n-1]
	stream = slices.Concat(slices.Concat(s.frames[1:n-1]...), last[:cut])
	return slices.Concat(first[len(first)-lead:], stream), stream
}

// A radio recording opens inside whatever frame the server was sending, and stops inside another:
// the stream starts at the first whole frame, the bytes ahead of it reported and out of the essence,
// and plays its whole frames.
func TestRecordingThatOpensInsideAFrame(t *testing.T) {
	for _, s := range midFrameStreams(t) {
		for _, lead := range []int{1, 19, len(s.frames[0]) / 2, len(s.frames[0]) - 1} {
			t.Run(fmt.Sprintf("%s %d bytes ahead", s.name, lead), func(t *testing.T) {
				file, stream := s.opening(lead, 40)
				doc := mustParseBytes(t, file)
				if doc.Format() != s.format {
					t.Fatalf("format = %v, want %v", doc.Format(), s.format)
				}
				if got, want := doc.Properties().First().TotalSamples, uint64(len(s.frames)-2)*s.samples; got != want {
					t.Errorf("TotalSamples = %d, want the %d of its whole frames", got, want)
				}
				want := fmt.Sprintf("%d byte(s) sit ahead of the first %s; preserved", lead, s.unit)
				if got := warningText(doc, wl.WarnLeadingBytes); !slices.Equal(got, []string{want}) {
					t.Errorf("leading-bytes warnings %q, want %q", got, want)
				}
				if n := countWarnings(doc, wl.WarnTruncatedAudio); n != 1 || len(doc.Warnings()) != 2 {
					t.Errorf("warnings = %v, want the leading bytes and the cut frame, once each", doc.Warnings())
				}
				if got := nativeSize(doc, "leading bytes"); got != lead {
					t.Errorf("native view: %d leading bytes, want %d", got, lead)
				}
				if !essenceOf(t, file).Equal(essenceOf(t, stream)) {
					t.Error("the digest is not that of the frames alone")
				}
			})
		}
	}
}

// warningText lists the messages of doc's warnings of code.
func warningText(doc *wl.Document, code wl.WarningCode) (out []string) {
	for _, w := range doc.Warnings() {
		if w.Code == code {
			out = append(out, w.Message)
		}
	}
	return out
}

// A tag written to such a recording goes ahead of the bytes it opens with, which stay, and clearing
// it leaves the recording as it was.
func TestTagsOnARecordingThatOpensInsideAFrame(t *testing.T) {
	for _, s := range midFrameStreams(t) {
		t.Run(s.name, func(t *testing.T) {
			file, _ := s.opening(19, 40)
			doc := mustParseBytes(t, file)
			plan, err := doc.Edit().Set(tag.Title, "Rip").Prepare(wl.WithVerifyEssence())
			if err != nil {
				t.Fatal(err)
			}
			tagged := applyToBytes(t, file, plan)
			if !bytes.HasSuffix(tagged, file) || !bytes.HasPrefix(tagged, []byte("ID3")) {
				t.Fatal("the edit is not a tag ahead of the recording as it was")
			}
			re := mustParseBytes(t, tagged)
			if v, _ := re.Get(tag.Title); !slices.Equal(v, []string{"Rip"}) || re.Format() != s.format {
				t.Errorf("read back TITLE %q in %v", v, re.Format())
			}
			if a, b := re.Properties().First(), doc.Properties().First(); a != b {
				t.Errorf("read back properties %+v, want %+v", a, b)
			}
			if !essenceOf(t, tagged).Equal(essenceOf(t, file)) {
				t.Error("the edit changed the digest")
			}
			if again, err := re.Edit().Set(tag.Title, "Rip").Prepare(); err != nil || !again.IsNoOp() {
				t.Errorf("the same edit again is not a no-op (%v)", err)
			}
			cleared, err := re.Edit().Clear(tag.Title).Prepare()
			if err != nil {
				t.Fatal(err)
			}
			if out := applyToBytes(t, tagged, cleared); !bytes.Equal(out, file) {
				t.Errorf("clearing the tag left %d bytes, want the %d of the recording", len(out), len(file))
			}
		})
	}
}

// Nothing but the frames says such a file is audio, so they must run on from the first whole one, and
// the bytes ahead of it must be fewer than one frame of the stream can hold: MPEG frames another
// container interleaves, junk a frame long and a chance pair in noise stay unidentified.
func TestFramesThatOpenNoRecording(t *testing.T) {
	refused := func(t *testing.T, data []byte) {
		t.Helper()
		if f := detect(t, data); f != core.FormatUnknown {
			t.Errorf("detected %v, want no format", f)
		}
		if _, err := wl.Parse(context.Background(), wl.BytesSource(data)); !errors.Is(err, waxerr.ErrUnsupportedFormat) {
			t.Errorf("err = %v, want ErrUnsupportedFormat", err)
		}
	}
	junk := func(n int) []byte { return bytes.Repeat([]byte{0xA5}, n) }
	// 320 kbit/s at 44.1 kHz, padded, is the longest frame a 44.1 kHz Layer III stream holds, and
	// 13 bits of length the longest ADTS frame.
	for _, c := range []struct {
		name    string
		stream  []byte
		format  core.Format
		longest int
	}{
		{"MP3", mp3Frames(200), core.FormatMP3, 1045},
		{"ADTS", adtsStream(2, 400, 200), core.FormatAAC, 8191},
	} {
		t.Run(c.name+" behind a frame of junk", func(t *testing.T) {
			if f := detect(t, slices.Concat(junk(c.longest-1), c.stream)); f != c.format {
				t.Errorf("a byte short of the longest frame ahead: detected %v, want %v", f, c.format)
			}
			refused(t, slices.Concat(junk(c.longest), c.stream))
			refused(t, slices.Concat(junk(c.longest+1), c.stream))
		})
	}
	t.Run("a run that turns into another stream's", func(t *testing.T) {
		at48k := bytes.Repeat(slices.Concat([]byte{0xFF, 0xFB, 0x94, 0x00}, make([]byte, 380)), 100)
		refused(t, slices.Concat(junk(100), mp3Frames(8), at48k))
		refused(t, slices.Concat(junk(100), adtsStream(2, 45, 200), adtsStream(1, 45, 200)))
	})
	for _, s := range midFrameStreams(t) {
		stream := slices.Concat(s.frames...)
		t.Run(s.name+" interleaved", func(t *testing.T) {
			var packs []byte
			for i := 0; i < len(stream); i += 2048 {
				packs = slices.Concat(packs, junk(12), stream[i:min(i+2048, len(stream))])
			}
			refused(t, packs)
		})
		t.Run(s.name+" pair in noise", func(t *testing.T) {
			rng := rand.New(rand.NewPCG(1, 2))
			noise := make([]byte, 100_000)
			for i := range noise {
				noise[i] = byte(rng.Uint32()) &^ 1 // no 0xFF, so no sync of its own
			}
			refused(t, slices.Concat(noise[:50], s.frames[0], s.frames[1], noise))
		})
	}
}

// An archive, or a container no codec reads, is no recording, though the audio file stored in it
// starts a few bytes in: a tag written ahead of it would break the archive. The headers are as long as
// those 7-Zip, RAR, cpio, ffmpeg and QuickTime before 6 write.
func TestAudioStoredInAnotherFileOpensNoRecording(t *testing.T) {
	header := func(magic string, n int) []byte { return append([]byte(magic), make([]byte, n-len(magic))...) }
	zipped := func(member []byte) []byte {
		var b bytes.Buffer
		z := zip.NewWriter(&b)
		w, err := z.CreateHeader(&zip.FileHeader{Name: "01 Song", Method: zip.Store})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = w.Write(member); err == nil {
			err = z.Close()
		}
		if err != nil {
			t.Fatal(err)
		}
		return b.Bytes()
	}
	tarred := func(member []byte, dir bool) []byte {
		var b bytes.Buffer
		w := tar.NewWriter(&b)
		if dir {
			if err := w.WriteHeader(&tar.Header{Name: "Album/", Typeflag: tar.TypeDir, Mode: 0o755}); err != nil {
				t.Fatal(err)
			}
		}
		if err := w.WriteHeader(&tar.Header{Name: "Album/01 Song", Mode: 0o644, Size: int64(len(member))}); err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(member); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		return b.Bytes()
	}
	gzipped := func(member []byte) []byte {
		var b bytes.Buffer
		w, err := gzip.NewWriterLevel(&b, gzip.NoCompression)
		if err == nil {
			_, err = w.Write(member)
		}
		if err == nil {
			err = w.Close()
		}
		if err != nil {
			t.Fatal(err)
		}
		return b.Bytes()
	}
	// The format tar had before POSIX: no magic, the checksum of the header alone.
	v7 := func(archive []byte) []byte {
		b := slices.Clone(archive)
		clear(b[257:265])
		copy(b[148:156], "        ")
		sum := 0
		for _, c := range b[:512] {
			sum += int(c)
		}
		copy(b[148:], fmt.Sprintf("%06o\x00 ", sum))
		return b
	}
	mp3 := mp3Frames(200)
	files := map[string][]byte{
		"MP3 in a CAF":              slices.Concat(header("caff\x00\x01\x00\x00desc", 129), mp3),
		"MP3 in a W64":              slices.Concat(header("riff\x2E\x91\xCF\x11\xA5\xD6\x28\xDB\x04\xC1\x00\x00", 152), mp3),
		"MP3 in a QuickTime movie":  slices.Concat([]byte{0, 0, 0, 8}, []byte("wide"), testfile.MP4Atom("mdat", mp3)),
		"MP3 in one of a bare mdat": testfile.MP4Atom("mdat", mp3),
	}
	for name, member := range map[string][]byte{"MP3": mp3, "ADTS": adtsStream(2, 400, 200), "Ogg": readFixture(t, sampleOgg)} {
		files[name+" in a zip"] = zipped(member)
		files[name+" in a tar"] = tarred(member, false)
		files[name+" in a tar of a directory"] = tarred(member, true)
		files[name+" in an old tar"] = v7(tarred(member, false))
		files[name+" in a cpio"] = slices.Concat(header("070701"+strings.Repeat("0", 104)+"01 Song", 120), member)
		files[name+" in a 7z"] = slices.Concat(header("7z\xBC\xAF\x27\x1C\x00\x04", 32), member)
		files[name+" in a RAR"] = slices.Concat(header("Rar!\x1A\x07\x01\x00", 71), member)
		// Compressors store what does not get shorter as it is.
		files[name+" in a gzip"] = gzipped(member)
		for by, magic := range map[string]string{"an xz": "\xFD7zXZ\x00", "a zstd": "\x28\xB5\x2F\xFD", "a pzstd": "\x50\x2A\x4D\x18",
			"an lz4": "\x04\x22\x4D\x18", "an old lz4": "\x02\x21\x4C\x18", "an lzop": "\x89LZO\x00\r\n\x1A\n"} {
			files[name+" in "+by] = slices.Concat(header(magic, 40), member)
		}
	}
	for name, data := range files {
		if _, err := wl.Parse(t.Context(), wl.BytesSource(data)); !errors.Is(err, waxerr.ErrUnsupportedFormat) {
			t.Errorf("%s: err = %v, want ErrUnsupportedFormat", name, err)
		}
	}
}

// Frames that break off near the end of the window are walked once, however many of them the search
// tries as the first: 9,300 frames of a header alone each took half a second.
func TestABrokenRunIsWalkedOnce(t *testing.T) {
	data := slices.Concat([]byte{1, 2, 3}, adtsStream(2, 9300, 0), make([]byte, 1000))
	best := time.Hour
	for range 5 {
		start := time.Now()
		if _, err := wl.Parse(t.Context(), wl.BytesSource(data)); !errors.Is(err, waxerr.ErrUnsupportedFormat) {
			t.Fatalf("err = %v, want ErrUnsupportedFormat", err)
		}
		if best = min(best, time.Since(start)); best < 250*time.Millisecond {
			return
		}
	}
	t.Errorf("took %v at best, want a few milliseconds", best)
}

// Two headers a frame apart, or three, are what a small file of numbers spells by chance, and Layer I
// headers what pixels and small negative numbers do: a time zone file, and a picture of one color.
func TestSmallFilesOfNumbersOpenNoRecording(t *testing.T) {
	junk := bytes.Repeat([]byte{0xA5}, 50)
	for _, s := range midFrameStreams(t) {
		cut := s.frames[5][:20]
		if f := detect(t, slices.Concat(junk, slices.Concat(s.frames[:3]...), cut)); f != core.FormatUnknown {
			t.Errorf("%s: three whole frames detected as %v", s.name, f)
		}
		if f := detect(t, slices.Concat(junk, slices.Concat(s.frames[:4]...), cut)); f.String() != s.format.String() {
			t.Errorf("%s: four whole frames detected as %v, want %v", s.name, f, s.format)
		}
	}
	offset := []byte{0xFF, 0xFF, 0xB9, 0xB0} // -5 hours in 32 bits: a Layer I frame of 528 bytes
	zones := slices.Concat([]byte("TZif2"), make([]byte, 200))
	for range 6 {
		zones = slices.Concat(zones, offset, make([]byte, 528-len(offset)))
	}
	pixels := slices.Concat([]byte("BM"), make([]byte, 52), bytes.Repeat([]byte{0xFF, 0xFF, 0xE0, 0xFF}, 1<<15)) // light cyan
	for name, data := range map[string][]byte{"offsets": zones, "pixels": pixels} {
		if f := detect(t, data); f != core.FormatUnknown {
			t.Errorf("%s detected as %v", name, f)
		}
	}
}

// A free-format frame does not say how long it is and nothing behind the last one of a short recording
// shows it: it is the stream's last all the same, whole or cut.
func TestShortFreeFormatRecording(t *testing.T) {
	for path, size := range map[string]int{freeformatMP3: 653, freeformat22MP3: 326} { // a frame's bytes, unpadded
		data := readFixture(t, path)
		pads := bytes.Index(data[3*size:], data[:2]) // ahead of the fourth frame
		if pads < 0 || pads > 3 || len(data) >= core.ResyncWindow {
			t.Fatalf("setup: %s: the fourth frame %d bytes past %d, of %d", path, pads, 3*size, len(data))
		}
		lead := 3*size + pads - 30 // inside the third
		for _, off := range []int{0, 1, 40, size - 2} {
			doc := mustParseBytes(t, data[lead:len(data)-off])
			if got := warningText(doc, wl.WarnLeadingBytes); doc.Format() != core.FormatMP3 || len(got) != 1 || !strings.HasPrefix(got[0], "30 byte(s)") {
				t.Errorf("%s, %d bytes off its end: %v, leading-bytes %q; want 30 ahead", path, off, doc.Format(), got)
			}
		}
	}
}

// A recording shorter than the window detection reads is one to its last bytes, wherever in a frame it
// ends, in its header too, and with the tags id3v2 -1, mp3gain or a lyrics tool put behind it.
func TestShortRecordingThatOpensInsideAFrame(t *testing.T) {
	id3v1 := testfile.ID3v1("Rip", "Station", "", "2026", "", 255)
	ape := apeTag(map[string]string{"MP3GAIN_MINMAX": "089,210"})
	lyrics := testfile.Lyrics3v2([2]string{"LYR", "la la"})
	for _, s := range midFrameStreams(t) {
		for _, cut := range []int{0, 1, 2, 3, 6, 40} {
			file, stream := s.opening(30, cut)
			for name, tags := range map[string][]byte{
				"no tag": nil, "ID3v1": id3v1, "APEv2": ape, "APEv2, ID3v1": slices.Concat(ape, id3v1), "Lyrics3, ID3v1": slices.Concat(lyrics, id3v1),
			} {
				data := slices.Concat(file, tags)
				if len(data) >= core.ResyncWindow {
					t.Fatalf("setup: %d bytes, want fewer than a window", len(data))
				}
				doc := mustParseBytes(t, data)
				if got := warningText(doc, wl.WarnLeadingBytes); doc.Format() != s.format || len(got) != 1 {
					t.Errorf("%s cut %d bytes into a frame, %s: %v, leading-bytes %q", s.name, cut, name, doc.Format(), got)
				}
				if n := countWarnings(doc, wl.WarnTruncatedAudio); (n == 1) != (cut > 0) {
					t.Errorf("%s cut %d bytes into a frame, %s: %d truncated-audio warnings", s.name, cut, name, n)
				}
				if !essenceOf(t, data).Equal(essenceOf(t, stream)) {
					t.Errorf("%s cut %d bytes into a frame, %s: not the digest of the frames alone", s.name, cut, name)
				}
			}
		}
	}
}

// A short recording's frames end where its tags begin, wherever the window detection reads ends: in a
// cover longer than the window, or inside an ID3v1 tag, ahead of which the last frame is cut short.
func TestShortRecordingWhoseTagsRunPastTheWindow(t *testing.T) {
	cover := apeTagBinaryItem("Cover Art (Front)", slices.Concat([]byte("cover.jpg\x00"), testfile.JPEG(), make([]byte, 80<<10)))
	id3v1 := testfile.ID3v1("Rip", "Station", "", "2026", "", 255)
	check := func(what string, s midFrameStream, file, stream, tags []byte) {
		t.Helper()
		data := slices.Concat(file, tags)
		if len(data) <= core.ResyncWindow {
			t.Fatalf("setup: %d bytes, want more than a window", len(data))
		}
		doc, err := wl.Parse(t.Context(), wl.BytesSource(data))
		if err != nil {
			t.Errorf("%s, %s: %v", s.name, what, err)
			return
		}
		if doc.Format() != s.format || !essenceOf(t, data).Equal(essenceOf(t, stream)) {
			t.Errorf("%s, %s: %v, or not the digest of the frames alone", s.name, what, doc.Format())
		}
	}
	for _, s := range midFrameStreams(t) {
		file, stream := s.opening(30, 40)
		check("a cover behind it", s, file, stream, cover)
		check("a cover and an ID3v1 tag behind it", s, file, stream, slices.Concat(cover, id3v1))

		long := s
		for n := 0; n < core.ResyncWindow; n += len(slices.Concat(s.frames[1:]...)) {
			long.frames = slices.Concat(long.frames, s.frames[1:])
		}
		for lead := 1; lead < len(s.frames[0]); lead += 23 {
			file, stream := long.opening(lead, 0)
			for short := 70; short <= 120; short += 25 {
				n := core.ResyncWindow - short
				check(fmt.Sprintf("%d bytes ahead of the first whole frame, an ID3v1 tag %d short of the window's end", lead, short), s, file[:n], stream[:n-lead], id3v1)
			}
		}
	}
}

// The bytes such a recording opens with look like a frame header one time in some hundreds: Layer II
// and III headers and ADTS ones that ffmpeg's AAC and LAME's frames spell. A header no frame follows
// is no start where a stream runs on from inside the frame, in the file alone and behind a tag.
func TestRecordingThatOpensOnAChanceHeader(t *testing.T) {
	lead := testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "Rip"))
	for _, s := range midFrameStreams(t) {
		for _, header := range [][]byte{{0xFF, 0xFC, 0x21, 0x1A}, {0xFF, 0xFB, 0x53, 0xE3}, {0xFF, 0xF1, 0x31, 0x62}, {0xFF, 0xF6, 0x05, 0xFF}} {
			t.Run(fmt.Sprintf("%s % x", s.name, header), func(t *testing.T) {
				file, stream := s.opening(100, 40)
				copy(file, header)
				want := mustParseBytes(t, stream).Properties().First()
				for where, data := range map[string][]byte{"ahead of": file, "between the ID3v2 tag and": slices.Concat(lead, file)} {
					doc := mustParseBytes(t, data)
					if got := doc.Properties().First(); doc.Format() != s.format || got != want {
						t.Fatalf("%v %+v, want %v %+v", doc.Format(), got, s.format, want)
					}
					msg := fmt.Sprintf("100 byte(s) sit %s the first %s; preserved", where, s.unit)
					if got := warningText(doc, wl.WarnLeadingBytes); !slices.Equal(got, []string{msg}) {
						t.Errorf("leading-bytes warnings %q, want %q", got, msg)
					}
					if !essenceOf(t, data).Equal(essenceOf(t, stream)) {
						t.Error("the digest is not that of the frames alone")
					}
				}
				tagged := writeTagged(t, file)
				if !bytes.HasSuffix(tagged, file) {
					t.Error("the edit is not a tag ahead of the recording as it was")
				}
			})
		}
	}
}

// writeTagged is data with a title set.
func writeTagged(t *testing.T, data []byte) []byte {
	t.Helper()
	plan, err := mustParseBytes(t, data).Edit().Set(tag.Title, "Rip").Prepare(wl.WithVerifyEssence())
	if err != nil {
		t.Fatal(err)
	}
	return applyToBytes(t, data, plan)
}

// A stream's own first frame is no such chance header: not where the frame behind it is damaged, or
// of another stream, nor where too few frames follow to say.
func TestAFirstFrameNothingFollowsStaysTheStart(t *testing.T) {
	damaged := func(b []byte, at int) []byte {
		b = slices.Clone(b)
		clear(b[at : at+7])
		return b
	}
	mp3, adts := mp3Frames(60), adtsStream(2, 60, 200)
	for name, c := range map[string]struct {
		data   []byte
		format core.Format
	}{
		"MP3, the second frame damaged":        {damaged(mp3, 417), core.FormatMP3},
		"ADTS, the second frame damaged":       {damaged(adts, 207), core.FormatAAC},
		"ADTS, the second of another config":   {slices.Concat(adtsStream(1, 1, 200), adts), core.FormatAAC},
		"MP3, three frames behind a lone one":  {slices.Concat(mp3Frames(1)[:300], mp3Frames(3)), core.FormatMP3},
		"ADTS, three frames behind a lone one": {slices.Concat(adtsStream(2, 1, 200)[:100], adtsStream(2, 3, 200)), core.FormatAAC},
		"MP3, one frame":                       {mp3Frames(1), core.FormatMP3},
	} {
		if f := detect(t, c.data); f != c.format {
			t.Errorf("%s: detected %v, want %v", name, f, c.format)
		}
		if got := warningText(mustParseBytes(t, c.data), wl.WarnLeadingBytes); len(got) > 0 {
			t.Errorf("%s: leading-bytes warnings %q, want none", name, got)
		}
	}
}

// A sync the bytes ahead of the stream spell, confirmed by another they spell, is no start: the
// stream starts where its frames run on from, in a file that opens on what looks like another
// format's header too. A write keeps the audio there.
func TestAFalsePairAheadOfTheFirstWholeFrame(t *testing.T) {
	mp3 := slices.Concat([]byte{0xFF, 0xFB, 0x10, 0x00}, make([]byte, 100), []byte{0xFF, 0xFB, 0x10, 0x00}, make([]byte, 40))
	adts := adtsStream(1, 2, 50)[:80]
	for name, c := range map[string]struct {
		format             core.Format
		opens, pair, audio []byte
	}{
		"MP3":                         {core.FormatMP3, []byte{1, 2, 3}, mp3, mp3Frames(100)},
		"ADTS":                        {core.FormatAAC, []byte{1, 2, 3}, adts, adtsStream(2, 400, 200)},
		"MP3 behind an ADTS header":   {core.FormatMP3, []byte{0xFF, 0xF1, 0x31, 0x62, 0, 0, 0}, mp3, mp3Frames(100)},
		"ADTS behind an MPEG header":  {core.FormatAAC, []byte{0xFF, 0xFB, 0x53, 0xE3, 0, 0, 0}, adts, adtsStream(2, 400, 200)},
		"ADTS behind a Layer II head": {core.FormatAAC, []byte{0xFF, 0xFD, 0x58, 0x40, 0, 0, 0}, adts, adtsStream(2, 400, 200)},
	} {
		file := slices.Concat(c.opens, c.pair, c.audio)
		doc := mustParseBytes(t, file)
		want := fmt.Sprintf("%d byte(s) sit ahead of the first ", len(c.opens)+len(c.pair))
		if got := warningText(doc, wl.WarnLeadingBytes); doc.Format() != c.format || len(got) != 1 || !strings.HasPrefix(got[0], want) {
			t.Fatalf("%s: %v, leading-bytes warnings %q, want one of %q", name, doc.Format(), got, want)
		}
		plan, err := doc.Edit().Set(tag.Title, "Rip").Prepare(wl.WithVerifyEssence())
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if _, _, err := plan.Execute(t.Context(), wl.WriteTo(&out, wl.BytesSource(file))); err != nil {
			t.Errorf("%s: a tag ahead of it: %v", name, err)
			continue
		}
		if !essenceOf(t, out.Bytes()).Equal(essenceOf(t, c.audio)) {
			t.Errorf("%s: the edit changed the digest", name)
		}
		// Cleared of a tag another tool wrote ahead of it.
		tagged := slices.Concat(testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "Rip")), file)
		if plan, err = mustParseBytes(t, tagged).Edit().Clear(tag.Title).Prepare(wl.WithVerifyEssence()); err != nil {
			t.Fatal(err)
		}
		if _, _, err := plan.Execute(t.Context(), wl.WriteTo(io.Discard, wl.BytesSource(tagged))); err != nil {
			t.Errorf("%s: the tag cleared: %v", name, err)
		}
	}
}

// Detection reads one window of a file no codec knows, and only a constant more where frames in it
// run on.
func TestDetectionOfUnknownBytesReadsAWindow(t *testing.T) {
	for name, data := range map[string][]byte{
		"no frames":            make([]byte, 1<<20),
		"MP3":                  slices.Concat(make([]byte, 100), mp3Frames(2500)),
		"ADTS":                 slices.Concat(make([]byte, 100), adtsStream(2, 5000, 200)),
		"a frame each 7 bytes": slices.Concat([]byte{0}, bytes.Repeat([]byte{0xFF, 0xF1, 0x50, 0x80, 0x00, 0xE0, 0x00}, 1<<17)),
	} {
		src := &byteCounter{ReaderAtSized: wl.BytesSource(data)}
		_, _, _, err := core.DetectLeading(src, id3.Leading(bits.DefaultLimits))
		if limit := int64(core.SniffWindow + 2*core.ResyncWindow); err != nil || src.n > limit {
			t.Errorf("%s: read %d bytes (%v), want at most %d", name, src.n, err, limit)
		}
	}
	src := &testfile.Faulty{Src: wl.BytesSource(slices.Concat(make([]byte, 100), mp3Frames(100))), Fails: testfile.Covering(core.SniffWindow + 100)}
	if _, _, _, err := core.DetectLeading(src, id3.Leading(bits.DefaultLimits)); err == nil {
		t.Error("a read that fails in the window is no error")
	}
}

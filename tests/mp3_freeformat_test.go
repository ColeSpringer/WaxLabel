package waxlabel_test

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode/utf16"

	wl "github.com/colespringer/waxlabel"
	"github.com/colespringer/waxlabel/internal/testfile"
	"github.com/colespringer/waxlabel/tag"
)

// freeformat.mp3 and freeformat22.mp3 are a second of a 440 Hz sine, mono, encoded free-format, at
// a bitrate no header states, by LAME 3.100 in Ubuntu 24.04: 200 kbps at 44.1 kHz, frames of 653
// bytes and a padding slot, and 100 kbps at 22.05 kHz, MPEG-2, frames of 326.
//
//	ffmpeg -f lavfi -i "sine=frequency=440:sample_rate=44100:duration=1" -ac 1 -c:a pcm_s16le s44.wav
//	ffmpeg -f lavfi -i "sine=frequency=440:sample_rate=22050:duration=1" -ac 1 -c:a pcm_s16le s22.wav
//	lame --quiet --freeformat -m m -b 200 s44.wav freeformat.mp3
//	lame --quiet --freeformat -m m -b 100 s22.wav freeformat22.mp3
//
// ffmpeg decodes neither ("Header missing"), so mpg123 1.32.5 is the witness of their length: the
// samples "mpg123 -q -s f.mp3 | wc -c" writes, two bytes each, which are the frames each Info header
// counts less the delay and padding it states, 40 x 1152 - 576 - 1404 and 41 x 576 - 576 - 990.
// freeformat-crc.mp3 is the second in stereo, its frames protected by a CRC, 44100 samples to mpg123:
//
//	ffmpeg -f lavfi -i "sine=frequency=440:sample_rate=44100:duration=1" -ac 2 -c:a pcm_s16le s44s.wav
//	lame --quiet -p --freeformat -m j -b 200 s44s.wav freeformat-crc.mp3
const (
	freeformatMP3       = "../testdata/freeformat.mp3"
	freeformat22MP3     = "../testdata/freeformat22.mp3"
	freeformatCRCMP3    = "../testdata/freeformat-crc.mp3"
	freeformatSamples   = 44100
	freeformat22Samples = 22050
)

// A free-format file reads the length a decoder plays and the bitrate the length of its frames
// gives, the whole of it audio, and an edit keeps its audio. Without its Info frame its frames,
// which pad, are counted.
func TestMP3FreeFormatFilesReadTheirLength(t *testing.T) {
	for _, c := range []struct {
		path             string
		rate             int
		samples          uint64
		frame, perFrame  int // the bytes of a frame, unpadded, and the samples it decodes to
		frames           uint64
		codec, canonical string
	}{
		{freeformatMP3, 44100, freeformatSamples, 653, 1152, 40, "MPEG-1 Layer 3", "MP3"},
		{freeformat22MP3, 22050, freeformat22Samples, 326, 576, 41, "MPEG-2 Layer 3", "MP3"},
	} {
		data := readFixture(t, c.path)
		doc := mustParseBytes(t, data)
		tr := doc.Properties().First()
		if doc.Format() != wl.FormatMP3 || tr.TotalSamples != c.samples || tr.SampleRate != c.rate || tr.Channels != 1 || tr.Codec != c.canonical ||
			tr.CodecProfile != c.codec {
			t.Errorf("%s: %v, %+v; want MP3 of %d samples at %d Hz, mono, %s", c.path, doc.Format(), tr, c.samples, c.rate, c.codec)
		}
		if want := c.frame * 8 * c.rate / c.perFrame; tr.Bitrate != want {
			t.Errorf("%s: bitrate %d, want the %d its %d-byte frames give", c.path, tr.Bitrate, want, c.frame)
		}
		if n := nativeSize(doc, "MPEG audio"); n != len(data) || len(doc.Warnings()) != 0 {
			t.Errorf("%s: MPEG audio of %d bytes in a file of %d, warnings %v; want the whole file and none", c.path, n, len(data), doc.Warnings())
		}
		// The frames alone, which pad: counted, each a whole frame of samples.
		bare := mustParseBytes(t, data[c.frame:]).Properties().First()
		if bare.TotalSamples != c.frames*uint64(c.perFrame) || bare.Bitrate != tr.Bitrate {
			t.Errorf("%s without its Info frame: %d samples at %d bps, want the %d of its %d frames at %d", c.path, bare.TotalSamples, bare.Bitrate,
				c.frames*uint64(c.perFrame), c.frames, tr.Bitrate)
		}
		// Tags around it are found, and an edit keeps every byte of the audio.
		tagged := slices.Concat(testfile.ID3v2(4, testfile.TextFrame(4, "TIT2", "Free")), data, testfile.ID3v1("V1", "", "", "", "", 255))
		edited := mustParseBytes(t, tagged)
		if got := edited.Properties().First(); got != tr || edited.Fields().Title != "Free" || nativeSize(edited, "ID3v1") != 128 {
			t.Errorf("%s between tags: %+v, title %q; want the file's own %+v and both tags read", c.path, got, edited.Fields().Title, tr)
		}
		plan, err := edited.Edit().Set(tag.Album, "Formats").Prepare()
		if err != nil {
			t.Fatalf("%s: %v", c.path, err)
		}
		out := applyToBytes(t, tagged, plan)
		if written := mustParseBytes(t, out); !bytes.Contains(out, data) || !essenceOf(t, out).Equal(essenceOf(t, data)) || written.Properties().First() != tr ||
			written.Fields().Album != "Formats" {
			t.Errorf("%s: the edit did not keep the audio, or the written file reads otherwise: %+v", c.path, written.Properties().First())
		}
	}
}

// A free-format file joined behind an ordinary one of its sample rate counts toward the length
// and the essence, and one of another sample rate is no part of the stream.
func TestMP3FreeFormatFileJoinedBehindAnother(t *testing.T) {
	notags, free, free22 := mp3Audio(t), readFixture(t, freeformatMP3), readFixture(t, freeformat22MP3)
	plain := mustParseBytes(t, notags).Properties().First().TotalSamples
	v1 := testfile.ID3v1("V1", "", "", "", "", 255)
	for name, c := range map[string]struct {
		data  []byte
		want  uint64
		audio int // the bytes of the MPEG audio
	}{
		"behind notags.mp3":            {slices.Concat(notags, free), plain + freeformatSamples, len(notags) + len(free)},
		"each file's tags kept":        {slices.Concat(ffmpegTag(), notags, v1, ffmpegTag(), free, v1), plain + freeformatSamples, len(notags) + 128 + len(ffmpegTag()) + len(free)},
		"ahead of notags.mp3":          {slices.Concat(free, notags), plain + freeformatSamples, len(notags) + len(free)},
		"between two":                  {slices.Concat(notags, free, notags), 2*plain + freeformatSamples, 2*len(notags) + len(free)},
		"twice":                        {slices.Concat(free, free), 2 * freeformatSamples, 2 * len(free)},
		"its frames alone behind it":   {slices.Concat(notags, free[653:]), plain + 40*1152, len(notags) + len(free) - 653},
		"one of another rate behind":   {slices.Concat(notags, free22), plain, len(notags)},
		"the MPEG-2 one twice":         {slices.Concat(free22, free22), 2 * freeformat22Samples, 2 * len(free22)},
		"the MPEG-2 one, frames alone": {slices.Concat(free22, free22[326:]), freeformat22Samples + 41*576, 2*len(free22) - 326},
	} {
		doc := mustParseBytes(t, c.data)
		if got := doc.Properties().First().TotalSamples; got != c.want {
			t.Errorf("%s: %d samples, want %d", name, got, c.want)
		}
		if n := nativeSize(doc, "MPEG audio"); n != c.audio {
			t.Errorf("%s: MPEG audio of %d bytes, want %d", name, n, c.audio)
		}
	}
}

// mp3Free8k is n free-format MPEG-2.5 Layer III frames at 8 kHz, mono, of 5760 bytes: the longest
// free-format frame looked for, as LAME 3.100 writes at 640 kbps. Their side information is zeros,
// their main data 0x55.
func mp3Free8k(n int) []byte {
	return bytes.Repeat(slices.Concat([]byte{0xFF, 0xE3, 0x08, 0xC0}, make([]byte, 9), bytes.Repeat([]byte{0x55}, 5747)), n)
}

// A free-format MP3 behind a leading tag whose declared size cannot be right reads as the clean
// stream does, as an ordinary one does (TestStreamBehindLeadingTagOfAWrongSize): the size runs past
// the end of the file or overstates inside it, the stream right behind the tag's frames or behind
// bytes no frame holds. The tag ends where its frames do, which is reported, and an edit keeps its
// frames in a tag of a true size and every byte behind them; bytes over the window a stream is
// looked for in go into a GEOB frame.
func TestMP3FreeFormatBehindATagOfAWrongSize(t *testing.T) {
	frames := slices.Concat(testfile.TextFrame(3, "TIT2", "Tag Title"), testfile.TextFrame(3, "TALB", "Tag Album"))
	tagBytes := testfile.ID3v2(3, frames)
	for _, s := range []struct {
		name string
		data []byte
	}{
		{"freeformat.mp3", readFixture(t, freeformatMP3)},
		{"freeformat22.mp3", readFixture(t, freeformat22MP3)},
		{"freeformat-crc.mp3", readFixture(t, freeformatCRCMP3)},
		{"frames that pad, no header", mp3FreeFrames(60, 653, true)},
		{"5760-byte frames at 8 kHz", mp3Free8k(30)},
	} {
		clean := mustParseBytes(t, s.data)
		essence := essenceOf(t, s.data)
		if clean.Properties().First().TotalSamples == 0 {
			t.Fatalf("setup: %s reads no samples alone", s.name)
		}
		for _, shape := range []struct {
			name string
			over int
		}{{"past the end", len(s.data) + 1000}, {"overstating inside the file", len(s.data) / 2}} {
			for _, gap := range []struct {
				name  string
				bytes []byte
			}{{"right behind", nil}, {"behind a gap", []byte("\x01\x02 bytes no frame holds \xfe")}} {
				t.Run(s.name+"/"+shape.name+"/"+gap.name, func(t *testing.T) {
					lead := declaring(tagBytes, shape.over+len(gap.bytes))
					src := slices.Concat(lead, gap.bytes, s.data)
					doc := mustParseBytes(t, src)
					if doc.Format() != wl.FormatMP3 || !reflect.DeepEqual(doc.Properties(), clean.Properties()) || !essenceOf(t, src).Equal(essence) {
						t.Fatalf("format %v, properties %+v; want MP3 read as the clean stream %+v, with its digest", doc.Format(), doc.Properties(), clean.Properties())
					}
					if e := leadingEntry(t, doc); e.Size != len(lead) || doc.Fields().Title != "Tag Title" || doc.Fields().Album != "Tag Album" {
						t.Errorf("leading tag %+v, fields %+v; want its %d bytes and its frames read", e, doc.Fields(), len(lead))
					}
					if countWarning(doc.Warnings(), wl.WarnMalformedTagEntry) != 1 || hasWarning(doc, wl.WarnLeadingBytes) != (gap.bytes != nil) {
						t.Errorf("warnings %v; want the declared size reported, and bytes ahead of the stream only behind a gap", doc.Warnings())
					}
					plan, err := doc.Edit().Set(tag.Artist, "Edited").Prepare(wl.WithVerifyEssence())
					if err != nil {
						t.Fatal(err)
					}
					edited := applyToBytes(t, src, plan)
					re := mustParseBytes(t, edited)
					if re.Format() != wl.FormatMP3 || !reflect.DeepEqual(re.Properties(), clean.Properties()) || !essenceOf(t, edited).Equal(essence) {
						t.Errorf("after the edit: format %v, properties %+v; want the clean stream's", re.Format(), re.Properties())
					}
					if f := re.Fields(); f.Title != "Tag Title" || !slices.Equal(f.Artists, []string{"Edited"}) || !bytes.HasSuffix(edited, src[len(lead):]) {
						t.Errorf("after the edit: fields %+v; want the tag's frames, the edit and every byte behind the frames", f)
					}
					if hasWarning(re, wl.WarnMalformedTagEntry) || planWarns(t, plan, wl.WarnMalformedTagEntryDropped) {
						t.Errorf("after the edit: warnings %v, plan warnings %v; want the tag written with a true size, nothing dropped", re.Warnings(), plan.Report().Warnings)
					}
				})
			}
		}
		t.Run(s.name+"/behind bytes over the window", func(t *testing.T) {
			junk := bytes.Repeat([]byte{0xA5}, 70<<10)
			editsWithTheBytesInAFrame(t, slices.Concat(declaring(tagBytes, len(junk)+len(s.data)/2), junk, s.data), s.data)
		})
	}
}

// utf16Text is s in UTF-16, little-endian behind a byte-order mark or big-endian, and its
// terminator where it has one.
func utf16Text(s string, big, terminated bool) []byte {
	var out []byte
	if !big {
		out = []byte{0xFF, 0xFE}
	}
	for _, u := range utf16.Encode([]rune(s)) {
		if big {
			out = append(out, byte(u>>8), byte(u))
		} else {
			out = append(out, byte(u), byte(u>>8))
		}
	}
	if terminated {
		out = append(out, 0, 0)
	}
	return out
}

// bmpImage is a 24-bit BMP of 40 by 40 pixels, its left half of one colour, red, green and blue.
func bmpImage(r, g, b byte) []byte {
	const w, h, row = 40, 40, 120
	data := make([]byte, row*h)
	for y := range h {
		for x := range w {
			c := []byte{b, g, r} // BMP stores blue, green, red
			if x >= w/2 {
				c = []byte{byte(x * 5), byte(y * 5), 77}
			}
			copy(data[y*row+3*x:], c)
		}
	}
	head := make([]byte, 54)
	copy(head, "BM")
	for _, f := range [][2]int{{2, 54 + len(data)}, {10, 54}, {14, 40}, {18, w}, {22, h}, {34, len(data)}} {
		binary.LittleEndian.PutUint32(head[f[0]:], uint32(f[1]))
	}
	head[26], head[28] = 1, 24
	return slices.Concat(head, data)
}

// Text and pixels in a tag's frames that spell free-format MPEG headers a frame apart start no
// stream there, so a tag of a wrong size is read whole ahead of the stream, as it was before
// free-format streams were looked for behind such a tag: UTF-16 strings led by a byte-order mark,
// empty or behind a newline as synced lyrics' lines are, spell Layer I headers; a replacement
// character or a fullwidth yen sign ahead of Latin text in big-endian UTF-16, Layer II; cyan pixels
// of an uncompressed picture, Layer I; a fullwidth macron ahead of Latin text and pixels of a blue of
// 0xFF, a green of 0xE3, 0xF3 or 0xFB and a red under 0x0C, Layer III frames whose side information
// breaks the standard's limits. A free-format stream is confirmed by frames of Layer III that hold
// side information within those limits, as LAME writes them, and where they state a CRC, only where
// it checks.
func TestTextAndPixelsInATagAreNoFreeFormatStream(t *testing.T) {
	lines := []string{
		"Twinkle, twinkle, little star", "How I wonder what you are", "Up above the world so high",
		"Like a diamond in the sky", "When the blazing sun is gone", "When he nothing shines upon",
		"Then you show your little light", "Twinkle, twinkle, all the night", "Then the traveller in the dark",
		"Thanks you for your tiny spark", "He could not see which way to go", "If you did not twinkle so",
		"In the dark blue sky you keep", "And often through my curtains peep", "For you never shut your eye",
		"Till the sun is in the sky",
	}
	syltLines := slices.Concat([]byte{1}, []byte("eng"), []byte{2, 1}, utf16Text("", false, true))
	syltEmpty := slices.Clone(syltLines)
	for i, l := range lines {
		syltLines = slices.Concat(syltLines, utf16Text("\n"+l, false, true), testfile.BE32(3000*(i+1)))
		if i < 6 {
			syltEmpty = slices.Concat(syltEmpty, utf16Text("", false, true), testfile.BE32(1000*(i+1)))
		}
	}
	var ipls []byte
	for range 4 {
		ipls = slices.Concat(ipls, utf16Text("", false, true), utf16Text("X", false, true))
	}
	empties := func(n int) []byte {
		return slices.Concat([]byte{1}, bytes.Repeat(utf16Text("", false, true), n), utf16Text("a", false, true))
	}
	replacement, yen := string(rune(0xFFFD)), string(rune(0xFFE5))
	macron := strings.Repeat(string(rune(0xFFE3))+"a, twinkle, twinkle, little star; ", 6)
	mojibake := strings.Repeat("Ol"+replacement+", se"+replacement+"or, ma"+replacement+"ana, cora"+replacement+"on y se"+replacement+"al; ", 8)
	var prices string
	for i := 1; i <= 12; i++ {
		prices += yen + strconv.Itoa(i) + "00 "
	}
	picture := func(img []byte) []byte { return slices.Concat([]byte{0}, []byte("image/bmp\x00"), []byte{3, 0}, img) }
	audio := mp3Audio(t)
	clean := essenceOf(t, audio)
	for _, c := range []struct {
		name  string
		major byte
		frame []byte
	}{
		{"synced lyrics, lines led by a newline, v2.3", 3, testfile.ID3Frame(3, "SYLT", syltLines)},
		{"synced lyrics, lines led by a newline, v2.4", 4, testfile.ID3Frame(4, "SYLT", syltLines)},
		{"synced lyrics, empty syllables", 3, testfile.ID3Frame(3, "SYLT", syltEmpty)},
		{"people with empty roles", 3, testfile.ID3Frame(3, "IPLS", slices.Concat([]byte{1}, ipls))},
		{"artists, empty values", 4, testfile.ID3Frame(4, "TPE1", empties(3))},
		{"user text, empty values", 4, testfile.ID3Frame(4, "TXXX", empties(4))},
		{"lyrics with replacement characters", 4, testfile.ID3Frame(4, "USLT", slices.Concat([]byte{2}, []byte("eng"), []byte{0, 0}, utf16Text(mojibake, true, false)))},
		{"a comment of yen prices", 4, testfile.ID3Frame(4, "COMM", slices.Concat([]byte{2}, []byte("eng"), []byte{0, 0}, utf16Text(prices, true, false)))},
		{"a picture of cyan pixels", 4, testfile.ID3Frame(4, "APIC", picture(bmpImage(0, 0xFF, 0xFF)))},
		{"a picture of a green of 0xFB and a blue of 0xFF", 4, testfile.ID3Frame(4, "APIC", picture(bmpImage(0, 0xFB, 0xFF)))},
		{"lyrics whose lines open with a fullwidth macron", 4, testfile.ID3Frame(4, "USLT", slices.Concat([]byte{2}, []byte("eng"), []byte{0, 0}, utf16Text(macron, true, false)))},
	} {
		for _, pad := range []int{0, 256} {
			tg := testfile.ID3v2(c.major, testfile.TextFrame(c.major, "TIT2", "Tag Title"), c.frame, make([]byte, pad))
			for name, over := range map[string]int{"past the end": len(audio) + 1000, "overstating inside the file": len(audio) / 2} {
				t.Run(fmt.Sprintf("%s/padding %d/%s", c.name, pad, name), func(t *testing.T) {
					src := slices.Concat(declaring(tg, over), audio)
					doc := mustParseBytes(t, src)
					if e := leadingEntry(t, doc); e.Size != len(tg) || doc.Fields().Title != "Tag Title" || !essenceOf(t, src).Equal(clean) {
						t.Errorf("leading tag %+v, title %q; want its %d bytes read and the clean digest", e, doc.Fields().Title, len(tg))
					}
				})
			}
		}
	}
	// Pictures of a blue of 0xFF, a green of 0xE3, 0xF3 or 0xFB and a red under 0x0C spell Layer III
	// headers a frame apart, rows apart too; their side information breaks the standard's limits.
	for _, g := range []byte{0xE3, 0xF3, 0xFB} {
		for r := range byte(0x0C) {
			tg := testfile.ID3v2(4, testfile.TextFrame(4, "TIT2", "Tag Title"), testfile.ID3Frame(4, "APIC", picture(bmpImage(r, g, 0xFF))))
			src := slices.Concat(declaring(tg, len(audio)+1000), audio)
			if e := leadingEntry(t, mustParseBytes(t, src)); e.Size != len(tg) || !essenceOf(t, src).Equal(clean) {
				t.Errorf("a picture of red %#x, green %#x, blue 0xff: leading tag %+v; want its %d bytes and the clean digest", r, g, e, len(tg))
			}
		}
	}
	// The same in a stray tag ahead of FLAC.
	flac := testfile.TaggedFLAC("x")
	tg := testfile.ID3v2(4, testfile.TextFrame(4, "TIT2", "Tag Title"), testfile.ID3Frame(4, "TPE1", empties(3)))
	if e := leadingEntry(t, mustParseBytes(t, slices.Concat(declaring(tg, len(flac)+1000), flac))); e.Size != len(tg) {
		t.Errorf("stray tag ahead of FLAC: leading tag %+v, want its %d bytes", e, len(tg))
	}
	// A file of such a tag alone, which declares more than the file holds: the parser's own scan takes
	// the first string for a frame, as a lone header, but no length is read from the strings, so the
	// file holds no measured audio, as before free-format frames were followed.
	for _, c := range []struct {
		name  string
		major byte
		frame []byte
	}{
		{"synced lyrics, empty syllables", 3, testfile.ID3Frame(3, "SYLT", syltEmpty)},
		{"artists, empty values", 4, testfile.ID3Frame(4, "TPE1", empties(3))},
	} {
		tg := testfile.ID3v2(c.major, testfile.TextFrame(c.major, "TIT2", "Tag Title"), c.frame)
		for _, tail := range []int{0, 200} {
			doc := mustParseBytes(t, slices.Concat(declaring(tg, tail+1000), make([]byte, tail)))
			if tr := doc.Properties().First(); tr.TotalSamples != 0 || tr.Duration != 0 || tr.Bitrate != 0 {
				t.Errorf("%s alone, %d bytes behind it: %+v, warnings %v; want no length read from the strings", c.name, tail, tr, doc.Warnings())
			}
		}
	}
}

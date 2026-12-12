package waxlabel_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	wl "github.com/colespringer/waxlabel"
	"github.com/colespringer/waxlabel/internal/testfile"
	"github.com/colespringer/waxlabel/tag"
	"github.com/colespringer/waxlabel/waxerr"
)

const (
	sampleWMA = "../testdata/sample.wma"
	notagsWMA = "../testdata/notags.wma"
	// lossless24WMA is the ll-44100-2ch-24 cell of WaxFlow's WMA Lossless corpus: Windows'
	// own encoder over a synthesized signal, copied here because ffmpeg cannot encode the
	// format at all. Format tag 0x0163, 44100 Hz stereo, wBitsPerSample 24, and 18 codec
	// extra bytes whose leading word repeats the depth.
	lossless24WMA = "../testdata/lossless24.wma"
)

// ASF synthesis. ffmpeg writes WMA, but not the WM/Picture descriptor or the Metadata Library
// records, so those shapes are built here.

// asfUTF16 encodes a NUL-terminated UTF-16LE string, the only text encoding ASF uses.
func asfUTF16(s string) []byte {
	b := make([]byte, 0, len(s)*2+2)
	for _, u := range utf16.Encode([]rune(s)) {
		b = binary.LittleEndian.AppendUint16(b, u)
	}
	return append(b, 0, 0)
}

// asfObject wraps a body in the 16-byte GUID and 64-bit size every ASF object carries.
func asfObject(guidHex string, body []byte) []byte {
	g, err := hexBytes(guidHex)
	if err != nil {
		panic(err)
	}
	out := append(slices.Clone(g), make([]byte, 8)...)
	binary.LittleEndian.PutUint64(out[16:24], uint64(len(body)+24))
	return append(out, body...)
}

func hexBytes(s string) ([]byte, error) {
	b := make([]byte, len(s)/2)
	for i := range b {
		var v int
		for j := range 2 {
			c := s[i*2+j]
			switch {
			case c >= '0' && c <= '9':
				v = v<<4 | int(c-'0')
			case c >= 'a' && c <= 'f':
				v = v<<4 | int(c-'a'+10)
			default:
				return nil, errors.New("bad hex")
			}
		}
		b[i] = byte(v)
	}
	return b, nil
}

// The on-disk GUID byte sequences, in the mixed-endian layout ASF stores them in.
const (
	guidHeaderHex      = "3026b2758e66cf11a6d900aa0062ce6c"
	guidFilePropsHex   = "a1dcab8c47a9cf118ee400c00c205365"
	guidStreamPropsHex = "9107dcb7b7a9cf118ee600c00c205365"
	guidHeaderExtHex   = "b503bf5f2ea9cf118ee300c00c205365"
	guidContentDescHex = "3326b2758e66cf11a6d900aa0062ce6c"
	guidExtContentHex  = "40a4d0d207e3d21197f000a0c95ea850"
	guidMetadataHex    = "eacbf8c5af5b77488467aa8c44fa4cca"
	guidLibraryHex     = "941c23449894d149a1411d134e457054"
	guidAudioMediaHex  = "409e69f84d5bcf11a8fd00805f5c442b"
	guidNoErrCorrHex   = "00000000000000000000000000000000"
	guidDataHex        = "3626b2758e66cf11a6d900aa0062ce6c"
	guidPaddingHex     = "74d40618dfca0945a4ba9aabcb96aae8"
)

// asfFileProperties builds a File Properties object with the given play duration and
// preroll, both of which a reader must combine to report a track length.
func asfFileProperties(play time.Duration, prerollMS uint64) []byte {
	b := make([]byte, 80)
	binary.LittleEndian.PutUint64(b[40:48], uint64(play/(100*time.Nanosecond)))
	binary.LittleEndian.PutUint64(b[56:64], prerollMS)
	binary.LittleEndian.PutUint32(b[76:80], 128000)
	return asfObject(guidFilePropsHex, b)
}

// asfStreamProperties builds an audio Stream Properties object carrying a WAVEFORMATEX
// with no codec extra bytes.
func asfStreamProperties(formatTag uint16, channels uint16, rate uint32, bits uint16) []byte {
	return asfStreamPropertiesRaw(asfWaveFormatEx(formatTag, channels, rate, bits, nil))
}

// asfWaveFormatEx builds a WAVEFORMATEX with cbSize declaring the codec extra bytes that follow it,
// where a codec's own configuration lives.
func asfWaveFormatEx(formatTag, channels uint16, rate uint32, bits uint16, extra []byte) []byte {
	w := make([]byte, 18)
	binary.LittleEndian.PutUint16(w[0:2], formatTag)
	binary.LittleEndian.PutUint16(w[2:4], channels)
	binary.LittleEndian.PutUint32(w[4:8], rate)
	binary.LittleEndian.PutUint32(w[8:12], rate*uint32(channels)*uint32(bits)/8)
	binary.LittleEndian.PutUint16(w[12:14], channels*bits/8)
	binary.LittleEndian.PutUint16(w[14:16], bits)
	binary.LittleEndian.PutUint16(w[16:18], uint16(len(extra)))
	return append(w, extra...)
}

// asfLosslessExtra is the 18-byte WMA Lossless codec configuration, whose leading word is the depth
// a decoder works at.
func asfLosslessExtra(depth uint16) []byte {
	b := make([]byte, 18)
	binary.LittleEndian.PutUint16(b[0:2], depth)
	binary.LittleEndian.PutUint32(b[2:6], 3) // channel mask: front left + front right
	binary.LittleEndian.PutUint16(b[14:16], 0x01A1)
	return b
}

// asfStreamPropertiesRaw wraps a whole WAVEFORMATEX, cbSize and any codec extra bytes included, in
// an audio Stream Properties object.
func asfStreamPropertiesRaw(w []byte) []byte {
	g, _ := hexBytes(guidAudioMediaHex)
	e, _ := hexBytes(guidNoErrCorrHex)
	b := append(slices.Clone(g), e...)
	b = append(b, make([]byte, 8)...) // time offset
	b = binary.LittleEndian.AppendUint32(b, uint32(len(w)))
	b = binary.LittleEndian.AppendUint32(b, 0) // error correction data length
	b = binary.LittleEndian.AppendUint16(b, 1) // flags: stream number 1
	b = binary.LittleEndian.AppendUint32(b, 0) // reserved
	return asfObject(guidStreamPropsHex, append(b, w...))
}

// asfContentDescription builds the five-field Content Description object.
func asfContentDescription(title, author, copyright, description, rating string) []byte {
	fields := [][]byte{asfUTF16(title), asfUTF16(author), asfUTF16(copyright), asfUTF16(description), asfUTF16(rating)}
	var b []byte
	for _, f := range fields {
		b = binary.LittleEndian.AppendUint16(b, uint16(len(f)))
	}
	for _, f := range fields {
		b = append(b, f...)
	}
	return asfObject(guidContentDescHex, b)
}

// asfDescriptor is one Extended Content Description entry.
type asfDescriptor struct {
	name      string
	valueType uint16
	value     []byte
}

func asfExtContentDescription(ds ...asfDescriptor) []byte {
	b := binary.LittleEndian.AppendUint16(nil, uint16(len(ds)))
	for _, d := range ds {
		n := asfUTF16(d.name)
		b = binary.LittleEndian.AppendUint16(b, uint16(len(n)))
		b = append(b, n...)
		b = binary.LittleEndian.AppendUint16(b, d.valueType)
		b = binary.LittleEndian.AppendUint16(b, uint16(len(d.value)))
		b = append(b, d.value...)
	}
	return asfObject(guidExtContentHex, b)
}

// asfHeaderExtension nests a Metadata object inside a Header Extension, the only
// place the Metadata and Metadata Library records can appear.
func asfHeaderExtension(ds ...asfDescriptor) []byte {
	return asfHeaderExtensionOf(asfMetadata(guidMetadataHex, ds...))
}

// asfMetadata builds a Metadata or Metadata Library object, as guidHex says, one record per
// descriptor: the two lay their records out alike.
func asfMetadata(guidHex string, ds ...asfDescriptor) []byte {
	recs := binary.LittleEndian.AppendUint16(nil, uint16(len(ds)))
	for _, d := range ds {
		n := asfUTF16(d.name)
		recs = binary.LittleEndian.AppendUint16(recs, 0) // reserved / language index
		recs = binary.LittleEndian.AppendUint16(recs, 1) // stream number
		recs = binary.LittleEndian.AppendUint16(recs, uint16(len(n)))
		recs = binary.LittleEndian.AppendUint16(recs, d.valueType)
		recs = binary.LittleEndian.AppendUint32(recs, uint32(len(d.value)))
		recs = append(recs, n...)
		recs = append(recs, d.value...)
	}
	return asfObject(guidHex, recs)
}

// asfHeaderExtensionOf nests objects in a Header Extension, behind a reserved GUID and word and the
// size of the objects.
func asfHeaderExtensionOf(objects ...[]byte) []byte {
	nested := slices.Concat(objects...)
	g, _ := hexBytes(guidNoErrCorrHex)
	b := append(slices.Clone(g), 6, 0) // reserved GUID + reserved word
	b = binary.LittleEndian.AppendUint32(b, uint32(len(nested)))
	return asfObject(guidHeaderExtHex, append(b, nested...))
}

// asfFile assembles a whole ASF file: the Header Object wrapping the given child
// objects, then a stub data region.
func asfFile(children ...[]byte) []byte {
	var body []byte
	for _, c := range children {
		body = append(body, c...)
	}
	g, _ := hexBytes(guidHeaderHex)
	head := append(slices.Clone(g), make([]byte, 14)...)
	binary.LittleEndian.PutUint64(head[16:24], uint64(30+len(body)))
	binary.LittleEndian.PutUint32(head[24:28], uint32(len(children)))
	head[28], head[29] = 0x01, 0x02
	return append(append(head, body...), make([]byte, 256)...)
}

// asfDataObject builds the Data Object that follows the header: a 16-byte File ID, the
// total packet count, two reserved bytes, then the media packets themselves.
func asfDataObject(packets []byte) []byte {
	b := make([]byte, 26)
	binary.LittleEndian.PutUint64(b[16:24], 1) // total data packets
	return asfObject(guidDataHex, append(b, packets...))
}

// asfFileWithData puts a real Data Object where asfFile leaves plain filler, so the file has an
// audio extent at all.
func asfFileWithData(data []byte, children ...[]byte) []byte {
	full := asfFile(children...)
	headerLen := int(binary.LittleEndian.Uint64(full[16:24]))
	return append(slices.Clone(full[:headerLen]), data...)
}

// asfCounted restates a file's Header Object child count.
func asfCounted(b []byte, count uint32) []byte {
	out := slices.Clone(b)
	binary.LittleEndian.PutUint32(out[24:28], count)
	return out
}

// nativeKinds lists the kinds of a document's native view, in order.
func nativeKinds(doc *wl.Document) []string {
	var kinds []string
	for _, e := range doc.Native().Describe() {
		kinds = append(kinds, e.Kind)
	}
	return kinds
}

// asfPictureValue builds a WM/Picture descriptor value: the type byte, the image
// length, a UTF-16LE MIME and description, then the bytes.
func asfPictureValue(picType byte, mime, desc string, data []byte) []byte {
	b := []byte{picType}
	b = binary.LittleEndian.AppendUint32(b, uint32(len(data)))
	b = append(b, asfUTF16(mime)...)
	b = append(b, asfUTF16(desc)...)
	return append(b, data...)
}

func TestWMAParse(t *testing.T) {
	doc := mustParseFile(t, sampleWMA)
	if doc.Format() != wl.FormatWMA {
		t.Fatalf("format = %v, want WMA", doc.Format())
	}
	tr := doc.Properties().First()
	if tr.Codec != "WMA v2" || tr.SampleRate != 44100 || tr.Channels != 2 {
		t.Errorf("track = %+v, want WMA v2 44100 Hz stereo", tr)
	}
	if tr.Duration <= 0 {
		t.Errorf("duration = %v, want > 0", tr.Duration)
	}
	if got := doc.Fields().Title; got != "Sample Title" {
		t.Errorf("title = %q", got)
	}
	if got := doc.Fields().RecordingDate; got != "2021" {
		t.Errorf("RecordingDate = %q, want 2021", got)
	}
}

// sample.wma's layout: its Data Object's packets start at 854, 3200 bytes each, 9 of them, playing
// 1500 ms.
const sampleWMAPackets, sampleWMAPacketLen = 854, 3200

// A WMA cut short, its Data Object running past the end of the file, reads the bytes the file holds
// as audio and the span of its whole packets as its length: from the first's first payload's
// presentation time to the last's plus its duration, as ffmpeg's muxer sends it (sample.wma's fifth
// ends 882 ms in, its fourth 696), rounded to the whole 2048-sample frames WMA v2 decodes. A cut
// inside the first packet holds none, and one of a variable packet size keeps the play duration.
// Each warns once; the whole file reads its play duration with no warning.
func TestWMACutReadsItsWholePackets(t *testing.T) {
	data := readFixture(t, sampleWMA)
	variable := slices.Clone(data)
	props, _ := hexBytes(guidFilePropsHex)
	at := bytes.Index(variable, props) + 24 + 68 // the minimum packet size
	binary.LittleEndian.PutUint32(variable[at:], sampleWMAPacketLen-1)
	for _, c := range []struct {
		name    string
		file    []byte
		at      int
		samples uint64
	}{
		{"at the end of the fifth packet", data, sampleWMAPackets + 5*sampleWMAPacketLen, 38912},
		{"at the end of the fourth packet", data, sampleWMAPackets + 4*sampleWMAPacketLen, 30720},
		{"inside the sixth packet", data, sampleWMAPackets + 5*sampleWMAPacketLen + 1000, 38912},
		{"inside the first packet", data, sampleWMAPackets + 1000, 0},
		{"a variable packet size", variable, sampleWMAPackets + 5*sampleWMAPacketLen, 66150},
		{"whole", data, len(data), 66150},
	} {
		t.Run(c.name, func(t *testing.T) {
			doc := mustParseBytes(t, c.file[:c.at])
			tr := doc.Properties().First()
			if want := time.Duration(c.samples) * time.Second / 44100; tr.TotalSamples != c.samples || tr.Duration != want {
				t.Errorf("TotalSamples %d, Duration %v; want %d, %v", tr.TotalSamples, tr.Duration, c.samples, want)
			}
			want := 1
			if c.at == len(data) {
				want = 0
			}
			if n := countWarnings(doc, wl.WarnTruncatedAudio); n != want || hasWarning(doc, wl.WarnNoAudioFrames) {
				t.Errorf("warnings %v, want %d truncated-audio, no no-audio", doc.Warnings(), want)
			}
			if got := nativeSize(doc, "data"); got != c.at-sampleWMAPackets {
				t.Errorf("native view %+v, want the %d bytes of packets the file holds", doc.Native().Describe(), c.at-sampleWMAPackets)
			}
		})
	}
}

// wmfShaped re-times sample.wma's packets as Windows Media Foundation sends them: at a peak rate,
// 100 ms apart, ahead of the times they present.
func wmfShaped(data []byte) []byte {
	out := slices.Clone(data)
	for k := 0; sampleWMAPackets+(k+1)*sampleWMAPacketLen <= len(out); k++ {
		at := sampleWMAPackets + k*sampleWMAPacketLen + 6 // past error correction, flags and padding length
		binary.LittleEndian.PutUint32(out[at:], uint32(k*100))
		binary.LittleEndian.PutUint16(out[at+4:], 100)
	}
	return out
}

// A cut file whose packets are sent ahead of their presentation ends at its last payload's
// presentation time plus the step to it: sample.wma's fifth packet holds 20 frames to 4029 ms, 929 ms
// in, its fourth 16 to 742 ms. Their send times and stated durations count for nothing.
func TestWMACutSentAhead(t *testing.T) {
	data := wmfShaped(readFixture(t, sampleWMA))
	for _, c := range []struct {
		packets int
		samples uint64
	}{{5, 40960}, {4, 32768}} {
		doc := mustParseBytes(t, data[:sampleWMAPackets+c.packets*sampleWMAPacketLen])
		tr := doc.Properties().First()
		if want := time.Duration(c.samples) * time.Second / 44100; tr.TotalSamples != c.samples || tr.Duration != want || countWarnings(doc, wl.WarnTruncatedAudio) != 1 {
			t.Errorf("%d packets: TotalSamples %d, Duration %v, warnings %v; want %d, %v, one truncated-audio",
				c.packets, tr.TotalSamples, tr.Duration, doc.Warnings(), c.samples, want)
		}
	}
}

// read-only contract: the refusal is the format sentinel (exit 3), not the unsupported-tag one,
// which is documented as "a tag exists that this version cannot model" and would misdescribe WMA.
func TestWMAWriteRefused(t *testing.T) {
	doc := mustParseFile(t, sampleWMA)
	if !doc.Capabilities().ReadOnly {
		t.Error("Capabilities().ReadOnly should be true for WMA")
	}
	_, err := doc.Edit().Set(tag.Title, "Nope").Prepare()
	if err == nil {
		t.Fatal("preparing an edit to a WMA file should fail")
	}
	if !errors.Is(err, waxerr.ErrUnsupportedFormat) {
		t.Errorf("err = %v, want ErrUnsupportedFormat", err)
	}
}

// The refusal sits after the no-op fast path, so a verbatim copy of a WMA still produces a whole
// file. Nothing rewrites a header, so a child count one short is copied as stored.
func TestWMAUnchangedCopyStillWorks(t *testing.T) {
	marked := asfFileWithData(asfDataObject(bytes.Repeat([]byte{0xA5}, 128)), asfFileProperties(time.Minute, 0),
		asfStreamProperties(0x0161, 2, 44100, 16), asfMarkers("", asfMarker{at: time.Second, desc: "One"}))
	for name, src := range map[string][]byte{
		"fixture":               readFixture(t, sampleWMA),
		"child count one short": asfCounted(marked, 2),
	} {
		t.Run(name, func(t *testing.T) {
			plan, err := mustParseBytes(t, src).Edit().Prepare()
			if err != nil {
				t.Fatalf("an unedited prepare must not be refused: %v", err)
			}
			if !plan.IsNoOp() {
				t.Error("an unedited WMA plan should be a no-op")
			}
			if out := applyToBytes(t, src, plan); !bytes.Equal(out, src) {
				t.Errorf("verbatim copy differs from the source (%d bytes vs %d)", len(out), len(src))
			}
		})
	}
}

// both tag objects at once, including the numeric descriptor types and the slash-pair split every
// codec shares.
func TestWMAContentDescriptionAndDescriptors(t *testing.T) {
	data := asfFile(
		asfFileProperties(3*time.Second, 500),
		asfStreamProperties(0x0161, 2, 44100, 16),
		asfContentDescription("The Title", "The Artist", "The Copyright", "The Comment", "5 stars"),
		asfExtContentDescription(
			asfDescriptor{"WM/AlbumTitle", 0, asfUTF16("The Album")},
			asfDescriptor{"WM/TrackNumber", 0, asfUTF16("4/9")},
			asfDescriptor{"WM/BeatsPerMinute", 3, binary.LittleEndian.AppendUint32(nil, 128)},
			asfDescriptor{"WM/Year", 5, binary.LittleEndian.AppendUint16(nil, 1999)},
			asfDescriptor{"AspectRatioX", 3, binary.LittleEndian.AppendUint32(nil, 1)},
		),
	)
	doc := mustParseBytes(t, data)
	f := doc.Fields()
	if f.Title != "The Title" || f.Artists[0] != "The Artist" || f.Album != "The Album" {
		t.Errorf("fields = %+v", f)
	}
	if got, _ := doc.Get(tag.Comment); len(got) != 1 || got[0] != "The Comment" {
		t.Errorf("COMMENT = %v, want the Description field", got)
	}
	if got, _ := doc.Get(tag.TrackNumber); !slices.Equal(got, []string{"4"}) {
		t.Errorf("TRACKNUMBER = %v, want the number half of 4/9", got)
	}
	if got, _ := doc.Get(tag.TrackTotal); !slices.Equal(got, []string{"9"}) {
		t.Errorf("TRACKTOTAL = %v, want 9", got)
	}
	if got, _ := doc.Get(tag.BPM); !slices.Equal(got, []string{"128"}) {
		t.Errorf("BPM = %v, want the DWORD rendered as decimal", got)
	}
	if got := doc.Fields().RecordingDate; got != "1999" {
		t.Errorf("RecordingDate = %q, want the WORD rendered as decimal", got)
	}
	// Stream bookkeeping is not metadata about the work and must not appear as a field.
	if _, ok := doc.Get(tag.Key("ASPECTRATIOX")); ok {
		t.Error("AspectRatioX leaked into the canonical set")
	}
	// Play duration includes the preroll, so the reported length is the difference.
	if got := doc.Properties().First().Duration; got != 2500*time.Millisecond {
		t.Errorf("duration = %v, want 2.5s (3s play minus 500ms preroll)", got)
	}
}

// ffmpeg family writes the Content Description fields and repeats them as descriptors. That is one
// value with two spellings, not a multi-valued field.
func TestWMADuplicateValueFolded(t *testing.T) {
	data := asfFile(
		asfStreamProperties(0x0161, 2, 44100, 16),
		asfContentDescription("Same", "", "", "", ""),
		asfExtContentDescription(asfDescriptor{"title", 0, asfUTF16("Same")}),
	)
	if got, _ := mustParseBytes(t, data).Get(tag.Title); !slices.Equal(got, []string{"Same"}) {
		t.Errorf("TITLE = %v, want one value", got)
	}

	// A disagreement still contributes both, so the conflict stays visible.
	data2 := asfFile(
		asfStreamProperties(0x0161, 2, 44100, 16),
		asfContentDescription("First", "", "", "", ""),
		asfExtContentDescription(asfDescriptor{"title", 0, asfUTF16("Second")}),
	)
	if got, _ := mustParseBytes(t, data2).Get(tag.Title); len(got) != 2 {
		t.Errorf("TITLE = %v, want both disagreeing values surfaced", got)
	}
}

// WM/Picture descriptor, including its role and description; which ASF stores and most other
// picture conventions do not.
func TestWMAPicture(t *testing.T) {
	png := testfile.PNG()
	data := asfFile(
		asfStreamProperties(0x0161, 2, 44100, 16),
		asfExtContentDescription(
			asfDescriptor{"WM/Picture", 1, asfPictureValue(3, "image/png", "Front art", png)},
			asfDescriptor{"WM/Picture", 1, asfPictureValue(4, "image/png", "", png)},
		),
	)
	pics := mustParseBytes(t, data).Pictures()
	if len(pics) != 2 {
		t.Fatalf("pictures = %d, want 2", len(pics))
	}
	if pics[0].Type != wl.PicFrontCover || pics[0].MIME != "image/png" || pics[0].Description != "Front art" {
		t.Errorf("first picture = %+v", pics[0])
	}
	if !bytes.Equal(pics[0].Data, png) {
		t.Error("the decoded image bytes do not match what was stored")
	}
	if pics[1].Type != wl.PicBackCover {
		t.Errorf("second picture type = %v, want back cover", pics[1].Type)
	}
}

// large cover is written into the Header Extension's Metadata objects rather than the Extended
// Content Description, whose value length is only 16 bits.
func TestWMAPictureInMetadataObject(t *testing.T) {
	png := testfile.PNG()
	data := asfFile(
		asfStreamProperties(0x0161, 2, 44100, 16),
		asfHeaderExtension(
			asfDescriptor{"WM/Picture", 1, asfPictureValue(3, "image/png", "", png)},
			asfDescriptor{"WM/AlbumTitle", 0, asfUTF16("Nested Album")},
		),
	)
	doc := mustParseBytes(t, data)
	if pics := doc.Pictures(); len(pics) != 1 || pics[0].Type != wl.PicFrontCover || !bytes.Equal(pics[0].Data, png) {
		t.Fatalf("pictures = %+v, want one front cover with the stored bytes", doc.Pictures())
	}
	if got := doc.Fields().Album; got != "Nested Album" {
		t.Errorf("album = %q, want the Metadata record read", got)
	}
}

// A bad cover is surfaced as a warning.
func TestWMAMalformedPictureWarns(t *testing.T) {
	data := asfFile(
		asfStreamProperties(0x0161, 2, 44100, 16),
		asfExtContentDescription(asfDescriptor{"WM/Picture", 1, []byte{3, 0, 0, 0, 0}}),
	)
	doc := mustParseBytes(t, data)
	if len(doc.Pictures()) != 0 {
		t.Errorf("pictures = %+v, want none decoded", doc.Pictures())
	}
	if !hasWarning(doc, wl.WarnInvalidPicture) {
		t.Error("expected an invalid-picture warning")
	}
}

// WMA is a family, and Pro/Lossless/Voice differ only in the decoder they need. A metadata reader
// must read all of them.
func TestWMACodecVariantsAllRead(t *testing.T) {
	for _, c := range []struct {
		tag  uint16
		name string
	}{
		{0x0160, "WMA v1"},
		{0x0161, "WMA v2"},
		{0x0162, "WMA Pro"},
		{0x0163, "WMA Lossless"},
		{0x000A, "WMA Voice"},
	} {
		data := asfFile(asfStreamProperties(c.tag, 2, 44100, 16), asfContentDescription("T", "", "", "", ""))
		doc := mustParseBytes(t, data)
		if got := doc.Properties().First().Codec; got != c.name {
			t.Errorf("format tag %#04x -> codec %q, want %q", c.tag, got, c.name)
		}
		// With no codec extra bytes there is nothing to read behind the structure, so every variant reports
		// the fixed field. Lossless included.
		if got := doc.Properties().First().BitsPerSample; got != 16 {
			t.Errorf("format tag %#04x -> bits per sample %d, want 16", c.tag, got)
		}
		if got := doc.Fields().Title; got != "T" {
			t.Errorf("format tag %#04x: title = %q", c.tag, got)
		}
	}
}

// For WMA Lossless the depth a decoder works at lives in the codec extra bytes, and an encoder can
// leave wBitsPerSample disagreeing. Only 16 and 24 count, the two depths the format defines; any
// other value is a misread, and the fixed field stands.
func TestWMALosslessDepthFromExtraBytes(t *testing.T) {
	lossless := asfWaveFormatEx(0x0163, 2, 44100, 16, asfLosslessExtra(24))
	for _, c := range []struct {
		name string
		w    []byte
		want int
	}{
		{"extra bytes correct the fixed field", lossless, 24},
		{"the two agree", asfWaveFormatEx(0x0163, 2, 44100, 24, asfLosslessExtra(24)), 24},
		{"no extra bytes", asfWaveFormatEx(0x0163, 2, 44100, 24, nil), 24},
		// cbSize declares 18 bytes that are not there: the structure is short, so nothing
		// behind it is read.
		{"cbSize overruns the structure", lossless[:28], 16},
		// The 10-byte configuration a WMA v2 stream carries, on the tag that carries it.
		// The rule is one tag's, so the bytes are never touched here.
		{"not lossless", asfWaveFormatEx(0x0161, 2, 44100, 16, make([]byte, 10)), 16},
		{"depth absent from the extra bytes", asfWaveFormatEx(0x0163, 2, 44100, 16, asfLosslessExtra(0)), 16},
		{"depth no decoder produces", asfWaveFormatEx(0x0163, 2, 44100, 16, asfLosslessExtra(32)), 16},
	} {
		t.Run(c.name, func(t *testing.T) {
			data := asfFile(asfStreamPropertiesRaw(c.w), asfContentDescription("T", "", "", "", ""))
			if got := mustParseBytes(t, data).Properties().First().BitsPerSample; got != c.want {
				t.Errorf("bits per sample = %d, want %d", got, c.want)
			}
		})
	}
}

// A Windows Media Lossless encode, with its wBitsPerSample patched to disagree with the codec extra
// bytes. The extra bytes must win: a decoder ignores the fixed field.
func TestWMALosslessFixtureDepth(t *testing.T) {
	src := readFixture(t, lossless24WMA)
	doc := mustParseBytes(t, src)
	tr := doc.Properties().First()
	if tr.Codec != "WMA Lossless" {
		t.Errorf("codec = %q, want WMA Lossless", tr.Codec)
	}
	if tr.SampleRate != 44100 || tr.Channels != 2 || tr.BitsPerSample != 24 {
		t.Errorf("track = %d Hz / %d ch / %d bit, want 44100/2/24", tr.SampleRate, tr.Channels, tr.BitsPerSample)
	}
	digest, err := doc.HashAudioEssence(context.Background(), wl.WithHashSource(wl.BytesSource(src)))
	if err != nil {
		t.Fatal(err)
	}
	if got := digest.String(); got != "sha256/asf-packets-v2:721bca220d3e17ae942a472ef6f45ac8347a1aaa54f4906a31bbd311a170fa90" {
		t.Errorf("digest = %s, want the v2 digest of the unchanged fixture", got)
	}

	// The WAVEFORMATEX, found by its tag, channel count and sample rate; a byte pattern that occurs
	// once in the fixture. wBitsPerSample is the word at offset 14.
	head := []byte{0x63, 0x01, 0x02, 0x00, 0x44, 0xAC, 0x00, 0x00}
	i := bytes.Index(src, head)
	if i < 0 || bytes.Contains(src[i+1:], head) {
		t.Fatalf("WAVEFORMATEX pattern found %d times, want exactly 1", bytes.Count(src, head))
	}
	patched := slices.Clone(src)
	binary.LittleEndian.PutUint16(patched[i+14:i+16], 16)
	if got := mustParseBytes(t, patched).Properties().First().BitsPerSample; got != 24 {
		t.Errorf("with wBitsPerSample patched to 16, bits per sample = %d, want 24", got)
	}

	// The fixed field is salted, so patching it moves the digest; the codec extra bytes the
	// depth comes from are not, so patching those leaves it unchanged.
	if essenceOf(t, patched).Equal(digest) {
		t.Error("patching wBitsPerSample left the digest unchanged: the salt dropped the stored field")
	}
	extra := slices.Clone(src)
	binary.LittleEndian.PutUint16(extra[i+18:i+20], 16) // the Lossless depth, behind cbSize
	if got := mustParseBytes(t, extra).Properties().First().BitsPerSample; got != 16 {
		t.Fatalf("patched extra bytes gave depth %d, want 16: the offset is not the depth word", got)
	}
	if !essenceOf(t, extra).Equal(digest) {
		t.Error("patching the codec extra bytes moved the digest: they leaked into the salt")
	}
}

// asfPatchU32 replaces the little-endian uint32 at off, first checking it holds want, so a
// change to the builders fails the test instead of patching a stale offset.
func asfPatchU32(t *testing.T, b []byte, off int, want, set uint32) []byte {
	t.Helper()
	if got := binary.LittleEndian.Uint32(b[off : off+4]); got != want {
		t.Fatalf("offset %d holds %d, want %d: the ASF builders moved", off, got, want)
	}
	out := slices.Clone(b)
	binary.LittleEndian.PutUint32(out[off:off+4], set)
	return out
}

// Every declared length inside the header is an unvalidated uint32 the reader turns into an int. On
// a 32-bit build a value near 2 GiB overflows a "base + length" bounds check to a negative number
// that passes and then panics on the slice, so each check compares against the bytes that remain.
func TestWMAOverlongLengthsRejected(t *testing.T) {
	const nearMaxInt32 = 0x7FFFFFFF
	// Every ASF object opens with a 16-byte GUID and an 8-byte size.
	const objectHeader = 16 + 8

	// A Stream Properties body carries the type-specific data length 40 bytes in, ahead of
	// the WAVEFORMATEX the builder puts there.
	props := asfStreamPropertiesRaw(asfWaveFormatEx(0x0161, 2, 44100, 16, nil))
	overlongProps := asfPatchU32(t, props, objectHeader+40, 18, nearMaxInt32)

	// A Header Extension body is a reserved GUID, a reserved word, then the size of the
	// nested objects; the Metadata record inside it declares its own value length after the
	// record count and four 16-bit fields.
	ext := asfHeaderExtension(asfDescriptor{"WM/AlbumTitle", 0, asfUTF16("Album")})
	const extDataLenAt = objectHeader + 16 + 2
	const metaValueLenAt = extDataLenAt + 4 + objectHeader + 2 + 8
	overlongRecord := asfPatchU32(t, ext, metaValueLenAt, uint32(len(asfUTF16("Album"))), nearMaxInt32)

	// The stream description is dropped whole, since its length is what says where the
	// WAVEFORMATEX ends.
	t.Run("stream properties type length", func(t *testing.T) {
		doc := mustParseBytes(t, asfFile(overlongProps, asfContentDescription("T", "", "", "", "")))
		if got := doc.Properties().Tracks; len(got) != 0 {
			t.Errorf("tracks = %v, want none: the WAVEFORMATEX was never readable", got)
		}
		if got := doc.Fields().Title; got != "T" {
			t.Errorf("title = %q, want T: the rest of the header must still read", got)
		}
	})
	// A record whose value runs past the object ends the walk, so the descriptor is gone.
	t.Run("metadata record value length", func(t *testing.T) {
		doc := mustParseBytes(t, asfFile(overlongRecord))
		if got := doc.Fields().Album; got != "" {
			t.Errorf("album = %q, want none: the record declares a value it does not hold", got)
		}
	})
}

// Data Object's declared length is what bounds the audio extent, and it is an unvalidated uint64. One
// past the end of the file, however far, is a cut: the extent is the bytes the file holds, which hash
// as the whole object does, and the file warns. One past the int64 range leaves the extent unknown.
func TestWMADataObjectLengthPastTheFile(t *testing.T) {
	props := asfStreamProperties(0x0161, 2, 44100, 16)
	good := asfFileWithData(asfDataObject(bytes.Repeat([]byte{0xA5}, 128)), props)
	hash := func(t *testing.T, b []byte) (wl.AudioDigest, error) {
		t.Helper()
		return mustParseBytes(t, b).HashAudioEssence(context.Background(), wl.WithHashSource(wl.BytesSource(b)))
	}
	want, err := hash(t, good)
	if err != nil {
		t.Fatalf("a well-formed Data Object should hash: %v", err)
	}

	// The object's size field sits 16 bytes into it, which begins where the header ends.
	sizeAt := int(binary.LittleEndian.Uint64(good[16:24])) + 16
	if got := binary.LittleEndian.Uint64(good[sizeAt : sizeAt+8]); got != uint64(len(good)-(sizeAt-16)) {
		t.Fatalf("offset %d holds %d, want the Data Object's own length: the builders moved", sizeAt, got)
	}
	overlong := slices.Clone(good)
	binary.LittleEndian.PutUint64(overlong[sizeAt:sizeAt+8], math.MaxInt64-1)
	if got, err := hash(t, overlong); err != nil || !got.Equal(want) || !hasWarning(mustParseBytes(t, overlong), wl.WarnTruncatedAudio) {
		t.Errorf("hash %v, err %v; want the bytes the file holds hashed, and truncated-audio", got, err)
	}

	binary.LittleEndian.PutUint64(overlong[sizeAt:sizeAt+8], math.MaxUint64)
	_, err = hash(t, overlong)
	if !errors.Is(err, waxerr.ErrInvalidData) {
		t.Fatalf("err = %v, want ErrInvalidData", err)
	}
	if !strings.Contains(err.Error(), "no audio essence") {
		t.Errorf("err = %v, want the no-audio-essence refusal: an unreadable length leaves the extent unknown", err)
	}
}

func TestWMATruncatedHeaderRejected(t *testing.T) {
	g, _ := hexBytes(guidHeaderHex)
	_, err := wl.Parse(context.Background(), wl.BytesSource(append(g, 0, 0, 0)))
	if !errors.Is(err, waxerr.ErrInvalidData) {
		t.Errorf("err = %v, want ErrInvalidData", err)
	}
}

// The Header Object's children are walked by its size, whatever its child count says: a count one
// short loses none of them, whichever is last, and neither does a count of zero or too large.
func TestWMAHeaderChildrenWalkedBySize(t *testing.T) {
	marker := asfMarkers("", asfMarker{at: 3 * time.Second, desc: "One"}, asfMarker{at: 33 * time.Second, desc: "Two"})
	stream := asfStreamProperties(0x0161, 2, 44100, 16)
	ext := asfExtContentDescription(asfDescriptor{"WM/AlbumTitle", 0, asfUTF16("The Album")})
	const n = 4 // File Properties, then each case's three
	for _, c := range []struct {
		last     string
		children [][]byte
	}{
		{"Marker", [][]byte{stream, ext, marker}},
		{"Stream Properties", [][]byte{ext, marker, stream}},
		{"Extended Content Description", [][]byte{marker, stream, ext}},
	} {
		file := asfFile(append([][]byte{asfFileProperties(time.Minute+3*time.Second, 3000)}, c.children...)...)
		for _, cnt := range []struct {
			name  string
			count uint32
		}{{"one short", n - 1}, {"zero", 0}, {"one too many", n + 1}, {"the largest", math.MaxUint32}} {
			t.Run(c.last+" last, count "+cnt.name, func(t *testing.T) {
				doc := mustParseBytes(t, asfCounted(file, cnt.count))
				if got := doc.Fields().Album; got != "The Album" {
					t.Errorf("album = %q, want The Album", got)
				}
				if chs := doc.Chapters(); len(chs) != 2 || chs[1].Start != 30*time.Second || chs[1].Title != "Two" {
					t.Errorf("chapters = %+v, want two, the second at 30s titled Two", chs)
				}
				if tr := doc.Properties().First(); tr.Codec != "WMA v2" || tr.SampleRate != 44100 || tr.Channels != 2 {
					t.Errorf("track = %+v, want WMA v2 44100 Hz stereo", tr)
				}
				if kinds := nativeKinds(doc); len(kinds) != n+1 || kinds[n-1] != c.last {
					t.Errorf("native view = %v, want the %d children, %s last, then the data", kinds, n, c.last)
				}
			})
		}
	}
}

// A header size past the end of the file is read up to a fixed window, which reaches the Data
// Object. The walk stops there whatever the child count, and whether the window holds the whole
// Data Object or it declares a size past the file: the Data Object is never a header child, so it
// is not listed or reported as damage in the header.
func TestWMAHeaderSizePastTheFileStopsAtTheData(t *testing.T) {
	fits := asfFileWithData(asfDataObject(bytes.Repeat([]byte{0xA5}, 128)),
		asfFileProperties(time.Second, 0), asfStreamProperties(0x0161, 2, 44100, 16), asfContentDescription("The Title", "", "", "", ""))
	dataAt := int(binary.LittleEndian.Uint64(fits[16:24]))
	binary.LittleEndian.PutUint64(fits[16:24], uint64(len(fits))+1)
	past := slices.Clone(fits)
	binary.LittleEndian.PutUint64(past[dataAt+16:], math.MaxUint64)
	for _, c := range []struct {
		name string
		data []byte
	}{{"a Data Object the window holds", fits}, {"a Data Object size past the file", past}} {
		for _, count := range []uint32{3, 0} {
			t.Run(fmt.Sprintf("%s, count %d", c.name, count), func(t *testing.T) {
				doc := mustParseBytes(t, asfCounted(c.data, count))
				if want, kinds := []string{"File Properties", "Stream Properties", "Content Description", "data"}, nativeKinds(doc); !slices.Equal(kinds, want) {
					t.Errorf("native view = %v, want %v", kinds, want)
				}
				if got := doc.Fields().Title; got != "The Title" {
					t.Errorf("title = %q, want The Title", got)
				}
				if hasWarning(doc, wl.WarnMalformedTagEntry) {
					t.Errorf("warnings = %+v, want no damage reported", doc.Warnings())
				}
			})
		}
	}
}

// A Header Extension's nested objects are walked to its own end by their sizes. The size it declares
// for them is not read, as ffmpeg does not read it, so a size short of them or past them loses no
// record and is not damage.
func TestWMAHeaderExtensionDataSizeNotRead(t *testing.T) {
	ext := asfHeaderExtension(asfDescriptor{"WM/AlbumTitle", 0, asfUTF16("The Album")})
	const sizeAt = 24 + 16 + 2 // past the object header and the reserved GUID and word
	nested := uint32(len(ext) - (sizeAt + 4))
	for _, size := range []uint32{0, 10, 0x7FFFFFFF} {
		t.Run(fmt.Sprintf("size %d", size), func(t *testing.T) {
			doc := mustParseBytes(t, asfFile(asfFileProperties(time.Second, 0), asfPatchU32(t, ext, sizeAt, nested, size)))
			if got := doc.Fields().Album; got != "The Album" {
				t.Errorf("album = %q, want The Album", got)
			}
			if hasWarning(doc, wl.WarnMalformedTagEntry) {
				t.Errorf("warnings = %+v, want no damage reported", doc.Warnings())
			}
		})
	}
}

// Bytes no object could be read from are one warning for each kind of object holding them, their
// counts summed over the parse however many objects hold them. A Header Extension too short for the
// 22 bytes ahead of its objects counts all of its body.
func TestWMAObjectDamageWarnsOncePerKind(t *testing.T) {
	const n = 1000
	stray := asfHeaderExtensionOf([]byte{0}) // one byte that is no object
	short := asfObject(guidHeaderExtHex, make([]byte, 10))
	doc := mustParseBytes(t, asfFile(bytes.Repeat(stray, n), short, make([]byte, 5)))
	var damage []string
	for _, w := range doc.Warnings() {
		if w.Code == wl.WarnMalformedTagEntry {
			damage = append(damage, w.Message)
		}
	}
	want := []string{
		"5 byte(s) of the Header Object could not be read as objects",
		fmt.Sprintf("%d byte(s) of the Header Extension Object could not be read as objects", n+10),
	}
	if !slices.Equal(damage, want) {
		t.Errorf("%d malformed-tag-entry warnings, the first %q; want %q", len(damage), damage[:min(len(damage), 2)], want)
	}
}

// A child whose size runs past the end of its parent, or is under its own 24-byte prefix, ends the
// walk with a warning, as do bytes too few for a prefix: the children before it are read, and
// neither it nor any after it. A Header Extension's children are walked the same way.
func TestWMAHeaderChildOverrunEndsTheWalk(t *testing.T) {
	props, desc := asfFileProperties(time.Second, 0), asfContentDescription("The Title", "", "", "", "")
	ext := asfExtContentDescription(asfDescriptor{"WM/AlbumTitle", 0, asfUTF16("The Album")})
	stream := asfStreamProperties(0x0161, 2, 44100, 16)
	file := asfFile(props, desc, ext, stream)
	headerLen := int(binary.LittleEndian.Uint64(file[16:24]))
	extSized := func(size uint64) []byte {
		b := slices.Clone(file)
		binary.LittleEndian.PutUint64(b[30+len(props)+len(desc)+16:], size)
		return b
	}
	// The Metadata object of a Header Extension follows the extension's object header, reserved GUID
	// and word, and nested size: 46 bytes.
	nested := asfHeaderExtension(asfDescriptor{"WM/AlbumTitle", 0, asfUTF16("The Album")})
	binary.LittleEndian.PutUint64(nested[46+16:], uint64(len(nested)-46+1))
	for _, c := range []struct {
		name   string
		data   []byte
		kinds  []string // the native view, short of its data row
		album  string
		parent string // the object whose walk stops
		unread int    // the bytes it leaves
	}{
		{"cut by the end of the file", file[:headerLen-10], []string{"File Properties", "Content Description", "Extended Content Description"},
			"The Album", "Header", len(stream) - 10},
		{"a size past the header", extSized(uint64(len(ext) + len(stream) + 1)), []string{"File Properties", "Content Description"},
			"", "Header", len(ext) + len(stream)},
		{"a size under the prefix", extSized(23), []string{"File Properties", "Content Description"},
			"", "Header", len(ext) + len(stream)},
		{"bytes too few for a prefix", asfFile(props, desc, ext, stream, make([]byte, 10)), []string{"File Properties", "Content Description", "Extended Content Description", "Stream Properties"},
			"The Album", "Header", 10},
		{"a Header Extension child past its parent", asfFile(props, desc, nested, stream), []string{"File Properties", "Content Description", "Header Extension", "Stream Properties"},
			"", "Header Extension", len(nested) - 46},
	} {
		t.Run(c.name, func(t *testing.T) {
			doc := mustParseBytes(t, c.data)
			if kinds, want := nativeKinds(doc), append(c.kinds, "data"); !slices.Equal(kinds, want) {
				t.Errorf("native view = %v, want %v", kinds, want)
			}
			if f := doc.Fields(); f.Title != "The Title" || f.Album != c.album {
				t.Errorf("title %q, album %q; want The Title, %q", f.Title, f.Album, c.album)
			}
			var damage []string
			for _, w := range doc.Warnings() {
				if w.Code == wl.WarnMalformedTagEntry {
					damage = append(damage, w.Message)
				}
			}
			if want := fmt.Sprintf("%d byte(s) of the %s Object could not be read as objects", c.unread, c.parent); !slices.Equal(damage, []string{want}) {
				t.Errorf("malformed-tag-entry warnings = %q, want [%q]", damage, want)
			}
		})
	}
}

// asf-packets-v2 salt is the WAVEFORMATEX as stored, so two streams over identical packets whose
// byte rates differ by exactly 65536, which the v1 salt's 16-bit field could not tell apart, or
// whose block aligns differ, which v1 never hashed, get different digests, while identical
// structures agree.
func TestWMADigestSaltCarriesByteRateAndBlockAlign(t *testing.T) {
	t.Parallel()
	packets := asfDataObject(bytes.Repeat([]byte{0xA5}, 128))
	// The builder derives the byte rate and block align from PCM geometry, which Lossless
	// does not follow, so both are set outright.
	wave := func(byteRate uint32, blockAlign uint16) []byte {
		w := asfWaveFormatEx(0x0163, 2, 44100, 24, asfLosslessExtra(24))
		binary.LittleEndian.PutUint32(w[8:12], byteRate)
		binary.LittleEndian.PutUint16(w[12:14], blockAlign)
		return w
	}
	digest := func(byteRate uint32, blockAlign uint16) wl.AudioDigest {
		return essenceOf(t, asfFileWithData(packets, asfStreamPropertiesRaw(wave(byteRate, blockAlign))))
	}
	ref := digest(144000, 13375)
	if ref.ExtentVersion != "asf-packets-v2" {
		t.Fatalf("extent = %q, want asf-packets-v2", ref.ExtentVersion)
	}
	if !ref.Equal(digest(144000, 13375)) {
		t.Error("identical structures over identical packets must hash alike")
	}
	if ref.Equal(digest(144000+65536, 13375)) {
		t.Error("byte rates 65536 apart hashed alike: the salt narrowed the field to 16 bits")
	}
	if ref.Equal(digest(144000, 13376)) {
		t.Error("block aligns one apart hashed alike: the salt left the field out")
	}
}

// asfUTF16Raw encodes s as UTF-16LE with no terminator, for a string whose own NULs are the test.
func asfUTF16Raw(s string) []byte {
	b := asfUTF16(s)
	return b[:len(b)-2]
}

// asfContentDescriptionRaw builds a Content Description from five fields already encoded.
func asfContentDescriptionRaw(fields ...[]byte) []byte {
	var b []byte
	for _, f := range fields {
		b = binary.LittleEndian.AppendUint16(b, uint16(len(f)))
	}
	return asfObject(guidContentDescHex, append(b, slices.Concat(fields...)...))
}

// A string is read up to its first NUL, as Windows reads it: a value, a descriptor name, a marker
// description. Text behind the NUL is reported; NUL padding is not.
func TestWMATextStopsAtTheFirstNUL(t *testing.T) {
	data := asfFile(
		asfFileProperties(3*time.Second, 0),
		asfStreamProperties(0x0161, 2, 44100, 16),
		asfContentDescriptionRaw(asfUTF16Raw("Ti\x00tle"), asfUTF16("Padded\x00\x00"), asfUTF16(""), asfUTF16(""), asfUTF16("5\x00stars")),
		asfExtContentDescription(
			asfDescriptor{"WM/Genre", 0, asfUTF16("Rock\x00Pop")},
			asfDescriptor{"WM/Composer\x00junk", 0, asfUTF16("The Composer")},
			asfDescriptor{"WM/AlbumTitle", 0, asfUTF16("The Album")},
			asfDescriptor{"WM/EncodingTime", 0, asfUTF16("1\x002")}, // a name no key reads
		),
		asfHeaderExtension(asfDescriptor{"WM/Mood\x00x", 0, asfUTF16("Calm\x00er")}),
		asfMarkers("", asfMarker{at: time.Second, desc: "Intro\x00hidden"}),
	)
	doc := mustParseBytes(t, data)
	for key, want := range map[tag.Key]string{
		tag.Title: "Ti", tag.Artist: "Padded", tag.Genre: "Rock", tag.Composer: "The Composer",
		tag.Album: "The Album", "MOOD": "Calm",
	} {
		if got, _ := doc.Get(key); !slices.Equal(got, []string{want}) {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
	tags := doc.Tags()
	for _, k := range tags.Keys() {
		vals, _ := tags.Get(k)
		for _, v := range vals {
			if strings.ContainsRune(v, 0) {
				t.Errorf("%s = %q holds a NUL", k, v)
			}
		}
	}
	if chs := doc.Chapters(); len(chs) != 1 || chs[0].Title != "Intro" {
		t.Errorf("chapters = %+v, want one titled Intro", chs)
	}

	var cut []wl.Warning
	for _, w := range doc.Warnings() {
		if w.Code == wl.WarnMalformedTagEntry {
			cut = append(cut, w)
		}
	}
	if len(cut) != 2 {
		t.Fatalf("warnings = %+v, want one for the descriptors and one for the marker", doc.Warnings())
	}
	// Title, Rating, WM/Genre's value, WM/Composer's name, WM/EncodingTime's value, and WM/Mood's
	// name and value.
	if !strings.Contains(cut[0].Message, "7 descriptor name(s) or value(s)") {
		t.Errorf("message = %q, want the seven cut texts counted", cut[0].Message)
	}
	if want := []tag.Key{tag.Title, tag.Genre, tag.Composer, "MOOD"}; !slices.Equal(cut[0].Keys, want) {
		t.Errorf("keys = %v, want %v", cut[0].Keys, want)
	}
	if !strings.Contains(cut[1].Message, "1 marker description(s)") {
		t.Errorf("message = %q, want the marker description counted", cut[1].Message)
	}
}

// A file whose strings end in their terminators, as every writer leaves them, raises no warning.
func TestWMATerminatedTextIsNotCut(t *testing.T) {
	for _, path := range []string{sampleWMA, notagsWMA, lossless24WMA} {
		if hasWarning(mustParseFile(t, path), wl.WarnMalformedTagEntry) {
			t.Errorf("%s: malformed-tag-entry on a well-formed file", path)
		}
	}
	if hasWarning(mustParseBytes(t, asfMarked()), wl.WarnMalformedTagEntry) {
		t.Error("malformed-tag-entry on markers whose descriptions end in their terminators")
	}
}

// WM/IsCompilation reads as COMPILATION, a BOOL or the text taggers write.
func TestWMAIsCompilation(t *testing.T) {
	for name, c := range map[string]struct {
		d    asfDescriptor
		want string
	}{
		"bool true":  {asfDescriptor{"WM/IsCompilation", 2, binary.LittleEndian.AppendUint32(nil, 1)}, "1"},
		"bool false": {asfDescriptor{"WM/IsCompilation", 2, binary.LittleEndian.AppendUint32(nil, 0)}, "0"},
		"text":       {asfDescriptor{"wm/iscompilation", 0, asfUTF16("1")}, "1"},
	} {
		data := asfFile(asfFileProperties(time.Second, 0), asfStreamProperties(0x0161, 2, 44100, 16), asfExtContentDescription(c.d))
		if got, _ := mustParseBytes(t, data).Get(tag.Compilation); !slices.Equal(got, []string{c.want}) {
			t.Errorf("%s: COMPILATION = %q, want %q", name, got, c.want)
		}
	}
}

// A Header Object larger than the allocation limit is refused, never read in part.
func TestWMAHeaderOverTheLimitRefused(t *testing.T) {
	data := asfFile(
		asfFileProperties(time.Second, 0),
		asfStreamProperties(0x0161, 2, 44100, 16),
		asfExtContentDescription(asfDescriptor{"WM/Lyrics", 0, asfUTF16(strings.Repeat("la ", 5000))}),
		asfContentDescription("Behind The Limit", "", "", "", ""),
	)
	headerLen := int64(binary.LittleEndian.Uint64(data[16:24]))
	_, err := wl.Parse(context.Background(), wl.BytesSource(data), wl.WithLimits(wl.Limits{MaxAllocBytes: headerLen - 1}))
	if !errors.Is(err, waxerr.ErrSizeTooLarge) {
		t.Errorf("limit one under the header: err = %v, want ErrSizeTooLarge", err)
	}
	if got := mustParseLimited(t, data, wl.Limits{MaxAllocBytes: headerLen}).Fields().Title; got != "Behind The Limit" {
		t.Errorf("limit at the header: title = %q, want the whole header read", got)
	}
}

// Descriptors and Metadata records past the element limit are not read, with a warning, as markers
// are. Their counts are 16-bit, below the default limit, so the limit is lowered.
func TestWMADescriptorElementCap(t *testing.T) {
	ds := []asfDescriptor{
		{"WM/AlbumTitle", 0, asfUTF16("The Album")},
		{"WM/Genre", 0, asfUTF16("Rock")},
		{"WM/Composer", 0, asfUTF16("The Composer")},
	}
	for _, c := range []struct {
		object, elements string
		child            []byte
	}{
		{"Extended Content Description", "descriptors", asfExtContentDescription(ds...)},
		{"Metadata", "records", asfHeaderExtension(ds...)},
		{"Metadata Library", "records", asfHeaderExtensionOf(asfMetadata(guidLibraryHex, ds...))},
	} {
		t.Run(c.object, func(t *testing.T) {
			doc := mustParseLimited(t, asfFile(asfStreamProperties(0x0161, 2, 44100, 16), c.child), wl.Limits{MaxElements: 2})
			if f := doc.Fields(); f.Album != "The Album" || !slices.Equal(f.Genres, []string{"Rock"}) || len(f.Composers) != 0 {
				t.Errorf("album %q, genres %v, composers %v; want the first two read and the third not", f.Album, f.Genres, f.Composers)
			}
			var capped []string
			for _, w := range doc.Warnings() {
				if w.Code == wl.WarnElementCap {
					capped = append(capped, w.Message)
				}
			}
			want := "the " + c.object + " Object has more " + c.elements + " than the element limit allows; the rest are not read"
			if !slices.Equal(capped, []string{want}) {
				t.Errorf("element-cap warnings = %q, want [%q]", capped, want)
			}
		})
	}
}

// The walks of the Header Object's children and of a Header Extension's stop at the element limit
// with a warning, as the reader's other walks do.
func TestWMAHeaderObjectElementCap(t *testing.T) {
	pad := asfObject(guidPaddingHex, nil)
	album := asfDescriptor{"WM/AlbumTitle", 0, asfUTF16("The Album")}
	for _, c := range []struct {
		parent string
		data   []byte
		kinds  []string
	}{
		{"Header", asfFile(asfFileProperties(time.Second, 0), pad, asfExtContentDescription(album)), []string{"File Properties", "header object", "data"}},
		{"Header Extension", asfFile(asfHeaderExtensionOf(pad, pad, asfMetadata(guidMetadataHex, album))), []string{"Header Extension", "data"}},
	} {
		t.Run(c.parent, func(t *testing.T) {
			doc := mustParseLimited(t, c.data, wl.Limits{MaxElements: 2})
			if got := doc.Fields().Album; got != "" {
				t.Errorf("album = %q, want the object past the limit unread", got)
			}
			if kinds := nativeKinds(doc); !slices.Equal(kinds, c.kinds) {
				t.Errorf("native view = %v, want %v", kinds, c.kinds)
			}
			var capped []string
			for _, w := range doc.Warnings() {
				if w.Code == wl.WarnElementCap {
					capped = append(capped, w.Message)
				}
			}
			if want := "the " + c.parent + " Object has more objects than the element limit allows; the rest are not read"; !slices.Equal(capped, []string{want}) {
				t.Errorf("element-cap warnings = %q, want [%q]", capped, want)
			}
		})
	}
}

// A header packed with empty Padding Objects, at the default limits, takes memory for its own bytes
// and for each child it keeps up to the element limit, and none for an object past the limit or one
// nested in a Header Extension.
func TestWMAHeaderFloodMemoryIsBounded(t *testing.T) {
	const limit = 100000 // the default element limit
	pad := asfObject(guidPaddingHex, nil)
	for _, c := range []struct {
		name         string
		build        func(n int) []byte
		small, large int
	}{
		{"padding objects", func(n int) []byte { return asfFile(bytes.Repeat(pad, n)) }, 2 * limit, 8 * limit},
		{"Header Extensions of padding objects", func(n int) []byte {
			return asfFile(bytes.Repeat(asfHeaderExtensionOf(bytes.Repeat(pad, limit/2)), n))
		}, 4, 16},
	} {
		t.Run(c.name, func(t *testing.T) {
			small, large := c.build(c.small), c.build(c.large)
			grown, header := int64(parseAllocs(t, large))-int64(parseAllocs(t, small)), int64(len(large)-len(small))
			if grown > 2*header {
				t.Errorf("%d more header bytes allocate %d more bytes, want at most twice as many", header, grown)
			}
		})
	}
}

// parseAllocs is the bytes a parse of data allocates.
func parseAllocs(t *testing.T, data []byte) uint64 {
	t.Helper()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, err := wl.Parse(context.Background(), wl.BytesSource(data))
	runtime.ReadMemStats(&after)
	if err != nil {
		t.Fatal(err)
	}
	return after.TotalAlloc - before.TotalAlloc
}

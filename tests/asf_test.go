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
	"github.com/colespringer/waxlabel/internal/core"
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
	// windowsWMA is Media Foundation's WMA 8 (v2) encoder over a synthesized chirp, from WaxFlow's
	// ASF fixtures, copied here because ffmpeg cannot write the bit reservoir, under which a
	// superframe holds several frames and the last runs on into the next one.
	windowsWMA = "../testdata/windows-v2.wma"
	// proWMA and voiceWMA are Windows' own WMA Pro and WMA Voice encoders over synthesized signals,
	// as ffmpeg encodes neither. The sources:
	//
	//	ffmpeg -f lavfi -i anoisesrc=seed=3:a=0.3:r=32000:d=1.6 -af lowpass=f=11000 -ac 2 pro.wav
	//	ffmpeg -f lavfi -i "aevalsrc=0.5*sin(2*PI*300*t)*lt(t\,1)+0.4*(random(0)-0.5)*between(t\,1\,2):s=16000:d=3.4" voice.wav
	//
	// Under powershell.exe, Windows.Media.Transcoding.MediaTranscoder makes the first at 32 kbit/s,
	// subtype Wma9 (a frame's length runs over from one packet into the next), and the speech encoder
	// WMSPDMOE.DLL behind a Media Foundation sink writer the second at 12 kbit/s (superframes that end
	// with their packet and that run over).
	proWMA   = "../testdata/wmapro.wma"
	voiceWMA = "../testdata/wmavoice.wma"
	// proTrimWMA is made as proWMA from a source that is no whole count of frames, 0.35 s, so its last
	// frame states what it is padded with.
	//
	//	ffmpeg -f lavfi -i "aevalsrc=0.3*sin(2*PI*(300+400*t)*t)+0.25*(random(0)-0.5)*gt(mod(t\,0.7)\,0.3):s=32000:d=0.35" -ac 2 trim.wav
	proTrimWMA = "../testdata/wmapro-trim.wma"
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
	guidVideoMediaHex  = "c0ef19bc4d5bcf11a8fd00805f5c442b"
	guidSimpleIndexHex = "90080033b1e5cf1189f400a0c90349cb"
	guidEncryptionHex  = "fbb3112223bdd211b4b700a0c955fc6e" // Content Encryption, DRM v1
	guidExtEncryptHex  = "14e68a292226174cb935dae07ee9289c" // Extended Content Encryption, DRM 7 on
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
// as audio, and as its length the frames ffmpeg decodes from it: of each superframe it holds whole, a
// media object each, one frame as ffmpeg encodes them, less one, the two the decoder skips net of the
// one it flushes. sample.wma's packets hold four superframes each: five packets play 19 frames, and
// a cut 1000 bytes into the sixth holds that packet's first whole; one 1700 bytes into the first
// holds two. One of a variable packet size keeps the play duration. Each warns once; the whole file
// reads its play duration with no warning.
func TestWMACutReadsItsWholeSuperframes(t *testing.T) {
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
		{"1000 bytes into the sixth packet", data, sampleWMAPackets + 5*sampleWMAPacketLen + 1000, 40960},
		{"3000 bytes into the sixth packet", data, sampleWMAPackets + 5*sampleWMAPacketLen + 3000, 45056},
		{"1000 bytes into the first packet", data, sampleWMAPackets + 1000, 0},
		{"1700 bytes into the first packet", data, sampleWMAPackets + 1700, 2048},
		{"a variable packet size", variable, sampleWMAPackets + 5*sampleWMAPacketLen, 66150},
		{"whole", data, len(data), 65536},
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

// asfFileID sets the File ID of b's File Properties to id.
func asfFileID(b []byte, id byte) []byte {
	b = slices.Clone(b)
	props, _ := hexBytes(guidFilePropsHex)
	at := bytes.Index(b, props) + 24
	copy(b[at:], bytes.Repeat([]byte{id}, 16))
	return b
}

// A whole WMA is as long as Windows plays it. Its encoder states in the header what its decoder makes
// of WMA v1 and v2, whose frames do not say how much of the last one plays, and of WMA Lossless; WMA Pro
// and Voice play what their frames say, which for Pro its header overstates by up to a frame. ffmpeg's
// muxer, known by the File ID it leaves zero, states the time its last packet ends at, which no decoder
// plays, so there the frames count for v1 and v2 too. Measured with Media Foundation under powershell.exe
// and ffmpeg, which plays the same but a quarter frame less of windows-v2.wma's kind, and 320 samples
// more of wmavoice.wma, its last superframe whole.
func TestWMAWholeFileLength(t *testing.T) {
	v2, sample := readFixture(t, windowsWMA), readFixture(t, sampleWMA)
	for _, c := range []struct {
		name    string
		data    []byte
		samples uint64
	}{
		{"WMA v2 by ffmpeg", sample, 65536},
		{"WMA v2 by ffmpeg, 1 s", readFixture(t, notagsWMA), 43008},
		{"WMA v2 by Windows, 6036 ms", v2, 266187},
		{"WMA Pro", readFixture(t, proWMA), 51200},
		{"WMA Pro, its last frame trimmed", readFixture(t, proTrimWMA), 10688},
		{"WMA Voice", readFixture(t, voiceWMA), 54400},
		{"WMA Lossless, 370 ms", readFixture(t, lossless24WMA), 16317},
		{"a header of ffmpeg's muxer on Windows' packets", asfFileID(v2, 0), 266240},
		{"a header of Windows' on ffmpeg's packets", asfFileID(sample, 0x5A), 66150},
	} {
		doc := mustParseBytes(t, c.data)
		tr := doc.Properties().First()
		if tr.TotalSamples != c.samples || hasWarning(doc, wl.WarnTruncatedAudio) {
			t.Errorf("%s: %d samples, %v, warnings %v; want %d", c.name, tr.TotalSamples, tr.Duration, doc.Warnings(), c.samples)
		}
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

// A cut WMA v1 or v2 file's packets sent ahead of their presentation, as Windows Media Foundation
// sends them, play what they would sent as they present: their send times and stated durations count
// for nothing, as ffmpeg's decoder takes no account of them.
func TestWMACutSentAhead(t *testing.T) {
	data := wmfShaped(readFixture(t, sampleWMA))
	for _, c := range []struct {
		packets int
		samples uint64
	}{{5, 38912}, {4, 30720}} {
		doc := mustParseBytes(t, data[:sampleWMAPackets+c.packets*sampleWMAPacketLen])
		tr := doc.Properties().First()
		if want := time.Duration(c.samples) * time.Second / 44100; tr.TotalSamples != c.samples || tr.Duration != want || countWarnings(doc, wl.WarnTruncatedAudio) != 1 {
			t.Errorf("%d packets: TotalSamples %d, Duration %v, warnings %v; want %d, %v, one truncated-audio",
				c.packets, tr.TotalSamples, tr.Duration, doc.Warnings(), c.samples, want)
		}
	}
}

// windows-v2.wma's layout: its packets start at 1691, 5974 bytes each, 20 of them, each a superframe
// of 5945 bytes and a byte of padding.
const windowsWMAPackets, windowsWMAPacketLen = 1691, 5974

// A Windows WMA cut short reads the frames ffmpeg decodes from it: the counts its whole superframes'
// first bytes state in their low four bits (7, 5, 6, 5, 5, 6, 6, 6, 6, 5, 6, ... in windows-v2.wma),
// less one for the frame the last of them leaves to the next and one more, the two frames the decoder
// skips net of the one it flushes. Cut inside a superframe, it reads the ones before; cut in the byte
// of padding after one, that one too.
func TestWMAWindowsCut(t *testing.T) {
	data := readFixture(t, windowsWMA)
	for _, c := range []struct {
		name    string
		at      int
		samples uint64
	}{
		{"one packet", windowsWMAPackets + windowsWMAPacketLen, (7 - 2) * 2048},
		{"ten packets", windowsWMAPackets + 10*windowsWMAPacketLen, (57 - 2) * 2048},
		{"inside the eleventh superframe", windowsWMAPackets + 10*windowsWMAPacketLen + 2987, (57 - 2) * 2048},
		{"in the eleventh packet's padding", windowsWMAPackets + 11*windowsWMAPacketLen - 1, (63 - 2) * 2048},
		{"nineteen packets", windowsWMAPackets + 19*windowsWMAPacketLen, (127 - 2) * 2048},
	} {
		t.Run(c.name, func(t *testing.T) {
			doc := mustParseBytes(t, data[:c.at])
			tr := doc.Properties().First()
			if want := time.Duration(c.samples) * time.Second / 44100; tr.TotalSamples != c.samples || tr.Duration != want {
				t.Errorf("TotalSamples %d, Duration %v; want %d, %v", tr.TotalSamples, tr.Duration, c.samples, want)
			}
			if n := countWarnings(doc, wl.WarnTruncatedAudio); n != 1 {
				t.Errorf("warnings %v, want one truncated-audio", doc.Warnings())
			}
		})
	}
}

// A WMA Pro, Voice or Lossless file cut short reads the frames it holds whole: as many at each packet
// boundary as follow from its packets, and between two as at the first. ffmpeg decodes the same of
// WMA Pro and Voice ([TestDifferentialWMACut]). Of lossless24.wma it decodes a frame of 2048 samples
// more at each boundary, 4096, 6144, 8192, 14336 and 16384, playing the last frame begun from the
// part the cut left; Windows' own decoder (Media Foundation, under powershell.exe) gives the counts
// here.
//
// Cut in the byte of padding behind its last packet's object, wmavoice.wma holds its last superframe
// too, which states that it plays 160 samples of its 480: 54400, as Windows decodes the whole file.
func TestWMAWholeFramesOfACut(t *testing.T) {
	voice := readFixture(t, voiceWMA)
	if got := mustParseBytes(t, voice[:1727+12*479-1]).Properties().First().TotalSamples; got != 54400 {
		t.Errorf("%s cut in its last byte of padding: %d samples, want 54400", voiceWMA, got)
	}
	for _, c := range []struct {
		path             string
		start, size, per int
		frames           []uint64
	}{
		{proWMA, 1699, 1565, 2048, []uint64{0, 2, 5, 9, 13, 16, 20}},
		{voiceWMA, 1727, 479, 480, []uint64{0, 5, 10, 16, 21, 27, 32, 52, 73, 90, 100, 110}},
		{lossless24WMA, 5039, 13406, 2048, []uint64{0, 1, 2, 3, 6, 7}},
	} {
		data := readFixture(t, c.path)
		for k, frames := range c.frames {
			for _, in := range []int{0, 1, c.size / 2, c.size - 100} {
				doc := mustParseBytes(t, data[:c.start+k*c.size+in])
				tr := doc.Properties().First()
				want := frames * uint64(c.per)
				if d := core.SamplesToDuration(want, tr.SampleRate); tr.TotalSamples != want || tr.Duration != d {
					t.Errorf("%s cut %d bytes into packet %d: %d samples in %v, want %d in %v", c.path, in, k, tr.TotalSamples, tr.Duration, want, d)
				}
				if k > 0 && (countWarnings(doc, wl.WarnTruncatedAudio) != 1 || hasWarning(doc, wl.WarnNoAudioFrames)) {
					t.Errorf("%s cut %d bytes into packet %d: warnings %v, want one truncated-audio", c.path, in, k, doc.Warnings())
				}
			}
		}
	}
}

// A copy-protected WMA, Windows Media DRM's Content Encryption or Extended Content Encryption object
// in its header, has its payloads encrypted, its superframes' frame counts with them: cut short, it
// reads the span its packets' presentation times give. windows-v2.wma's tenth packet presents at
// 5321 ms, 278 after the ninth, so its ten play from 3000 to 5599 ms, whatever bytes they carry.
func TestWMAProtectedCut(t *testing.T) {
	data := readFixture(t, windowsWMA)
	for k := range 20 {
		data[windowsWMAPackets+k*windowsWMAPacketLen+28] = 0xFF // a count of 15 frames
	}
	for _, guidHex := range []string{guidEncryptionHex, guidExtEncryptHex} {
		protected := asfWith(data, asfObject(guidHex, make([]byte, 16)))
		at := len(protected) - len(data) + windowsWMAPackets + 10*windowsWMAPacketLen
		doc := mustParseBytes(t, protected[:at])
		if tr := doc.Properties().First(); tr.Duration != 2599*time.Millisecond || countWarnings(doc, wl.WarnTruncatedAudio) != 1 {
			t.Errorf("%s: Duration %v, warnings %v; want 2.599s, one truncated-audio", guidHex, tr.Duration, doc.Warnings())
		}
	}
}

// A packet of zero-length objects in a compressed payload, a byte each, as a crafted file can make
// one of any size, allocates its own bytes in a parse and no more: the objects are counted, not
// listed. sample.wma's header declares one such packet of size bytes, under the Broadcast flag.
func TestWMACompressedPayloadMemoryIsBounded(t *testing.T) {
	data := readFixture(t, sampleWMA)
	headerLen := int(binary.LittleEndian.Uint64(data[16:24]))
	empty := slices.Clone(data[:headerLen+50])
	binary.LittleEndian.PutUint64(empty[headerLen+16:], 50)
	build := func(size int) []byte {
		packet := slices.Concat([]byte{0x82, 0, 0, 0x00, 0x5D, 0, 0, 0, 0, 0, 0, 0x81, 0, 0x1C, 0x0C, 0, 0, 1, 23}, make([]byte, size-19))
		file := asfPiped(t, empty, packet)
		props, _ := hexBytes(guidFilePropsHex)
		at := bytes.Index(file, props) + 24 + 68
		binary.LittleEndian.PutUint32(file[at:], uint32(size))
		binary.LittleEndian.PutUint32(file[at+4:], uint32(size))
		return file
	}
	small, large := build(1<<16), build(1<<22)
	grown, packet := int64(parseAllocs(t, large))-int64(parseAllocs(t, small)), int64(len(large)-len(small))
	if grown > 2*packet {
		t.Errorf("%d more packet bytes allocate %d more bytes, want at most twice as many", packet, grown)
	}
}

// asfEndOfStream is the chunk ffmpeg's muxer closes a file it cannot seek back in with.
var asfEndOfStream = []byte{'$', 'E', 8, 0, 0, 0, 0, 0, 0, 0, 8, 0}

// asfVideoStreamProperties is a video stream's Stream Properties object, stream 2, its type-specific
// data left out.
func asfVideoStreamProperties() []byte {
	g, _ := hexBytes(guidVideoMediaHex)
	b := slices.Concat(g, make([]byte, 16+8+4+4)) // error correction type, time offset, two data lengths
	b = binary.LittleEndian.AppendUint16(b, 2)
	return asfObject(guidStreamPropsHex, binary.LittleEndian.AppendUint32(b, 0))
}

// asfSimpleIndex is a Simple Index Object of n entries, as ffmpeg's muxer writes one after a video's
// packets: a file ID, the time between entries, the most packets an entry spans, the entry count,
// then each entry's packet number and packet count.
func asfSimpleIndex(n int) []byte {
	b := binary.LittleEndian.AppendUint64(make([]byte, 16), 10000000)
	b = binary.LittleEndian.AppendUint32(b, 1)
	b = binary.LittleEndian.AppendUint32(b, uint32(n))
	for k := range n {
		b = binary.LittleEndian.AppendUint32(b, uint32(k))
		b = binary.LittleEndian.AppendUint16(b, 1)
	}
	return asfObject(guidSimpleIndexHex, b)
}

// asfWith adds objects to an ASF file's Header Object.
func asfWith(data []byte, objects ...[]byte) []byte {
	headerLen := int(binary.LittleEndian.Uint64(data[16:24]))
	out := slices.Concat(data[:headerLen], slices.Concat(objects...), data[headerLen:])
	binary.LittleEndian.PutUint64(out[16:24], uint64(len(out)-len(data)+headerLen))
	binary.LittleEndian.PutUint32(out[24:28], binary.LittleEndian.Uint32(out[24:28])+uint32(len(objects)))
	return out
}

// asfPiped is a finished ASF file as ffmpeg's muxer leaves it on a pipe it cannot seek back in: the
// File Properties Broadcast flag set, the file size, send duration and packet counts 0, the play
// duration the preroll alone, and the Data Object's size its 50-byte header; objects added to its
// header, and after its packets what the muxer writes there.
func asfPiped(t testing.TB, data, after []byte, objects ...[]byte) []byte {
	t.Helper()
	headerLen := int(binary.LittleEndian.Uint64(data[16:24]))
	head := asfWith(data[:headerLen], objects...)
	props, _ := hexBytes(guidFilePropsHex)
	p := head[bytes.Index(head, props)+24:]
	if flags := binary.LittleEndian.Uint32(p[64:68]); flags != 2 {
		t.Fatalf("setup: File Properties flags %#x, want the seekable file's 2", flags)
	}
	clear(p[16:24]) // file size
	clear(p[32:40]) // packet count
	binary.LittleEndian.PutUint64(p[40:48], binary.LittleEndian.Uint64(p[56:64])*10000)
	clear(p[48:56]) // send duration
	binary.LittleEndian.PutUint32(p[64:68], 3)
	dataLen := int(binary.LittleEndian.Uint64(data[headerLen+16:]))
	dataHead := slices.Clone(data[headerLen : headerLen+50])
	binary.LittleEndian.PutUint64(dataHead[16:24], 50)
	clear(dataHead[40:48]) // packet count
	return slices.Concat(head, dataHead, data[headerLen+50:headerLen+dataLen], after)
}

// A WMA ffmpeg wrote to a pipe it could not seek back in carries the File Properties Broadcast flag,
// and states neither its Data Object's size nor its play duration. Its packets run to the end of the
// file, less the end-of-stream chunk the muxer closes it with, or, in a WMV, to the Simple Index Object
// the muxer writes after them, shorter or longer than a packet. They play what ffmpeg decodes from
// them, the 32 frames of sample.wma's 33 superframes, and hash as the file ffmpeg finished; the file
// warns as that one does.
func TestWMABroadcastReadsItsPackets(t *testing.T) {
	data := readFixture(t, sampleWMA)
	finished := mustParseBytes(t, data)
	for _, c := range []struct {
		name string
		file []byte
	}{
		{"WMA", asfPiped(t, data, asfEndOfStream)},
		{"WMV, its index shorter than a packet", asfPiped(t, data, slices.Concat(asfSimpleIndex(10), asfEndOfStream), asfVideoStreamProperties())},
		{"WMV, its index longer than a packet", asfPiped(t, data, slices.Concat(asfSimpleIndex(600), asfEndOfStream), asfVideoStreamProperties())},
	} {
		t.Run(c.name, func(t *testing.T) {
			doc := mustParseBytes(t, c.file)
			tr := doc.Properties().First()
			if want := 65536 * time.Second / 44100; tr.TotalSamples != 65536 || tr.Duration != want {
				t.Errorf("TotalSamples %d, Duration %v; want 65536, %v", tr.TotalSamples, tr.Duration, want)
			}
			if got, want := warningCodes(doc), warningCodes(finished); !slices.Equal(got, want) {
				t.Errorf("warnings %v, want the finished file's %v", doc.Warnings(), want)
			}
			if got := nativeSize(doc, "data"); got != 9*sampleWMAPacketLen {
				t.Errorf("native view %+v, want the nine packets' %d bytes", doc.Native().Describe(), 9*sampleWMAPacketLen)
			}
			if !essenceOf(t, c.file).Equal(essenceOf(t, data)) {
				t.Error("the packets hash apart from the finished file's")
			}
		})
	}
}

// A WMA written to a pipe and cut short has no end-of-stream chunk. Cut at a packet boundary, nothing
// shows the cut: sample.wma's first five packets read the 19 frames ffmpeg decodes from them, and the
// file warns as the finished one does. Cut inside a packet, it reads as the finished file cut at the
// same byte, and warns of the bytes its last packet lacks.
func TestWMABroadcastCut(t *testing.T) {
	data := readFixture(t, sampleWMA)
	pipe := asfPiped(t, data, asfEndOfStream)
	at := sampleWMAPackets + 5*sampleWMAPacketLen
	doc := mustParseBytes(t, pipe[:at])
	if tr := doc.Properties().First(); tr.TotalSamples != 38912 || !slices.Equal(warningCodes(doc), warningCodes(mustParseBytes(t, data))) {
		t.Errorf("at a boundary: TotalSamples %d, warnings %v; want 38912, the finished file's", tr.TotalSamples, doc.Warnings())
	}
	for _, held := range []int{1000, 3000} {
		got, want := mustParseBytes(t, pipe[:at+held]), mustParseBytes(t, data[:at+held])
		gt, wt := got.Properties().First(), want.Properties().First()
		if gt.TotalSamples != wt.TotalSamples || gt.Duration != wt.Duration || nativeSize(got, "data") != nativeSize(want, "data") ||
			!slices.Equal(warningCodes(got), warningCodes(want)) {
			t.Errorf("%d bytes into the sixth packet: TotalSamples %d, Duration %v, native view %+v, warnings %v; want the finished file's %d, %v, %+v, %v",
				held, gt.TotalSamples, gt.Duration, got.Native().Describe(), got.Warnings(), wt.TotalSamples, wt.Duration, want.Native().Describe(), want.Warnings())
		}
		lacks := fmt.Sprintf("the last data packet, by %d byte(s),", sampleWMAPacketLen-held)
		if ws := got.Warnings(); countWarnings(got, wl.WarnTruncatedAudio) != 1 || !strings.Contains(fmt.Sprint(ws), lacks) {
			t.Errorf("%d bytes into the sixth packet: warnings %v, want one truncated-audio naming %q", held, ws, lacks)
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

// asfExtensible is a WAVEFORMATEXTENSIBLE structure as ffmpeg's ASF muxer writes one, for more than
// two channels or a rate over 48 kHz: the depth, the channel mask and the codec's GUID, its tag in
// the first word, then the codec's own extra bytes.
func asfExtensible(codec, channels uint16, rate uint32, bits uint16, extra []byte) []byte {
	b := binary.LittleEndian.AppendUint16(nil, bits)
	b = binary.LittleEndian.AppendUint32(b, 0x3F)
	b = binary.LittleEndian.AppendUint16(b, codec)
	b = append(b, 0, 0, 0, 0, 0x10, 0, 0x80, 0, 0, 0xAA, 0, 0x38, 0x9B, 0x71)
	return asfWaveFormatEx(0xFFFE, channels, rate, bits, append(b, extra...))
}

// A multichannel or high-rate WMA ffmpeg copies names its codec in a WAVEFORMATEXTENSIBLE structure,
// behind which the codec's extra bytes follow: it reads as the codec it is, a cut one's frames
// counted, and hashes by the structure as stored. PCM in one stays as it was named.
func TestWMAInAnExtensibleStructure(t *testing.T) {
	for _, c := range []struct {
		tag   uint16
		name  string
		extra []byte
		depth int
	}{
		{0x0162, "WMA Pro", nil, 16},
		{0x0163, "WMA Lossless", asfLosslessExtra(24), 24},
		{0x0001, "PCM (extensible)", nil, 16},
	} {
		w := asfExtensible(c.tag, 6, 44100, 16, c.extra)
		tr := mustParseBytes(t, asfFile(asfStreamPropertiesRaw(w), asfContentDescription("T", "", "", "", ""))).Properties().First()
		if tr.Codec != c.name || tr.BitsPerSample != c.depth || tr.Channels != 6 {
			t.Errorf("%#04x: %q, %d bits, %d channels; want %q, %d, 6", c.tag, tr.Codec, tr.BitsPerSample, tr.Channels, c.name, c.depth)
		}
	}

	// wmapro.wma with its structure rewritten so, cut after four packets.
	data := readFixture(t, proWMA)
	at := bytes.Index(data, []byte{0x62, 0x01, 0x02, 0x00, 0x00, 0x7D, 0x00, 0x00}) // the tag, 2 channels, 32 kHz
	w := data[at : at+18+int(binary.LittleEndian.Uint16(data[at+16:]))]
	wrapped := asfExtensible(0x0162, 2, 32000, 16, w[18:])
	copy(wrapped[8:14], w[8:14]) // the byte rate and block align
	out := slices.Concat(data[:at], wrapped, data[at+len(w):])
	grown := len(wrapped) - len(w)
	stream := at - 54 - 24 // the Stream Properties object, its body holding 54 bytes ahead of the structure
	for _, field := range []int{16, stream + 16, stream + 24 + 40} {
		binary.LittleEndian.PutUint32(out[field:], binary.LittleEndian.Uint32(out[field:])+uint32(grown))
	}
	doc := mustParseBytes(t, out[:1699+grown+4*1565])
	if tr := doc.Properties().First(); tr.Codec != "WMA Pro" || tr.TotalSamples != 13*2048 {
		t.Errorf("cut: %s, %d samples; want WMA Pro and the %d its packets hold", tr.Codec, tr.TotalSamples, 13*2048)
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

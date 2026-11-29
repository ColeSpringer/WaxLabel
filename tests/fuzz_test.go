package waxlabel_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	wl "github.com/colespringer/waxlabel"
	"github.com/colespringer/waxlabel/internal/ape"
	"github.com/colespringer/waxlabel/internal/testfile"
	"github.com/colespringer/waxlabel/internal/vorbis"
	"github.com/colespringer/waxlabel/tag"
	"github.com/colespringer/waxlabel/waxerr"
)

// FuzzParse asserts that the parser never panics on arbitrary input and that accepted input stays
// internally consistent: a no-op write reproduces the input bytes, and re-parsing succeeds.
func FuzzParse(f *testing.F) {
	// Seed with the real fixtures and hand-built malformations, including Ogg page
	// edge cases such as multi-page packets and truncated pages.
	for _, p := range []string{
		sampleFLAC, "../testdata/notags.flac", sampleOgg, sampleOpus, notagsOgg, "../testdata/notags.opus",
		sampleOggFLAC, notagsOggFLAC,
		sampleMP3, sampleMP324, notagsMP3, sampleWAV, notagsWAV, sampleMP4, notagsMP4,
		sampleMKA, sampleWebM, notagsMKA, chaptersMKA, sampleAIFF, notagsAIFF, sampleAIFC, sampleM4B,
		sampleAAC, notagsAAC, sampleRF64, sampleWV, notagsWV, sampleAPE, notagsAPE, sampleWMA, notagsWMA, chaptersMPC,
		// A QuickTime ".mp3" entry with its mdat ahead of the moov, and a WMA Lossless
		// stream whose depth sits in the codec extra bytes.
		mp3MOV, lossless24WMA,
		// The HE-AAC shapes, whose esds descriptor nest and AudioSpecificConfig the MP4 path
		// decodes; heaac_v1.aac is the same stream as raw ADTS.
		"../testdata/heaac_v1.m4a", "../testdata/heaac_v2.m4a", "../testdata/heaac_ds.m4a", heaacAAC,
	} {
		if b, err := os.ReadFile(p); err == nil {
			f.Add(b)
		}
	}
	f.Add([]byte("ID3\x03\x00\x00\x00\x00\x00\x7f"))                            // ID3v2.3 header claiming 127 body bytes it lacks
	f.Add(append([]byte("ID3\x04\x00\x00\x00\x00\x00\x10"), []byte("TIT2")...)) // truncated v2.4 frame
	f.Add([]byte("\xff\xfb\x90\x00"))                                           // bare MPEG-1 Layer 3 frame header, no body
	f.Add([]byte("fLaC"))                                                       // marker only, no blocks
	f.Add([]byte("fLaC\x00\x00\x00\x22"))                                       // STREAMINFO header, no body
	f.Add([]byte("fLaC\x80\xff\xff\xff"))                                       // last block, absurd length
	f.Add(append([]byte("ID3\x04\x00\x00\x00\x00\x00\x0a"), []byte("fLaC")...)) // stray ID3 then truncated
	// A minimal STREAMINFO declaring 192 samples (fLaC marker, one last-block STREAMINFO, 44.1 kHz
	// stereo 16-bit, 192-sample blocks) for the frame-tail walk: once with a complete one-frame stream
	// plus junk, once with the frame's payload cut behind an intact header.
	flacTail := "fLaC\x80\x00\x00\x22\x00\xc0\x00\xc0\x00\x00\x00\x00\x00\x00\x0a\xc4\x42\xf0\x00\x00\x00\xc0\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00"
	f.Add([]byte(flacTail + "\xff\xf8\x19\x18\x00\xed\x00\x12\x34\x00\x12\x34\x60\x78" + "junkjunk"))                         // valid frame, then trailing junk
	f.Add([]byte(flacTail + "\xff\xf8\x19\x18\x00\xed\x00\x12"))                                                              // frame cut behind its header
	f.Add([]byte("OggS\x00\x02"))                                                                                             // Ogg capture pattern, truncated header
	f.Add([]byte("OggS\x00\x02\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x01\x00\x00\x00\x00\x00\x00\x00\xff"))         // page header claiming a 255-byte body it lacks
	f.Add(testfile.OggFLAC(testfile.FLACBlock(4, vorbis.RenderCommentList("v", nil))))                                        // Ogg FLAC, comment block only
	f.Add(testfile.OggFLAC(testfile.FLACBlock(6, []byte{0xFF, 0xFF, 0xFF, 0xFF})))                                            // Ogg FLAC, undecodable PICTURE block
	f.Add([]byte("OggS\x00\x02\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x01\x00\x00\x00\x00\x00\x00\x00\x05\x7fFLAC")) // Ogg FLAC signature, identification packet truncated
	f.Add([]byte("wvpk\x18\x00\x00\x00\x10\x04"))                                                                             // wvpk marker, block header truncated
	f.Add(append([]byte("wvpk\x18\x00\x00\x00\x10\x04\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x01\x18\xbc\x54\x00\x00\x00\x00"),
		apeTagBinaryItem("Cover Art (Front)", []byte("no-nul-here"))...)) // WavPack with a malformed cover item
	f.Add([]byte("wvpk0000\x10\x040000000000000000000000000000APETAGEX0000A\x00\x00\x000000000000000000")) // APE footer landing inside the first WavPack block
	f.Add([]byte("MAC \x96\x0f\x00\x00"))                                                                  // MAC marker, descriptor truncated
	f.Add(append(legacyAPEHeader(3970, 2000, 0, 2, 44100, 1, 100), make([]byte, 64)...))                   // pre-3.98 inline header
	f.Add([]byte("MAC \x96\x0f\xff\xff\xff\xff\xff\xff\xff\xff\xff\xff"))
	f.Add([]byte("MAC 0000\xe6\x00\x00\x00" + strings.Repeat("0", 136)))                                        // descriptor declared past the file's end, where a tag rewrite would end it: refused at parse; the seed above declares absurd region sizes
	f.Add([]byte("MAC 0000\xeb\x00\x00\x00" + strings.Repeat("0", 166)))                                        // descriptor declared past the file's end, into where a rewrite would append the tag: refused at parse
	f.Add(asfFile(asfStreamProperties(0x0161, 2, 44100, 16), asfContentDescription("T", "A", "", "", "")))      // minimal ASF
	f.Add(asfFile(asfStreamPropertiesRaw(asfWaveFormatEx(0x0163, 2, 44100, 16, asfLosslessExtra(24)))))         // WMA Lossless, depth behind the structure
	f.Add(asfFile(asfExtContentDescription(asfDescriptor{"WM/Picture", 1, []byte{3, 0xFF, 0xFF, 0xFF, 0xFF}}))) // WM/Picture declaring an absurd image length
	f.Add(asfFile(asfHeaderExtension(asfDescriptor{"WM/AlbumTitle", 0, asfUTF16("x")})))                        // nested Metadata record
	f.Add([]byte("RF640000WAVEds64\x1c\x00\x00\x00000000000000000\xdd0000000000\x00\x00data\xff\xff\xff\xff"))  // ds64 dataSize above MaxInt64
	f.Add(mpcSV8(44100, 0, 0, 2))                                                                               // Musepack SV8, keyed packets
	f.Add(mpcSV7(100, 0))                                                                                       // Musepack SV7, fixed header
	f.Add(append([]byte("MPCK"), testfile.MPCPacket("SH", []byte{0, 0, 0, 0, 8, 0xFF, 0xFF, 0xFF, 0xFF})...))   // SH whose varlen sample count never terminates
	f.Add(append(testfile.ID3v2(4, testfile.TextFrame(4, "TIT2", "x")), mpcSV7(4, 0)...))                       // SV7 behind a leading ID3v2
	f.Add(slices.Concat(strayContentTag(), mpcSV7(4, 0)))                                                       // SV7 behind a stray tag holding legacy content
	f.Add(testfile.MPCChaptered())                                                                              // SV8 with a chapter run before the end marker
	f.Add(testfile.MPCStream(44100, 0, 2, testfile.MPCAudio(8),                                                 // chapter packets with a never-ending start sample and a short tag
		testfile.MPCPacket("CT", []byte{0xFF, 0xFF}), testfile.MPCChapter(0, []byte("junk")), testfile.MPCEnd()))
	f.Add(testfile.MPCStream(44100, 0, 2, mpcSeekOffset(0), testfile.MPCAudio(8), mpcSeekTable(), testfile.MPCTitled(0, "x"), testfile.MPCEnd()))         // seek offset landing on the audio packet, chapters after the table
	f.Add(asfFile(asfFileProperties(time.Minute, 3000), asfMarkers("m", asfMarker{at: time.Second, desc: "x"})))                                          // Marker Object inside the preroll
	f.Add(asfFile(truncatedObject(asfMarkers("m", asfMarker{at: time.Second, desc: "x"}), 60)))                                                           // Marker Object truncated inside its first entry
	f.Add(asfCounted(asfFile(asfFileProperties(time.Minute, 3000), asfMarkers("m", asfMarker{at: time.Second, desc: "x"})), 1))                           // header child count one short, the Marker Object past it
	f.Add([]byte("RIFF\x04\x00\x00\x00WAVE"))                                                                                                             // RIFF/WAVE, no chunks
	f.Add([]byte("RIFF\xff\xff\xff\xffWAVEdata\xff\xff\xff\xff"))                                                                                         // absurd RIFF + data sizes
	f.Add([]byte("RIFF\x10\x00\x00\x00WAVELIST\x04\x00\x00\x00INFO"))                                                                                     // empty INFO list
	f.Add([]byte("RF64\x04\x00\x00\x00WAVE"))                                                                                                             // RF64 with no ds64 chunk: reject, not panic
	f.Add([]byte("RF64\xff\xff\xff\xffWAVEds64\x1c\x00\x00\x00"))                                                                                         // RF64 whose ds64 body is entirely missing
	f.Add(rf64File("RF64", 1<<40, testfile.WAVFmtPCM(), testfile.WAVData(8)))                                                                             // well-formed RF64 with an absurd sample count
	f.Add(rf64File("BW64", 4, testfile.WAVFmtPCM(), testfile.WAVInfo([2]string{"INAM", "x"}), testfile.WAVData(8)))                                       // BW64 with a tag chunk
	f.Add([]byte("\x00\x00\x00\x10ftypM4A \x00\x00\x00\x00"))                                                                                             // ftyp only, no moov
	f.Add([]byte("\x00\x00\x00\x08ftyp\x00\x00\x00\x08moov"))                                                                                             // empty moov, no tracks
	f.Add([]byte("\x00\x00\x00\x08ftyp\x00\x00\x00\x01moov\xff\xff\xff\xff\xff\xff\xff\xff"))                                                             // 64-bit atom, absurd size
	f.Add([]byte("\x00\x00\x00\x10ftypM4A \x00\x00\x00\x08moof"))                                                                                         // ftyp(16) swallows the trailing bytes: no moov, must reject not panic
	f.Add([]byte("\x00\x00\x00\x10ftypM4A \x00\x00\x00\x00\x00\x00\x00\x08moov\x00\x00\x00\x08moof\x00\x00\x00\x10mdat\x00\x00\x00\x00\x00\x00\x00\x00")) // fragmented: parses, reaches Plan, must refuse not panic
	f.Add([]byte("\x00\x00\x00\x10ftypM4A \x00\x00\x00\x00\x00\x00\x00\x08styp\x00\x00\x00\x08moof"))                                                     // fragmented segment (no moov): must reject, not panic
	f.Add([]byte("\x00\x00\x00\x10ftypM4A \x00\x00\x00\x00\x00\x00\x00\x14moov\x00\x00\x00\x0cchpl\x01\x00\x00\x00"))                                     // chpl v1 header, count truncated
	f.Add([]byte("\x00\x00\x00\x10ftypM4A \x00\x00\x00\x00\x00\x00\x00\x11moov\x00\x00\x00\x09chpl\x00\x00\x00\x00\x05"))                                 // chpl v0 declaring 5 chapters, none present
	f.Add([]byte("\x00\x00\x00\x1cftyp00000000000000000000\x00\x00\x00\x11moov\x00\x00\x00\x00udta\x00"))                                                 // ftyp(28)+moov(17){udta zero-body}: a created tag must not append past the stray zero
	f.Add([]byte("\x00\x00\x00\x10ftypM4A \x00\x00\x00\x00\x00\x00\x00\xffmoov\x00\x00\x00\bfree\x00\x00\x00\x00"))                                       // truncated moov (declares 255, clamps to EOF) with a gap after its free child: reject, not write 2x-size
	f.Add(mp4AllITunesAtoms())                                                                                                                            // every owned iTunes structured atom
	f.Add(testfile.MP4Tagged(                                                                                                                             // malformed structured atoms: must stay preserved-not-owned, no panic
		testfile.MP4Atom("rtng", testfile.MP4Data(21, nil)),                   // empty integer value
		testfile.MP4Atom("pgap", testfile.MP4Data(21, []byte{0, 1})),          // 2-byte boolean
		testfile.MP4Atom("tmpo", testfile.MP4Data(21, []byte{0, 0, 0, 0, 1})), // 5-byte integer
	))
	// MP4 shapes read first-wins or sized on write: duplicate chpl and udta text atoms, a title in
	// Mac OS Roman, two "chap" atoms, two files joined, a final mdat open-ended or cut short, and
	// bytes after the last atom.
	staleChpl := mp4Chpl(1, []time.Duration{0, 45 * time.Second}, []string{"Old", "Caf\x8e"})
	f.Add(testfile.MP4AssembleUdta(mp4Chpl(1, nil, nil), mp4Chpl(1, []time.Duration{0, time.Second}, []string{"One", "Two"}), staleChpl))
	f.Add(testfile.MP4QTFile([]int{0, 3000}, []string{"Caf\x8e", "B"}, staleChpl, staleChpl))
	f.Add(testfile.MP4AssembleUdta(mp4UdtaText("\xa9nam", mp4QTTextEntry(langUnd, "")), mp4UdtaText("\xa9nam", mp4QTTextEntry(langUnd, "A")),
		mp4UdtaText("\xa9nam", mp4QTTextEntry(langDeu, "B"), mp4QTTextEntry(langEng, "C"))))
	f.Add(mp4TwoChapAtoms())
	tagged := testfile.MP4Tagged(testfile.MP4Text("\xa9nam", "T"))
	f.Add(slices.Concat(tagged, tagged))
	f.Add(slices.Concat(tagged, testfile.ID3v1("t", "", "", "", "", 255)))
	f.Add(slices.Concat(tagged, []byte{0, 0, 0, 5}))
	// Chapter samples leading an mdat whose audio no table names, and a second moov cut short.
	astray := mp4QTFileSharedMdat([]int{0, 5000}, []string{"A", "B"})
	binary.BigEndian.PutUint32(astray[bytes.Index(astray, []byte("stco"))+12:], 4)
	f.Add(astray)
	moovLast := slices.Concat(testfile.MP4Ftyp(), testfile.MP4Atom("mdat", bytes.Repeat([]byte{0xA7}, 120)),
		testfile.MP4Atom("moov", testfile.MP4SoundTrak(1, uint32(len(testfile.MP4Ftyp())+8))))
	cutMoov := slices.Concat(moovLast, moovLast)
	binary.BigEndian.PutUint32(cutMoov[bytes.LastIndex(cutMoov, []byte("moov"))-4:], uint32(len(moovLast)))
	f.Add(cutMoov)
	// Titles ending at a NUL or in UTF-16, and a "chap" reference naming the audio track itself.
	f.Add(testfile.MP4QTFile([]int{0, 3000}, []string{"Intro\x00", "\xfe\xff\x00I\x00n"},
		mp4Chpl(1, []time.Duration{0, time.Second}, []string{"Caf\xe9\x00", "x"})))
	audioAt := len(testfile.MP4Ftyp()) + len(testfile.MP4Atom("moov", testfile.MP4AudioTrakChap(1, 0))) + 8
	f.Add(slices.Concat(testfile.MP4Ftyp(), testfile.MP4Atom("moov", testfile.MP4AudioTrakChap(1, uint32(audioAt))),
		testfile.MP4Atom("mdat", bytes.Repeat([]byte{0xA7}, 120))))
	// Chapter tracks named beside a video track of thumbnails, from the video track alone, in a
	// trak nested in another, and none yet in a file of sound and video; UTF-16 titles beside a
	// list; and a chapter track whose first chapter starts late.
	one := []string{"One", "Two"}
	f.Add(testfile.MP4TracksFile(one, func(audio, text, thumbs uint32) []byte {
		return slices.Concat(testfile.MP4VideoTrak(3, thumbs), testfile.MP4SoundTrak(1, audio, testfile.MP4TrefChap(99, 2, 1, 3)),
			testfile.MP4TextTrak(2, 1000, []int{0, 3000}, one, text))
	}))
	f.Add(testfile.MP4TracksFile(one, func(audio, text, thumbs uint32) []byte {
		return slices.Concat(testfile.MP4SoundTrak(1, audio), testfile.MP4VideoTrak(3, thumbs, testfile.MP4TrefChap(2)),
			testfile.MP4TextTrak(2, 1000, []int{0, 3000}, one, text))
	}))
	f.Add(testfile.MP4TracksFile(one, func(audio, text, thumbs uint32) []byte {
		return testfile.MP4SoundTrak(1, audio, testfile.MP4VideoTrak(3, thumbs, testfile.MP4TrefChap(2)),
			testfile.MP4TextTrak(2, 1000, []int{0, 3000}, one, text))
	}))
	f.Add(testfile.MP4TracksFile(nil, func(audio, _, thumbs uint32) []byte {
		return slices.Concat(testfile.MP4SoundTrak(1, audio, testfile.MP4TrefChap(3)), testfile.MP4VideoTrak(3, thumbs))
	}))
	// A chapter track of track id 0, one only its own list names, and one whose edit list ends
	// before its last chapter starts, in a movie whose header is 64-bit.
	f.Add(testfile.MP4TracksFile(one, func(audio, text, _ uint32) []byte {
		return slices.Concat(testfile.MP4SoundTrak(1, audio, testfile.MP4TrefChap(0)), testfile.MP4TextTrak(0, 1000, []int{0, 3000}, one, text))
	}))
	f.Add(testfile.MP4TracksFile(one, func(audio, text, _ uint32) []byte {
		return slices.Concat(testfile.MP4SoundTrak(1, audio), mp4AfterTkhd(testfile.MP4TextTrak(2, 1000, []int{0, 3000}, one, text), testfile.MP4TrefChap(2)))
	}))
	f.Add(testfile.MP4TracksFile(one, func(audio, text, _ uint32) []byte {
		return slices.Concat(testfile.MP4Mvhd(1_000_000, 2*3600*1_000_000), testfile.MP4SoundTrak(1, audio, testfile.MP4TrefChap(2)),
			mp4AfterTkhd(testfile.MP4TextTrak(2, 1000, []int{0, 8000, 10000}, one, text), testfile.MP4Edts([2]int64{-1, -1}, [2]int64{5000, 0})))
	}))
	f.Add(testfile.MP4QTFile([]int{0, 3000}, []string{"\xfe\xff\x00C\x00a\x00f\x00\xe9", "\xff\xfe\x3d\xd8"},
		mp4Chpl(1, []time.Duration{0, 3 * time.Second}, []string{"Caf\xc3\xa9", ""})))
	if m4b, err := os.ReadFile(sampleM4B); err == nil {
		doc, err := wl.Parse(context.Background(), wl.BytesSource(m4b))
		if err != nil {
			f.Fatal(err)
		}
		plan, err := doc.Edit().SetChapters(wl.Chapter{Start: 2 * time.Second, Title: "A"}, wl.Chapter{Start: 5 * time.Second, Title: "B"}).Prepare()
		if err != nil {
			f.Fatal(err)
		}
		var late writerTo
		if _, _, err := plan.Execute(context.Background(), wl.WriteTo(&late, wl.BytesSource(m4b))); err != nil {
			f.Fatal(err)
		}
		f.Add(late.b)
	}
	for _, declared := range []uint32{0, 1 << 20} {
		open := slices.Clone(tagged)
		binary.BigEndian.PutUint32(open[bytes.LastIndex(open, []byte("mdat"))-4:], declared)
		f.Add(open)
	}
	if b, err := os.ReadFile(notagsMP3); err == nil {
		f.Add(append(testfile.ID3v2(3, testfile.TextFrame(3, "MVIN", "ab/cd/12")), b...)) // garbage MVIN pair: projects verbatim, round-trips, no panic
		chap := slices.Concat([]byte("ch0\x00"), testfile.BE32(2000), testfile.BE32(1000), bytes.Repeat([]byte{0xFF}, 8))
		f.Add(append(testfile.ID3v2(3, testfile.ID3Frame(3, "CHAP", chap)), b...)) // a CHAP that ends before it starts: reads open
	}
	for _, damaged := range damagedMatroska() {
		f.Add(damaged)
	}
	for _, scoped := range scopedMatroska() {
		f.Add(scoped)
	}
	f.Add([]byte("\x1a\x45\xdf\xa3\x84\x42\x82\x81m"))                                                                                    // EBML magic + truncated DocType
	f.Add([]byte("\x1a\x45\xdf\xa3\xff"))                                                                                                 // EBML magic, unknown-size header
	f.Add([]byte("\x1a\x45\xdf\xa3\x80\x18\x53\x80\x67\xff"))                                                                             // empty EBML header + unknown-size Segment
	f.Add([]byte("\x1a\x45\xdf\xa3\x80\x18\x53\x80\x67\x88\x10\x43\xa7\x70\x84\x45\xb9\x81\xb6"))                                         // EBML + Segment{Chapters{EditionEntry{empty ChapterAtom}}}
	f.Add([]byte("FORM\x00\x00\x00\x04AIFF"))                                                                                             // AIFF, no chunks
	f.Add([]byte("FORM\xff\xff\xff\xffAIFCFVER\xff\xff\xff\xff"))                                                                         // absurd FORM + chunk sizes
	f.Add([]byte("FORM\x00\x00\x00\x12AIFFCOMM\x00\x00\x00\x06\x00\x02\x00\x00\x00\x01"))                                                 // truncated COMM (no 80-bit rate)
	f.Add([]byte("FORM\x00\x00\x00\x14AIFFSSND\x00\x00\x00\x08\x00\x00\x00\x00\x00\x00\x00\x00"))                                         // SSND-only, header but no frames
	f.Add([]byte("FORM\x00\x00\x00\x1eAIFCCOMM\x00\x00\x00\x12\x00\x02\x00\x00\x00\x01\x00\x10\x7f\xff\x80\x00\x00\x00\x00\x00\x00\x00")) // AIFF-C 18-byte COMM, 0x7FFF-exponent Inf/NaN rate decoded
	f.Add([]byte("FORM\x00\x00\x00\x0eAIFFANNO\x00\x00\x00\x06hello\x00"))                                                                // lone ANNO comment chunk
	f.Add(testfile.AIFF("AIFC", testfile.COMMCFrames(1, math.MaxUint32, 4, 44100, "ima4"), aiffSSND(68)))                                 // ima4 declaring 2^32-1 packets of 64 frames
	f.Add([]byte{0xFF, 0xF1, 0x50, 0x40, 0x01, 0x00, 0xFC})                                                                               // valid ADTS header, frame_length 8 but only 7 bytes present (short payload)
	f.Add([]byte{0xFF, 0xF1, 0x50, 0x00, 0x00, 0x00, 0x00})                                                                               // ADTS sync but frame_length 0 (below header)
	f.Add(append([]byte("ID3\x04\x00\x00\x00\x00\x00\x00"), 0xFF, 0xF1, 0x50, 0x40, 0x01, 0x5F, 0xFC))                                    // empty front ID3 then a bare ADTS frame
	// WavPack and Monkey's Audio behind a leading ID3v2.
	f.Add(append(testfile.ID3v2(4, testfile.TextFrame(4, "TIT2", "x")), wvBlock(1|wvRate44k|wvFinal, 4410, make([]byte, 16))...))
	f.Add(append(testfile.ID3v2(4, testfile.TextFrame(4, "TIT2", "x")), append(legacyAPEHeader(3970, 2000, 0, 2, 44100, 1, 100), make([]byte, 64)...)...))
	// Streams behind a leading tag and a gap or a second tag, and Ogg behind a Skeleton page.
	f.Add(slices.Concat(testfile.ID3v2(4, testfile.TextFrame(4, "TIT2", "x")), []byte{1, 2, 3}, adtsStream(2, 3, 16)))
	f.Add(slices.Concat(testfile.ID3v2(4, testfile.TextFrame(4, "TIT2", "x")), []byte{1, 2, 3}, mp3Frames(3)))
	f.Add(slices.Concat(testfile.ID3v2(4, testfile.TextFrame(4, "TIT2", "x")), []byte{1, 2, 3}, wvBlock(1|wvRate44k|wvFinal, 4410, make([]byte, 16))))
	f.Add(slices.Concat(testfile.ID3v2(4), testfile.ID3v2(4, testfile.TextFrame(4, "TALB", "y")), testfile.TaggedFLAC("x")))
	f.Add(slices.Concat(testfile.OggPage(2, 0, 7, 0, []byte("fishead\x00\x03\x00")), testfile.OggPage(2, 0, 1, 0, []byte("\x01vorbis\x00"))))
	// Streams behind a leading tag whose declared size cannot be right: past the end of the file and
	// overstating inside it; with padding, a v2.4 footer, v2.4 frame sizes plain and sync-safe, a
	// frame running on into the stream, and the v2.2 frame IDs "MPC" and "MAC" that stream markers
	// read as; and a tag the end of the file cuts.
	{
		small := testfile.ID3v2(4, testfile.TextFrame(4, "TIT2", "x"))
		long := slices.Concat([]byte("\x00eng\x00"), bytes.Repeat([]byte("c"), 300))
		v22 := slices.Concat([]byte("ID3\x02\x00\x00\x00\x00\x00\x00"), textFrame22("TT2", "x"))
		monkeys := append(legacyAPEHeader(3970, 2000, 0, 2, 44100, 1, 100), make([]byte, 64)...)
		for _, stream := range [][]byte{mp3Frames(3), adtsStream(2, 3, 16), wvBlock(1|wvRate44k|wvFinal, 4410, make([]byte, 16)),
			mpcSV7(4, 0), mpcSV8(44100, 0, 0, 2), monkeys, testfile.TaggedFLAC("x")} {
			f.Add(slices.Concat(declaring(small, 1<<20), stream))
			f.Add(slices.Concat(declaring(small, len(stream)/2), stream))
		}
		f.Add(slices.Concat(declaring(slices.Concat(small, make([]byte, 16)), 1<<20), mp3Frames(3)))
		f.Add(slices.Concat(declaring(slices.Concat([]byte("ID3\x04\x00\x10\x00\x00\x00\x00"), testfile.TextFrame(4, "TIT2", "x"), []byte("3DI\x04\x00\x10\x00\x00\x00\x00")), 1<<20), mp3Frames(3)))
		f.Add(slices.Concat(declaring(testfile.ID3v2(4, testfile.ID3Frame(4, "COMM", long)), 1<<20), mp3Frames(3)))
		f.Add(slices.Concat(declaring(testfile.ID3v2(4, slices.Concat([]byte("COMM"), testfile.BE32(len(long)), []byte{0, 0}, long)), 1<<20), adtsStream(2, 3, 16)))
		f.Add(slices.Concat(declaring(slices.Concat(small, []byte("TALB"), testfile.BE32(100), []byte{0, 0}), 1<<20), mp3Frames(3)))
		f.Add(slices.Concat(declaring(slices.Concat(small, []byte("TALB"), testfile.BE32(40), []byte{0, 0}), 1<<20), wvBlock(1|wvRate44k|wvFinal, 4410, make([]byte, 16))))
		f.Add(slices.Concat(declaring(v22, 1<<20), mpcSV8(44100, 0, 0, 2)))
		f.Add(slices.Concat(declaring(v22, 1<<20), monkeys))
		f.Add(testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "cut by the end of the file"))[:30])
		// A tag of no known version declaring past the end of the file, a byte, then FLAC: an edit grows the file until the tag's size fits.
		f.Add([]byte("ID3000\x00\x00000fLaC\x00\x00\x00\"0000000000000000000000000000000000\x81\x00\x00\x000"))
	}
	// Ogg behind a leading tag and a gap, ahead of an ID3v1 tag, with junk between its pages, cut
	// inside its last page (alone and ahead of a tag), and beside a Skeleton stream.
	{
		ogg, err := os.ReadFile(sampleOgg)
		if err != nil {
			f.Fatal(err)
		}
		pages := oggPages(ogg)
		last := pages[len(pages)-1]
		v1 := testfile.ID3v1("T", "A", "", "", "", 255)
		f.Add(slices.Concat(testfile.ID3v2(4, testfile.TextFrame(4, "TIT2", "x")), []byte{1, 2, 3}, ogg, v1))
		f.Add(slices.Concat(declaring(testfile.ID3v2(4, testfile.TextFrame(4, "TIT2", "x")), 1<<20), ogg)) // a tag past the end of the file
		f.Add(slices.Concat(ogg[:last.off], []byte("0123456789"), ogg[last.off:]))
		f.Add(slices.Concat([]byte("stray bytes"), ogg)) // no tag ahead of the stream
		f.Add(ogg[:len(ogg)-100])
		f.Add(slices.Concat(ogg[:len(ogg)-100], v1))
		f.Add(slices.Concat(testfile.OggPage(2, 0, 7, 0, []byte("fishead\x00\x03\x00")), ogg, testfile.OggPage(4, 0, 7, 1, nil)))
	}
	// Streams joined past the ID3 tags a file opens with, and a truncated MP3 with a tag after its last
	// whole frame.
	f.Add(slices.Concat(adtsStream(2, 2, 16), testfile.ID3v2(4), adtsStream(2, 2, 16), testfile.ID3v1("t", "", "", "", "", 255), adtsStream(2, 2, 16)))
	f.Add(slices.Concat(mp3Frames(3), testfile.ID3v2(4, testfile.TextFrame(4, "TSSE", "x")), mp3Frames(3)))
	// Headed MP3 streams joined, their tags between them, and a tag there that declares 1024 bytes it lacks.
	f.Add(slices.Concat(mp3InfoStream(3, 128, 576, 700), testfile.ID3v1("t", "", "", "", "", 255), testfile.ID3v2(4), mp3InfoStream(2, 192, 1105, 0), mp3Frames(2)))
	f.Add(slices.Concat(mp3InfoStream(3, 128, 576, 700), []byte("ID3\x04\x00\x00\x00\x00\x08\x00"), mp3InfoStream(3, 128, 576, 700)))
	// Behind such a tag, an ID3v1 tag and a tag whose body holds frames.
	f.Add(slices.Concat(mp3InfoStream(3, 128, 576, 700), []byte("ID3\x04\x00\x00\x00\x00\x08\x00"), testfile.ID3v1("t", "", "", "", "", 255), testfile.ID3v2(4, mp3Frames(2)),
		mp3InfoStream(3, 128, 576, 700)))
	truncated := mp3VBRStream(4, 6)
	truncated[43] = 3 // frame count and byte count present
	binary.BigEndian.PutUint32(truncated[48:52], 6*417)
	f.Add(slices.Concat(truncated, apeTagText(map[string]string{"Title": "a"}), trailerJunk(10)))
	// Streams cut inside a frame, then a tag longer than the frame's rest and junk.
	long := apeTagText(map[string]string{"Comment": strings.Repeat("c", 600)})
	f.Add(slices.Concat(truncated[:2*417+300], long, trailerJunk(10)))
	f.Add(slices.Concat(adtsStream(2, 3, 300)[:2*307+100], long, trailerJunk(10)))
	// Streams followed by two APE tags, junk, a Lyrics3 block and stacked ID3v1 tags: APE-tagged ones
	// whose audio end is known (WavPack, SV8) or not (SV7), and MP3, ADTS and FLAC, whose tags are all
	// legacy, the MP3 end found by a VBR header's byte count (notags.mp3) or by the frames, the FLAC
	// end by the frame walk over the one-frame stream or notags.flac.
	streams := [][]byte{wvBlock(1|wvRate44k|wvFinal, 4410, make([]byte, 16)), mpcSV8(44100, 0, 0, 2), mpcSV7(4, 0),
		mp3VBRStream(3, 3), mp3Frames(3), adtsStream(2, 3, 16), []byte(flacTail + "\xff\xf8\x19\x18\x00\xed\x00\x12\x34\x00\x12\x34\x60\x78")}
	for _, p := range []string{notagsMP3, notagsFLAC} {
		if b, err := os.ReadFile(p); err == nil {
			streams = append(streams, b)
		}
	}
	for _, stream := range streams {
		f.Add(slices.Concat(stream, apeTagText(map[string]string{"Title": "a"}), apeTagText(map[string]string{"Title": "b"}), trailerJunk(40),
			testfile.Lyrics3v2([2]string{"LYR", "x"}), testfile.ID3v1("t", "", "", "", "", 255), testfile.ID3v1("u", "", "", "", "", 255)))
	}
	// APE tags as other taggers and damaged files leave them, after a one-block WavPack stream: cover
	// items under several names with two of one role and one that does not decode; a tag marked
	// read-only whose footer counts fewer items than it holds; names outside the specification, a
	// terminated value, empty values and an external locator.
	oneBlock := wvBlock(1|wvRate44k|wvFinal, 4410, make([]byte, 16))
	apeSeed := func(count int, flags uint32, items ...ape.Item) []byte {
		b, err := ape.Render(items, 2000, true, flags)
		if err != nil {
			f.Fatal(err)
		}
		if count >= 0 {
			binary.LittleEndian.PutUint32(b[16:], uint32(count))
			binary.LittleEndian.PutUint32(b[len(b)-16:], uint32(count))
		}
		return slices.Concat(oneBlock, b)
	}
	f.Add(apeSeed(-1, 0, append(roleItems(), ape.Item{Key: "Cover Art (Back)", Data: []byte("no-nul"), Flags: 2},
		ape.Item{Key: "Cover Art (Artist)", Data: []byte("a.png\x00x"), Flags: 2})...))
	f.Add(apeSeed(1, 1, ape.Item{Key: "Title", Value: "T"}, ape.Item{Key: "Artist", Value: "A"}, ape.Item{Key: "Album", Value: "B"}))
	f.Add(apeSeed(-1, 0, ape.Item{Key: "X", Value: "one"}, ape.Item{Key: "Track\t", Value: "3/12"}, ape.Item{Key: "Title", Value: "T\x00"},
		ape.Item{Key: "Artist", Value: "A\x00\x00B"}, ape.Item{Key: "Genre", Value: "\x00"}, ape.Item{Key: "Link", Data: []byte("http://x"), Flags: 4}))
	// ASF text with bytes behind a NUL: a Content Description field, a descriptor name and value.
	f.Add(asfFile(asfStreamProperties(0x0161, 2, 44100, 16), asfContentDescriptionRaw(asfUTF16Raw("Ti\x00tle"), asfUTF16(""), asfUTF16(""), asfUTF16(""), asfUTF16("")),
		asfExtContentDescription(asfDescriptor{"WM/Genre\x00x", 0, asfUTF16("Rock\x00Pop")}, asfDescriptor{"WM/IsCompilation", 2, []byte{1, 0, 0, 0}})))
	// MP4 tag stores and properties: a store under moov.meta, alone and beside one under moov.udta; a
	// keys store under ffmpeg's names, with a key held twice, a non-text item and cover art; atoms in
	// encodings no rebuild renders; sound and video chunks placed by sample tables; a TrueHD entry
	// whose first sample opens with a major sync; bytes behind the last atom that form none.
	keysMeta := mp4MdtaMeta([]string{"title", "track", "software", "encoder", "com.apple.quicktime.rating.user", "com.apple.quicktime.artwork"},
		[]string{"T", "3/12", "QT", "Lavf"}, testfile.MP4Atom("free", make([]byte, 24)))
	f.Add(mp4MoovMetaFile(keysMeta))
	f.Add(mp4MoovMetaFile(testfile.MP4Atom("udta", slices.Concat(mp4UdtaText("\xa9nam", mp4QTTextEntry(langUnd, "U")),
		testfile.MP4Meta(testfile.MP4HdlrMdir(), testfile.MP4Ilst(testfile.MP4Text("\xa9nam", "T"))))), keysMeta))
	f.Add(testfile.MP4Assemble(testfile.MP4HdlrMdta(), testfile.MP4Keys("title", "com.apple.quicktime.rating.user", "covr"),
		testfile.MP4Ilst(testfile.MP4KeyItem(1, "T"), testfile.MP4KeyItemData(2, testfile.MP4Data(23, []byte{0x40, 0xA0, 0, 0})),
			testfile.MP4KeyItemData(3, testfile.MP4Data(13, testfile.JPEG())), testfile.MP4Atom("covr", testfile.MP4Data(14, testfile.PNG())))))
	f.Add(testfile.MP4Tagged(testfile.MP4Atom("gnre", testfile.MP4Data(0, []byte{0, 18})), testfile.MP4Text("\xa9gen", "Custom"),
		testfile.MP4Atom("trkn", testfile.MP4Data(0, []byte{0, 0, 0, 7})), testfile.MP4Atom("disk", testfile.MP4Data(0, []byte{0, 0, 0, 1, 0, 2, 0, 0})),
		testfile.MP4Atom("stik", testfile.MP4Data(22, []byte{2})), testfile.MP4Text("tvsh", "Show"), testfile.MP4Atom("tves", testfile.MP4Data(21, []byte{0, 0, 0, 2})),
		mp4Freeform("com.apple.iTunes", "ITUNESADVISORY", "2"), testfile.MP4Atom("rtng", testfile.MP4Data(21, []byte{1}))))
	f.Add(mp4AV(0x11, []byte("video one"), keysMeta))
	f.Add(mp4AV(0x11, nil)[:len(mp4AV(0x11, nil))-30])
	trueHD := testfile.MP4AssembleStsd(testfile.MP4Stsd(testfile.MP4StsdEntry("mlpa", 2, 16, 0,
		testfile.MP4Atom("dmlp", make([]byte, 10)))), nil, nil, nil, 96000)
	copy(trueHD[bytes.Index(trueHD, []byte("mdat"))+4:], majorSync(0xBA, 0x10, 0))
	f.Add(trueHD)
	f.Add(mp4AACFile(48000, 2, 48000, testfile.MP4EsdsRaw(0xDD, bytes.Repeat([]byte{0x5A}, 2000), mp4DescrLong)))
	for _, tail := range []string{"\x00\x00\x00\x05junk", "\x00\x00\x00\x01junk", "\x00\x00\x00\x01junk\x00\x00\x00\x00\x00\x00\x00\x09", "abc"} {
		f.Add(slices.Concat(testfile.MP4Tagged(testfile.MP4Text("\xa9nam", "T")), []byte(tail)))
	}
	// Regression seeds recovered from prior fuzz runs.
	f.Add([]byte("\x00\x00\x00\bftyp0000moov0")) // MP4: 8-byte ftyp box then a short moov tail
	f.Add([]byte("RIFF0000WAVE000000000"))       // WAV: RIFF/WAVE with ASCII-digit chunk sizes
	// MP4 ending in four bytes that form no atom, its chunk offset past them: a chapter edit's mdat went behind them, unread.
	f.Add([]byte("\x00\x00\x00\x1cftyp00000000000000000000\x00\x00\x01\x02moov\x00\x00\x00\xa4trak\x00\x00\x00\x9cmdia\x00\x00\x00 hdlr00000000soun000000000000\x00\x00\x00\x1c000000000000000000000000\x00\x00\x00Xminf\x00\x00\x00Pstbl\x00\x00\x004000000000000000000000000000000000000000000000000\x00\x00\x00\x14stco0000\x00\x00\x00\x010000\x00\x00\x00V0000000000000000000000000000000000000000000000000000000000000000000000000000000000\x00\x00\x00\x80mdat000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000\x00\x00\x00\x05"))
	// Ogg Opus whose first audio packet shares the OpusTags page: it parses but is not
	// page-aligned, so an edit's Prepare refuses with ErrUnalignedStream (accept-listed below).
	f.Add([]byte("OggS\x00\x02\x00\x00\x00\x00\x00\x00\x00\x004\x12\x00\x00\x00\x00\x00\x00\x16\xbb\xdb\t\x01\x13OpusHead\x01\x02\x00\x00\x80\xbb\x00\x00\x00\x00\x00OggS\x00\x00\xc0\x03\x00\x00\x00\x00\x00\x004\x12\x00\x00\x01\x00\x00\x00\xe3K\x9c\x11\x02\x10\nOpusTags\x00\x00\x00\x00\x00\x00\x00\x00AUDIOPKT!!"))
	f.Add([]byte{})
	f.Add(flacCommentPictureSeed()) // FLAC with a base64 METADATA_BLOCK_PICTURE comment (regression)
	// Owned comments nothing reads: a time that does not parse, a repeated chapter, a stray title,
	// an untimed and a second SYNCEDLYRICS, a cover comment that is not base64.
	f.Add(flacWithComments("CHAPTER001=bogus", "CHAPTER001NAME=Intro", "CHAPTER002=00:00:01.000", "CHAPTER002=00:00:05.000",
		"CHAPTER009NAME=Stray", "SYNCEDLYRICS=just words", "SYNCEDLYRICS=[00:01.00]sung", "SYNCEDLYRICS=[00:02.00]again",
		"METADATA_BLOCK_PICTURE=not~base64"))
	// A cover comment without its base64 padding, and one with a line break behind it.
	cover := commentPictureValue(wl.Picture{Type: wl.PicFrontCover, MIME: "image/png", Data: testfile.PNG()})
	f.Add(flacWithComments("METADATA_BLOCK_PICTURE="+strings.TrimRight(cover, "="), "METADATA_BLOCK_PICTURE="+cover+"\n"))
	// Values and a chapter title that are not valid UTF-8, and names that are no key's spelling.
	f.Add(flacWithComments("TITLE=caf\xe9", "TITLE=second", "CHAPTER001=00:00:00.000", "CHAPTER001NAME=Intr\xf6",
		"t\u0131tle=dotless", " ALBUM=padded", "GENRE =trail", "\u017fYNCEDLYRICS=long s"))
	if b, err := os.ReadFile(notagsMP3); err == nil {
		f.Add(slices.Concat(b, apeTagBinaryItem("Cover Art (Front)", slices.Concat([]byte("c.png\x00"), testfile.PNG())))) // a legacy APEv2 cover
		// Comment and lyrics frames with descriptions, a shared, an undefined and a garbage language.
		f.Add(append(testfile.ID3v2(4, commFrame(4, "eng", "", "a\x00b"), commFrame(4, "eng", "", "c"), commFrame(4, "XXX", "d", "e"),
			commFrame(4, "\xff\xfe\x01", "iTunNORM", "f"), usltFrame(4, "deu", "d", "g"), usltFrame(4, "deu", "d", "g")), b...))
	}
	f.Add(languageMKA()) // comments and a lyric with a TagLanguage

	ctx := context.Background()
	f.Fuzz(func(t *testing.T, data []byte) {
		doc, err := wl.Parse(ctx, wl.BytesSource(data))
		if err != nil {
			return // rejecting malformed input is fine; panicking is not
		}

		// Accessors on a valid document must not panic.
		_ = doc.Fields()
		_ = doc.Properties()
		_ = doc.Pictures()
		_ = doc.Warnings()
		_ = doc.Inspect()

		assertChapterTimes(t, doc.Format().String(), doc.Chapters())
		for _, l := range doc.LegacyContent() {
			assertChapterTimes(t, doc.Format().String()+" legacy "+l.Family.String(), l.Chapters)
		}

		// A no-op write must reproduce the exact input bytes. A read-only format may refuse any plan,
		// including a no-op, so accept that and skip the write round-trip.
		plan, err := doc.Edit().Prepare()
		if err != nil {
			if errors.Is(err, waxerr.ErrUnsupportedFormat) && !doc.Format().Writable() {
				return
			}
			// A file the parser flagged as having no audio essence (WarnNoAudioFrames) is refused by
			// Editor.Prepare (ErrInvalidData): the library declines to rewrite a contradictory file.
			if errors.Is(err, waxerr.ErrInvalidData) && hasWarning(doc, wl.WarnNoAudioFrames) {
				return
			}
			t.Fatalf("prepare on a parsed doc failed: %v", err)
		}
		var out bytes.Buffer
		if _, _, err := plan.Execute(ctx, wl.WriteTo(&out, wl.BytesSource(data))); err != nil {
			t.Fatalf("no-op write failed: %v", err)
		}
		if plan.IsNoOp() && !bytes.Equal(out.Bytes(), data) {
			t.Fatalf("no-op write changed bytes: in=%d out=%d", len(data), out.Len())
		}

		// The comment and lyrics items mirror the flat values on any accepted input.
		assertTextItemsMatch(t, doc)

		// An edit on accepted input must round-trip and re-parse. refused reports a refusal a codec
		// may make of some shapes: a chained Ogg (ErrChainedStream), a non-page-aligned Ogg
		// (ErrUnalignedStream), an oversized layout (ErrInvalidData), a structure past the read limit
		// (ErrSizeTooLarge), a fragmented MP4 (ErrFragmented), an MP4 carrying an unpatchable
		// absolute-offset box (ErrUnsupportedFormat), a Matroska layout the writer does not handle (no
		// reserved Void, a position that would overflow its width, a Title with no Info element:
		// ErrUnsupportedTag), a tag already at the frame, item or comment count a reader takes, or an MP4
		// whose crafted offsets would overflow a 32-bit table on a grow (ErrContentTooLarge), or any WMA,
		// which is read-only.
		roundTrip := func(edit func(*wl.Editor)) (refused bool) {
			ed := doc.Edit()
			edit(ed)
			plan2, err := ed.Prepare()
			if err != nil {
				if errors.Is(err, waxerr.ErrChainedStream) || errors.Is(err, waxerr.ErrInvalidData) ||
					errors.Is(err, waxerr.ErrUnalignedStream) || errors.Is(err, waxerr.ErrSizeTooLarge) ||
					errors.Is(err, waxerr.ErrContentTooLarge) ||
					errors.Is(err, waxerr.ErrUnsupportedTag) || errors.Is(err, waxerr.ErrFragmented) ||
					((doc.Format() == wl.FormatMP4 || doc.Format() == wl.FormatWMA) && errors.Is(err, waxerr.ErrUnsupportedFormat)) {
					return true
				}
				t.Fatalf("edit prepare failed: %v", err)
			}
			var out2 bytes.Buffer
			if _, _, err := plan2.Execute(ctx, wl.WriteTo(&out2, wl.BytesSource(data))); err != nil {
				t.Fatalf("edit write failed: %v", err)
			}
			edited, err := wl.Parse(ctx, wl.BytesSource(out2.Bytes()))
			if err != nil {
				t.Fatalf("re-parse of edited output failed: %v", err)
			}
			assertTextItemsMatch(t, edited)
			return false
		}
		if roundTrip(func(e *wl.Editor) { e.Set(tag.Title, "fuzz") }) {
			return
		}
		// Behind leading ID3v2 tags the output's audio must hash to the source's: the reader places
		// the end of the tags again there, by sizes the edit may have left wrong or moved the end of
		// the file past.
		if bytes.HasPrefix(data, []byte("ID3")) {
			if plan, err := doc.Edit().Set(tag.Album, "fuzz").Prepare(wl.WithVerifyEssence()); err == nil {
				if _, _, err := plan.Execute(ctx, wl.WriteTo(io.Discard, wl.BytesSource(data))); err != nil {
					t.Fatalf("edit behind leading tags, audio verified: %v", err)
				}
			}
		}
		// Comments and lyrics with qualifiers, whose frames or tags are rendered item by item beside
		// the file's own. A refusal here leaves the chapter write below to run.
		roundTrip(func(e *wl.Editor) {
			e.Add(tag.Comment, "fuzz").SetLyrics(wl.Lyrics{Text: "fuzz", Description: "d", Language: "fra"})
		})

		// Picture write: in a format whose pictures are named APE items, an added picture takes its
		// role's name beside the items the file holds. It must be in the output, and so must every
		// picture of another role the file held: only items under the added role's own name give way.
		switch doc.Format() {
		case wl.FormatWavPack, wl.FormatMonkeysAudio, wl.FormatMusepack:
			added := wl.Picture{Type: wl.PicArtist, Data: append(testfile.PNG(), 0x16)}
			pp, err := doc.Edit().AddPicture(added).Prepare()
			if err != nil {
				if errors.Is(err, waxerr.ErrInvalidData) || errors.Is(err, waxerr.ErrSizeTooLarge) || errors.Is(err, waxerr.ErrContentTooLarge) {
					return
				}
				t.Fatalf("picture edit prepare failed: %v", err)
			}
			var pout bytes.Buffer
			if _, _, err := pp.Execute(ctx, wl.WriteTo(&pout, wl.BytesSource(data))); err != nil {
				t.Fatalf("picture edit write failed: %v", err)
			}
			re, err := wl.Parse(ctx, wl.BytesSource(pout.Bytes()))
			if err != nil {
				t.Fatalf("re-parse of picture-edited output failed: %v", err)
			}
			pics := re.Pictures()
			if !slices.ContainsFunc(pics, func(p wl.Picture) bool { return p.Type == added.Type && bytes.Equal(p.Data, added.Data) }) {
				t.Fatalf("the added picture is not in the output (%d pictures)", len(pics))
			}
			same := func(a, b wl.Picture) bool { return a.Type == b.Type && bytes.Equal(a.Data, b.Data) }
			for _, held := range doc.Pictures() {
				if held.Type == added.Type {
					continue
				}
				count := func(in []wl.Picture) int {
					n := 0
					for _, p := range in {
						if same(p, held) {
							n++
						}
					}
					return n
				}
				if before, after := count(doc.Pictures()), count(pics); after != before {
					t.Fatalf("the output holds %d of the file's %d %s pictures of %d bytes", after, before, held.Type, len(held.Data))
				}
			}
		}

		// Chapter writes: a chapter edit on an accepted MP4 rebuilds the QuickTime chapter track, and a
		// clear removes it; on an accepted Matroska an edit re-renders the Chapters element. A crafted
		// shape that parses must not panic that rewrite, and its output must re-parse.
		chapterWrite := func(what string, chs ...wl.Chapter) {
			cp, err := doc.Edit().SetChapters(chs...).Prepare()
			if err != nil {
				if errors.Is(err, waxerr.ErrInvalidData) || errors.Is(err, waxerr.ErrSizeTooLarge) ||
					errors.Is(err, waxerr.ErrContentTooLarge) ||
					errors.Is(err, waxerr.ErrUnsupportedTag) || errors.Is(err, waxerr.ErrFragmented) ||
					(doc.Format() == wl.FormatMP4 && errors.Is(err, waxerr.ErrUnsupportedFormat)) {
					return
				}
				t.Fatalf("%s prepare failed: %v", what, err)
			}
			var cout bytes.Buffer
			if _, _, err := cp.Execute(ctx, wl.WriteTo(&cout, wl.BytesSource(data))); err != nil {
				t.Fatalf("%s write failed: %v", what, err)
			}
			if _, err := wl.Parse(ctx, wl.BytesSource(cout.Bytes())); err != nil {
				t.Fatalf("re-parse of the %s output failed: %v", what, err)
			}
		}
		if doc.Format() == wl.FormatMP4 || doc.Format() == wl.FormatMatroska {
			chapterWrite("chapter edit", wl.Chapter{Start: 0, End: time.Second, Title: "a"}, wl.Chapter{Start: time.Second, Title: "b"})
		}
		if doc.Format() == wl.FormatMP4 {
			chapterWrite("chapter clear")
		}
	})
}

// FuzzChainedMP4ChapterWrite exercises the returned-document chapter-write path. A tag edit grows
// ilst inside meta, then a follow-up SetChapters on that returned document must splice chpl into
// self-consistent bytes and parse again cleanly.
func FuzzChainedMP4ChapterWrite(f *testing.F) {
	for _, p := range []string{sampleM4B, sampleMP4, notagsMP4} {
		if b, err := os.ReadFile(p); err == nil {
			f.Add(b)
		}
	}
	ctx := context.Background()
	// Some parsed fuzz inputs are still unwritable: oversized layouts, offsets a grow would take
	// past a 32-bit table, unrepresentable tags, or content-unrecognized rewrites.
	accept := func(err error) bool {
		return errors.Is(err, waxerr.ErrInvalidData) || errors.Is(err, waxerr.ErrSizeTooLarge) ||
			errors.Is(err, waxerr.ErrContentTooLarge) ||
			errors.Is(err, waxerr.ErrUnsupportedTag) || errors.Is(err, waxerr.ErrUnsupportedFormat) ||
			errors.Is(err, waxerr.ErrFragmented)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		doc, err := wl.Parse(ctx, wl.BytesSource(data))
		if err != nil || doc.Format() != wl.FormatMP4 {
			return // only the MP4 chained-write path is under test here
		}
		// 1. Grow ilst; the returned document is the base of the chained edit.
		p1, err := doc.Edit().Set(tag.Title, "a substantially longer title that grows the ilst region").Prepare()
		if err != nil {
			if accept(err) {
				return
			}
			t.Fatalf("tag-grow prepare failed: %v", err)
		}
		var w1 bytes.Buffer
		res1, _, err := p1.Execute(ctx, wl.WriteTo(&w1, wl.BytesSource(data)))
		if err != nil {
			t.Fatalf("tag-grow write failed: %v", err)
		}
		// 2. SetChapters on the returned document splices chpl into the cached udta bytes.
		p2, err := res1.Edit().SetChapters(
			wl.Chapter{Start: 0, End: time.Second, Title: "a"},
			wl.Chapter{Start: time.Second, Title: "b"},
		).Prepare()
		if err != nil {
			if accept(err) {
				return
			}
			t.Fatalf("chained chapter prepare failed: %v", err)
		}
		var w2 bytes.Buffer
		if _, _, err := p2.Execute(ctx, wl.WriteTo(&w2, wl.BytesSource(w1.Bytes()))); err != nil {
			t.Fatalf("chained chapter write failed: %v", err)
		}
		// 3. The twice-edited output must parse cleanly.
		if _, err := wl.Parse(ctx, wl.BytesSource(w2.Bytes())); err != nil {
			t.Fatalf("re-parse of chained chapter output failed: %v", err)
		}
	})
}

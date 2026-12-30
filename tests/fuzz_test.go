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
		sampleAAC, notagsAAC, sampleRF64, sampleWV, notagsWV, sampleAPE, notagsAPE, sampleWMA, notagsWMA, chaptersMPC, sv7MPC,
		sv8Stereo, sv8Mono, sv8Pipe, sv8SilentTail,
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
	// Each container that owns no leading ID3v2 tag, behind the one mid3v2 writes.
	for _, p := range []string{sampleWAV, sampleAIFF, sampleMKA, sampleMP4, sampleWMA} {
		if b, err := os.ReadFile(p); err == nil {
			f.Add(slices.Concat(mid3v2Tag(4, "Title", "Artist"), b))
		}
	}
	f.Add(slices.Concat(mid3v2Tag(4, "Title", "Artist"), mp4FragAAC()))         // a fragmented MP4 behind it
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
	f.Add(slices.Concat(mp3Frames(3), mp3InfoStream(3, 128, 576, 1080)))                                        // headerless MP3 frames, a headed stream of their bitrate joined behind
	f.Add(slices.Concat(mp3Frames(3), apeTagItems(apeItem{"Odd~Name", []byte("v"), false})))                    // a legacy APEv2 text item whose name no key takes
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
		// A copy of the stream's first bytes ahead of it, and of its bytes from 1200 on, as a tag grown in
		// place leaves them, in a tag past the end of the file.
		f.Add(slices.Concat(declaring(testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "T"), b[:1000]), len(b)+1000), b))
		f.Add(slices.Concat(declaring(testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "T"), b[1200:1200+5*417+100]), len(b)+1000), b))
		// A v2.4 tag of a true size, a PRIV holding two MPEG frames ahead of a TALB that runs on.
		f.Add(slices.Concat(testfile.ID3v2(4, testfile.TextFrame(4, "TIT2", "T"), testfile.ID3Frame(4, "PRIV", slices.Concat([]byte("o\x00"), mp3Frames(2))),
			[]byte("TALB"), testfile.Syncsafe(110), []byte{0, 0}, []byte("\x00Tag Album")), b))
	}
	// Copies of a stream of frames no two alike in a tag past the end of the file, and a stream that
	// opens with frames alike.
	{
		var distinct, broken []byte
		for i := range 40 {
			fr := slices.Concat([]byte{0xFF, 0xFB, 0x90, 0x00}, make([]byte, 413))
			for k := 4; k < len(fr); k += 8 {
				fr[k] = byte(i + 1)
			}
			distinct = append(distinct, fr...)
			if broken = append(broken, fr...); i == 9 {
				broken = append(broken, "JUNKJUN"...)
			}
		}
		title := testfile.TextFrame(3, "TIT2", "T")
		for _, c := range []struct{ lead, stream []byte }{
			{slices.Concat(title, distinct[:16*417]), distinct},                                                                                  // its first 16 frames
			{slices.Concat(title, distinct[417:16*417], []byte{1, 1, 1}), distinct},                                                              // frames from its second, bytes no frame holds behind
			{slices.Concat(title, broken[417:30*417+7]), broken},                                                                                 // holding a break of its own, 20 frames behind it
			{title, slices.Concat(mp3Frames(3), distinct)},                                                                                       // no copy: three frames alike open the stream
			{title, slices.Concat(paddedSilence(24, 70), distinct)},                                                                              // silence that repeats with its padding, cut ahead of its short frame
			{slices.Concat(title, paddedSilence(0, 36), distinct[:4*417]), slices.Concat(paddedSilence(0, 36), distinct)},                        // a copy opening in silence
			{title, slices.Concat(markedFrame(false, 500), markedFrame(false, 501), markedFrame(false, 500), markedFrame(false, 501), distinct)}, // two frames that alternate, twice
		} {
			f.Add(slices.Concat(declaring(testfile.ID3v2(3, c.lead), len(c.stream)+1000), c.stream))
		}
	}
	// ADTS frames of 8000 bytes, a run of them resuming inside the second's body, ahead of frames of
	// another channel layout, behind a tag past the end of the file.
	{
		run := make([]byte, 36000)
		for _, at := range []int{0, 8000, 12000, 20000, 28000} {
			copy(run[at:], adtsStream(2, 1, 7993)[:7])
		}
		audio := slices.Concat(run, adtsStream(3, 40, 200))
		f.Add(slices.Concat(declaring(testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "T")), len(audio)+1000), audio))
	}
	for _, damaged := range damagedMatroska() {
		f.Add(damaged)
	}
	for _, scoped := range scopedMatroska() {
		f.Add(scoped)
	}
	// Matroska blocks the length walk counts, whole and cut inside the last, sized and of unknown size.
	for _, unknown := range []bool{false, true} {
		data := opusFile(unknown)
		f.Add(data)
		f.Add(data[:len(data)-30])
	}
	// MP4s whose first samples are read: HE-AAC whose config leaves SBR to its frames, and Opus whose
	// first sample states its packet short.
	f.Add(mp4ImplicitAAC(22050, 2, 22050, 1024, []byte{0x13, 0x90}, adtsBlocks(f, heaacAAC, 4)))
	f.Add(mp4OpusFile(nil, 312, 0xF8, []int{648, 960, 960}))
	// Every lacing of MP3 under header removal, Vorbis laced, an E-AC-3 track beside video, and Opus
	// first seen two clusters into a movie.
	{
		f.Add(mkvMovie(testfile.AudioTrack(2, "A_OPUS", 48000, 2, 0, testfile.El(testfile.IDCodecPrivate, testfile.OpusHead(312))),
			mkvStamps(3, 960, 312, 48000, 2014), 16, func(_ int, tc int16) []byte { return testfile.SimpleBlock(2, tc, testfile.NoLacing, opus20) }))
		mp3 := mkvPacket(417, mp3Head...)[2:]
		f.Add(testfile.AudioFile(0, 0, [][]byte{testfile.AudioTrack(1, "A_MPEG/L3", 44100, 2, 0, testfile.HeaderRemoval(mp3Head[:2]))},
			testfile.Cluster(0, testfile.SimpleBlock(1, 0, testfile.XiphLacing, mp3, mp3), testfile.SimpleBlock(1, 52, testfile.EBMLLacing, mp3, mp3[:300], mp3),
				testfile.SimpleBlock(1, 130, testfile.FixedLacing, mp3, mp3))))
		f.Add(testfile.AudioFile(0, 100, [][]byte{testfile.AudioTrack(1, "A_VORBIS", 44100, 2, 0, testfile.El(testfile.IDCodecPrivate, vorbisPrivate()))},
			testfile.Cluster(0, testfile.SimpleBlock(1, 0, testfile.XiphLacing, mkvPacket(300, 0x02), mkvPacket(20, 0x00), mkvPacket(20, 0x02)))))
		video := testfile.El(testfile.IDTrackEntry, testfile.Uint(testfile.IDTrackNumber, 1), testfile.Uint(testfile.IDTrackType, testfile.TrackVideo))
		f.Add(testfile.AudioFile(0, 100, [][]byte{video, testfile.AudioTrack(2, "A_EAC3", 48000, 2, 0, testfile.Uint(testfile.IDDefaultDuration, 32000000))},
			testfile.Cluster(0, testfile.SimpleBlock(1, 0, testfile.NoLacing, make([]byte, 64)), testfile.BlockGroup(testfile.BlockBody(2, 0, testfile.NoLacing, make([]byte, 64)),
				testfile.Uint(testfile.IDBlockDuration, 32), testfile.Int(testfile.IDDiscardPadding, 1000000)))))
		// HE-AACv2 frames under a config that leaves parametric stereo to them, as mkvmerge muxes ADTS.
		f.Add(testfile.AudioFile(0, 0, [][]byte{testfile.AudioTrack(1, "A_AAC", 24000, 1, 0, testfile.El(testfile.IDCodecPrivate, []byte{0x13, 0x08, 0x56, 0xe5, 0x98}))},
			testfile.Cluster(0, testfile.SimpleBlock(1, 0, testfile.XiphLacing, adtsBlocks(f, "../testdata/heaac_v2.aac", 4)...))))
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
	// read as; free-format streams; and a tag the end of the file cuts.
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
		// A free-format stream behind a tag overstating inside it, behind bytes no frame holds, and its
		// second header damaged behind a tag past the end; a tag frame holding free-format frames to its end.
		free := mp3FreeFrames(6, 96, true)
		f.Add(slices.Concat(declaring(small, len(free)/2), free))
		f.Add(slices.Concat(declaring(small, len(free)/2+3), []byte{1, 2, 3}, free))
		damaged := slices.Clone(free)
		damaged[97] = 0
		f.Add(slices.Concat(declaring(small, 1<<20), damaged))
		f.Add(slices.Concat(declaring(testfile.ID3v2(4, testfile.ID3Frame(4, "PRIV", mp3FreeFrames(4, 96, false)), []byte("ZZZZ\x00\x00\x00\x40\x00\x00")), 1<<20), free))
		if crc, err := os.ReadFile(freeformatCRCMP3); err == nil {
			f.Add(slices.Concat(declaring(small, len(crc)/2), crc)) // its frames protected by a CRC
		}
		// UTF-16 synced lyrics, each line behind a byte-order mark and a newline, in a tag past the end.
		lyrics := slices.Concat([]byte{1}, []byte("eng"), []byte{2, 1}, utf16Text("", false, true))
		for i := range 4 {
			lyrics = slices.Concat(lyrics, utf16Text("\nline "+string(rune('0'+i)), false, true), testfile.BE32(1000*(i+1)))
		}
		f.Add(slices.Concat(declaring(testfile.ID3v2(3, testfile.ID3Frame(3, "SYLT", lyrics)), 1<<20), mp3Frames(3)))
		// A picture whose pixels spell Layer III headers a frame apart, in a tag past the end.
		picture := slices.Concat([]byte{0}, []byte("image/bmp\x00"), []byte{3, 0}, bmpImage(0, 0xFB, 0xFF))
		f.Add(slices.Concat(declaring(testfile.ID3v2(4, testfile.ID3Frame(4, "APIC", picture)), 1<<20), mp3Frames(3)))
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
		f.Add(oggCutFirstPage(ogg))                   // bytes ahead of the first page shaped as one beginning a stream
		f.Add(slices.Concat(forgedVorbisPage(), ogg)) // a page beginning a stream, its checksum failing, ahead of the first
		if opus, err := os.ReadFile(sampleOpus); err == nil {
			f.Add(slices.Concat(ogg, opus[:len(opus)-100], ogg[:pages[1].off+10])) // a chain of three links, its second cut short ahead of the third, the file ending in the third's header pages
		}
		// Opus whose bytes among its header pages are shaped as a page of the stream that a header
		// rebuild could complete, ahead of an ID3v1 tag, with its OpusHead or one of 16 bytes; and Opus
		// behind a page beginning a stream whose lacing values overstate it past a page continuing it.
		if opus, err := os.ReadFile(sampleOpus); err == nil {
			first := oggPages(opus)[0].len
			cut := slices.Concat([]byte("OggS\x00\x00"), make([]byte, 8), opus[14:18], testfile.LE32(1), make([]byte, 4), []byte{255}, bytes.Repeat([]byte{255}, 255))
			f.Add(slices.Concat(opus[:first], cut, opus[first:], v1))
			short := testfile.OggPage(opus[5], 0, binary.LittleEndian.Uint32(opus[14:18]), 0, opus[27+int(opus[26]) : first][:16])
			f.Add(slices.Concat(short, cut, opus[first:], v1))
			f.Add(slices.Concat(short, opus[first:])) // an OpusHead of 16 bytes, which holds no gain
			for _, n := range []int{20, 255} {
				f.Add(slices.Concat([]byte("OggS\x00\x02"), make([]byte, 8), testfile.LE32(7), make([]byte, 8), []byte{byte(n)}, bytes.Repeat([]byte{255}, n),
					[]byte("OpusHead"), testfile.OggPage(0, 0, 7, 1, []byte("x")), opus))
			}
		}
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
	f.Add(slices.Concat(mp3InfoStream(3, 128, 576, 700), mp3FreeInfoStream(4, 208, 576, 700, true), mp3FreeFrames(3, 96, false))) // free-format streams, headed and not, joined behind one that states its bitrate
	// A tag between joined streams whose size overstates by three frames of a stream with no header
	// behind it, and one over a whole stream, in MP3 and in ADTS.
	f.Add(slices.Concat(mp3InfoStream(3, 128, 576, 700), overBy(3*417), mp3Frames(6)))
	f.Add(slices.Concat(mp3InfoStream(3, 128, 576, 700), overBy(3*417), mp3InfoStream(2, 128, 576, 0), mp3InfoStream(2, 128, 576, 0)))
	f.Add(slices.Concat(adtsStream(2, 2, 16), overBy(3*23), adtsStream(2, 6, 16)))
	f.Add(slices.Concat(adtsStream(2, 2, 16), overBy(2*23), adtsStream(2, 2, 16), adtsStream(2, 2, 16)))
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
	// Ogg Opus whose one audio page holds no byte: no audio, so an edit is refused at Prepare.
	f.Add([]byte("OggS\x00200000000d\x0f\x06d00000000\x01\x13OpusHead00000000000OggS\x00000000000d\x0f\x06d00000000\x01=OpusTags\f\x00\x00\x00000000000000\x01\x00\x00\x00\x1d\x00\x00\x0000000000000000000000000000000OggS\x00000000000d\x0f\x06d00000000\x00"))
	// Ogg Opus ended by a page of no segments at one past its last position, as liquidsoap ends a link.
	f.Add([]byte("OggS\x00\x02\x00\x00\x00\x00\x00\x00\x00\x00\x01\x00\x00\x00\x00\x00\x00\x00\x9a\x91\xa9\xa1\x01\x13OpusHead\x01\x02\x00\x00\x80\xbb\x00\x00\x00\x00\x00OggS\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x01\x00\x00\x00\x01\x00\x00\x00\xd1\xb67D\x01\x11OpusTags\x01\x00\x00\x00v\x00\x00\x00\x00OggS\x00\x00\xc0\x03\x00\x00\x00\x00\x00\x00\x01\x00\x00\x00\x02\x00\x00\x00\xf3\xe58\xde\x01\x01\x08OggS\x00\x04\xc1\x03\x00\x00\x00\x00\x00\x00\x01\x00\x00\x00\x03\x00\x00\x00\xf0\xccs\xf9\x00"))
	// Ogg Opus chain whose first link ends in a page header with its body gone, the next link beginning inside the bytes it claims.
	f.Add([]byte("OggS\x00\x02\x00\x00\x00\x00\x00\x00\x00\x00\x01\x00\x00\x00\x00\x00\x00\x00\x9a\x91\xa9\xa1\x01\x13OpusHead\x01\x02\x00\x00\x80\xbb\x00\x00\x00\x00\x00OggS\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x01\x00\x00\x00\x01\x00\x00\x00\xd1\xb67D\x01\x11OpusTags\x01\x00\x00\x00v\x00\x00\x00\x00OggS\x00\x00\xc0\x03\x00\x00\x00\x00\x00\x00\x01\x00\x00\x00\x02\x00\x00\x00\xf3\xe58\xde\x01\x01\x08OggS\x00\x04\x80\x07\x00\x00\x00\x00\x00\x00\x01\x00\x00\x00\x03\x00\x00\x00P\x02\xaaZ\x01(OggS\x00\x02\x00\x00\x00\x00\x00\x00\x00\x00\x02\x00\x00\x00\x00\x00\x00\x00\x0fU\xa9X\x01\x13OpusHead\x01\x02\x00\x00\x80\xbb\x00\x00\x00\x00\x00OggS\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x02\x00\x00\x00\x01\x00\x00\x00Y\xa2\xa5&\x01\x11OpusTags\x01\x00\x00\x00v\x00\x00\x00\x00OggS\x00\x00\xc0\x03\x00\x00\x00\x00\x00\x00\x02\x00\x00\x00\x02\x00\x00\x00\xd2\xdb\xe9\xbd\x01\x01\x08OggS\x00\x04\xc1\x03\x00\x00\x00\x00\x00\x00\x02\x00\x00\x00\x03\x00\x00\x00H+^\xc4\x00"))
	// Ogg Opus chain whose first link holds header pages and an empty end page alone, so the next link is read in its place.
	f.Add([]byte("OggS\x00\x02\x00\x00\x00\x00\x00\x00\x00\x00\x01\x00\x00\x00\x00\x00\x00\x00\x9a\x91\xa9\xa1\x01\x13OpusHead\x01\x02\x00\x00\x80\xbb\x00\x00\x00\x00\x00OggS\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x01\x00\x00\x00\x01\x00\x00\x00\xd1\xb67D\x01\x11OpusTags\x01\x00\x00\x00v\x00\x00\x00\x00OggS\x00\x04\x01\x00\x00\x00\x00\x00\x00\x00\x01\x00\x00\x00\x02\x00\x00\x002\x8e5\x90\x00OggS\x00\x02\x00\x00\x00\x00\x00\x00\x00\x00\x02\x00\x00\x00\x00\x00\x00\x00\x0fU\xa9X\x01\x13OpusHead\x01\x02\x00\x00\x80\xbb\x00\x00\x00\x00\x00OggS\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x02\x00\x00\x00\x01\x00\x00\x00Y\xa2\xa5&\x01\x11OpusTags\x01\x00\x00\x00v\x00\x00\x00\x00OggS\x00\x00\xc0\x03\x00\x00\x00\x00\x00\x00\x02\x00\x00\x00\x02\x00\x00\x00\xd2\xdb\xe9\xbd\x01\x01\x08OggS\x00\x04\x80\x07\x00\x00\x00\x00\x00\x00\x02\x00\x00\x00\x03\x00\x00\x00\xe5\xa7\xb8N\x01\x01\x08"))
	// MP3 whose Info header counts its own frame, no extension vouching for it, as xingmux writes one.
	f.Add(mp3Restated(mp3InfoStream(2, 128, 0, 0), 3, "", 0))
	// WMA cut after five packets sent ahead of their presentation, as Windows Media Foundation sends them.
	if b, err := os.ReadFile(sampleWMA); err == nil {
		f.Add(wmfShaped(b)[:sampleWMAPackets+5*sampleWMAPacketLen])
		// The same cut, its first packet's replicated data length a dword with its top bit set.
		cut := slices.Clone(b[:sampleWMAPackets+5*sampleWMAPacketLen])
		copy(cut[sampleWMAPackets:], []byte{0x82, 0, 0, 0x01, 0x43, 0, 0, 0, 0, 0, 0, 0x42, 0x01, 0, 0, 0, 0x80, 0, 0, 0, 0, 0, 0})
		f.Add(cut)
	}
	f.Add(relaidJoin)     // Musepack whose audio and trailing bytes a rewrite joins into an APE footer
	f.Add(relaidOverlap)  // Musepack whose older tag a rewrite uncovers, dropping the duplicate over it
	f.Add(relaidOverlaps) // the same behind trailing bytes, a Lyrics3 block and an ID3v1 tag
	// Musepack SV8 cut in a packet's length, which a rewrite's trailing bytes make none.
	f.Add(slices.Concat(readFixture(f, sv8Stereo)[:48], apeTag(map[string]string{"Title": "Relaid"}), bytes.Repeat([]byte{0xA5}, 40)))
	f.Add(relaidBudget) // Musepack whose ID3v1 tags spend the tags a scan takes, which only a strip gives back
	f.Add(relaidADTS)   // ADTS whose stream runs on from the tag a strip uncovers, which the strip's read must not count
	// WavPack whose damaged first block only a block past the audio, running on into the APE tag an edit
	// replaces, witnessed: the parse refuses it.
	f.Add([]byte("ID3000000000000000\x10\x04\x0000000\x00\x00\x00\x0000008A020000wvpk0000\x10\x04\x0000000\x00\x00\x00\x0000008002APETAGEX00000\x00\x00\x000000000A00000000"))
	// SV8 behind a stray tag, a stale marker between whose first packet the tag an edit writes behind
	// the stream lets fit: an edit keeping the tag holds those bytes in it, or here is refused.
	f.Add([]byte("ID300000000MPCKMPCKSH\x0f0000\b1000000"))
	// WavPack whose first block states a size past the end of the file, read short: the tag an edit
	// writes behind the stream would read as part of that block, so the file is read-only.
	f.Add([]byte("ID300000000wvpk9\x00\x00\x00\x10\x04000000000000000A00000000000000\x10\x040000000000000000000000"))
	// WavPack behind a stray tag found where it is only as the file ends: the APE tag an edit writes
	// completes a block header the end of the file cuts, and the tag would read on, so it is not kept.
	f.Add([]byte("ID3\x040A\x00\x00\x00$0wvpk0\x00\x00\x00\x10\x040000000000000000000000000wvpk0000\x10\x04000000000000wvpk0000\x10\x04"))
	// Streams behind a stray tag whose declared size a rewrite writes true, and Ogg read-only for bytes
	// between its header pages shaped as a page of the stream.
	f.Add(strayFramePastTheEnd)   // FLAC, a frame of the tag past the end of the file
	f.Add(strayExtHeaderFLAC)     // FLAC, the tag's extended header past the end
	f.Add(strayExtHeaderAPE)      // Monkey's Audio, the tag's extended header past the end
	f.Add(strayOverStream())      // FLAC, a frame of the tag over the stream inside the file
	f.Add(oggCutPageAmongHeaders) // Ogg FLAC
	f.Add(slices.Concat(testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "T"), bytes.Repeat([]byte{1}, 8), []byte("fLaC\x00\x00\x00\x22"), bytes.Repeat([]byte{1}, 8)),
		[]byte(flacTail+"\xff\xf8\x19\x18\x00\xed\x00\x12\x34\x00\x12\x34\x60\x78"))) // FLAC behind a stray tag of a true size holding a stale marker
	f.Add(cutMarkerAtDeclaredEnd) // WavPack whose block holds a marker cut short where the stray tag declares its end
	// The same with an APE tag, and with zeros, behind the audio, which make the marker's header whole.
	f.Add(slices.Concat(cutMarkerAtDeclaredEnd, apeTagText(map[string]string{"Title": "Behind"})))
	f.Add(slices.Concat(cutMarkerAtDeclaredEnd, make([]byte, 64)))
	f.Add(markerPastTheAudio) // WavPack whose block holds a marker whose header runs past the audio into the tags
	// WavPack block headers back to back behind a tag past the end, each holding the rest in its body.
	headers := wvBlock(1|wvRate44k|wvInitial|wvFinal, 4410, nil)
	binary.LittleEndian.PutUint32(headers[4:8], 64*32+8)
	f.Add(slices.Concat(declaring(testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "T")), 2*64*32+1100), bytes.Repeat(headers, 64),
		bytes.Repeat([]byte{0xFF, 0xF1, 0x50, 0x80, 0x00, 0xFF, 0xFC}, 2), make([]byte, 64*32+64)))
	// MPEG frames behind a tag past the end of the file, the 31st stating 48 kHz, its rate damaged.
	flipped := mp3Frames(60)
	flipped[30*417+2] = 0x94
	f.Add(slices.Concat(declaring(testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "T")), len(flipped)+1000), flipped))
	// Two MPEG streams joined, 44.1 kHz then 48 kHz, behind a tag past the end of the file.
	joined := slices.Concat(mp3Frames(60), []byte("no frame's bytes"), bytes.Repeat(slices.Concat([]byte{0xFF, 0xFB, 0x94, 0x00}, make([]byte, 380)), 40))
	f.Add(slices.Concat(declaring(testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "T")), len(joined)+1000), joined))
	// MPEG frames at 48 kHz right ahead of a stream at 44.1 kHz, in a tag declaring its end where it
	// begins; and a copy from its second frame of a stream broken behind its tenth, ending where a
	// frame ends, in a tag past the end of the file.
	stale48 := bytes.Repeat(slices.Concat([]byte{0xFF, 0xFB, 0x94, 0x00}, make([]byte, 380)), 3)
	f.Add(slices.Concat(testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "T"), stale48), mp3Frames(20)))
	var broken []byte
	for i := range 30 {
		frame := slices.Concat([]byte{0xFF, 0xFB, 0x90, 0x00}, bytes.Repeat([]byte{byte(i)}, 413))
		if broken = append(broken, frame...); i == 9 {
			broken = append(broken, "JUNKJUN"...)
		}
	}
	f.Add(slices.Concat(declaring(testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "T"), broken[417:16*417+7]), len(broken)+1000), broken))
	if wv, err := os.ReadFile(sampleWV); err == nil {
		// The stream's first block cut 1000 bytes short ahead of it, its first two blocks and its third
		// so cut, and its first block whole, in a tag past the end of the file.
		first := int(binary.LittleEndian.Uint32(wv[4:8])) + 8
		f.Add(slices.Concat(declaring(testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "T"), wv[:first-1000]), len(wv)+1000), wv))
		f.Add(slices.Concat(declaring(testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "T"), wv[:56010-1000]), len(wv)+1000), wv))
		f.Add(slices.Concat(declaring(testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "T"), wv[:first]), len(wv)+1000), wv))
		// The first block's marker damaged, behind a tag whose last frame runs on into it and behind one
		// of a true size; the second block's marker and size damaged.
		damaged := slices.Clone(wv)
		copy(damaged, "xxxx")
		f.Add(slices.Concat(declaring(overrunningTag(3, 30), len(wv)+1000), damaged))
		f.Add(slices.Concat(testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "T")), damaged))
		damaged = slices.Clone(wv)
		copy(damaged[first:], "xxxxxxxx")
		f.Add(damaged)
		// The second block's size, its marker whole, running 100 bytes on into the third.
		damaged = slices.Clone(wv)
		binary.LittleEndian.PutUint32(damaged[first+4:], binary.LittleEndian.Uint32(damaged[first+4:])+100)
		f.Add(damaged)
		// The second block's 32 header bytes gone, alone and behind a tag whose last frame runs on into
		// the first block, declaring its end on the third.
		third := first + int(binary.LittleEndian.Uint32(wv[first+4:first+8])) + 8
		damaged = slices.Clone(wv)
		copy(damaged[first:], make([]byte, 32))
		f.Add(damaged)
		f.Add(slices.Concat(declaring(overrunningTag(3, 30), third), damaged))
		f.Add(wv[:third-100]) // cut inside the second block
	}
	f.Add([]byte("ID3\x040A\x00\x00\x00$0wvpk0\x00\x00\x00\x10\x04000000000k00000000wvpk0000\x10\x0400000000000$0wvpk0w")) // WavPack behind a stray tag, its blocks cut
	f.Add(descriptorAPEStream(1, 1000, 1200, 800)[:1500])                                                                  // Monkey's Audio cut inside its second frame
	f.Add(legacyAPEStream(3, 1000, 1)[:1500])                                                                              // pre-3.98 Monkey's Audio cut inside its second frame
	if b, err := os.ReadFile(sv7MPC); err == nil {
		f.Add(b[:6000]) // SV7 cut inside a frame
	}
	if b, err := os.ReadFile(sv8Stereo); err == nil {
		f.Add(b[:49])    // SV8 cut behind its first audio packet's header
		f.Add(b[:1500])  // SV8 cut inside its third frame
		f.Add(b[:15829]) // SV8 cut a byte short of its first audio packet's end
	}
	if b, err := os.ReadFile(sv8Pipe); err == nil {
		f.Add(b[:4000]) // SV8 written to a pipe, cut inside its audio packet
	}
	if b, err := os.ReadFile(sampleWMA); err == nil {
		f.Add(b[:sampleWMAPackets+5*sampleWMAPacketLen+1000]) // WMA cut inside a packet
		f.Add(asfPiped(f, b, asfEndOfStream))                 // WMA written to a pipe, its Data Object's size unset
		// WMV written to a pipe, its Simple Index Object longer than a packet.
		f.Add(asfPiped(f, b, slices.Concat(asfSimpleIndex(600), asfEndOfStream), asfVideoStreamProperties()))
	}
	if b, err := os.ReadFile(windowsWMA); err == nil {
		f.Add(b[:windowsWMAPackets+3*windowsWMAPacketLen+1000]) // Windows WMA under the bit reservoir, cut inside a superframe
	}
	// WMA Pro and Voice cut after a packet whose last frame runs on into the next.
	if b, err := os.ReadFile(proWMA); err == nil {
		f.Add(b[:1699+5*1565])
	}
	if b, err := os.ReadFile(voiceWMA); err == nil {
		f.Add(b[:1727+8*479])
	}
	if b, err := os.ReadFile(proTrimWMA); err == nil {
		f.Add(b) // whole, its frames stating trims
	}
	f.Add(testfile.AudioFile(0, 0, [][]byte{mkvACM(0x0161, 40, []byte{4: 2, 9: 0})}, testfile.Cluster(0,
		testfile.SimpleBlock(1, 0, testfile.XiphLacing, append([]byte{0x37}, make([]byte, 39)...), append([]byte{0x35}, make([]byte, 39)...))))) // WMA v2 in Matroska

	// Matroska tracks counted by what their frames say of themselves: TrueHD, joined, ALAC and WavPack.
	first, last := truehdUnit(true), truehdUnit(false, 0xD2, 0x34, 0xE0, 0x0A)
	for codec, blocks := range map[string][][]byte{
		"A_TRUEHD":   {first, last, slices.Concat(first, truehdUnit(false), last)},
		"A_ALAC":     {mkvPacket(80, 0x20, 0, 0x04), mkvPacket(80, 0x20, 0, 0x14, 0, 0, 0x15, 0x6C)},
		"A_WAVPACK4": {mkvPacket(80, 0x22, 0x56), mkvPacket(80, 0x74, 0x22)},
	} {
		var frames []byte
		for i, b := range blocks {
			frames = append(frames, testfile.SimpleBlock(1, int16(i), testfile.NoLacing, b)...)
		}
		config := testfile.El(testfile.IDCodecPrivate, []byte{0, 0, 0x10, 0}, make([]byte, 20)) // ALAC's, 4096 samples a frame
		f.Add(testfile.AudioFile(0, 100, [][]byte{testfile.AudioTrack(1, codec, 48000, 2, 24, config)}, testfile.Cluster(0, frames)))
	}

	// GStreamer's MP4, its tags in the sound track, whole and cut in the cover there, and one whose
	// movie store disagrees, a sibling beside the track's.
	if b, err := os.ReadFile(gstTrackTags); err == nil {
		f.Add(b)
		f.Add(b[:len(b)-600])
	}
	f.Add(mp4GstFile(true, testfile.MP4Text("\xa9nam", "Movie Title")))
	f.Add(testfile.MP4TrackStoreFile(true, mp4Store(append(mp4TrackItems(), mp4SMPBItem(mp4SMPB(2112, 892, 40000)))...),
		testfile.MP4Atom("udta", mp4Store(mp4SMPBItem(mp4SMPB(2112, 892, 41000)))))) // a gapless item in both stores
	f.Add(testfile.MP4TrackStoreFile(false, slices.Concat(testfile.MP4Atom("XTRA", []byte("x")), mp4Store(mp4TrackItems()...)),
		mp4MdtaMeta([]string{"album"}, []string{"Meta Album"})))

	// MP4 lengths: ffmpeg's fragmented layouts, whole and cut, a faststart file cut, and truns of
	// default samples declaring 2^32-1.
	for _, data := range [][]byte{mp4FragAAC(), mp4Frag300(), mp4Hybrid(), mp4Ismv()} {
		f.Add(data)
		f.Add(data[:len(data)*2/3])
	}
	if fs, _, _ := mp4Faststart(); len(fs) > 0 {
		f.Add(fs[:len(fs)*6/10])
	}
	// MP4 moovs the end of the file cuts: behind the mdat inside the cover, the chpl, the header of
	// the udta and the stbl; ahead of it inside the cover.
	cutLast, cutFirst := mp4CutLayout(false), mp4CutLayout(true)
	for _, at := range []int{bytes.Index(cutLast, []byte("covr")) + 100, bytes.Index(cutLast, []byte("chpl")) + 8,
		bytes.Index(cutLast, []byte("udta")) - 2, bytes.Index(cutLast, []byte("stbl")) + 50} {
		f.Add(cutLast[:at])
	}
	f.Add(cutFirst[:bytes.Index(cutFirst, []byte("covr"))+100])
	f.Add(mp4HugeRun(false, 1))
	f.Add(mp4HugeRun(true, 1))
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
		// v2.4 tags whose frame sizes read two ways: one overstating its size, whose tie a character
		// the sync-safe reading cuts settles plain, and one of a true size the plain reading reaches,
		// a PRIV holding a frame where its size read sync-safe ends.
		euros := slices.Concat([]byte("COMM\x00\x00\x01\x2b\x00\x00\x03eng\x00"), bytes.Repeat([]byte("\xe2\x82\xac"), 98))
		f.Add(slices.Concat(declaring(testfile.ID3v2(4, testfile.TextFrame(4, "TIT2", "Title"), euros), len(b)/2), bytes.Repeat([]byte("stale tag bytes "), 30), b))
		priv := slices.Concat([]byte("PRIV\x00\x00\x01\x31\x00\x00"), make([]byte, 177), []byte("TALB\x00\x00\x00\x32\x00\x00"), bytes.Repeat([]byte("x"), 118))
		f.Add(slices.Concat(testfile.ID3v2(4, testfile.TextFrame(4, "TIT2", "Title"), priv), b))
		// A frame size holding a byte of 0x80 or more ahead of the frame where the readings part.
		high := slices.Concat([]byte("USLT\x00\x00\x00\xc8\x00\x00\x00eng\x00"), bytes.Repeat([]byte("l"), 195),
			[]byte("COMM\x00\x00\x01\x2c\x00\x00\x00eng\x00"), bytes.Repeat([]byte("c"), 295))
		f.Add(slices.Concat(declaring(testfile.ID3v2(4, testfile.TextFrame(4, "TIT2", "Title"), high), len(b)/2), bytes.Repeat([]byte("stale tag bytes "), 30), b))
		// A sync-safe cover of 700 bytes whose image ends where it does, then 640 stale bytes, as many
		// as its size read plain adds, ending where the stream begins.
		cover := slices.Concat([]byte("\x00image/png\x00\x03\x00"), testfile.PNG())
		cover = slices.Concat(cover, bytes.Repeat([]byte{0xAB}, 700-len(cover)-12), []byte("\x00\x00\x00\x00IEND\xae\x42\x60\x82"))
		f.Add(slices.Concat(declaring(testfile.ID3v2(4, testfile.TextFrame(4, "TIT2", "Title"), testfile.ID3Frame(4, "APIC", cover)), len(b)/2),
			bytes.Repeat([]byte("stale tag bytes "), 40), b))
		// Files a rewrite wrote with the bytes ahead of the audio, stale MPEG frames at 48 kHz, in a
		// GEOB frame: the first of a v2.4 tag and the last of a v2.3 one ahead of MP3, and the first
		// of a stray v2.4 tag read plain, behind a data-length indicator, ahead of FLAC.
		stale := bytes.Repeat(slices.Concat([]byte{0xFF, 0xFB, 0x94, 0x00}, make([]byte, 380)), 3)
		f.Add(slices.Concat(testfile.ID3v2(4, keptFrame(4, stale), testfile.TextFrame(4, "TIT2", "Title"), make([]byte, 64)), b))
		f.Add(slices.Concat(testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "Title"), keptFrame(3, stale), make([]byte, 64)), b))
		if flac, err := os.ReadFile(notagsFLAC); err == nil {
			f.Add(slices.Concat(testfile.ID3v2(4, keptFramePlain(stale), plainFrames()), flac))
			// A cover whose plain size runs into the FLAC padding the declared size ends inside.
			jpeg := slices.Concat([]byte("\x00image/jpeg\x00\x03\x00"), testfile.JPEG(), bytes.Repeat([]byte{0xA5}, 563), []byte{0xFF, 0xD9})
			f.Add(slices.Concat(declaring(testfile.ID3v2(4, testfile.TextFrame(4, "TIT2", "Title"), testfile.ID3Frame(4, "APIC", jpeg)), 1000), flac))
			// Stray tags chained ahead of FLAC, bytes no tag holds behind them.
			f.Add(slices.Concat(testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "A")), testfile.ID3v2(4, testfile.TextFrame(4, "TALB", "B")), []byte{1, 2, 3}, flac))
		}
		// A comment of 300 bytes whose plain size runs into the zeros of the Info frame behind it.
		comm := testfile.ID3Frame(4, "COMM", append([]byte("\x00eng\x00"), bytes.Repeat([]byte("c"), 295)...))
		f.Add(slices.Concat(declaring(testfile.ID3v2(4, testfile.TextFrame(4, "TIT2", "Title"), comm), 300), mp3InfoStream(20, 128, 576, 1080)))
		// A tag as long as it declares, written plain, whose comment the sync-safe reading cuts in a character.
		plainComm := slices.Concat([]byte("COMM\x00\x00\x01\x31\x00\x00\x03eng\x00"), bytes.Repeat([]byte("a\xc3\xa9bcdefgh"), 30))
		f.Add(slices.Concat(testfile.ID3v2(4, testfile.TextFrame(4, "TIT2", "Title"), plainComm, bytes.Repeat([]byte("text, no frame. "), 12)), b))
		// Ten frames copied from the twentieth into a tag that ends where the stream starts.
		if starts := mpegFrameStarts(b); len(starts) > 30 {
			f.Add(slices.Concat(testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "T"), b[starts[20]:starts[30]]), b))
		}
	}
	// The first 1000 bytes of an Ogg stream copied into a stray tag, bytes no page holds behind them.
	if ogg, err := os.ReadFile(notagsOgg); err == nil {
		f.Add(slices.Concat(testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "T"), ogg[:1000], make([]byte, 37)), ogg))
	}
	// Marked streams behind a stray tag overstating into them: the first 1000 bytes of a FLAC and of
	// an SV7 stream copied into the tag, and a FLAC, a Monkey's Audio stream of the older layout and
	// an SV8 stream each joined to itself.
	if flac, err := os.ReadFile(notagsFLAC); err == nil {
		f.Add(slices.Concat(declaring(testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "T"), flac[:1000], make([]byte, 37)), 500), flac))
		f.Add(slices.Concat(declaring(testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "T")), len(flac)+500), flac, flac))
	}
	sv7, legacy := mpcSV7Stream(10, 1), legacyAPEStream(3, 400, 1)
	f.Add(slices.Concat(declaring(testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "T"), sv7[:1000]), 500), sv7))
	f.Add(slices.Concat(declaring(testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "T")), len(legacy)+500), legacy, legacy))
	if mpc, err := os.ReadFile(chaptersMPC); err == nil {
		f.Add(slices.Concat(declaring(testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "T")), len(mpc)+500), mpc, mpc))
	}
	// A copy of the first 170 of 340 MPEG frames no two alike, which recurs more than a window behind
	// it, in a tag whose size ends 200 bytes short of it; and an MP3 joined to itself.
	moved := movedStreams()[0].data[:340*418]
	if starts := mpegFrameStarts(moved); len(starts) > 300 {
		moved = moved[:starts[300]]
		f.Add(slices.Concat(declaring(testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "T"), moved[:starts[170]]), -200), moved))
	}
	if mp3, err := os.ReadFile(notagsMP3); err == nil {
		f.Add(slices.Concat(declaring(testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "T")), len(mp3)+500), mp3, mp3))
	}
	// Whole streams joined ahead of another behind a stray tag: a WavPack stream of one block, one of
	// an unknown total, and an SV7 stream counting no frames, the tag's size ending at the second.
	if wv, err := os.ReadFile(sampleWV); err == nil {
		one := wvStream(1, 1|wvRate44k, 4410, 4410, 512)
		unknown := wvStream(2, 1|wvRate44k, 4410, 0xFFFFFFFF, 512)
		f.Add(slices.Concat(declaring(testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "T")), len(one)), one, wv))
		f.Add(slices.Concat(declaring(testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "T")), len(unknown)+500), unknown, wv))
	}
	countless := mpcSV7Stream(10, 1)
	copy(countless[4:8], make([]byte, 4))
	f.Add(slices.Concat(declaring(testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "T")), len(countless)), countless, mpcSV7Stream(8, 2)))
	// Recordings that open inside a frame, on bytes that look like a header, behind a tag, and with a
	// false pair of frames ahead of the first whole one.
	f.Add(slices.Concat([]byte{0xFF, 0xFB, 0x53, 0xE3, 0, 0, 0}, adtsStream(1, 2, 50)[:80], adtsStream(2, 30, 200)))
	for _, s := range midFrameStreams(f) {
		s.frames = s.frames[:12]
		file, _ := s.opening(100, 40)
		chance := slices.Clone(file)
		copy(chance, []byte{0xFF, 0xFC, 0x21, 0x1A})
		f.Add(file)
		f.Add(chance)
		f.Add(slices.Concat(testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "T")), chance))
	}
	// Chapters whose ID3v1 tag holds what no such tag does, alone, joined, behind an APE tag and
	// ahead of one byte of junk.
	bareV1 := testfile.ID3v1("\x13;020 1", "", "", "90s", "", 255)
	for _, s := range [][]byte{mp3InfoStream(4, 128, 576, 100), mp3Frames(5), adtsStream(1, 4, 60)} {
		chapter := slices.Concat(testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "T")), s, bareV1)
		f.Add(chapter)
		f.Add(slices.Concat(chapter, chapter, chapter))
		f.Add(slices.Concat(s, apeTagText(map[string]string{"Title": "T"}), bareV1))
		f.Add(slices.Concat(chapter, []byte{0}))
	}
	for _, p := range []string{notagsWV, notagsAPE, sv8Stereo} {
		if b, err := os.ReadFile(p); err == nil {
			f.Add(slices.Concat(b, apeTagText(map[string]string{"Title": "T"}), bareV1))
		}
	}
	// Joins whose chapters are cut inside a frame or of another sample rate, and ADTS that lost bytes.
	for _, s := range [][]byte{mp3InfoStream(4, 128, 576, 100), mp3Frames24(6)} {
		for _, inside := range []int{4, 200} {
			f.Add(slices.Concat(ffmpegTag(), mp3InfoStream(6, 128, 576, 100)[:4*417+inside], ffmpegTag(), s, mp3InfoStream(3, 192, 576, 100)))
		}
		f.Add(slices.Concat(mp3Frames(4), s, bareV1, s, trailerJunk(9), s))
		f.Add(slices.Concat(mp3InfoStream(6, 128, 576, 100)[:4*417+90], apeTagText(map[string]string{"Title": "T"}), ffmpegTag(), s, ffmpegTag(), mp3Frames(4)))
	}
	f.Add(slices.Concat(adtsStream(1, 6, 60)[:3*67+20], adtsStream(1, 6, 60)[2*67+30:], bareV1))
	f.Add(slices.Concat(adtsStream(1, 4, 60), apeTagText(map[string]string{"Title": "T"}), adtsStream(1, 4, 60)[30:]))
	f.Add(slices.Concat(adtsStream(2, 4, 60), adtsStream(1, 6, 60)[30:4*67+30], adtsStream(1, 4, 60)[5:], ffmpegTag(), adtsStream(1, 4, 60)))
	// Chapters with an APE tag each, more than the tail takes tags, the last one cut, and an MP3 chapter
	// cut where the length of its last frame runs just to a frame of the next one's audio.
	part := slices.Concat(ffmpegTag(), adtsStream(2, 2, 16), headedAPETag(f, "Title", "T"), id3v1Tag())
	f.Add(bytes.Repeat(part, 40))
	f.Add(slices.Concat(bytes.Repeat(part, 34), adtsStream(2, 2, 16)[:40]))
	f.Add(slices.Concat(mp3InfoStream(4, 192, 576, 100)[:3*626+209], mp3InfoStream(4, 128, 576, 100)))
	// A chapter cut ahead of one with neither tag nor header, of its own kind and of another, and a
	// stream that lost bytes amid it.
	for _, next := range [][]byte{mp3Frames(6), mp3Frames24(6)} {
		f.Add(slices.Concat(mp3InfoStream(4, 192, 576, 100)[:3*626+100], next))
	}
	f.Add(slices.Concat(mp3Frames(8)[:4*417+100], mp3Frames(8)[5*417+50:]))
	// Musicians beside production credits, a pair short of its name and one of no function among them.
	for _, v := range []byte{3, 4} {
		id := map[byte]string{3: "IPLS", 4: "TIPL"}[v]
		f.Add(slices.Concat(testfile.ID3v2(v, testfile.ID3Frame(v, id, []byte("\x00producer\x00P\x00guitar\x00Ann\x00\x00Zed")),
			testfile.ID3Frame(v, "TMCL", []byte("\x00guitar (solo)\x00Ann\x00drums\x00\x00bass"))), adtsStream(1, 3, 60)))
		f.Add(slices.Concat(testfile.ID3v2(v, testfile.ID3Frame(v, id, []byte("\x00guitar\x00Ann\x00performer\x00f(x)")),
			testfile.ID3Frame(v, "TMCL", []byte("\x00guitar\x00Ann\x00engineer\x00Rudy")), txxxFrame(v, "PERFORMER", "Rudy (engineer)")), adtsStream(1, 3, 60)))
	}
	// MusicBrainz ids joined in one field, and one that only looks it.
	for _, v := range []string{mbidA + "/" + mbidB, mbidA + "; " + mbidB, mbidA + "/" + mbidB + "/"} {
		f.Add(flacWithComments("MUSICBRAINZ_ARTISTID="+v, "MUSICBRAINZ_WORKID="+v))
		f.Add(testfile.MP4Tagged(mp4Freeform("com.apple.iTunes", "MusicBrainz Artist Id", v)))
	}
	f.Add(countless)     // alone, as long as its frames walked
	f.Add(languageMKA()) // comments and a lyric with a TagLanguage

	ctx := context.Background()
	f.Fuzz(func(t *testing.T, data []byte) {
		// What parses unmeasured states no length and is for reading only.
		if doc, err := wl.Parse(ctx, wl.BytesSource(data), wl.WithUnmeasuredAudio()); err == nil {
			for _, tr := range doc.Properties().Tracks {
				if tr.TotalSamples != 0 || tr.Duration != 0 || tr.Bitrate != 0 {
					t.Fatalf("unmeasured, a track states a length: %+v", tr)
				}
			}
			assertChapterTimes(t, doc.Format().String()+" unmeasured", doc.Chapters())
			_ = doc.Pictures()
			_ = doc.Inspect()
			_ = doc.LegacyContent()
			if _, err := doc.Edit().Prepare(); !doc.Unmeasured() || !errors.Is(err, waxerr.ErrUnmeasured) {
				t.Fatalf("unmeasured: Unmeasured() = %v, Prepare: %v", doc.Unmeasured(), err)
			}
		}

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
		if doc.HasUncarriedLegacyContent() && !doc.HasOpaqueLegacyContent() {
			t.Fatal("legacy content no accessor returns is not reported as content the tags do not show")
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
		// An output-gain change rewrites the stream's first page alone, which a file whose tags are
		// read-only still takes where no R128 gain tag must follow it.
		if doc.Format() == wl.FormatOggOpus {
			roundTrip(func(e *wl.Editor) { e.SetOutputGain(-256) })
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
	for _, p := range []string{sampleM4B, sampleMP4, notagsMP4, gstTrackTags} {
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

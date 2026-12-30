package waxlabel_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	wl "github.com/colespringer/waxlabel"
	"github.com/colespringer/waxlabel/internal/testfile"
	"github.com/colespringer/waxlabel/tag"
	"github.com/colespringer/waxlabel/waxerr"
)

// Parsed WithUnmeasuredAudio, every fixture reads as it does without, but for the length fields, has
// the same fingerprint, by which a caller tells a changed file, and is for reading only.
func TestUnmeasuredReadsEveryFixture(t *testing.T) {
	const dir = "../testdata"
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Type().IsRegular() {
			t.Run(e.Name(), func(t *testing.T) {
				data := readFixture(t, filepath.Join(dir, e.Name()))
				doc, _ := checkUnmeasured(t, data)
				if doc.Identity().Fingerprint != mustParseBytes(t, data).Identity().Fingerprint {
					t.Error("the fingerprint differs from a measured parse's")
				}
			})
		}
	}
}

// checkUnmeasured parses data with WithUnmeasuredAudio and without, holds the one to the other, and
// returns the unmeasured Document and the warnings it lacks, by code.
func checkUnmeasured(t *testing.T, data []byte) (doc *wl.Document, lost []string) {
	t.Helper()
	ref := mustParseBytes(t, data)
	doc, err := wl.Parse(context.Background(), wl.BytesSource(data), wl.WithUnmeasuredAudio())
	if err != nil {
		t.Fatalf("unmeasured: %v", err)
	}
	drift, lost := unmeasuredDrift(ref, doc)
	if len(drift) > 0 {
		t.Errorf("unmeasured reads differently: %v (properties %+v, want %+v)", drift, doc.Properties(), ref.Properties())
	}
	checkForReading(t, data, ref, doc)
	return doc, lost
}

// unmeasuredDrift names what got, a parse WithUnmeasuredAudio, reads differently from ref, one
// without, beyond the length fields. lost lists the codes of the warnings got lacks that only a walk
// of the audio raises.
func unmeasuredDrift(ref, got *wl.Document) (drift, lost []string) {
	drift = contentDrift(ref, got)
	props := ref.Properties()
	for i := range props.Tracks {
		tr := &props.Tracks[i]
		tr.TotalSamples, tr.Duration, tr.Bitrate = 0, 0, 0
	}
	if !reflect.DeepEqual(props, got.Properties()) {
		drift = append(drift, "properties")
	}
	for _, d := range warningDrift(ref, got, func(w wl.Warning) string { return w.Code.String() + ": " + w.Message }) {
		code, _, _ := strings.Cut(strings.TrimPrefix(d, "warning -"), ":")
		switch code {
		case wl.WarnTruncatedAudio.String(), wl.WarnTrailingBytes.String(), wl.WarnPageGap.String(), wl.WarnChainedStream.String():
			lost = append(lost, code)
		default: // gained, reworded, or no walk's
			drift = append(drift, d)
		}
	}
	return drift, lost
}

// checkForReading holds doc, parsed of data WithUnmeasuredAudio, to what such a Document is for:
// ref is data parsed without.
func checkForReading(t *testing.T, data []byte, ref, doc *wl.Document) {
	t.Helper()
	ctx := context.Background()
	if ref.Unmeasured() || !doc.Unmeasured() {
		t.Errorf("Unmeasured() = %v with the option and %v without, want true and false", doc.Unmeasured(), ref.Unmeasured())
	}
	_, noEdit := doc.Edit().Prepare()
	_, edit := doc.Edit().Set(tag.Title, "x").Prepare(wl.WithAllowUnwritableDrop())
	_, plan := doc.PlanTransfer(wl.FormatMP3)
	_, fromReport, from := doc.PrepareTransfer(ref)
	_, ontoReport, onto := ref.PrepareTransfer(doc)
	if n := len(fromReport.Items) + len(ontoReport.Items); n > 0 {
		t.Errorf("a refused transfer grades %d items", n)
	}
	_, essence := doc.HashAudioEssence(ctx, wl.WithHashSource(wl.BytesSource(data)))
	for name, err := range map[string]error{
		"Prepare of no edit": noEdit, "Prepare of an edit": edit, "PlanTransfer": plan,
		"PrepareTransfer from it": from, "PrepareTransfer onto it": onto, "HashAudioEssence": essence,
	} {
		if !errors.Is(err, waxerr.ErrUnmeasured) {
			t.Errorf("%s: %v, want ErrUnmeasured", name, err)
		}
	}
	caps, own := doc.Capabilities(), ref.Capabilities().ReadOnlyReason()
	if !caps.ReadOnly || caps.StripOnlyReason() != nil || caps.TagsReadOnlyReason() != nil {
		t.Errorf("read-only %v, but for a strip %v, but for the tags %v; want read-only and no exception",
			caps.ReadOnly, caps.StripOnlyReason(), caps.TagsReadOnlyReason())
	}
	if why := caps.ReadOnlyReason(); !errors.Is(why, waxerr.ErrUnmeasured) && (own == nil || why.Error() != own.Error()) {
		t.Errorf("read-only for %v, neither ErrUnmeasured nor the file's own reason, %v", why, own)
	}
	if i := slices.IndexFunc(doc.Lint(), func(f wl.Finding) bool { return f.Fixable }); i >= 0 {
		t.Errorf("lint calls %v fixable", doc.Lint()[i])
	}
	want, err := ref.HashFile(ctx, wl.WithHashSource(wl.BytesSource(data)))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := doc.HashFile(ctx, wl.WithHashSource(wl.BytesSource(data))); err != nil || !got.Equal(want) {
		t.Errorf("HashFile = %s, %v, want %s", got, err, want)
	}
}

// A file its codec cannot write is read-only for that reason unmeasured too, which parsing it again
// would not change; any other is for want of the measure.
func TestUnmeasuredCapabilitiesGiveTheFilesOwnReason(t *testing.T) {
	stray := testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "T"))
	for name, tc := range map[string]struct {
		data []byte
		want error
	}{
		"WMA":                         {readFixture(t, sampleWMA), waxerr.ErrUnsupportedFormat},
		"Matroska":                    {readFixture(t, sampleMKA), waxerr.ErrUnmeasured},
		"Matroska behind a stray tag": {slices.Concat(stray, readFixture(t, sampleMKA)), waxerr.ErrUnmeasured},
		"FLAC":                        {readFixture(t, sampleFLAC), waxerr.ErrUnmeasured},
		"a fragmented MP4":            {mp4Fragmented("T"), waxerr.ErrFragmented},
		// Of this one a measured parse says that a strip of the tag is still written.
		"a fragmented MP4 behind a stray tag": {slices.Concat(stray, mp4Fragmented("T")), waxerr.ErrUnmeasured},
	} {
		t.Run(name, func(t *testing.T) {
			doc, _ := checkUnmeasured(t, tc.data)
			if err := doc.Capabilities().ReadOnlyReason(); !errors.Is(err, tc.want) {
				t.Errorf("ReadOnlyReason() = %v, want %v", err, tc.want)
			}
		})
	}
}

// Under an allocation limit a measured parse reads a file within, so does an unmeasured one.
func TestUnmeasuredReadsWithinTheLimitsAMeasuredParseDoes(t *testing.T) {
	files := map[string][]byte{}
	entries, err := os.ReadDir("../testdata")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Type().IsRegular() {
			files[e.Name()] = readFixture(t, filepath.Join("../testdata", e.Name()))
		}
	}
	for _, path := range []string{sampleOgg, sampleOpus, sampleOggFLAC} {
		files["a longer "+filepath.Base(path)] = longOgg(t, path, 50, 4000)
	}
	for name, data := range files {
		for _, limit := range []int64{4 << 10, 16 << 10, 32 << 10} {
			lim := wl.WithLimits(wl.Limits{MaxAllocBytes: limit})
			if _, err := wl.Parse(context.Background(), wl.BytesSource(data), lim); err != nil {
				continue
			}
			if _, err := wl.Parse(context.Background(), wl.BytesSource(data), lim, wl.WithUnmeasuredAudio()); err != nil {
				t.Errorf("%s at a limit of %d: %v, where a measured parse reads it", name, limit, err)
			}
		}
	}
}

// OpenSource takes the option, and a file parsed by path is refused in place too.
func TestUnmeasuredDocumentsOfPathsAndStreams(t *testing.T) {
	ctx := context.Background()
	src, err := wl.OpenSource(ctx, strings.NewReader(string(readFixture(t, sampleMP3))), wl.WithUnmeasuredAudio())
	if err != nil {
		t.Fatal(err)
	}
	doc, err := wl.ParseFile(ctx, sampleMP3, wl.WithUnmeasuredAudio())
	if err != nil {
		t.Fatal(err)
	}
	for name, d := range map[string]*wl.Document{"OpenSource": src.Document(), "ParseFile": doc} {
		if _, err := d.HashAudioEssence(ctx); !d.Unmeasured() || !errors.Is(err, waxerr.ErrUnmeasured) {
			t.Errorf("%s: Unmeasured() = %v, HashAudioEssence: %v; want true and ErrUnmeasured", name, d.Unmeasured(), err)
		}
	}
	if _, err := doc.HashFile(ctx); err != nil {
		t.Errorf("HashFile: %v", err)
	}
	var zero *wl.Document
	if zero.Unmeasured() {
		t.Error("a nil Document reads unmeasured")
	}
}

// unmeasuredReads parses data with WithUnmeasuredAudio and returns how many reads that takes, and of
// how many bytes.
func unmeasuredReads(t *testing.T, data []byte) (reads, bytes int64) {
	t.Helper()
	src := &countingBytes{ReaderAtSized: wl.BytesSource(data)}
	if _, err := wl.Parse(context.Background(), src, wl.WithUnmeasuredAudio()); err != nil {
		t.Fatal(err)
	}
	return src.reads, src.bytes
}

// implicitHEAAC is a Matroska track 2 of HE-AAC whose config is silent on SBR, and its frames.
func implicitHEAAC(t *testing.T) (track []byte, frames [][]byte) {
	return testfile.AudioTrack(2, "A_AAC", 22050, 2, 0, testfile.El(testfile.IDCodecPrivate, mp4ASC(t, "1390"))),
		adtsBlocks(t, "../testdata/heaac_v1.aac", 20)
}

// A Matroska file takes one read a Cluster, of its header, and nothing else that grows with the
// audio: with its Tracks behind the clusters too, and where an HE-AAC track's first frames are read
// for its SBR.
func TestUnmeasuredMatroskaReadsAHeaderACluster(t *testing.T) {
	opus := testfile.AudioTrack(2, "A_OPUS", 48000, 2, 0, testfile.El(testfile.IDCodecPrivate, testfile.OpusHead(312)))
	aac, frames := implicitHEAAC(t)
	picture := testfile.SimpleBlock(1, 0, testfile.NoLacing, make([]byte, 5000))
	opusCluster := testfile.Cluster(0, bytes.Repeat(testfile.SimpleBlock(2, 0, testfile.NoLacing, make([]byte, 400)), 50))
	aacCluster := testfile.Cluster(0, picture, testfile.SimpleBlock(2, 0, testfile.XiphLacing, frames...), bytes.Repeat(picture, 5))
	for name, file := range map[string]func(clusters int) []byte{
		"Opus": func(n int) []byte {
			return testfile.AudioFile(0, 0, [][]byte{opus}, bytes.Repeat(opusCluster, n))
		},
		"a movie's HE-AAC": func(n int) []byte {
			return testfile.AudioFile(0, 0, [][]byte{mkvVideo, aac}, bytes.Repeat(aacCluster, n))
		},
		"its Tracks behind the clusters": func(n int) []byte {
			return slices.Concat(testfile.EBMLHeader("matroska"), testfile.El(testfile.IDSegment,
				bytes.Repeat(aacCluster, n), testfile.El(testfile.IDTracks, mkvVideo, aac)))
		},
	} {
		reads, size := unmeasuredReads(t, file(50))
		more, moreSize := unmeasuredReads(t, file(200))
		if more-reads != 150 || moreSize-size > 150*12 {
			t.Errorf("%s: 150 more clusters take %d more reads of %d bytes, want one each of at most 12", name, more-reads, moreSize-size)
		}
	}
	// The Cues, which only a write needs, are read by the fingerprint alone.
	film := testfile.ManyCues(manyCuePoints)
	if _, size := unmeasuredReads(t, film); size > int64(len(film))*5/4 {
		t.Errorf("a file mostly of Cues: %d bytes read of %d, want each about once", size, len(film))
	}
}

// Damaged and unusual Matroska files read the same unmeasured: a Cluster the end of the file cuts is
// still told, a block it cuts is not.
func TestUnmeasuredMatroskaShapes(t *testing.T) {
	aac, frames := implicitHEAAC(t)
	block := func(fs ...[]byte) []byte { return testfile.SimpleBlock(2, 0, testfile.XiphLacing, fs...) }
	clusters := [][]byte{testfile.Cluster(0, block(frames[:4]...)), testfile.Cluster(100, block(frames[4:12]...)), testfile.Cluster(300, block(frames[12:]...))}
	sized := testfile.AudioFile(0, 9999, [][]byte{aac}, clusters...)
	live := slices.Concat(testfile.EBMLHeader("matroska"), testfile.ElUnknown(testfile.IDSegment, testfile.El(testfile.IDTracks, aac), slices.Concat(clusters...)))
	tags := testfile.El(testfile.IDTags, testfile.TagGroup(0, testfile.SimpleTag("ARTIST", "A")))
	recorded := slices.Concat(testfile.EBMLHeader("webm"), testfile.ElUnknown(testfile.IDSegment, testfile.El(testfile.IDTracks, aac),
		testfile.ElUnknown(testfile.IDCluster, testfile.Uint(testfile.IDTimestamp, 0), block(frames[:16]...), block(frames[16:]...))))
	for _, tc := range []struct {
		name string
		data []byte
		cut  bool // truncated-audio is reported
		lost []string
	}{
		{"whole", sized, false, nil},
		{"cut in its last Cluster", sized[:len(sized)-10], true, nil},
		{"a live stream cut in its last Cluster", live[:len(live)-10], true, nil},
		{"Tags behind a Cluster of unknown size", slices.Concat(recorded, tags), false, nil},
		{"a recording cut in its last block", recorded[:len(recorded)-10], false, []string{"truncated-audio"}},
		{"Tracks behind the clusters", slices.Concat(testfile.EBMLHeader("matroska"), testfile.El(testfile.IDSegment,
			slices.Concat(clusters...), testfile.El(testfile.IDTracks, aac), tags)), false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc, lost := checkUnmeasured(t, tc.data)
			if tr := doc.Properties().First(); tr.CodecProfile != "HE-AAC" || tr.SampleRate != 44100 {
				t.Errorf("track = %q at %d Hz, want HE-AAC at 44100 (from its frames)", tr.CodecProfile, tr.SampleRate)
			}
			if hasWarning(doc, wl.WarnTruncatedAudio) != tc.cut || !slices.Equal(lost, tc.lost) {
				t.Errorf("warnings %v, %v not reported; want truncated-audio %v, %v not reported", doc.Warnings(), lost, tc.cut, tc.lost)
			}
		})
	}
}

// In a format whose length takes a walk of the audio, a file of four times the audio takes no more
// reading unmeasured.
func TestUnmeasuredReadsDoNotGrowWithTheAudio(t *testing.T) {
	wma := readFixture(t, sampleWMA)
	for name, file := range map[string]func(n int) []byte{
		// The packets of an ffmpeg file, which states a length its frames do not play.
		"WMA": func(n int) []byte {
			b := slices.Concat(wma[:sampleWMAPackets], bytes.Repeat(wma[sampleWMAPackets:sampleWMAPackets+9*sampleWMAPacketLen], n))
			binary.LittleEndian.PutUint64(b[binary.LittleEndian.Uint64(b[16:])+16:], uint64(50+9*n*sampleWMAPacketLen))
			return b
		},
		"MP3 with no header": func(n int) []byte { return mp3Frames(20 * n) },
		// GStreamer's header, which its frames are counted past.
		"MP3 GStreamer wrote": func(n int) []byte { return mp3Restated(mp3InfoStream(20*n, 128, 576, 756), 20*n+1, "", 0) },
		"joined MP3": func(n int) []byte {
			return bytes.Repeat(slices.Concat(ffmpegTag(), mp3InfoStream(300, 128, 576, 1080)), n)
		},
		"ADTS": func(n int) []byte { return adtsStream(2, 20*n, 200) },
		"Musepack SV7, its count of frames in the header": func(n int) []byte { return sv7Counting(uint32(20*n), 20*n) },
		"Musepack SV7 counting none":                      func(n int) []byte { return sv7Counting(0, 20*n) },
		"WavPack":                                         func(n int) []byte { return wvHalves(4*n, true) },
		"WavPack by ffmpeg":                               func(n int) []byte { return ffmpegHalves(4 * n) },
		// Half a second of 32-bit samples, stereo at 44.1 kHz: a block longer than the usual tail read.
		"WavPack of long blocks": func(n int) []byte { return wvStream(n, 3|wvRate44k, 22050, uint32(n*22050), 120<<10) },
		"Ogg Vorbis":             func(n int) []byte { return longOgg(t, sampleOgg, n, 4000) },
		"Ogg Opus":               func(n int) []byte { return longOgg(t, sampleOpus, n, 4000) },
		"Ogg FLAC":               func(n int) []byte { return longOgg(t, sampleOggFLAC, n, 4000) },
	} {
		_, size := unmeasuredReads(t, file(40))
		if _, more := unmeasuredReads(t, file(160)); more != size {
			t.Errorf("%s: %d bytes read of %d, %d of %d; want as many", name, size, len(file(40)), more, len(file(160)))
		}
	}
}

// A WMA cut short says so unmeasured: its Data Object, or on a pipe its last packet, shows the cut.
func TestUnmeasuredWMAShapes(t *testing.T) {
	data := readFixture(t, sampleWMA)
	pipe := asfPiped(t, data, asfEndOfStream)
	const at = sampleWMAPackets + 5*sampleWMAPacketLen + 1000
	for _, tc := range []struct {
		name string
		data []byte
		cut  bool
	}{{"cut", data[:at], true}, {"on a pipe", pipe, false}, {"on a pipe, cut", pipe[:at], true}} {
		t.Run(tc.name, func(t *testing.T) {
			if doc, lost := checkUnmeasured(t, tc.data); hasWarning(doc, wl.WarnTruncatedAudio) != tc.cut || len(lost) > 0 {
				t.Errorf("warnings %v, %v not reported; want truncated-audio %v and all reported", doc.Warnings(), lost, tc.cut)
			}
		})
	}
}

// Joined and cut MP3 streams read the same unmeasured, but for what only the walk along their frames
// or from header to header shows: the ID3 tags between them, and a last one cut short.
func TestUnmeasuredMP3Shapes(t *testing.T) {
	tag, headed := ffmpegTag(), mp3InfoStream(300, 128, 576, 1080)
	joined := slices.Concat(tag, headed, tag, headed)
	v1 := testfile.ID3v1("V1", "", "", "", "", 255)
	for _, tc := range []struct {
		name string
		data []byte
		cut  bool // truncated-audio is reported
		lost []string
	}{
		{"no header, its last frame cut", mp3Frames(300)[:300*417-100], true, nil},
		{"a header, the stream cut", headed[:len(headed)-1000], true, nil},
		{"joined", joined, false, []string{"trailing-bytes"}},
		{"joined, an ID3v1 tag at the end", slices.Concat(joined, v1), false, []string{"trailing-bytes"}},
		{"joined, the last stream cut", joined[:len(joined)-1000], false, []string{"trailing-bytes", "truncated-audio"}},
		{"joined with no header, the last frame cut", slices.Concat(mp3Frames(300), tag, mp3Frames(200))[:500*417-100], true, []string{"trailing-bytes"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if doc, lost := checkUnmeasured(t, tc.data); hasWarning(doc, wl.WarnTruncatedAudio) != tc.cut || !slices.Equal(lost, tc.lost) {
				t.Errorf("warnings %v, %v not reported; want truncated-audio %v, %v not reported", doc.Warnings(), lost, tc.cut, tc.lost)
			}
		})
	}
}

// The audio of an ADTS file is taken to run to the tags at its end unmeasured, which are found behind
// junk too: the junk, a frame cut short and the tags between joined streams go unreported.
func TestUnmeasuredADTSShapes(t *testing.T) {
	stream := adtsStream(2, 30, 200)
	v1, apev2 := testfile.ID3v1("V1", "", "", "", "", 255), headedAPETag(t, "Title", "Coda")
	for _, tc := range []struct {
		name   string
		data   []byte
		lost   []string
		legacy []wl.Family // whose tags are read
		no     bool        // no-audio-frames is reported
	}{
		{"junk ahead of an ID3v1 tag", slices.Concat(stream, trailerJunk(100), v1), []string{"trailing-bytes"}, []wl.Family{wl.FamilyID3v1}, false},
		{"junk behind an APE tag", slices.Concat(stream, apev2, trailerJunk(100)), []string{"trailing-bytes"}, []wl.Family{wl.FamilyAPEv2}, false},
		{"junk on both sides of an APE tag", slices.Concat(stream, trailerJunk(50), apev2, trailerJunk(100), v1), []string{"trailing-bytes", "trailing-bytes"},
			[]wl.Family{wl.FamilyAPEv2, wl.FamilyID3v1}, false},
		{"the last frame cut", stream[:len(stream)-50], []string{"truncated-audio"}, nil, false},
		{"joined", slices.Concat(ffmpegTag(), stream, ffmpegTag(), stream), []string{"trailing-bytes"}, nil, false},
		{"less than a frame", stream[:150], []string{"truncated-audio"}, nil, true},
		{"less than a frame, ahead of an ID3v1 tag", slices.Concat(stream[:20], v1), []string{"truncated-audio"}, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc, lost := checkUnmeasured(t, tc.data)
			var legacy []wl.Family
			for _, f := range doc.Families() {
				if f.Legacy && !slices.Contains(legacy, f.Family) {
					legacy = append(legacy, f.Family)
				}
			}
			if !slices.Equal(lost, tc.lost) || !slices.Equal(legacy, tc.legacy) || hasWarning(doc, wl.WarnNoAudioFrames) != tc.no {
				t.Errorf("%v not reported, legacy tags of %v, warnings %v; want %v, %v, no-audio-frames %v", lost, legacy, doc.Warnings(), tc.lost, tc.legacy, tc.no)
			}
		})
	}
}

// Of the APE tags that end the chapters of a joined ADTS file, those amid audio no parse reads are not
// read: of short chapters all are, of long ones the last.
func TestUnmeasuredADTSChaptersWithAPETags(t *testing.T) {
	for frames, want := range map[int]int{20: 3, 400: 1} { // 4 and 81 KiB
		var data []byte
		for i := range 3 {
			data = slices.Concat(data, adtsStream(2, frames, 200), headedAPETag(t, "Title", fmt.Sprint("Part ", i+1)))
		}
		doc, err := wl.Parse(t.Context(), wl.BytesSource(data), wl.WithUnmeasuredAudio())
		if err != nil {
			t.Fatal(err)
		}
		titles := func(doc *wl.Document) (n int) {
			for _, f := range doc.Families() {
				if f.Family == wl.FamilyAPEv2 && f.Key == tag.Title {
					n++
				}
			}
			return n
		}
		if got, measured := titles(doc), titles(mustParseBytes(t, data)); got != want || measured != 3 {
			t.Errorf("chapters of %d frames: %d APE titles unmeasured and %d measured, want %d and 3", frames, got, measured, want)
		}
	}
}

// sv7Counting is an SV7 stream of frames frames whose header counts count.
func sv7Counting(count uint32, frames int) []byte {
	b := sv7Stream(mpcSV7(0, 0), frames, 1)
	binary.LittleEndian.PutUint32(b[4:], count)
	return b
}

// A Musepack SV7 stream is audio unmeasured where it opens with a frame, whatever its header counts,
// but is not told to be cut; an SV8 stream's packets, walked for its chapters, still tell.
func TestUnmeasuredMusepackShapes(t *testing.T) {
	const pipe = 10000 * 3600 * 44100 / 1152 // what mppenc counts of an input of unknown length
	counted, sv8 := mpcSV7Stream(40, 1), testfile.MPCChaptered()
	for _, tc := range []struct {
		name string
		data []byte
		cut  bool // truncated-audio is reported
		no   bool // no-audio-frames is reported
		lost []string
	}{
		{"SV7, cut", counted[:len(counted)-1000], false, false, []string{"truncated-audio"}},
		{"SV7 counting no frames", sv7Counting(0, 40), false, false, nil},
		{"SV7 from a pipe", sv7Counting(pipe, 40), false, false, nil},
		{"SV7 counting no frames, holding none", sv7Counting(0, 0), false, true, nil},
		{"SV7 from a pipe, holding none", sv7Counting(pipe, 0), false, true, nil},
		{"SV8 with chapters", sv8, false, false, nil},
		{"SV8 with chapters, cut", sv8[:len(sv8)-20], true, false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc, lost := checkUnmeasured(t, tc.data)
			if hasWarning(doc, wl.WarnTruncatedAudio) != tc.cut || hasWarning(doc, wl.WarnNoAudioFrames) != tc.no || !slices.Equal(lost, tc.lost) {
				t.Errorf("warnings %v, %v not reported; want truncated-audio %v, no-audio-frames %v, %v not reported", doc.Warnings(), lost, tc.cut, tc.no, tc.lost)
			}
		})
	}
}

// wvHalves is a WavPack stream of n mono blocks of half a second, 1032 bytes each, stating how many
// samples they hold in all where stated is set, as wavpack does but into a pipe.
func wvHalves(n int, stated bool) []byte {
	total := uint32(0)
	if stated {
		total = uint32(n * 22050)
	}
	return wvStream(n, 1|wvRate44k|wvMono, 22050, total, 1000)
}

// ffmpegHalves is wvHalves as ffmpeg writes it: it goes back to state the total in the first block
// alone, the others stating none.
func ffmpegHalves(n int) []byte {
	b := wvHalves(n, true)
	for at := 1032; at < len(b); at += 1032 {
		clear(b[at+12 : at+16])
	}
	return b
}

// A damaged WavPack block goes unreported unmeasured where the blocks at the stream's end settle it;
// where the first block is damaged, or the end is not settled, the blocks are walked and it is told.
func TestUnmeasuredWavPackShapes(t *testing.T) {
	const block = 1032
	damaged := func(blocks ...int) []byte { // their sizes run past the file
		b := wvHalves(200, true)
		for _, k := range blocks {
			binary.LittleEndian.PutUint32(b[k*block+4:], 1<<20)
		}
		return b
	}
	whole, piped, ffmpeg := wvHalves(200, true), wvHalves(200, false), ffmpegHalves(200)
	for _, tc := range []struct {
		name string
		data []byte
		code wl.WarningCode // a warning reported, 0 for none
		lost []string
	}{
		{"whole", whole, 0, nil},
		{"a damaged block", damaged(50), 0, []string{"trailing-bytes"}},
		{"a damaged first block", damaged(0), wl.WarnTrailingBytes, nil},
		{"a damaged first block and another", damaged(0, 50), wl.WarnTrailingBytes, nil},
		{"cut", whole[:150*block+100], wl.WarnTruncatedAudio, nil},
		{"from a pipe, cut", piped[:150*block+100], wl.WarnTruncatedAudio, nil},
		{"by ffmpeg", ffmpeg, 0, nil},
		{"by ffmpeg, cut", ffmpeg[:150*block+100], wl.WarnTruncatedAudio, nil},
		{"by ffmpeg, cut between two blocks", ffmpeg[:150*block], wl.WarnTruncatedAudio, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc, lost := checkUnmeasured(t, slices.Concat(tc.data, headedAPETag(t, "Title", "T")))
			if tc.code != 0 && !hasWarning(doc, tc.code) || tc.code == 0 && len(doc.Warnings()) > 0 || !slices.Equal(lost, tc.lost) {
				t.Errorf("warnings %v, %v not reported; want %v, %v not reported", doc.Warnings(), lost, tc.code, tc.lost)
			}
		})
	}
}

// longOgg is an Ogg fixture's header pages, then n audio pages of size bytes each.
func longOgg(t *testing.T, path string, n, size int) []byte {
	stream := readFixture(t, path)
	pages := oggPages(stream)
	first := pages[slices.IndexFunc(pages, func(p oggPage) bool { return p.granule != 0 })]
	out, serial := slices.Clone(stream[:first.off]), binary.LittleEndian.Uint32(stream[14:])
	for i := range n {
		out = append(out, testfile.OggPage(0, uint64(960*(i+1)), serial, first.seq+uint32(i), make([]byte, size))...)
	}
	return out
}

// An Ogg file reads the same unmeasured, its pages read up to the first that holds audio: what the
// pages behind it show, a chain, a gap between pages, a page cut short or bytes behind the last, goes
// unreported, and what those ahead show is told. The tags behind the pages are read.
func TestUnmeasuredOggShapes(t *testing.T) {
	for _, pair := range oggChainPairs {
		tagged, other := readFixture(t, pair[0]), readFixture(t, pair[1])
		pages := oggPages(tagged)
		serial := binary.LittleEndian.Uint32(tagged[14:])
		audio := slices.IndexFunc(pages, func(p oggPage) bool { return p.granule != 0 })
		empty := testfile.OggEmptyPage(0, 0, serial, pages[audio].seq)
		skeleton := slices.Concat([]byte("fishead\x00"), testfile.LE16(3), testfile.LE16(0), make([]byte, 52))
		v1 := testfile.ID3v1("V1", "", "", "", "", 255)
		v2 := testfile.ID3v2(3, testfile.TextFrame(3, "TCOM", "Legacy Composer"))
		for _, tc := range []struct {
			name string
			data []byte
			told []wl.WarningCode // reported beside what tagged alone reports
			lost []string
		}{
			{"alone", tagged, nil, nil},
			{"chained", slices.Concat(tagged, other), nil, []string{"chained-stream"}},
			{"behind a link holding no audio", slices.Concat(headersOnly(other), tagged), []wl.WarningCode{wl.WarnChainedStream}, nil},
			{"beside a Skeleton", slices.Concat(testfile.OggPage(2, 0, 7, 0, skeleton), tagged), []wl.WarningCode{wl.WarnMultiplexedStream}, nil},
			{"an audio page of no bytes first", slices.Concat(tagged[:pages[audio].off], empty, renumberPages(tagged, 1)[pages[audio].off:]), nil, nil},
			{"cut inside its last page", tagged[:len(tagged)-100], nil, []string{"truncated-audio"}},
			{"junk among its header pages", insertAfterPage(t, tagged, 0, trailerJunk(50)), nil, []string{"page-gap"}},
			{"junk behind its first audio page", insertAfterPage(t, slices.Concat(tagged[:pages[audio].off], longOgg(t, pair[0], 3, 4000)[pages[audio].off:]), audio, trailerJunk(50)),
				nil, []string{"page-gap"}},
			{"junk and an ID3v1 tag behind it, an ID3v2 tag ahead", slices.Concat(v2, tagged, trailerJunk(50), v1),
				[]wl.WarningCode{wl.WarnStrayLeadingID3, wl.WarnTrailingID3v1}, []string{"trailing-bytes"}},
			{"an APE tag behind it", slices.Concat(tagged, headedAPETag(t, "Title", "Coda")), []wl.WarningCode{wl.WarnLegacyAPE}, nil},
		} {
			t.Run(filepath.Base(pair[0])+", "+tc.name, func(t *testing.T) {
				doc, lost := checkUnmeasured(t, tc.data)
				alone, _ := checkUnmeasured(t, tagged)
				want := append(warningCodes(alone), tc.told...)
				slices.Sort(want)
				if got := slices.Sorted(slices.Values(warningCodes(doc))); !slices.Equal(got, want) || !slices.Equal(lost, tc.lost) {
					t.Errorf("warnings %v, %v not reported; want %v, %v not reported", doc.Warnings(), lost, want, tc.lost)
				}
				if slices.Contains(nativeKinds(doc), "audio pages") {
					t.Errorf("native view %+v counts the audio pages, which were not read", doc.Native().Describe())
				}
			})
		}
		t.Run(filepath.Base(pair[0])+", no audio", func(t *testing.T) {
			if doc, lost := checkUnmeasured(t, headersOnly(tagged)); !hasWarning(doc, wl.WarnNoAudioFrames) || len(lost) > 0 {
				t.Errorf("warnings %v, %v not reported; want no-audio-frames and all reported", doc.Warnings(), lost)
			}
		})
	}
}

// Audio on the page that ends an Ogg stream's headers is audio, that page being the last or not.
func TestUnmeasuredOggHeaderPageHoldingAudio(t *testing.T) {
	const serial = 0x57A7
	head := testfile.OggPage(2, 0, serial, 0, testfile.OpusHead(312))
	tags := slices.Concat([]byte("OpusTags"), testfile.LE32(1), []byte("v"), testfile.LE32(1), testfile.LE32(9), []byte("TITLE=One"))
	// One page of two packets: the comment header, then an audio packet.
	both := testfile.OggPage(0, 960, serial, 1, slices.Concat(tags, opus20))
	both = slices.Concat(both[:26], []byte{2, byte(len(tags)), byte(len(opus20))}, both[28:])
	testfile.OggSealPage(both)
	for name, data := range map[string][]byte{
		"the only page": slices.Concat(head, both),
		"the first":     slices.Concat(head, both, testfile.OggPage(4, 1920, serial, 2, opus20)),
	} {
		t.Run(name, func(t *testing.T) {
			if doc, lost := checkUnmeasured(t, data); doc.Fields().Title != "One" || len(doc.Warnings()) > 0 || len(lost) > 0 {
				t.Errorf("title %q, warnings %v, %v not reported; want One and no warning", doc.Fields().Title, doc.Warnings(), lost)
			}
		})
	}
}

// STREAMINFO's sample count is no sign of a cut unmeasured, whatever the pages read hold of it.
func TestUnmeasuredOggFLACStatingItsLength(t *testing.T) {
	data := withStreamInfoTotal(t, readFixture(t, sampleOggFLAC), 66150, true)
	if doc, lost := checkUnmeasured(t, data); hasWarning(doc, wl.WarnTruncatedAudio) || len(lost) > 0 {
		t.Errorf("warnings %v, %v not reported; want no truncated-audio", doc.Warnings(), lost)
	}
}

// No packet of an Ogg stream is read for where the stream starts, which its length alone counts from.
func TestUnmeasuredOggReadsNoPacket(t *testing.T) {
	const serial, packets = 0x57A7, 200
	page := testfile.OggPage(0, 960*packets, serial, 2, bytes.Repeat(opus20, packets))
	lacing := bytes.Repeat([]byte{byte(len(opus20))}, packets)
	page = slices.Concat(page[:26], []byte{packets}, lacing, page[27+int(page[26]):])
	testfile.OggSealPage(page)
	data := slices.Concat(testfile.OggPage(2, 0, serial, 0, testfile.OpusHead(312)),
		testfile.OggPage(0, 0, serial, 1, slices.Concat([]byte("OpusTags"), testfile.LE32(1), []byte("v"), testfile.LE32(0))), page)
	if got := mustParseBytes(t, data).Properties().First().TotalSamples; got != 960*packets-312 {
		t.Fatalf("setup: %d samples, want %d", got, 960*packets-312)
	}
	if reads, _ := unmeasuredReads(t, data); reads > packets/2 {
		t.Errorf("%d reads of a page of %d packets", reads, packets)
	}
}

// The last chapter of a stray leading tag keeps the end it gives where the audio's length is not
// known, and reads as measured where the length is known without the audio.
func TestUnmeasuredLegacyChapterEnds(t *testing.T) {
	inside := testfile.ID3v2(3, testfile.ID3Frame(3, "CHAP", slices.Concat([]byte("ch0\x00"), testfile.BE32(500), testfile.BE32(500), bytes.Repeat([]byte{0xFF}, 8))))
	for name, data := range map[string][]byte{
		"FLAC, past the end":     slices.Concat(strayContentTag(), readFixture(t, sampleFLAC)),
		"WavPack, past the end":  slices.Concat(strayContentTag(), readFixture(t, sampleWV)),
		"Ogg, behind its page 1": slices.Concat(inside, longOgg(t, sampleOgg, 40, 400)),
	} {
		t.Run(name, func(t *testing.T) {
			if doc, _ := checkUnmeasured(t, data); len(doc.LegacyContent()) != 1 || len(doc.LegacyContent()[0].Chapters) == 0 {
				t.Errorf("legacy content %+v, want the tag's chapters", doc.LegacyContent())
			}
		})
	}
}

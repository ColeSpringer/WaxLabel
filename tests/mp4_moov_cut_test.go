package waxlabel_test

import (
	"bytes"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	wl "github.com/colespringer/waxlabel"
	"github.com/colespringer/waxlabel/internal/testfile"
	"github.com/colespringer/waxlabel/tag"
	"github.com/colespringer/waxlabel/waxerr"
)

// mp4CutLayout is a file of one second of 44.1 kHz audio whose moov holds an mvhd, the sound trak
// and a udta of an ilst (a title, an encoder and a cover) and then a chpl. The moov lies behind
// the mdat, as ffmpeg writes it, or ahead of a free box and the mdat, as iTunes keeps it.
func mp4CutLayout(moovFirst bool) []byte {
	audio := bytes.Repeat([]byte{0xA7}, 120)
	cover := slices.Concat(testfile.JPEG(), bytes.Repeat([]byte{0x5A}, 300))
	udta := testfile.MP4Atom("udta", slices.Concat(
		testfile.MP4Meta(testfile.MP4HdlrMdir(), testfile.MP4Ilst(
			testfile.MP4Text("\xa9nam", "Cut Title"), testfile.MP4Text("\xa9too", "Cut Encoder"),
			testfile.MP4Atom("covr", testfile.MP4Data(13, cover)))),
		mp4Chpl(1, []time.Duration{0, 500 * time.Millisecond}, []string{"One", "Two"})))
	build := func(at uint32) []byte {
		stbl := slices.Concat(testfile.MP4StsdAudio(), testfile.MP4SampleTables([]uint32{at}, [][]int{{60, 60}}))
		moov := testfile.MP4Atom("moov", slices.Concat(testfile.MP4Mvhd(1000, 1000), testfile.MP4Trak("soun", 1, stbl), udta))
		if moovFirst {
			return slices.Concat(testfile.MP4Ftyp(), moov, testfile.MP4Atom("free", make([]byte, 32)), testfile.MP4Atom("mdat", audio))
		}
		return slices.Concat(testfile.MP4Ftyp(), testfile.MP4Atom("mdat", audio), moov)
	}
	return build(uint32(bytes.Index(build(0), []byte("mdat")) + 4))
}

// mp4BoxAt returns where the box a path of names from the top level reaches starts and ends.
func mp4BoxAt(t *testing.T, data []byte, path ...string) (start, end int) {
	t.Helper()
	lo, hi := 0, len(data)
	for _, name := range path {
		off, size := mp4FindBox(t, data, lo, hi, name)
		start, end = off, off+size
		lo, hi = off+8, end
		if name == "meta" {
			lo += 4
		}
	}
	return start, end
}

// mp4CutRead parses data and checks what every file cut behind its sound track reads: the samples
// the whole file holds, the file read-only and a tag edit refused.
func mp4CutRead(t *testing.T, data []byte, samples uint64) *wl.Document {
	t.Helper()
	doc, err := wl.Parse(t.Context(), wl.BytesSource(data))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if got := doc.Properties().Tracks[0].TotalSamples; got != samples {
		t.Errorf("%d samples, want %d", got, samples)
	}
	if caps := doc.Capabilities(); !caps.ReadOnly {
		t.Error("not read-only")
	}
	if _, err := doc.Edit().Set(tag.Title, "Edited").Prepare(); !errors.Is(err, waxerr.ErrInvalidData) {
		t.Errorf("a tag edit: %v, want ErrInvalidData", err)
	}
	return doc
}

// An ffmpeg M4A a tagger gave a cover, cut inside the cover: the sound track and the items ahead
// of the cover read; the cover does not, and the file is read-only.
func TestMP4CutInCover(t *testing.T) {
	whole := writeBack(t, "../testdata/sample.m4a", func(e *wl.Editor) {
		e.AddPicture(wl.Picture{Type: wl.PicFrontCover, Data: slices.Concat(testfile.JPEG(), bytes.Repeat([]byte{0x5A}, 3000))})
	})
	wholeDoc := mustParseBytes(t, whole)
	covr, _ := mp4BoxAt(t, whole, "moov", "udta", "meta", "ilst", "covr")
	_, ilstEnd := mp4BoxAt(t, whole, "moov", "udta", "meta", "ilst")
	_, covrEnd := mp4BoxAt(t, whole, "moov", "udta", "meta", "ilst", "covr")
	if covrEnd != ilstEnd {
		t.Fatal("the cover is not the last item")
	}
	doc := mp4CutRead(t, whole[:covr+1000], wholeDoc.Properties().Tracks[0].TotalSamples)
	if got, want := doc.Fields().Encoder, wholeDoc.Fields().Encoder; got == "" || got != want {
		t.Errorf("ENCODER %q, want %q", got, want)
	}
	if got, want := doc.Fields().Title, wholeDoc.Fields().Title; got != want {
		t.Errorf("TITLE %q, want %q", got, want)
	}
	if n := len(doc.Pictures()); n != 0 {
		t.Errorf("%d pictures, want none", n)
	}
	var truncated []string
	for _, w := range doc.Warnings() {
		if w.Code == wl.WarnTruncatedAudio {
			truncated = append(truncated, w.Message)
		}
	}
	if len(truncated) != 1 || !strings.Contains(truncated[0], "covr") {
		t.Errorf("truncated-audio warnings %q, want one naming the covr item", truncated)
	}
}

// A moov behind its mdat cut anywhere inside its udta reads the items wholly ahead of the cut and
// no chapters, read-only; cut ahead of the udta, it reads and writes.
func TestMP4MoovLastCutThroughTags(t *testing.T) {
	data := mp4CutLayout(false)
	whole := mustParseBytes(t, data)
	samples := whole.Properties().Tracks[0].TotalSamples
	if samples != 44100 || whole.Fields().Title != "Cut Title" || len(whole.Pictures()) != 1 || len(whole.Chapters()) != 2 {
		t.Fatalf("the whole file reads %d samples, %q, %d pictures, %d chapters", samples, whole.Fields().Title, len(whole.Pictures()), len(whole.Chapters()))
	}
	udta, moovEnd := mp4BoxAt(t, data, "moov", "udta")
	_, nam := mp4BoxAt(t, data, "moov", "udta", "meta", "ilst", "\xa9nam")
	_, too := mp4BoxAt(t, data, "moov", "udta", "meta", "ilst", "\xa9too")
	_, covr := mp4BoxAt(t, data, "moov", "udta", "meta", "ilst", "covr")
	for cut := udta + 1; cut < moovEnd; cut++ {
		doc := mp4CutRead(t, data[:cut], samples)
		if got, want := doc.Fields().Title != "", nam <= cut; got != want {
			t.Errorf("cut at %d: title read %v, want %v", cut, got, want)
		}
		if got, want := doc.Fields().Encoder != "", too <= cut; got != want {
			t.Errorf("cut at %d: encoder read %v, want %v", cut, got, want)
		}
		if got, want := len(doc.Pictures()) == 1, covr <= cut; got != want {
			t.Errorf("cut at %d: cover read %v, want %v", cut, got, want)
		}
		if n := len(doc.Chapters()); n != 0 {
			t.Errorf("cut at %d: %d chapters from a cut chpl", cut, n)
		}
		if n := countWarnings(doc, wl.WarnTruncatedAudio); n != 1 || hasWarning(doc, wl.WarnNoAudioFrames) {
			t.Errorf("cut at %d: %d truncated-audio warnings, no-audio %v; want one and no", cut, n, hasWarning(doc, wl.WarnNoAudioFrames))
		}
	}

	// Cut where the udta starts, the moov ends at a child: it reads and writes as ever.
	doc := mustParseBytes(t, data[:udta])
	if doc.Capabilities().ReadOnly || countWarnings(doc, wl.WarnTruncatedAudio) != 1 || doc.Properties().Tracks[0].TotalSamples != samples {
		t.Errorf("cut at the udta: read-only %v, warnings %v, %d samples", doc.Capabilities().ReadOnly, doc.Warnings(), doc.Properties().Tracks[0].TotalSamples)
	}
	if _, err := doc.Edit().Set(tag.Title, "Edited").Prepare(); err != nil {
		t.Errorf("cut at the udta: a tag edit: %v", err)
	}
}

// A moov cut inside a box the sound track's length, rate or samples need is refused, the error
// naming the box.
func TestMP4MoovCutThroughSoundTrack(t *testing.T) {
	data := mp4CutLayout(false)
	for _, path := range [][]string{
		{"moov", "mvhd"},
		{"moov", "trak", "mdia", "minf", "stbl"},
	} {
		start, end := mp4BoxAt(t, data, path...)
		for cut := start + 8; cut < end; cut++ {
			_, err := wl.Parse(t.Context(), wl.BytesSource(data[:cut]))
			if !errors.Is(err, waxerr.ErrInvalidData) || !strings.Contains(err.Error(), strings.Join(path, ".")) {
				t.Errorf("cut at %d: %v, want invalid data naming %s", cut, err, strings.Join(path, "."))
			}
		}
	}
}

// A moov ahead of its mdat cut inside its cover holds no audio: no-audio alone, the items ahead of
// the cover as its tags, read-only. Cut at the moov's end it reads as ever.
func TestMP4MoovFirstCutInCover(t *testing.T) {
	data := mp4CutLayout(true)
	if got := mustParseBytes(t, data).Properties().Tracks[0].TotalSamples; got != 44100 {
		t.Fatalf("the whole file reads %d samples", got)
	}
	covr, _ := mp4BoxAt(t, data, "moov", "udta", "meta", "ilst", "covr")
	doc := mp4CutRead(t, data[:covr+100], 0)
	if !hasWarning(doc, wl.WarnNoAudioFrames) || hasWarning(doc, wl.WarnTruncatedAudio) {
		t.Errorf("warnings %v, want no-audio and no truncated-audio", doc.Warnings())
	}
	if f := doc.Fields(); f.Title != "Cut Title" || f.Encoder != "Cut Encoder" || len(doc.Pictures()) != 0 {
		t.Errorf("title %q, encoder %q, %d pictures; want the items ahead of the cover", f.Title, f.Encoder, len(doc.Pictures()))
	}

	_, moovEnd := mp4BoxAt(t, data, "moov")
	doc = mustParseBytes(t, data[:moovEnd])
	if doc.Capabilities().ReadOnly || !hasWarning(doc, wl.WarnNoAudioFrames) || len(doc.Pictures()) != 1 {
		t.Errorf("cut at the moov's end: read-only %v, warnings %v, %d pictures", doc.Capabilities().ReadOnly, doc.Warnings(), len(doc.Pictures()))
	}
}

// A moov cut inside its chapter text track reads without the track, read-only.
func TestMP4MoovCutInChapterTrack(t *testing.T) {
	data := testfile.MP4QTFile([]int{0, 500}, []string{"One", "Two"}, mp4Chpl(1, []time.Duration{0, 500 * time.Millisecond}, []string{"One", "Two"}))
	moov, moovEnd := mp4BoxAt(t, data, "moov")
	offs, names := mp4Boxes(data, moov+8, moovEnd)
	if !slices.Equal(names, []string{"trak", "trak", "udta"}) {
		t.Fatalf("moov holds %v", names)
	}
	samples := mustParseBytes(t, data[:moovEnd]).Properties().Tracks[0].TotalSamples
	for cut := offs[1] + 1; cut < offs[2]; cut++ {
		doc := mp4CutRead(t, data[:cut], samples)
		if n := len(doc.Chapters()); n != 0 {
			t.Errorf("cut at %d: %d chapters from a cut track", cut, n)
		}
	}
}

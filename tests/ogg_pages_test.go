package waxlabel_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	wl "github.com/colespringer/waxlabel"
	"github.com/colespringer/waxlabel/internal/testfile"
	"github.com/colespringer/waxlabel/tag"
	"github.com/colespringer/waxlabel/waxerr"
)

// oggPage is one page of a stream whose pages sit back to back.
type oggPage struct {
	off, len int
	flags    byte
	granule  uint64
	seq      uint32
	ends     bool // a packet ends on the page
}

// oggPages walks data page by page up to the first byte that opens no whole page.
func oggPages(data []byte) []oggPage {
	var pages []oggPage
	for off := 0; off+27 <= len(data) && string(data[off:off+4]) == "OggS"; {
		n := 27 + int(data[off+26])
		if off+n > len(data) {
			break
		}
		ends := false
		for _, lacing := range data[off+27 : off+n] {
			n += int(lacing)
			ends = ends || lacing < 255
		}
		if off+n > len(data) {
			break
		}
		pages = append(pages, oggPage{
			off: off, len: n, flags: data[off+5], ends: ends,
			granule: binary.LittleEndian.Uint64(data[off+6:]),
			seq:     binary.LittleEndian.Uint32(data[off+18:]),
		})
		off += n
	}
	return pages
}

// editPages returns a copy of data with edit applied to each page's bytes and the page resealed.
func editPages(data []byte, edit func(i int, page []byte)) []byte {
	out := slices.Clone(data)
	for i, p := range oggPages(out) {
		page := out[p.off : p.off+p.len]
		edit(i, page)
		testfile.OggSealPage(page)
	}
	return out
}

// renumberPages adds delta to every page's sequence number.
func renumberPages(data []byte, delta uint32) []byte {
	return editPages(data, func(_ int, page []byte) {
		binary.LittleEndian.PutUint32(page[18:], binary.LittleEndian.Uint32(page[18:])+delta)
	})
}

// shiftGranules adds delta to the granule position of every page that ends audio: one past the
// header pages, which hold position 0, that completes a packet.
func shiftGranules(data []byte, delta uint64) []byte {
	return editPages(data, func(_ int, page []byte) {
		if g := binary.LittleEndian.Uint64(page[6:]); g != 0 && g != math.MaxUint64 {
			binary.LittleEndian.PutUint64(page[6:], g+delta)
		}
	})
}

// insertAfterPage returns data with junk inserted after its page n, counted from 0.
func insertAfterPage(t *testing.T, data []byte, n int, junk []byte) []byte {
	t.Helper()
	pages := oggPages(data)
	if n >= len(pages) {
		t.Fatalf("no page %d among %d", n, len(pages))
	}
	return slices.Insert(slices.Clone(data), pages[n].off+pages[n].len, junk...)
}

// assertContiguousPageSequence fails unless the pages of data, back to back to its end, count up
// from first without a hole.
func assertContiguousPageSequence(t *testing.T, data []byte, first uint32) {
	t.Helper()
	pages := oggPages(data)
	if pagesEnd(pages) != len(data) {
		t.Fatalf("pages cover %d of %d bytes", pagesEnd(pages), len(data))
	}
	for i, p := range pages {
		if want := first + uint32(i); p.seq != want {
			t.Fatalf("page %d has sequence number %d, want %d", i, p.seq, want)
		}
	}
}

// pagesEnd is the offset where the last of pages ends.
func pagesEnd(pages []oggPage) int {
	if len(pages) == 0 {
		return 0
	}
	last := pages[len(pages)-1]
	return last.off + last.len
}

// A rewrite goes on from the first page's own sequence number: whatever the edit does to the
// header pages, the written pages count up from it without a hole.
func TestOggRewriteKeepsPageNumbering(t *testing.T) {
	const first = 100
	type edit struct {
		name  string
		apply func(*wl.Editor)
	}
	edits := []edit{
		{"title", func(e *wl.Editor) { e.Set(tag.Title, "Renumbered") }},
		{"cover spilling onto more header pages", func(e *wl.Editor) {
			e.AddPicture(wl.Picture{Type: wl.PicFrontCover, MIME: "image/png", Data: pattern(70000)})
		}},
	}
	gain := []edit{
		{"output gain", func(e *wl.Editor) { e.SetOutputGain(-512) }},
		{"output gain and title", func(e *wl.Editor) { e.SetOutputGain(-512).Set(tag.Title, "Renumbered") }},
	}
	for _, f := range oggFixtures {
		src := renumberPages(readFixture(t, f), first)
		assertContiguousPageSequence(t, src, first)
		cases := edits
		if f == sampleOpus {
			cases = slices.Concat(edits, gain)
		}
		for _, c := range cases {
			t.Run(f+"/"+c.name, func(t *testing.T) {
				e := mustParseBytes(t, src).Edit()
				c.apply(e)
				plan, err := e.Prepare(wl.WithUnrecognizedPictures())
				if err != nil {
					t.Fatal(err)
				}
				out := applyToBytes(t, src, plan)
				assertContiguousPageSequence(t, out, first)
				if got, want := essenceOf(t, out), essenceOf(t, src); !got.Equal(want) {
					t.Errorf("essence = %s, want %s", got, want)
				}
			})
		}
	}
}

// A header packet spilling over pages leaves pages no packet ends on, which hold granule position
// -1; the file still reads whole and takes the next edit.
func TestOggContinuationHeaderPagesHoldNoGranule(t *testing.T) {
	for _, f := range oggFixtures {
		src := readFixture(t, f)
		plan, err := mustParseBytes(t, src).Edit().
			AddPicture(wl.Picture{Type: wl.PicFrontCover, MIME: "image/png", Data: pattern(200000)}).
			Prepare(wl.WithUnrecognizedPictures())
		if err != nil {
			t.Fatal(err)
		}
		out := applyToBytes(t, src, plan)
		open := 0
		for i, p := range oggPages(out) {
			if p.ends {
				continue
			}
			open++
			if p.granule != math.MaxUint64 {
				t.Errorf("%s: page %d, which no packet ends on, holds granule %#x", f, i, p.granule)
			}
		}
		if open < 2 {
			t.Fatalf("%s: setup: the cover leaves %d pages no packet ends on", f, open)
		}
		doc := mustParseBytes(t, out)
		if got, want := doc.Properties().First().Duration, mustParseBytes(t, src).Properties().First().Duration; got != want {
			t.Errorf("%s: duration = %v, want %v", f, got, want)
		}
		next, err := doc.Edit().Set(tag.Title, "Again").Prepare()
		if err != nil {
			t.Fatalf("%s: edit after the spill: %v", f, err)
		}
		if got := mustParseBytes(t, applyToBytes(t, out, next)).Fields().Title; got != "Again" {
			t.Errorf("%s: title = %q", f, got)
		}
	}
}

// A file cut inside its last page reads up to the last whole page: the tags, the duration that
// page's granule position gives and the essence of the file cut at the page boundary, with a
// truncated-audio warning. A rewrite keeps the cut page's bytes where they were.
func TestOggTruncatedFinalPage(t *testing.T) {
	for _, f := range oggFixtures {
		t.Run(f, func(t *testing.T) {
			whole := readFixture(t, f)
			pages := oggPages(whole)
			last := pages[len(pages)-1]
			if last.len <= 100 {
				t.Fatalf("setup: the last page is %d bytes", last.len)
			}
			cut, boundary := whole[:len(whole)-100], whole[:last.off]
			partial := cut[last.off:]

			doc, atBoundary := mustParseBytes(t, cut), mustParseBytes(t, boundary)
			if !hasWarning(doc, wl.WarnTruncatedAudio) {
				t.Errorf("warnings = %v, want truncated-audio", doc.Warnings())
			}
			if hasWarning(doc, wl.WarnTrailingBytes) {
				t.Errorf("the cut page is reported as trailing bytes too: %v", doc.Warnings())
			}
			if got := doc.Fields().Title; got != "Sample Title" {
				t.Errorf("title = %q", got)
			}
			rate := doc.Properties().First().SampleRate
			wantSamples := pages[len(pages)-2].granule
			if doc.Format() == wl.FormatOggOpus {
				wantSamples -= 312 // the fixture's pre-skip
			}
			if got, want := doc.Properties().First().Duration, samplesDuration(wantSamples, rate); got != want {
				t.Errorf("duration = %v, want %v, up to the last whole page", got, want)
			}
			if got, want := essenceOf(t, cut), essenceOf(t, boundary); !got.Equal(want) {
				t.Errorf("essence = %s, want that of the file cut at the page boundary, %s", got, want)
			}
			if hasWarning(atBoundary, wl.WarnTruncatedAudio) && doc.Format() != wl.FormatOggFLAC {
				t.Errorf("a file cut at a page boundary warns truncated-audio: %v", atBoundary.Warnings())
			}

			for name, edit := range map[string]func(*wl.Editor){
				"title": func(e *wl.Editor) { e.Set(tag.Title, "Cut") },
				"cover spilling onto more header pages": func(e *wl.Editor) {
					e.Set(tag.Title, "Cut").AddPicture(wl.Picture{Type: wl.PicFrontCover, MIME: "image/png", Data: pattern(70000)})
				},
			} {
				e := doc.Edit()
				edit(e)
				plan, err := e.Prepare(wl.WithUnrecognizedPictures())
				if err != nil {
					t.Fatalf("%s: %v", name, err)
				}
				out := applyToBytes(t, cut, plan)
				if !bytes.HasSuffix(out, partial) {
					t.Errorf("%s: the cut page's bytes do not end the rewritten file", name)
				}
				got := mustParseBytes(t, out)
				if got.Fields().Title != "Cut" || !hasWarning(got, wl.WarnTruncatedAudio) {
					t.Errorf("%s: reread title %q, warnings %v", name, got.Fields().Title, got.Warnings())
				}
				if after := essenceOf(t, out); !after.Equal(essenceOf(t, cut)) {
					t.Errorf("%s: the essence changed", name)
				}
			}
		})
	}
}

// samplesDuration is the duration of n samples at rate, as the parsers round it.
func samplesDuration(n uint64, rate int) time.Duration {
	return time.Duration(float64(n) / float64(rate) * float64(time.Second))
}

// A file cut inside its header pages holds no stream to read: it is refused as invalid data.
func TestOggTruncatedHeaderPagesRefused(t *testing.T) {
	for _, f := range oggFixtures {
		whole := readFixture(t, f)
		pages := oggPages(whole)
		for name, n := range map[string]int{
			"inside the first page":  pages[0].len - 5,
			"inside the second page": pages[1].off + pages[1].len - 5,
		} {
			_, err := wl.Parse(context.Background(), wl.BytesSource(whole[:n]))
			if !errors.Is(err, waxerr.ErrInvalidData) {
				t.Errorf("%s cut %s: err = %v, want invalid data", f, name, err)
			}
		}
	}
}

// Bytes between two pages belong to no page. The pages behind them still read, so the duration
// and the essence are the clean file's, and a rewrite keeps the bytes between pages: behind the
// first page when they sat among the header pages, where they were otherwise.
func TestOggJunkBetweenPages(t *testing.T) {
	junk := []byte("0123456789")
	// A page-shaped run in the junk whose checksum does not hold is junk too.
	forged := slices.Concat([]byte("--"), testfile.OggPage(0, 7, 1, 9, []byte("not a page")), []byte("--"))
	forged[2+22] ^= 0xFF
	for _, f := range oggFixtures {
		clean := readFixture(t, f)
		cleanDoc := mustParseBytes(t, clean)
		for _, c := range []struct {
			name  string
			after int
			junk  []byte
		}{
			{"among the header pages", 0, junk},
			{"before the first audio page", 1, junk},
			{"between audio pages", 2, junk},
			{"holding a forged page", 2, forged},
		} {
			t.Run(f+"/"+c.name, func(t *testing.T) {
				data := insertAfterPage(t, clean, c.after, c.junk)
				doc := mustParseBytes(t, data)
				if !hasWarning(doc, wl.WarnPageGap) || !lintHasCode(doc, "page-gap") {
					t.Errorf("warnings = %v, want page-gap, in lint too", doc.Warnings())
				}
				if hasWarning(doc, wl.WarnChainedStream) || hasWarning(doc, wl.WarnTrailingBytes) {
					t.Errorf("warnings = %v, want the gap alone", doc.Warnings())
				}
				if got, want := doc.Properties().First(), cleanDoc.Properties().First(); got.Duration != want.Duration || got.Bitrate != want.Bitrate {
					t.Errorf("duration %v at %d bps, want the clean file's %v at %d", got.Duration, got.Bitrate, want.Duration, want.Bitrate)
				}
				if got, want := essenceOf(t, data), essenceOf(t, clean); !got.Equal(want) {
					t.Errorf("essence = %s, want the clean file's %s", got, want)
				}
				if got := doc.Fields().Title; got != "Sample Title" {
					t.Errorf("title = %q", got)
				}

				for name, edit := range map[string]func(*wl.Editor){
					"title": func(e *wl.Editor) { e.Set(tag.Title, "Gapped") },
					"cover spilling onto more header pages": func(e *wl.Editor) {
						e.AddPicture(wl.Picture{Type: wl.PicFrontCover, MIME: "image/png", Data: pattern(70000)})
					},
				} {
					e, ce := doc.Edit(), cleanDoc.Edit()
					edit(e)
					edit(ce)
					plan, err := e.Prepare(wl.WithUnrecognizedPictures())
					if err != nil {
						t.Fatalf("%s: %v", name, err)
					}
					cleanPlan, err := ce.Prepare(wl.WithUnrecognizedPictures())
					if err != nil {
						t.Fatalf("%s: %v", name, err)
					}
					out, want := applyToBytes(t, data, plan), applyToBytes(t, clean, cleanPlan)
					at := bytes.Index(out, c.junk)
					if at < 0 {
						t.Fatalf("%s: the bytes between the pages are gone", name)
					}
					// Without the junk the file is the clean file's rewrite, pages numbered in a row.
					if got := slices.Delete(slices.Clone(out), at, at+len(c.junk)); !bytes.Equal(got, want) {
						t.Errorf("%s: the rewrite differs from the clean file's beyond the junk", name)
					}
					if !slices.ContainsFunc(oggPages(want), func(p oggPage) bool { return p.off == at }) {
						t.Errorf("%s: the junk at %d sits inside a page", name, at)
					}
					if !hasWarning(mustParseBytes(t, out), wl.WarnPageGap) {
						t.Errorf("%s: the rewritten file no longer reports the gap", name)
					}
				}
			})
		}
	}
}

// A 20 second Vorbis stream with ten bytes of junk after its fourth page reads to its full length,
// and ffmpeg decodes the rewrite that renumbers its pages around the junk.
func TestOggDifferentialJunkBetweenPages(t *testing.T) {
	requireTool(t, "ffmpeg")
	dir := t.TempDir()
	clean := readFixture(t, ffmpegEncode(t, filepath.Join(dir, "tone.ogg"),
		"-f", "lavfi", "-i", "sine=frequency=440:duration=20", "-c:a", "libvorbis"))
	want := mustParseBytes(t, clean).Properties().First().Duration
	if want < 19*time.Second {
		t.Fatalf("setup: the clean stream is %v long", want)
	}
	data := insertAfterPage(t, clean, 3, []byte("0123456789"))
	doc := mustParseBytes(t, data)
	if got := doc.Properties().First().Duration; got != want || !hasWarning(doc, wl.WarnPageGap) {
		t.Errorf("duration = %v, want %v; warnings %v", got, want, doc.Warnings())
	}

	plan, err := doc.Edit().Set(tag.Comment, strings.Repeat("c", 70000)).Prepare()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(plan.Report().Operations, func(op string) bool { return strings.Contains(op, "renumber") }) {
		t.Fatalf("operations = %v, want a renumber", plan.Report().Operations)
	}
	path := writeTempFile(t, "gapped.ogg", applyToBytes(t, data, plan))
	if out, err := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-xerror",
		"-i", path, "-f", "null", "-").CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg rejected the rewrite: %v\n%s", err, out)
	}
	if got := ffprobeStream(t, path).Duration; (got - want).Abs() > 50*time.Millisecond {
		t.Errorf("ffprobe reads %v from the rewrite, want %v", got, want)
	}
}

// A stream lasts from the granule position it starts at, so one whose positions are all moved on
// by a second is as long as before.
func TestOggDurationCountsFromTheStartGranule(t *testing.T) {
	for _, f := range oggFixtures {
		clean := readFixture(t, f)
		want := mustParseBytes(t, clean).Properties().First()
		got := mustParseBytes(t, shiftGranules(clean, uint64(want.SampleRate))).Properties().First()
		if got.Duration != want.Duration || got.TotalSamples != want.TotalSamples || got.Bitrate != want.Bitrate {
			t.Errorf("%s: %v, %d samples, %d bps; want the unmoved stream's %v, %d, %d",
				f, got.Duration, got.TotalSamples, got.Bitrate, want.Duration, want.TotalSamples, want.Bitrate)
		}
	}
}

// A stream ffmpeg cut from a longer one without rewriting its timestamps starts at a granule
// position past 0: its length is the samples ffmpeg decodes from it.
func TestOggDifferentialCutStreamLength(t *testing.T) {
	requireTool(t, "ffmpeg")
	for _, c := range []struct{ ext, codec string }{{"ogg", "libvorbis"}, {"opus", "libopus"}, {"oga", "flac"}} {
		t.Run(c.codec, func(t *testing.T) {
			dir := t.TempDir()
			whole := ffmpegEncode(t, filepath.Join(dir, "tone."+c.ext),
				"-f", "lavfi", "-i", "sine=frequency=440:duration=5", "-c:a", c.codec)
			cut := ffmpegEncode(t, filepath.Join(dir, "cut."+c.ext), "-ss", "2.5", "-i", whole, "-copyts", "-c", "copy")
			tr := mustParseFile(t, cut).Properties().First()
			if pages := oggPages(readFixture(t, cut)); pages[2].granule < uint64(2*tr.SampleRate) {
				t.Fatalf("setup: the cut stream's first audio page ends at granule position %d", pages[2].granule)
			}
			pcm, err := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-i", cut,
				"-f", "s16le", "-ac", "1", "-ar", strconv.Itoa(tr.SampleRate), "-").Output()
			if err != nil {
				t.Fatalf("ffmpeg decode: %v", err)
			}
			decoded := uint64(len(pcm) / 2)
			if tr.TotalSamples != decoded {
				t.Errorf("total samples = %d (%v), ffmpeg decodes %d", tr.TotalSamples, tr.Duration, decoded)
			}
			if c.codec != "flac" {
				return
			}
			// ffmpeg leaves STREAMINFO's count at 0. One that still declares the whole stream,
			// as a copy of libFLAC's header would, is reported and set aside.
			data := readFixture(t, cut)
			binary.BigEndian.PutUint32(data[27+1+17+14:], 5*uint32(tr.SampleRate))
			testfile.OggSealPage(data[:oggPages(data)[0].len])
			doc := mustParseBytes(t, data)
			if got := doc.Properties().First().TotalSamples; got != decoded || !hasWarning(doc, wl.WarnTruncatedAudio) {
				t.Errorf("with the whole stream declared: total samples = %d, want %d; warnings %v", got, decoded, doc.Warnings())
			}
		})
	}
}

// Junk among the header pages stays ahead of the pages a rewrite builds, so the first audio page
// still follows a header page and reads as it did, even one whose checksum does not hold. Junk
// ahead of the first audio page stays apart from it.
func TestOggHeaderJunkRewriteKeepsTheAudioAsRead(t *testing.T) {
	for _, f := range oggFixtures {
		clean := readFixture(t, f)
		first := oggPages(clean)[2]
		damaged := insertAfterPage(t, clean, 0, []byte("0123456789"))
		damaged[10+first.off+first.len-1] ^= 0x01
		apart := insertAfterPage(t, insertAfterPage(t, clean, 1, bytes.Repeat([]byte{0xA5}, 40000)), 0, bytes.Repeat([]byte{0x5A}, 40000))
		for name, data := range map[string][]byte{"a first audio page with a broken checksum": damaged, "two long runs": apart} {
			doc := mustParseBytes(t, data)
			want := doc.Properties().First().Duration
			if want != mustParseBytes(t, clean).Properties().First().Duration {
				t.Fatalf("%s, %s: setup: the source reads %v", f, name, want)
			}
			plan, err := doc.Edit().Set(tag.Title, "Edited").Prepare()
			if err != nil {
				t.Fatalf("%s, %s: %v", f, name, err)
			}
			out := applyToBytes(t, data, plan)
			got := mustParseBytes(t, out)
			if got.Properties().First().Duration != want || got.Fields().Title != "Edited" {
				t.Errorf("%s, %s: the rewrite reads %v, title %q; want %v", f, name, got.Properties().First().Duration, got.Fields().Title, want)
			}
			if after, before := essenceOf(t, out), essenceOf(t, data); !after.Equal(before) {
				t.Errorf("%s, %s: the edit changed the essence", f, name)
			}
		}
	}
}

// A page that would end the read of the stream, by beginning another stream or belonging to one
// that never began, counts only if its checksum holds. Bytes shaped like such a page are junk,
// wherever they sit, and a page of the stream with a flipped flag is a gap, not the stream's end.
func TestOggOnlyAWholePageEndsTheStream(t *testing.T) {
	clean := readFixture(t, sampleOgg)
	want := mustParseBytes(t, clean)
	forged := testfile.OggPage(2, 0, 99, 0, []byte("\x01vorbis forged"))
	forged[22] ^= 0xFF
	pages := oggPages(clean)
	flagged := slices.Clone(clean)
	flagged[pages[2].off+5] |= 0x02 // the first audio page claims to begin a stream

	full := want.Properties().First().Duration
	for name, c := range map[string]struct {
		data  []byte
		code  wl.WarningCode
		whole bool // every page of the stream still reads
	}{
		"a forged page behind the stream":  {slices.Concat(clean, forged), wl.WarnTrailingBytes, true},
		"a bare capture pattern and zeros": {slices.Concat(clean, []byte("OggS"), make([]byte, 60)), wl.WarnTrailingBytes, true},
		"an audio page flagged as a start": {flagged, wl.WarnPageGap, false},
	} {
		doc := mustParseBytes(t, c.data)
		if hasWarning(doc, wl.WarnChainedStream) || !hasWarning(doc, c.code) {
			t.Errorf("%s: warnings = %v, want %v and no chained-stream", name, doc.Warnings(), c.code)
		}
		if _, err := doc.HashAudioEssence(context.Background(), wl.WithHashSource(wl.BytesSource(c.data))); err != nil {
			t.Errorf("%s: no essence digest: %v", name, err)
		}
		if _, err := doc.Edit().Set(tag.Title, "Still Writable").Prepare(); err != nil {
			t.Errorf("%s: an edit is refused: %v", name, err)
		}
		// The flagged page is skipped as a gap; the page behind it still reads.
		if got := doc.Properties().First().Duration; c.whole && got != full || !c.whole && (got <= 0 || got >= full) {
			t.Errorf("%s: duration = %v of %v", name, got, full)
		}
	}

	// A strip that leaves such bytes right behind the last page does not turn the file chained.
	data := slices.Concat(clean, apeTag(map[string]string{"Composer": "C"}), forged)
	plan, err := mustParseBytes(t, data).Edit().Prepare(wl.WithLegacyPolicy(wl.LegacyStrip))
	if err != nil {
		t.Fatal(err)
	}
	out := applyToBytes(t, data, plan)
	if !bytes.Equal(out, slices.Concat(clean, forged)) {
		t.Fatal("setup: the strip did not leave the forged page behind the stream")
	}
	if got := mustParseBytes(t, out); hasWarning(got, wl.WarnChainedStream) {
		t.Errorf("the stripped file reads as chained: %v", got.Warnings())
	}
}

// A file with more junk between its pages than the read crosses is read up to where the read
// gives up, and says so; the pages behind that are not read, so it has no essence digest.
func TestOggReadThatGivesUpHasNoDigest(t *testing.T) {
	clean := readFixture(t, sampleOgg)
	pages := oggPages(clean)
	audio := clean[pages[2].off : pages[2].off+pages[2].len]
	data := slices.Clone(clean[:pages[2].off])
	for range 300 { // more gaps than a read crosses
		data = append(append(data, '-'), audio...)
	}
	doc := mustParseBytes(t, data)
	gaps := 0
	for _, w := range doc.Warnings() {
		if w.Code == wl.WarnPageGap {
			gaps++
		}
	}
	if gaps != 2 {
		t.Errorf("warnings = %v, want page-gap for the gaps and for the read giving up", doc.Warnings())
	}
	if _, err := doc.HashAudioEssence(context.Background(), wl.WithHashSource(wl.BytesSource(data))); !errors.Is(err, waxerr.ErrInvalidData) {
		t.Errorf("err = %v, want the digest refused as invalid data", err)
	}
	if doc.Fields().Title != "Sample Title" {
		t.Errorf("title = %q", doc.Fields().Title)
	}
	// What the read left holds pages: it is not junk that belongs to nothing, and a rewrite
	// would renumber the pages it read and not those, so the file is read-only.
	if hasWarning(doc, wl.WarnTrailingBytes) {
		t.Errorf("warnings = %v: the unread pages are reported as trailing bytes", doc.Warnings())
	}
	if _, err := doc.Edit().Set(tag.Comment, strings.Repeat("c", 70000)).Prepare(); !errors.Is(err, waxerr.ErrInvalidData) {
		t.Errorf("an edit: err = %v, want a refusal as invalid data", err)
	}
	if caps := doc.Capabilities(); !caps.ReadOnly {
		t.Error("capabilities report the file writable")
	}
}

// Pages ahead of the page that begins the stream are bytes that precede it, like any others:
// the tail of a stream whose start is gone, ahead of a whole stream, reads as that stream.
func TestOggBehindPagesOfAnotherStream(t *testing.T) {
	clean := readFixture(t, sampleOgg)
	pages := oggPages(clean)
	stray := clean[pages[3].off:]
	for name, lead := range map[string][]byte{
		"the last page of a stream":            stray,
		"junk and the last page of a stream":   slices.Concat([]byte("junk"), stray),
		"a tag and the last page of a stream":  slices.Concat(testfile.ID3v2(3, testfile.TextFrame(3, "TCOM", "C")), stray),
		"a page that begins an unknown stream": testfile.OggPage(2, 0, 9, 0, []byte("unknown codec")),
	} {
		data := slices.Concat(lead, clean)
		doc, err := wl.Parse(context.Background(), wl.BytesSource(data))
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if doc.Format() != wl.FormatOggVorbis || doc.Fields().Title != "Sample Title" || !hasWarning(doc, wl.WarnLeadingBytes) {
			t.Errorf("%s: format %v, title %q, warnings %v", name, doc.Format(), doc.Fields().Title, doc.Warnings())
		}
		if got, want := essenceOf(t, data), essenceOf(t, clean); !got.Equal(want) {
			t.Errorf("%s: essence = %s, want the stream's own %s", name, got, want)
		}
	}
}

// Junk among a later link's pages and a cut last page are that link's, and leave what the first
// link reads as alone: the first link's STREAMINFO is still read, and the later link adds what it
// reads alone.
func TestOggChainedLaterLinksLeaveTheFirstAlone(t *testing.T) {
	// The first link's STREAMINFO declares a little more than its pages hold, within a page.
	first := readFixture(t, sampleOggFLAC)
	const declared = 66150 + 100
	binary.BigEndian.PutUint32(first[27+1+17+14:], declared)
	testfile.OggSealPage(first[:oggPages(first)[0].len])
	if got := mustParseBytes(t, first).Properties().First().TotalSamples; got != declared {
		t.Fatalf("setup: the first link alone reads %d samples", got)
	}
	later := insertAfterPage(t, readFixture(t, sampleOgg), 1, []byte("0123456789"))
	later = later[:len(later)-100]
	laterAlone := mustParseBytes(t, later).Properties().First().TotalSamples
	doc := mustParseBytes(t, slices.Concat(first, later))
	if !hasWarning(doc, wl.WarnChainedStream) || hasWarning(doc, wl.WarnPageGap) {
		t.Errorf("warnings = %v, want chained-stream and no page-gap for the later link's junk", doc.Warnings())
	}
	if got := doc.Properties().First().TotalSamples; got != declared+laterAlone {
		t.Errorf("the chain reads %d samples, want STREAMINFO's %d and the later link's %d", got, declared, laterAlone)
	}
}

// Ogg FLAC whose bytes between its header pages open a page of the stream that the end of the file
// cuts short. FuzzParse found it.
var oggCutPageAmongHeaders = []byte("OggS\x00200000000Wu\xacW00000000\x013\x7fFLAC\x01000fLaC\x00\x00\x00\"0000000000000000000000000000000000OggS\x00000000000Wu\xacW00000000\x01XOggS\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00Wu\xacW\x01\x00\x00\x00o\xb9\xf2k\x01\b\x86\x00\x00\x04\xff\xff\xff\xffOggS\x00000000000Wu\xacW00000000\x01\x1100000000000000000")

// oggCutFirstPage is ogg behind bytes shaped as a page beginning a Vorbis stream, 40 lacing values
// of 255 long, which the file holds too few bytes to complete.
func oggCutFirstPage(ogg []byte) []byte {
	return slices.Concat([]byte("OggS\x00\x02"), make([]byte, 8), testfile.LE32(7), make([]byte, 8), []byte{40},
		bytes.Repeat([]byte{255}, 40), []byte("\x01vorbis"), ogg)
}

// oggCutFirstPageContinued is oggCutFirstPage with a whole page continuing the cut page's stream
// between it and ogg.
func oggCutFirstPageContinued(ogg []byte) []byte {
	return slices.Concat(oggCutFirstPage(nil), testfile.OggPage(0, 0, 7, 1, []byte("x")), ogg)
}

// oggCutFirstPageStraddled is oggCutFirstPage with a page continuing the cut page's stream between
// it and ogg, whose body is the first 40 bytes of ogg's first page and whose checksum holds over them.
func oggCutFirstPageStraddled(ogg []byte) []byte {
	page := slices.Concat([]byte("OggS\x00\x00"), make([]byte, 8), testfile.LE32(7), testfile.LE32(1), make([]byte, 4), []byte{1, 40}, ogg[:40])
	testfile.OggSealPage(page)
	return slices.Concat(oggCutFirstPage(nil), page[:len(page)-40], ogg)
}

// oggCutPageAfterFirst is ogg with bytes behind its first page shaped as a page of its stream, 255
// lacing values of 255 long, which the file holds too few bytes to complete.
func oggCutPageAfterFirst(t *testing.T, ogg []byte) []byte {
	t.Helper()
	page := slices.Concat([]byte("OggS\x00\x00"), make([]byte, 8), ogg[14:18], testfile.LE32(1), make([]byte, 4), []byte{255},
		bytes.Repeat([]byte{255}, 255))
	return insertAfterPage(t, ogg, 0, page)
}

// Bytes the read passes over among the header pages that a header rebuild could complete into a
// page of the stream the read takes unverified: an edit is refused at Prepare with the reason, and
// the file's tags are read-only. Only a legacy strip that rebuilds no header page is written; with
// nothing to strip, or the strip refused, the file is read-only. Lint marks fixable no finding whose
// fix rebuilds the header pages. Shapes the read verifies or never takes leave the file writable:
// ahead of the first page, among others, a page beginning a stream that a page continuing it begins
// inside, which no rebuild makes the read take.
func TestOggBytesShapedAsAPagePassedOver(t *testing.T) {
	const reason = "that the read passed over"
	ogg := readFixture(t, sampleOgg)
	gap := oggCutPageAfterFirst(t, ogg)
	v1 := testfile.ID3v1("T", "A", "", "", "", 255)
	echo := testfile.ID3v1("Sample Title", "Sample Artist", "Sample Album", "2021", "", 255)
	stray := testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "Tag Title"))
	edit := func(e *wl.Editor) { e.Set(tag.Comment, strings.Repeat("c", 4000)) }
	refused := func(t *testing.T, doc *wl.Document, opts ...wl.WriteOption) {
		t.Helper()
		e := doc.Edit()
		edit(e)
		if _, err := e.Prepare(opts...); !errors.Is(err, waxerr.ErrInvalidData) || !strings.Contains(err.Error(), reason) {
			t.Errorf("edit (%d options): err = %v, want the refusal", len(opts), err)
		}
	}
	noneFixable := func(t *testing.T, doc *wl.Document) {
		t.Helper()
		for _, f := range doc.Lint() {
			if f.Fixable {
				t.Errorf("finding %s is fixable", f.Code)
			}
		}
	}
	tagsReadOnly := func(t *testing.T, doc *wl.Document) {
		t.Helper()
		if caps := doc.Capabilities(); caps.ReadOnly || caps.StripOnlyReason() != nil || caps.TagsReadOnlyReason() == nil || !strings.Contains(caps.TagsReadOnlyReason().Error(), reason) {
			t.Errorf("read-only %v (%v), strip-only %v, tags read-only %v; want only the tags read-only", caps.ReadOnly, caps.ReadOnlyReason(), caps.StripOnlyReason(), caps.TagsReadOnlyReason())
		}
	}
	for _, data := range [][]byte{oggCutPageAmongHeaders, gap} {
		doc := mustParseBytes(t, data)
		caps := doc.Capabilities()
		if !caps.ReadOnly || caps.ReadOnlyReason() == nil || !strings.Contains(caps.ReadOnlyReason().Error(), reason) {
			t.Errorf("%d bytes, no legacy tag: read-only %v, reason %v; want read-only for the bytes shaped as a page", len(data), caps.ReadOnly, caps.ReadOnlyReason())
		}
		refused(t, doc)
		noneFixable(t, doc)
	}

	t.Run("among the header pages, an ID3v1 tag", func(t *testing.T) {
		src := slices.Concat(gap, v1)
		doc := mustParseBytes(t, src)
		tagsReadOnly(t, doc)
		refused(t, doc)
		refused(t, doc, wl.WithLegacyPolicy(wl.LegacyStrip))
		plan, err := doc.Edit().Prepare(wl.WithLegacyPolicy(wl.LegacyStrip), wl.WithVerifyEssence())
		if err != nil {
			t.Fatalf("strip: %v", err)
		}
		if out := applyToBytes(t, src, plan); !bytes.Equal(out, gap) || !essenceOf(t, out).Equal(essenceOf(t, ogg)) {
			t.Errorf("the strip wrote %d bytes, want the %d ahead of the tag", len(out), len(gap))
		}
		noneFixable(t, doc)
	})

	t.Run("among the header pages, a strip refused", func(t *testing.T) {
		// Two APE tags among junk, each splitting the record of a footer the strip joins: the two
		// footers then declare more item bytes together than the limit lets a search read.
		const n = 6 << 10
		split := func(size int) (head, rest []byte) {
			rec := slices.Concat([]byte("APETAGEX"), testfile.LE32(2000), testfile.LE32(size), testfile.LE32(1), make([]byte, 12))
			return rec[:4], rec[4:]
		}
		h1, r1 := split(n + 32)
		h2, r2 := split(2*n + 64)
		junk := bytes.Repeat([]byte{0xa5}, n)
		src := slices.Concat(gap, junk, h1, apeTag(map[string]string{"Title": "a"}), r1,
			junk, h2, apeTag(map[string]string{"Title": "b"}), r2, []byte{0xa5})
		doc, err := wl.Parse(context.Background(), wl.BytesSource(src), wl.WithLimits(wl.Limits{MaxAllocBytes: 16 << 10}))
		if err != nil {
			t.Fatal(err)
		}
		caps := doc.Capabilities()
		if why := caps.ReadOnlyReason(); !caps.ReadOnly || caps.StripOnlyReason() != nil || why == nil ||
			!strings.Contains(why.Error(), reason) || !strings.Contains(why.Error(), "would not read back") ||
			strings.Count(why.Error(), "invalid data") != 1 {
			t.Errorf("read-only %v (%v), strip-only %v; want read-only for both refusals, the class named once", caps.ReadOnly, why, caps.StripOnlyReason())
		}
		refused(t, doc)
		refused(t, doc, wl.WithLegacyPolicy(wl.LegacyStrip))
		noneFixable(t, doc)
	})

	t.Run("among the header pages, behind a stray tag", func(t *testing.T) {
		src := slices.Concat(stray, gap)
		doc := mustParseBytes(t, src)
		tagsReadOnly(t, doc)
		refused(t, doc)
		refused(t, doc, wl.WithLegacyPolicy(wl.LegacyStrip))
		plan, err := doc.Edit().Prepare(wl.WithLegacyPolicy(wl.LegacyStrip), wl.WithVerifyEssence())
		if err != nil {
			t.Fatalf("strip: %v", err)
		}
		if out := applyToBytes(t, src, plan); !bytes.Equal(out, gap) {
			t.Errorf("the strip wrote %d bytes, want the stream's own %d", len(out), len(gap))
		}
	})

	// The strip is lint's fix where the ID3v1 tag holds nothing of its own; the stamps' fix rebuilds
	// the header pages, so it is left out.
	t.Run("among the header pages, a redundant ID3v1 tag", func(t *testing.T) {
		src := slices.Concat(gap, echo)
		doc := mustParseBytes(t, src)
		fixable := map[string]bool{}
		for _, f := range doc.Lint() {
			fixable[f.Code] = fixable[f.Code] || f.Fixable
		}
		if !fixable["trailing-id3v1"] || fixable["inherited-encoder"] {
			t.Errorf("fixable %v, want the strip and no stamp", fixable)
		}
		fix := doc.PlanLintFix()
		plan, err := doc.Edit().Apply(fix.Patch).Prepare(fix.Options...)
		if err != nil {
			t.Fatalf("lint fix: %v", err)
		}
		if out := applyToBytes(t, src, plan); !bytes.Equal(out, gap) {
			t.Errorf("the lint fix wrote %d bytes, want the strip's %d", len(out), len(gap))
		}
	})

	for _, c := range []struct {
		name string
		data []byte
	}{
		{"a page beginning a stream ahead of the first, cut short", oggCutFirstPage(ogg)},
		{"a page beginning a stream ahead of the first, cut short, an ID3v1 tag", slices.Concat(oggCutFirstPage(ogg), v1)},
		{"a page beginning a stream ahead of the first, cut short, behind a stray tag", slices.Concat(stray, oggCutFirstPage(ogg))},
		{"a page beginning a stream ahead of the first, a page continuing it inside it", oggCutFirstPageContinued(ogg)},
		{"a page beginning a stream ahead of the first, a page continuing it inside it, an ID3v1 tag", slices.Concat(oggCutFirstPageContinued(ogg), v1)},
		{"a page beginning a stream ahead of the first, a page continuing it inside it, behind a stray tag", slices.Concat(stray, oggCutFirstPageContinued(ogg))},
		{"a page beginning a stream ahead of the first, a page continuing it inside it and ending inside the first page", oggCutFirstPageStraddled(ogg)},
		{"a page beginning a stream ahead of the first, its checksum failing", slices.Concat(forgedVorbisPage(), ogg)},
		{"a forged page among the header pages", insertAfterPage(t, ogg, 0, forgedVorbisPage())},
		{"a page beginning an unknown stream ahead of the first", slices.Concat(kateBOSPage(), ogg)},
		{"a page beginning an unknown stream ahead of the first, an ID3v1 tag", slices.Concat(kateBOSPage(), ogg, v1)},
	} {
		t.Run(c.name, func(t *testing.T) {
			doc := mustParseBytes(t, c.data)
			if caps := doc.Capabilities(); caps.ReadOnly || caps.StripOnlyReason() != nil || caps.TagsReadOnlyReason() != nil {
				t.Fatalf("read-only %v (%v), strip-only %v, tags read-only %v; want writable", caps.ReadOnly, caps.ReadOnlyReason(), caps.StripOnlyReason(), caps.TagsReadOnlyReason())
			}
			e := doc.Edit()
			edit(e)
			plan, err := e.Prepare(wl.WithVerifyEssence())
			if err != nil {
				t.Fatal(err)
			}
			out := applyToBytes(t, c.data, plan)
			if got := mustParseBytes(t, out).Fields().Comment; !slices.Equal(got, []string{strings.Repeat("c", 4000)}) || !essenceOf(t, out).Equal(essenceOf(t, ogg)) {
				t.Errorf("comments read back %d, want the edit and the essence kept", len(got))
			}
		})
	}
}

// An Opus file whose bytes among the header pages are shaped as a page of the stream the read
// passed over, which a header rebuild could complete: a change of its output gain, which rewrites
// the first page alone and keeps its length, is written, as is a legacy strip that rebuilds no
// header page; an edit of its tags, which rebuilds them, is refused, with a strip or without, the
// bytes ahead of the first page dropped with a stray tag or not. The capabilities say so: the file is
// not read-only, its tags are, its output gain is written, and lint marks fixable only a strip; the
// reason names a strip as a way through only where it is one. With an OpusHead of 16 bytes, which
// holds no output gain, the gain change is refused and the capabilities say it is: the reason names
// only a strip, and with nothing to strip the file is read-only.
func TestOggOutputGainBesideBytesShapedAsAPage(t *testing.T) {
	const reason = "that the read passed over"
	opus := readFixture(t, sampleOpus)
	gap := oggCutPageAfterFirst(t, opus)
	// Bytes ahead of the first page shaped as a page beginning an Opus stream, which a whole page
	// continuing it begins inside.
	head := slices.Concat([]byte("OggS\x00\x02"), make([]byte, 8), testfile.LE32(7), make([]byte, 8), []byte{255},
		bytes.Repeat([]byte{255}, 255), []byte("OpusHead"), testfile.OggPage(0, 0, 7, 1, []byte("x")))
	// The stream with an OpusHead cut to its first 16 bytes, ahead of the output gain.
	page0 := oggPageLen(t, opus)
	body := opus[27+int(opus[26]) : page0]
	short := oggCutPageAfterFirst(t, slices.Concat(testfile.OggPage(opus[5], 0, binary.LittleEndian.Uint32(opus[14:18]), 0, body[:16]), opus[page0:]))
	v1 := testfile.ID3v1("T", "A", "", "", "", 255)
	stray := testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "Tag Title"))
	tagsRefused := func(t *testing.T, doc *wl.Document, opts ...wl.WriteOption) {
		t.Helper()
		if _, err := doc.Edit().Set(tag.Comment, "c").Prepare(opts...); !errors.Is(err, waxerr.ErrInvalidData) || !strings.Contains(err.Error(), reason) {
			t.Errorf("tag edit (%d options): err = %v, want the refusal", len(opts), err)
		}
	}
	gainWritten := func(t *testing.T, src []byte, doc *wl.Document, opts ...wl.WriteOption) []byte {
		t.Helper()
		plan, err := doc.Edit().SetOutputGain(-896).Prepare(append(opts, wl.WithVerifyEssence())...)
		if err != nil {
			t.Fatalf("gain change (%d options): %v", len(opts), err)
		}
		out := applyToBytes(t, src, plan)
		if re := mustParseBytes(t, out); re.Properties().First().OutputGain != -896 || !essenceOf(t, out).Equal(essenceOf(t, opus)) {
			t.Errorf("the gain change read back gain %d; want -896 and the essence kept", re.Properties().First().OutputGain)
		}
		return out
	}
	for _, c := range []struct {
		name string
		data []byte
	}{
		{"among the header pages", gap},
		{"among the header pages, an ID3v1 tag", slices.Concat(gap, v1)},
		{"among the header pages, behind a stray tag", slices.Concat(stray, gap)},
		{"ahead of the first page and among the header pages, behind a stray tag", slices.Concat(stray, head, gap)},
	} {
		t.Run(c.name, func(t *testing.T) {
			doc := mustParseBytes(t, c.data)
			caps := doc.Capabilities()
			if why := caps.TagsReadOnlyReason(); caps.ReadOnly || caps.StripOnlyReason() != nil || why == nil || !strings.Contains(why.Error(), reason) ||
				!strings.Contains(why.Error(), "an output-gain change") || strings.Contains(why.Error(), "unless") || caps.OutputGain != wl.AccessFull {
				t.Errorf("read-only %v (%v), strip-only %v, tags read-only %v, output gain %v; want only the tags read-only, a gain change named written",
					caps.ReadOnly, caps.ReadOnlyReason(), caps.StripOnlyReason(), why, caps.OutputGain)
			}
			tagsRefused(t, doc)
			tagsRefused(t, doc, wl.WithLegacyPolicy(wl.LegacyStrip))
			out := gainWritten(t, c.data, doc)
			if behind := bytes.Index(c.data, opus[:page0]) + page0; len(out) != len(c.data) || !bytes.Equal(out[behind:], c.data[behind:]) {
				t.Error("the gain change wrote more than the stream's first page")
			}
			for _, f := range doc.Lint() {
				if f.Fixable && f.Code != "trailing-id3v1" && f.Code != "stray-leading-id3" {
					t.Errorf("finding %s is fixable", f.Code)
				}
			}
		})
	}

	t.Run("among the header pages, an ID3v1 tag, stripped", func(t *testing.T) {
		src := slices.Concat(gap, v1)
		doc := mustParseBytes(t, src)
		if out := gainWritten(t, src, doc, wl.WithLegacyPolicy(wl.LegacyStrip)); len(out) != len(gap) {
			t.Errorf("the gain change with a strip wrote %d bytes, want %d", len(out), len(gap))
		}
	})

	t.Run("an OpusHead of 16 bytes, among the header pages", func(t *testing.T) {
		doc := mustParseBytes(t, short)
		caps := doc.Capabilities()
		if why := caps.ReadOnlyReason(); !caps.ReadOnly || why == nil || !strings.Contains(why.Error(), reason) || caps.OutputGain != wl.AccessNone {
			t.Errorf("read-only %v (%v), output gain %v; want read-only, no output gain", caps.ReadOnly, why, caps.OutputGain)
		}
		if _, err := doc.Edit().SetOutputGain(-896).Prepare(); err == nil {
			t.Error("the gain change was planned")
		}
		tagsRefused(t, doc)
	})

	t.Run("an OpusHead of 16 bytes, among the header pages, an ID3v1 tag", func(t *testing.T) {
		src := slices.Concat(short, v1)
		doc := mustParseBytes(t, src)
		caps := doc.Capabilities()
		if why := caps.TagsReadOnlyReason(); caps.ReadOnly || why == nil || !strings.Contains(why.Error(), "a legacy strip") ||
			strings.Contains(why.Error(), "output-gain") || caps.OutputGain != wl.AccessNone {
			t.Errorf("read-only %v (%v), tags read-only %v, output gain %v; want the tags read-only for a strip alone, no output gain",
				caps.ReadOnly, caps.ReadOnlyReason(), why, caps.OutputGain)
		}
		if _, err := doc.Edit().SetOutputGain(-896).Prepare(); !errors.Is(err, waxerr.ErrInvalidData) || !strings.Contains(err.Error(), "holds no output gain") {
			t.Errorf("gain change: err = %v, want the OpusHead's reason", err)
		}
		tagsRefused(t, doc)
		plan, err := doc.Edit().Prepare(wl.WithLegacyPolicy(wl.LegacyStrip), wl.WithVerifyEssence())
		if err != nil {
			t.Fatalf("strip: %v", err)
		}
		if out := applyToBytes(t, src, plan); !bytes.Equal(out, short) {
			t.Errorf("the strip wrote %d bytes, want the %d ahead of the tag", len(out), len(short))
		}
	})

	// An output-gain change rebases the R128 gain tags, a change of the tags: with bytes the read
	// passed over among the header pages, it is refused but where it leaves them alone, and the
	// refusal and the capabilities both name the option that does.
	t.Run("R128 gain tags, among the header pages", func(t *testing.T) {
		plan, err := mustParseBytes(t, opus).Edit().Set(tag.Key("R128_TRACK_GAIN"), "-512").Prepare()
		if err != nil {
			t.Fatal(err)
		}
		src := oggCutPageAfterFirst(t, applyToBytes(t, opus, plan))
		doc := mustParseBytes(t, src)
		if why := doc.Capabilities().TagsReadOnlyReason(); why == nil || !strings.Contains(why.Error(), "--keep-r128") {
			t.Errorf("tags read-only %v; want the reason to name --keep-r128", why)
		}
		if _, err := doc.Edit().SetOutputGain(-896).Prepare(); !errors.Is(err, waxerr.ErrInvalidData) || !strings.Contains(err.Error(), "--keep-r128") {
			t.Errorf("gain change: err = %v, want the refusal naming --keep-r128", err)
		}
		gainWritten(t, src, doc, wl.WithKeepR128Gains())
	})
}

// Bytes ahead of a stream's first page shaped as a page beginning a stream, its checksum failing,
// whose lacing values state a body that a whole page continuing its stream begins inside: no page
// of a stream's own lies inside the one it continues, so those values overstate it, and the read
// passes over it to the stream behind, however long the body they state. Every write keeps it and
// reads back so: an edit of the tags, which rebuilds the header pages and grows the file past the end
// of that body, and a change of the output gain, behind a stray tag or none; the file and its tags
// are writable. So is a Vorbis file whose page continuing such a page ends inside its first page.
func TestOggPageOverstatedPastWhereItIsContinuedIsPassedOver(t *testing.T) {
	opus, ogg := readFixture(t, sampleOpus), readFixture(t, sampleOgg)
	stray := testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "Tag Title"))
	big := strings.Repeat("c", 70000) // grows the file past the body the longest page states
	type shape struct {
		name         string
		ahead, clean []byte
		gain         bool
	}
	var shapes []shape
	for _, n := range []int{20, 40, 80, 100, 200, 255} {
		head := slices.Concat([]byte("OggS\x00\x02"), make([]byte, 8), testfile.LE32(7), make([]byte, 8), []byte{byte(n)},
			bytes.Repeat([]byte{255}, n), []byte("OpusHead"), testfile.OggPage(0, 0, 7, 1, []byte("x")))
		shapes = append(shapes, shape{fmt.Sprintf("Opus, %d lacing values", n), head, opus, true})
	}
	straddled := oggCutFirstPageStraddled(ogg)
	shapes = append(shapes,
		shape{"Vorbis, 40 lacing values", oggCutFirstPageContinued(nil), ogg, false},
		shape{"Vorbis, 40 lacing values, the page continuing it ending inside the first page", straddled[:len(straddled)-len(ogg)], ogg, false})
	for _, s := range shapes {
		want := mustParseBytes(t, s.clean)
		for name, src := range map[string][]byte{"": slices.Concat(s.ahead, s.clean), ", behind a stray tag": slices.Concat(stray, s.ahead, s.clean)} {
			t.Run(s.name+name, func(t *testing.T) {
				doc := mustParseBytes(t, src)
				if doc.Format() != want.Format() || doc.Properties().First() != want.Properties().First() || !essenceOf(t, src).Equal(essenceOf(t, s.clean)) {
					t.Fatalf("read %s %+v, want the stream behind the page", doc.Format(), doc.Properties().First())
				}
				if caps := doc.Capabilities(); caps.ReadOnly || caps.StripOnlyReason() != nil || caps.TagsReadOnlyReason() != nil {
					t.Fatalf("read-only %v (%v), strip-only %v, tags read-only %v; want writable", caps.ReadOnly, caps.ReadOnlyReason(), caps.StripOnlyReason(), caps.TagsReadOnlyReason())
				}
				plan, err := doc.Edit().Set(tag.Comment, big).Prepare(wl.WithVerifyEssence())
				if err != nil {
					t.Fatalf("tag edit: %v", err)
				}
				out := applyToBytes(t, src, plan)
				if re := mustParseBytes(t, out); !bytes.Contains(out, s.ahead) || !slices.Equal(re.Fields().Comment, []string{big}) || !essenceOf(t, out).Equal(essenceOf(t, s.clean)) {
					t.Errorf("the tag edit read back %d comments; want the page kept, the edit and the essence", len(re.Fields().Comment))
				}
				if !s.gain {
					return
				}
				if plan, err = doc.Edit().SetOutputGain(-896).Prepare(wl.WithVerifyEssence()); err != nil {
					t.Fatalf("gain change: %v", err)
				}
				out = applyToBytes(t, src, plan)
				if re := mustParseBytes(t, out); re.Properties().First().OutputGain != -896 || !essenceOf(t, out).Equal(essenceOf(t, s.clean)) {
					t.Errorf("the gain change read back gain %d; want -896 and the essence kept", re.Properties().First().OutputGain)
				}
			})
		}
	}
}

// forgedVorbisPage is a page beginning another Vorbis stream whose checksum does not hold.
func forgedVorbisPage() []byte {
	forged := testfile.OggPage(2, 0, 99, 0, []byte("\x01vorbis forged"))
	forged[22] ^= 0xFF
	return forged
}

// kateBOSPage is a whole page, its checksum holding, beginning a Kate stream, which the read does not
// know: ahead of the first page, it is never taken for one.
func kateBOSPage() []byte {
	return testfile.OggPage(2, 0, 0x63, 0, slices.Concat([]byte("\x80kate"), make([]byte, 59)))
}

// A whole page beginning a stream the read knows, its checksum failing, ahead of an Ogg stream's
// first page (one beginning another stream, or a broken copy of the stream's own) is bytes ahead of
// the stream: the file reads as the stream behind it, its properties and digest, the page reported
// as leading bytes. An edit keeps the page and reads back, and a strip takes only the legacy tags.
// The stream's own first page with its checksum failing, which the page behind it continues, still
// reads as that page, in a chained file too.
func TestOggFirstPageWhoseChecksumFails(t *testing.T) {
	broken := func(page []byte) []byte {
		page = slices.Clone(page)
		page[22] ^= 0xFF
		return page
	}
	v1 := testfile.ID3v1("T", "A", "", "", "", 255)
	for _, c := range []struct{ name, fixture, id string }{
		{"Vorbis", sampleOgg, "\x01vorbis"},
		{"Opus", sampleOpus, "OpusHead"},
		{"FLAC", sampleOggFLAC, "\x7fFLAC"},
	} {
		clean := readFixture(t, c.fixture)
		want := mustParseBytes(t, clean)
		first := clean[:oggPageLen(t, clean)]
		for _, s := range []struct {
			name string
			bad  []byte
		}{
			{"a page beginning another stream", broken(testfile.OggPage(2, 0, 99, 0, []byte(c.id+" forged")))},
			{"a copy of the stream's first page", broken(first)},
		} {
			t.Run(c.name+", "+s.name, func(t *testing.T) {
				src := slices.Concat(s.bad, clean)
				doc := mustParseBytes(t, src)
				if doc.Format() != want.Format() || doc.Properties().First() != want.Properties().First() {
					t.Errorf("read %s %+v, want %s %+v", doc.Format(), doc.Properties().First(), want.Format(), want.Properties().First())
				}
				if !essenceOf(t, src).Equal(essenceOf(t, clean)) {
					t.Error("the digest differs from the stream's")
				}
				lead := fmt.Sprintf("%d byte(s) precede the Ogg stream", len(s.bad))
				if !slices.ContainsFunc(doc.Warnings(), func(w wl.Warning) bool {
					return w.Code == wl.WarnLeadingBytes && strings.Contains(w.Message, lead)
				}) {
					t.Errorf("warnings %v, want %q", doc.Warnings(), lead)
				}
				if caps := doc.Capabilities(); caps.ReadOnly || caps.StripOnlyReason() != nil {
					t.Fatalf("read-only %v (%v), strip-only %v; want writable", caps.ReadOnly, caps.ReadOnlyReason(), caps.StripOnlyReason())
				}
				e := doc.Edit()
				e.Set(tag.Comment, strings.Repeat("c", 4000))
				plan, err := e.Prepare(wl.WithVerifyEssence())
				if err != nil {
					t.Fatal(err)
				}
				out := applyToBytes(t, src, plan)
				if got := mustParseBytes(t, out).Fields().Comment; !bytes.HasPrefix(out, s.bad) || len(got) != 1 || !essenceOf(t, out).Equal(essenceOf(t, clean)) {
					t.Errorf("the edit read back %d comments, the page kept %v; want the edit, the page and the digest kept", len(got), bytes.HasPrefix(out, s.bad))
				}
				tagged := slices.Concat(src, v1)
				if plan, err = mustParseBytes(t, tagged).Edit().Prepare(wl.WithLegacyPolicy(wl.LegacyStrip)); err != nil {
					t.Fatalf("strip: %v", err)
				}
				if out := applyToBytes(t, tagged, plan); !bytes.Equal(out, src) {
					t.Errorf("the strip wrote %d bytes, want the %d ahead of the ID3v1 tag", len(out), len(src))
				}
			})
		}
		t.Run(c.name+", the stream's own first page", func(t *testing.T) {
			src := slices.Concat(broken(first), clean[len(first):])
			doc := mustParseBytes(t, src)
			if doc.Properties().First() != want.Properties().First() || hasWarning(doc, wl.WarnLeadingBytes) {
				t.Errorf("read %+v, leading bytes %v; want the stream from its first page", doc.Properties().First(), hasWarning(doc, wl.WarnLeadingBytes))
			}
		})
		// The page behind it continues its stream, so it is the first link's, though the second
		// link's first page follows within reach: the chain reads as two links.
		t.Run(c.name+", the stream's own first page, chained", func(t *testing.T) {
			src := slices.Concat(broken(first), clean[len(first):], clean)
			doc := mustParseBytes(t, src)
			twice := want.Properties().First()
			twice.TotalSamples, twice.Duration = 2*twice.TotalSamples, 2*twice.Duration
			if doc.Properties().First() != twice || hasWarning(doc, wl.WarnLeadingBytes) || !hasWarning(doc, wl.WarnChainedStream) {
				t.Errorf("read %+v, warnings %v; want the first link twice over, chained", doc.Properties().First(), doc.Warnings())
			}
			if caps := doc.Capabilities(); !caps.ReadOnly {
				t.Error("writable, want read-only for the chained streams")
			}
			if _, err := doc.Edit().Set(tag.Comment, "c").Prepare(); !errors.Is(err, waxerr.ErrChainedStream) {
				t.Errorf("edit: err = %v, want the chained streams refused", err)
			}
		})
	}
}

// ffmpeg reads past a page beginning a stream, its checksum failing, ahead of an Ogg stream's first
// page, as the read does: it decodes such a file, and an edit of it, as the stream behind the page.
func TestOggDifferentialFirstPageWhoseChecksumFails(t *testing.T) {
	requireTool(t, "ffmpeg")
	decode := func(t *testing.T, data []byte) []byte {
		t.Helper()
		pcm, err := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "fatal", "-i", writeTempFile(t, "in.ogg", data), "-f", "s16le", "-").Output()
		if err != nil {
			t.Fatalf("ffmpeg decode: %v", err)
		}
		return pcm
	}
	for _, c := range []struct{ fixture, id string }{{sampleOgg, "\x01vorbis"}, {sampleOpus, "OpusHead"}, {sampleOggFLAC, "\x7fFLAC"}} {
		clean := readFixture(t, c.fixture)
		bad := testfile.OggPage(2, 0, 99, 0, []byte(c.id+" forged"))
		bad[22] ^= 0xFF
		src := slices.Concat(bad, clean)
		plan, err := mustParseBytes(t, src).Edit().Set(tag.Comment, "c").Prepare()
		if err != nil {
			t.Fatalf("%s: %v", c.fixture, err)
		}
		want := decode(t, clean)
		if len(want) == 0 || !bytes.Equal(decode(t, src), want) || !bytes.Equal(decode(t, applyToBytes(t, src, plan)), want) {
			t.Errorf("%s: ffmpeg decodes the file or its edit otherwise than the stream", c.fixture)
		}
	}
}

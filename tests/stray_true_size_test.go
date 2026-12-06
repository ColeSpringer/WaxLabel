package waxlabel_test

import (
	"bytes"
	"errors"
	"slices"
	"strings"
	"testing"

	wl "github.com/colespringer/waxlabel"
	"github.com/colespringer/waxlabel/internal/id3"
	"github.com/colespringer/waxlabel/internal/testfile"
	"github.com/colespringer/waxlabel/tag"
	"github.com/colespringer/waxlabel/waxerr"
)

// Streams behind a stray leading ID3v2 tag whose declared size its frames do not bear out, which a
// rewrite that kept the size let take in the stream. FuzzParse found them.
var (
	// FLAC behind a v2.4 tag declaring 6212 bytes of a 65-byte file, its frame running past the end
	// of the file: the padding a rewrite wrote completed the frame walk to the declared end.
	strayFramePastTheEnd = []byte("ID3\x0400\x00\x00000000\x00\x000 fLaC\x00\x00\x00\"0000000000000000000000000000000000\x81\x00\x00\x000")
	// FLAC and Monkey's Audio behind tags whose extended header runs past the end of the file: the
	// rewritten file held that header, and the frame walk started past the stream.
	strayExtHeaderFLAC = []byte("ID3\x040A\x00\x0000\x00\x00 0fLaC\x00\x00\x00\"0000000000000000000000000000000000\x81\x00\x00\x000")
	strayExtHeaderAPE  = []byte("ID3\x040A\x00\x00\x002\x00\x00\x000MAC 0\x0f00000000000000000000000000")
)

// strayOverStream is FLAC behind a v2.4 tag declaring 200 bytes inside the file, whose one frame
// runs over the stream to offset 150, audio behind it: the padding a rewrite writes lands where
// the frame ends and runs on to the declared end.
func strayOverStream() []byte {
	streamInfo := "fLaC\x80\x00\x00\x22\x00\xc0\x00\xc0\x00\x00\x00\x00\x00\x00\x0a\xc4\x42\xf0\x00\x00\x00\xc0\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00"
	return slices.Concat([]byte("ID3\x04\x00\x00"), testfile.Syncsafe(200), []byte("XXXX"), testfile.Syncsafe(130), []byte{0, 0},
		[]byte(streamInfo), bytes.Repeat([]byte{0x55}, 300))
}

// strayFootered is a v2.4 tag with a footer, declaring 1000 bytes more than it holds, ahead of data.
func strayFootered(data []byte) []byte {
	body := testfile.TextFrame(4, "TIT2", "Tag Title")
	size := testfile.Syncsafe(len(body) + 1000)
	return slices.Concat([]byte("ID3\x04\x00\x10"), size, body, []byte("3DI\x04\x00\x10"), size, data)
}

// trueSized returns lead, which opens with an ID3v2 tag read as n bytes holding no footer, with
// the tag's size field declaring those bytes and its footer flag clear.
func trueSized(lead []byte, n int) []byte {
	out := slices.Clone(lead)
	out[5] &^= 0x10
	copy(out[6:10], testfile.Syncsafe(n-10))
	return out
}

// aheadOfStream is how many bytes the native view of doc puts ahead of its stream: the leading
// ID3v2 tag and the bytes kept with it.
func aheadOfStream(t *testing.T, doc *wl.Document) int {
	t.Helper()
	n := 0
	for _, e := range doc.Native().Describe() {
		if !strings.HasPrefix(e.Kind, "ID3v2") && e.Kind != "leading bytes" {
			break
		}
		n += e.Size
	}
	return n
}

// A stray leading tag whose declared size its frames do not bear out is written with the size it is
// read to, so its read takes in nothing the rewrite writes behind it: a frame or an extended header
// running past the end of the file, a frame running over the stream inside the file, and a v2.4 tag
// whose footer is read. Every other byte up to the stream is kept, and the file reads back as itself
// with the clean digest and no longer reports the size.
func TestStrayTagOfAWrongSizeIsWrittenWithItsTrueSize(t *testing.T) {
	flac := readFixture(t, notagsFLAC)
	for _, c := range []struct {
		name   string
		data   []byte
		footer bool // the tag's footer is read, its size patched as the header's
	}{
		{"FLAC, a frame past the end", strayFramePastTheEnd, false},
		{"FLAC, an extended header past the end", strayExtHeaderFLAC, false},
		{"Monkey's Audio, an extended header past the end", strayExtHeaderAPE, false},
		{"FLAC, a frame over the stream inside the file", strayOverStream(), false},
		{"FLAC, a footer read", strayFootered(flac), true},
		{"FLAC, a v2.4 tag flagging a footer it lacks", slices.Concat(flagged(4, len(flac)+1000), flac), false},
		{"FLAC, a v2.3 tag with the bit v2.4 flags a footer by", slices.Concat(flagged(3, len(flac)+1000), flac), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			doc := mustParseBytes(t, c.data)
			lead, ahead := leadingEntry(t, doc), aheadOfStream(t, doc)
			if !hasWarning(doc, wl.WarnMalformedTagEntry) {
				t.Fatalf("warnings %v, want the declared size reported", doc.Warnings())
			}
			plan, err := doc.Edit().Set(tag.Title, "Edited").Prepare(wl.WithVerifyEssence())
			if err != nil {
				t.Fatal(err)
			}
			out := applyToBytes(t, c.data, plan)
			re := mustParseBytes(t, out)
			if re.Format() != doc.Format() || re.Fields().Title != "Edited" || !essenceOf(t, out).Equal(essenceOf(t, c.data)) {
				t.Errorf("read back as %v, title %q; want %v with the edit and the clean digest", re.Format(), re.Fields().Title, doc.Format())
			}
			if got := leadingEntry(t, re); got != lead || aheadOfStream(t, re) != ahead {
				t.Errorf("leading tag read back as %+v and %d bytes ahead of the stream, want %+v and %d", got, aheadOfStream(t, re), lead, ahead)
			}
			if hasWarning(re, wl.WarnMalformedTagEntry) {
				t.Errorf("warnings %v, want the size no longer reported", re.Warnings())
			}
			want := trueSized(c.data[:ahead], lead.Size)
			if c.footer {
				want = slices.Clone(c.data[:ahead])
				size := testfile.Syncsafe(lead.Size - 20)
				copy(want[6:10], size)
				copy(want[lead.Size-4:lead.Size], size)
			}
			if !bytes.HasPrefix(out, want) {
				t.Errorf("the rewrite opens with %q, want %q: every byte kept but the size", out[:ahead], want)
			}
			if size, ok := id3.TagSize(out); !ok || size != int64(lead.Size) {
				t.Errorf("the rewritten tag declares %d bytes, want the %d it is read to", size, lead.Size)
			}
		})
	}

	// A chain of two tags, one believed and one not: the believed tag is written as the file holds
	// it, the other with its true size.
	one := testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "Tag Title"))
	two := testfile.ID3v2(3, testfile.TextFrame(3, "TALB", "Tag Album"))
	for _, c := range []struct {
		name        string
		first, next []byte // as the file holds them
		want        []byte // as the rewrite writes them
	}{
		{"FLAC, the second tag of a chain past the end", one, declaring(two, len(flac)+1000), slices.Concat(one, two)},
		{"FLAC, the first tag of a chain past the end", declaring(one, len(two)+len(flac)+1000), two, slices.Concat(one, two)},
	} {
		t.Run(c.name, func(t *testing.T) {
			src := slices.Concat(c.first, c.next, flac)
			doc := mustParseBytes(t, src)
			plan, err := doc.Edit().Set(tag.Album, "Edited").Prepare(wl.WithVerifyEssence())
			if err != nil {
				t.Fatal(err)
			}
			out := applyToBytes(t, src, plan)
			if !bytes.HasPrefix(out, c.want) || !essenceOf(t, out).Equal(essenceOf(t, flac)) {
				t.Errorf("the rewrite opens with %q, want %q and the clean digest", out[:len(c.want)], c.want)
			}
			if re := mustParseBytes(t, out); hasWarning(re, wl.WarnMalformedTagEntry) {
				t.Errorf("warnings %v, want the size no longer reported", re.Warnings())
			}
		})
	}
}

// flagged is a tag of major holding a title, its sixth byte flagging a footer it lacks, declaring n
// bytes more than it holds.
func flagged(major byte, n int) []byte {
	tg := testfile.ID3v2(major, testfile.TextFrame(major, "TIT2", "Tag Title"))
	tg[5] = 0x10
	return declaring(tg, n)
}

// A stray tag a rewrite cannot keep, its v2.4 frame sizes reading two ways that end apart, ahead of a
// WavPack stream whose first block's marker is damaged, which a strip of the tag would leave the
// file opening with: an edit and a strip are both refused, so the file is read-only with both
// reasons, its stray tag's warning promises no strip, and lint marks nothing fixable.
func TestStrayTagWhoseEditAndStripAreRefusedIsReadOnly(t *testing.T) {
	wv := readFixture(t, sampleWV)
	damaged := slices.Clone(wv)
	copy(damaged, "xxxx")
	long := strings.Repeat("c", 300)
	twoWays := testfile.ID3v2(4, testfile.TextFrame(4, "TIT2", "Tag Title"),
		slices.Concat([]byte("COMM"), testfile.BE32(5+len(long)), []byte{0, 0}, []byte("\x00eng\x00"), []byte(long)))
	src := slices.Concat(declaring(twoWays, len(wv)+1000), bytes.Repeat([]byte("stale tag bytes "), 30), damaged)
	doc := mustParseBytes(t, src)
	caps := doc.Capabilities()
	if why := caps.ReadOnlyReason(); !caps.ReadOnly || caps.StripOnlyReason() != nil || why == nil ||
		!strings.Contains(why.Error(), "two ways") || !strings.Contains(why.Error(), "damaged") ||
		strings.Count(why.Error(), "invalid data") != 1 {
		t.Errorf("read-only %v (%v), strip-only %v; want read-only for both refusals, the class named once", caps.ReadOnly, why, caps.StripOnlyReason())
	}
	for name, opts := range map[string][]wl.WriteOption{"edit": nil, "strip": {wl.WithLegacyPolicy(wl.LegacyStrip)}} {
		if _, err := doc.Edit().Set(tag.Album, "Edited").Prepare(opts...); !errors.Is(err, waxerr.ErrInvalidData) {
			t.Errorf("%s: err = %v, want it refused", name, err)
		}
	}
	if slices.ContainsFunc(doc.Warnings(), func(w wl.Warning) bool { return strings.Contains(w.Message, "legacy strip") }) {
		t.Errorf("warnings %v promise a strip", doc.Warnings())
	}
	for _, f := range doc.Lint() {
		if f.Fixable {
			t.Errorf("finding %s is fixable", f.Code)
		}
	}
}

// A stray tag whose declared size is not believed, with what detection would take for a stream lying
// between the tag's frames and the stream (MPEG frames), where no tag of the chain can take a frame to
// hold those bytes, is written only by a legacy strip: written with its true size, the tag would leave
// the stream where detection does not find it, while a strip writes no size of it. No tag can where
// its v2.4 header flags every frame unsynchronised, as the bytes a frame would hold are not, where
// it is of a version no specification defines, read as its header, its frames laid out by nothing,
// or where its extended header states a CRC of its frames, which a frame added would break. The same
// files without those bytes take any edit.
func TestBytesNoStrayTagCanHoldAreWrittenOnlyStripped(t *testing.T) {
	unsynced := testfile.ID3v2(4, testfile.TextFrame(4, "TIT2", "Tag Title"))
	unsynced[5] = 0x80
	undefined := testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "Tag Title"))
	undefined[3] = 5
	crc := slices.Concat([]byte{0, 0, 0, 10, 0x80, 0, 0, 0, 0, 0, 0, 0, 0, 0}, testfile.TextFrame(3, "TIT2", "Tag Title"))
	crc = slices.Concat([]byte{'I', 'D', '3', 3, 0, 0x40}, testfile.Syncsafe(len(crc)), crc)
	for _, s := range taggedStreams(t) {
		if s.name != "FLAC" && s.name != "WavPack" && s.name != "Ogg" {
			continue
		}
		for name, c := range map[string]struct {
			tag []byte
			why string
		}{
			"every frame unsynchronised":         {unsynced, "no tag ahead of it can hold the bytes between in a frame: the nearest flags every frame unsynchronised"},
			"a version no specification defines": {undefined, "no tag ahead of it can hold the bytes between in a frame: the nearest declares ID3v2 major version 5"},
			"an extended header stating a CRC":   {crc, "no tag ahead of it can hold the bytes between in a frame: the nearest's extended header states a CRC of its frames"},
		} {
			lead := declaring(c.tag, len(s.data)+1000)
			t.Run(s.name+"/"+name, func(t *testing.T) {
				src := slices.Concat(lead, mp3Frames(3), s.data)
				if doc := mustParseBytes(t, src); doc.Format() != mustParseBytes(t, s.data).Format() || !essenceOf(t, src).Equal(essenceOf(t, s.data)) {
					t.Fatalf("format %v, want the stream read with the clean digest", doc.Format())
				}
				writtenOnlyStripped(t, src, s.data, c.why)
			})
			t.Run(s.name+"/"+name+"/nothing between", func(t *testing.T) {
				src := slices.Concat(lead, s.data)
				doc := mustParseBytes(t, src)
				if caps := doc.Capabilities(); caps.ReadOnly || caps.StripOnlyReason() != nil {
					t.Fatalf("read-only %v (%v), strip-only %v", caps.ReadOnly, caps.ReadOnlyReason(), caps.StripOnlyReason())
				}
				plan, err := doc.Edit().Set(tag.Album, "Edited").Prepare(wl.WithVerifyEssence())
				if err != nil {
					t.Fatal(err)
				}
				if got := mustParseBytes(t, applyToBytes(t, src, plan)).Fields().Album; got != "Edited" {
					t.Errorf("album read back %q", got)
				}
			})
		}
	}
}

// writtenOnlyStripped checks src, which holds stream behind a stray tag that a write must strip
// for reason: the file is not read-only, its capabilities and an edit's refusal give reason and
// name the strip, a legacy strip writes the stream alone, and with an edit the stream with the
// clean digest; the stray tag's warning names the strip, and lint marks no finding fixable, as
// its fix either keeps the tag or drops bytes behind it that nothing proves redundant.
func writtenOnlyStripped(t *testing.T, src, stream []byte, reason string) {
	t.Helper()
	doc := mustParseBytes(t, src)
	caps := doc.Capabilities()
	if caps.ReadOnly || caps.StripOnlyReason() == nil || !strings.Contains(caps.StripOnlyReason().Error(), reason) {
		t.Errorf("read-only %v (%v), strip-only %v; want a write refused unless it strips, for %q",
			caps.ReadOnly, caps.ReadOnlyReason(), caps.StripOnlyReason(), reason)
	}
	if _, err := doc.Edit().Set(tag.Album, "Edited").Prepare(); !errors.Is(err, waxerr.ErrInvalidData) ||
		!strings.Contains(err.Error(), reason) || !strings.Contains(err.Error(), "legacy strip") {
		t.Errorf("edit: err = %v, want it refused, naming the strip", err)
	}
	plan, err := doc.Edit().Prepare(wl.WithLegacyPolicy(wl.LegacyStrip), wl.WithVerifyEssence())
	if err != nil {
		t.Fatalf("strip: %v", err)
	}
	if out := applyToBytes(t, src, plan); !bytes.Equal(out, stream) {
		t.Errorf("the strip wrote %d bytes, want the stream's own %d", len(out), len(stream))
	}
	plan, err = doc.Edit().Set(tag.Album, "Edited").Prepare(wl.WithLegacyPolicy(wl.LegacyStrip), wl.WithVerifyEssence())
	if err != nil {
		t.Fatalf("strip with an edit: %v", err)
	}
	out := applyToBytes(t, src, plan)
	if re := mustParseBytes(t, out); re.Fields().Album != "Edited" || !essenceOf(t, out).Equal(essenceOf(t, stream)) {
		t.Errorf("strip with an edit: album %q; want the edit and the clean digest", re.Fields().Album)
	}
	if !slices.ContainsFunc(doc.Warnings(), func(w wl.Warning) bool {
		return w.Code == wl.WarnStrayLeadingID3 && strings.Contains(w.Message, "legacy strip")
	}) {
		t.Errorf("warnings %v, want the stray tag's naming the strip", doc.Warnings())
	}
	for _, f := range doc.Lint() {
		if f.Fixable {
			t.Errorf("finding %s is fixable", f.Code)
		}
	}
}

// A stray tag a rewrite cannot keep, ahead of a stream no rewrite of which is planned (a chained Ogg
// stream; a Musepack whose trailer a rewrite relays so the audio would read otherwise): the file is
// read-only for the stream, a strip is refused with every other write, and the stray tag's warning
// promises no strip.
func TestStrayWarningPromisesNoStripOnAReadOnlyFile(t *testing.T) {
	for name, stream := range map[string][]byte{
		"a chained Ogg stream":                slices.Concat(readFixture(t, sampleOgg), readFixture(t, notagsOgg)),
		"a Musepack trailer a rewrite relays": relaidJoin,
	} {
		t.Run(name, func(t *testing.T) {
			frames := mp3Frames(3)
			src := slices.Concat(declaring(testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "Tag Title")), len(frames)+len(stream)+1000), frames, stream)
			doc := mustParseBytes(t, src)
			if caps := doc.Capabilities(); !caps.ReadOnly {
				t.Fatalf("writable (strip-only %v), want read-only for the stream", caps.StripOnlyReason())
			}
			if _, err := doc.Edit().Prepare(wl.WithLegacyPolicy(wl.LegacyStrip)); err == nil {
				t.Error("the strip is planned, want it refused")
			}
			if !hasWarning(doc, wl.WarnStrayLeadingID3) || slices.ContainsFunc(doc.Warnings(), func(w wl.Warning) bool {
				return strings.Contains(w.Message, "legacy strip")
			}) {
				t.Errorf("warnings %v, want the stray tag's promising no strip", doc.Warnings())
			}
		})
	}
}

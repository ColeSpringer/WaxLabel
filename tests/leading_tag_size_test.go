package waxlabel_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"reflect"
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

// declaring returns a copy of an ID3v2 tag whose header declares n bytes more than the tag holds.
func declaring(tagBytes []byte, n int) []byte {
	out := slices.Clone(tagBytes)
	copy(out[6:10], testfile.Syncsafe(len(tagBytes)-10+n))
	return out
}

// taggedStream is a stream a leading ID3v2 tag may sit ahead of. The tag is the format's own for
// MP3 and ADTS and a stray one, kept as legacy, for the rest.
type taggedStream struct {
	name string
	data []byte
	own  bool
}

func taggedStreams(t *testing.T) []taggedStream {
	t.Helper()
	return []taggedStream{
		{"FLAC", readFixture(t, sampleFLAC), false},
		{"WavPack", readFixture(t, sampleWV), false},
		{"Monkey's Audio", readFixture(t, sampleAPE), false},
		{"Musepack SV7", mpcSV7(100, 0), false},
		{"Musepack SV8", readFixture(t, chaptersMPC), false},
		{"Ogg", readFixture(t, sampleOgg), false},
		{"ADTS", readFixture(t, notagsAAC), true},
		{"MP3", mp3Audio(t), true},
	}
}

// leadingEntry is the native entry of the ID3v2 tag a file opens with.
func leadingEntry(t *testing.T, doc *wl.Document) wl.NativeEntry {
	t.Helper()
	entries := doc.Native().Describe()
	if len(entries) == 0 || !strings.HasPrefix(entries[0].Kind, "ID3v2") {
		t.Fatalf("native view %+v, want an ID3v2 tag first", entries)
	}
	return entries[0]
}

// A stream behind a leading ID3v2 tag whose declared size cannot be right reads as the clean
// stream does: the size runs past the end of the file, with frames alone, a cover no resync window
// spans or padding behind them, or it overstates inside the file. The tag ends where its frames
// and padding do, which is reported; an edit keeps the digest, a stray tag byte for byte and the
// frames of a tag the format owns, whose size it corrects; and a legacy strip removes a stray tag
// and nothing else.
func TestStreamBehindLeadingTagOfAWrongSize(t *testing.T) {
	frames := slices.Concat(testfile.TextFrame(3, "TIT2", "Tag Title"), testfile.TextFrame(3, "TALB", "Tag Album"))
	cover := testfile.FrontCover("image/png", append(testfile.PNG(), bytes.Repeat([]byte{0xA5}, 70<<10)...))
	for _, s := range taggedStreams(t) {
		clean := mustParseBytes(t, s.data)
		essence := essenceOf(t, s.data)
		for _, shape := range []struct {
			name string
			tag  []byte
			over int // how far past the tag's own end its header declares
		}{
			{"past the end", testfile.ID3v2(3, frames), len(s.data) + 1000},
			{"past the end with a cover", testfile.ID3v2(3, frames, cover), len(s.data) + 1000},
			{"past the end with padding", testfile.ID3v2(3, frames, make([]byte, 300)), len(s.data) + 1000},
			{"overstating inside the file", testfile.ID3v2(3, frames), len(s.data) / 2},
		} {
			t.Run(s.name+"/"+shape.name, func(t *testing.T) {
				lead := declaring(shape.tag, shape.over)
				src := slices.Concat(lead, s.data)
				doc := mustParseBytes(t, src)
				if doc.Format() != clean.Format() {
					t.Fatalf("format %v, want %v", doc.Format(), clean.Format())
				}
				if !reflect.DeepEqual(doc.Properties(), clean.Properties()) {
					t.Errorf("properties %+v, want the clean file's %+v", doc.Properties(), clean.Properties())
				}
				if !essenceOf(t, src).Equal(essence) {
					t.Error("the digest differs from the clean file's")
				}
				if e := leadingEntry(t, doc); e.Size != len(lead) {
					t.Errorf("leading tag %+v, want its %d bytes", e, len(lead))
				}
				if countWarning(doc.Warnings(), wl.WarnMalformedTagEntry) != 1 || hasWarning(doc, wl.WarnLeadingBytes) {
					t.Errorf("warnings %v, want the declared size reported and no bytes between the tag and the stream", doc.Warnings())
				}

				plan, err := doc.Edit().Set(tag.Album, "Edited").Prepare(wl.WithVerifyEssence())
				if err != nil {
					t.Fatal(err)
				}
				edited := applyToBytes(t, src, plan)
				re := mustParseBytes(t, edited)
				if re.Format() != clean.Format() || re.Fields().Album != "Edited" || !reflect.DeepEqual(re.Properties(), clean.Properties()) {
					t.Errorf("after the edit: format %v, album %q, properties %+v", re.Format(), re.Fields().Album, re.Properties())
				}
				if !essenceOf(t, edited).Equal(essence) {
					t.Error("the edit changed the digest")
				}
				if s.own {
					if re.Fields().Title != "Tag Title" || hasWarning(re, wl.WarnMalformedTagEntry) || planWarns(t, plan, wl.WarnMalformedTagEntryDropped) {
						t.Errorf("after the edit: title %q, warnings %v, plan warnings %v; want the tag's frames kept in a tag of a true size",
							re.Fields().Title, re.Warnings(), plan.Report().Warnings)
					}
					return
				}
				if !bytes.HasPrefix(edited, lead) || leadingEntry(t, re) != leadingEntry(t, doc) {
					t.Errorf("after the edit the leading tag reads %+v, want it kept byte for byte as %+v", leadingEntry(t, re), leadingEntry(t, doc))
				}
				if !slices.ContainsFunc(doc.Families(), func(f wl.FamilyValue) bool {
					return f.Family == wl.FamilyID3v2 && f.Legacy && f.Key == tag.Title && slices.Equal(f.Values, []string{"Tag Title"})
				}) {
					t.Errorf("families %+v, want the stray tag's title as a legacy value", doc.Families())
				}

				plan, err = doc.Edit().Set(tag.Album, "Edited").Prepare(wl.WithLegacyPolicy(wl.LegacyStrip), wl.WithVerifyEssence())
				if err != nil {
					t.Fatal(err)
				}
				want, err := clean.Edit().Set(tag.Album, "Edited").Prepare()
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(applyToBytes(t, src, plan), applyToBytes(t, s.data, want)) {
					t.Error("the stripped file differs from the clean file given the same edit")
				}
			})
		}
	}
}

// A stray tag is kept byte for byte, its size field too. One that declares more than the file holds
// comes to fit once an edit grows the file past the size it declares; it then overstates inside the
// file and reads as it did, whether its frames end at the stream, ahead of it, or one of them runs
// on into it and the tag is its header alone. A legacy strip of the grown file still takes no audio.
func TestStrayTagPastTheEndReadsTheSameOnceItFits(t *testing.T) {
	const past = 500
	title := testfile.TextFrame(3, "TIT2", "Tag Title")
	for _, s := range taggedStreams(t) {
		if s.own {
			continue
		}
		for name, tagBytes := range map[string][]byte{
			"frames ending at the stream":        testfile.ID3v2(3, title),
			"a frame running on into the stream": overrunningTag(3, 100),
			"a version no tag has":               slices.Concat(testfile.ID3v2(9, title), []byte{0x7E}),
			"bytes between it and the stream":    slices.Concat(testfile.ID3v2(3, title), []byte("\x01 no frame's \xfe")),
		} {
			t.Run(s.name+"/"+name, func(t *testing.T) {
				lead := declaring(tagBytes, len(s.data)+past)
				src := slices.Concat(lead, s.data)
				doc := mustParseBytes(t, src)
				plan, err := doc.Edit().Set(tag.Comment, strings.Repeat("grown ", 5000)).Prepare(wl.WithVerifyEssence())
				if err != nil {
					t.Fatal(err)
				}
				grown := applyToBytes(t, src, plan)
				if len(grown) < len(src)+past || !bytes.HasPrefix(grown, lead) {
					t.Fatalf("the edit wrote %d bytes from %d, want the tag kept and its declared %d to fit", len(grown), len(src), len(src)+past)
				}
				re := mustParseBytes(t, grown)
				if re.Format() != doc.Format() || !reflect.DeepEqual(re.Properties(), doc.Properties()) || !essenceOf(t, grown).Equal(essenceOf(t, s.data)) {
					t.Errorf("grown: format %v, properties %+v; want %v, %+v and the clean digest", re.Format(), re.Properties(), doc.Format(), doc.Properties())
				}
				if leadingEntry(t, re) != leadingEntry(t, doc) {
					t.Errorf("grown: leading tag %+v, want %+v", leadingEntry(t, re), leadingEntry(t, doc))
				}
				for _, code := range []wl.WarningCode{wl.WarnStrayLeadingID3, wl.WarnMalformedTagEntry, wl.WarnLeadingBytes} {
					if got, want := countWarning(re.Warnings(), code), countWarning(doc.Warnings(), code); got != want || code != wl.WarnLeadingBytes && got != 1 {
						t.Errorf("grown: %d %s warning(s), want %d as before: %v", got, code, want, re.Warnings())
					}
				}
				plan, err = re.Edit().Prepare(wl.WithLegacyPolicy(wl.LegacyStrip), wl.WithVerifyEssence())
				if err != nil {
					t.Fatal(err)
				}
				if stripped := applyToBytes(t, grown, plan); !bytes.Equal(stripped, grown[len(lead):]) {
					t.Errorf("the strip of the grown file wrote %d bytes, want the %d behind the tag", len(stripped), len(grown)-len(lead))
				}
			})
		}
	}
}

// A frame whose size runs on into the stream ends the frame walk inside it, past where the stream
// starts. A tag that declares more than the file holds, or more than its frames reach with the
// stream inside what it declares, is then its 10-byte header and the rest bytes ahead of the
// stream: an edit of the MP3 replaces the header alone, and a legacy strip of the WavPack or FLAC
// file takes the header as the tag and what follows as leading bytes, no audio with it.
func TestFrameRunningIntoTheStreamLeavesTheTagItsHeader(t *testing.T) {
	// The last frame declares 100 bytes more than it holds.
	tagBytes := overrunningTag(3, 100)
	for _, s := range taggedStreams(t) {
		if s.name != "WavPack" && s.name != "FLAC" && s.name != "MP3" {
			continue
		}
		for name, over := range map[string]int{"past the end": len(s.data) + 1000, "overstating inside the file": len(s.data) / 2} {
			t.Run(s.name+"/"+name, func(t *testing.T) {
				lead := declaring(tagBytes, over)
				src := slices.Concat(lead, s.data)
				doc := mustParseBytes(t, src)
				if doc.Format() != mustParseBytes(t, s.data).Format() || !essenceOf(t, src).Equal(essenceOf(t, s.data)) {
					t.Fatalf("format %v, want the stream read with the clean digest", doc.Format())
				}
				if e := leadingEntry(t, doc); e.Size != 10 || !hasWarning(doc, wl.WarnMalformedTagEntry) || !hasWarning(doc, wl.WarnLeadingBytes) {
					t.Errorf("leading tag %+v, warnings %v; want its header alone, reported, and bytes ahead of the stream", e, doc.Warnings())
				}
				plan, err := doc.Edit().Set(tag.Album, "Edited").Prepare(wl.WithVerifyEssence())
				if err != nil {
					t.Fatal(err)
				}
				edited := applyToBytes(t, src, plan)
				if !essenceOf(t, edited).Equal(essenceOf(t, s.data)) {
					t.Error("the edit changed the digest")
				}
				if s.own {
					if !bytes.HasSuffix(edited, src[10:]) {
						t.Error("the edit did not keep every byte behind the tag's header")
					}
					return
				}
				if !bytes.HasPrefix(edited, lead) {
					t.Error("the edit did not keep the stray tag and the bytes behind its header")
				}
				plan, err = doc.Edit().Prepare(wl.WithLegacyPolicy(wl.LegacyStrip), wl.WithVerifyEssence())
				if err != nil {
					t.Fatal(err)
				}
				op := fmt.Sprintf("leading ID3v2 strip (10 bytes + %d leading bytes)", len(lead)-10)
				if !slices.Contains(plan.Report().Operations, op) {
					t.Errorf("operations %v, want %q", plan.Report().Operations, op)
				}
				if stripped := applyToBytes(t, src, plan); !bytes.Equal(stripped, s.data) {
					t.Errorf("the strip wrote %d bytes, want the stream's own %d", len(stripped), len(s.data))
				}
			})
		}
	}
}

// A stream marker that reads as a frame ID is no frame: "MPCK" opens with the ID3v2.2 frame ID
// "MPC" and a size that fits most files, and "MAC " with "MAC". The frame walk stops where the
// stream's codec sniffs it.
func TestStreamMarkersAreNoFrameIDs(t *testing.T) {
	for _, s := range taggedStreams(t) {
		if s.name != "Musepack SV8" && s.name != "Monkey's Audio" {
			continue
		}
		for name, lead := range map[string][]byte{
			"ID3v2.2": slices.Concat([]byte{'I', 'D', '3', 2, 0, 0}, testfile.Syncsafe(0), textFrame22("TT2", "Tag Title")),
			"ID3v2.3": testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "Tag Title")),
		} {
			t.Run(s.name+"/"+name, func(t *testing.T) {
				lead := declaring(lead, len(s.data)+1000)
				src := slices.Concat(lead, s.data)
				doc := mustParseBytes(t, src)
				if doc.Format() != mustParseBytes(t, s.data).Format() || !essenceOf(t, src).Equal(essenceOf(t, s.data)) {
					t.Fatalf("format %v, want the stream read with the clean digest", doc.Format())
				}
				if e := leadingEntry(t, doc); e.Size != len(lead) {
					t.Errorf("leading tag %+v, want its %d bytes", e, len(lead))
				}
			})
		}
	}
}

// The frames of an ID3v2 tag that declares more than the file holds are walked as its version and
// flags lay them out: ID3v2.4 frame sizes sync-safe or plain, whichever ends at the stream, behind an
// extended header, ahead of a footer. An MP3 reads the frames, and its edit keeps them; a FLAC
// stream behind the same tag is found where the tag ends, and the stray tag reads with no byte
// left over.
func TestLeadingTagPastTheEndIsWalkedByItsLayout(t *testing.T) {
	long := strings.Repeat("c", 300) // a size that reads differently plain and sync-safe
	comment := func(size []byte) []byte {
		return slices.Concat([]byte("COMM"), size, []byte{0, 0}, []byte("\x00eng\x00"), []byte(long))
	}
	title4 := testfile.TextFrame(4, "TIT2", "Tag Title")
	flagged := func(version, flags byte, body ...[]byte) []byte {
		t := testfile.ID3v2(version, body...)
		t[5] = flags
		return t
	}
	footer := []byte{'3', 'D', 'I', 4, 0, 0x10, 0, 0, 0, 0}
	flac := readFixture(t, sampleFLAC)
	audio := mp3Audio(t)
	for _, c := range []struct {
		name string
		tag  []byte
	}{
		{"ID3v2.4 sync-safe sizes", testfile.ID3v2(4, title4, comment(testfile.Syncsafe(5+len(long))))},
		{"ID3v2.4 plain sizes", testfile.ID3v2(4, title4, comment(testfile.BE32(5+len(long))))},
		{"ID3v2.3 extended header", flagged(3, 0x40, testfile.BE32(6), make([]byte, 6), testfile.TextFrame(3, "TIT2", "Tag Title"), comment(testfile.BE32(5+len(long))))},
		{"ID3v2.4 extended header", flagged(4, 0x40, testfile.Syncsafe(6), []byte{1, 0}, title4, comment(testfile.Syncsafe(5+len(long))))},
		{"ID3v2.4 footer", slices.Concat(flagged(4, 0x10, title4, comment(testfile.Syncsafe(5+len(long)))), footer)},
		{"ID3v2.4 footer behind padding", slices.Concat(flagged(4, 0x10, title4, comment(testfile.Syncsafe(5+len(long))), make([]byte, 40)), footer)},
		{"ID3v2.2", slices.Concat([]byte{'I', 'D', '3', 2, 0, 0}, testfile.Syncsafe(0), textFrame22("TT2", "Tag Title"), textFrame22("COM", "eng\x00"+long))},
	} {
		t.Run(c.name, func(t *testing.T) {
			lead := declaring(c.tag, len(audio)+len(flac)+1000)
			src := slices.Concat(lead, audio)
			doc := mustParseBytes(t, src)
			if f := doc.Fields(); f.Title != "Tag Title" || !slices.Equal(f.Comment, []string{long}) {
				t.Errorf("title %q, %d comment(s); want the tag's frames read", f.Title, len(f.Comment))
			}
			if e := leadingEntry(t, doc); e.Size != len(lead) || countWarning(doc.Warnings(), wl.WarnMalformedTagEntry) != 1 {
				t.Errorf("leading tag %+v, warnings %v; want its %d bytes and the declared size alone reported", e, doc.Warnings(), len(lead))
			}
			if !essenceOf(t, src).Equal(essenceOf(t, audio)) {
				t.Error("the digest differs from the clean file's")
			}
			plan, err := doc.Edit().Set(tag.Album, "Edited").Prepare(wl.WithVerifyEssence())
			if err != nil {
				t.Fatal(err)
			}
			re := mustParseBytes(t, applyToBytes(t, src, plan))
			if f := re.Fields(); f.Title != "Tag Title" || !slices.Equal(f.Comment, []string{long}) || f.Album != "Edited" || planWarns(t, plan, wl.WarnMalformedTagEntryDropped) {
				t.Errorf("after the edit: fields %+v, plan warnings %v; want the frames kept", f, plan.Report().Warnings)
			}

			behind := mustParseBytes(t, slices.Concat(lead, flac))
			if e := (wl.NativeEntry{Kind: "ID3v2", Size: len(lead), Note: "leading, legacy, preserved"}); behind.Format() != wl.FormatFLAC || leadingEntry(t, behind) != e {
				t.Errorf("ahead of FLAC: format %v, leading tag %+v; want FLAC behind %+v, all of it read", behind.Format(), leadingEntry(t, behind), e)
			}
		})
	}
}

// A tag that ends short of its declared size is read as its frames were walked to that end, not as
// its header and a vote over its frame IDs would have it: a footer the header places five bytes
// later is still the footer, and plain frame sizes are plain though the same bytes read sync-safe
// meet more known frame IDs. So nothing of the tag reads as unreadable, and an edit drops nothing.
func TestClippedTagIsReadAsItsFramesWereWalked(t *testing.T) {
	audio := mp3Audio(t)
	title := testfile.TextFrame(4, "TIT2", "Tag Title")
	footed := slices.Concat(testfile.ID3v2(4, title), []byte{'3', 'D', 'I', 4, 0, 0x10, 0, 0, 0, 0})
	footed[5] = 0x10
	copy(footed[6:10], testfile.Syncsafe(len(title)+5)) // with the footer, 5 bytes more than the tag holds
	// 305 bytes read plain. Read sync-safe they are 177, which end on a "TALB" inside the frame, and
	// what follows that is no frame.
	body := slices.Concat(make([]byte, 177), []byte("TALB"), testfile.Syncsafe(50), []byte{0, 0}, bytes.Repeat([]byte("x"), 50+68))
	plain := declaring(testfile.ID3v2(4, title, slices.Concat([]byte("PRIV"), testfile.BE32(305), []byte{0, 0}, body)), len(audio)+1000)
	for name, lead := range map[string][]byte{"a footer placed five bytes on": footed, "plain sizes a vote reads sync-safe": plain} {
		t.Run(name, func(t *testing.T) {
			src := slices.Concat(lead, audio)
			doc := mustParseBytes(t, src)
			if f := doc.Fields(); f.Title != "Tag Title" || f.Album != "" || countWarning(doc.Warnings(), wl.WarnMalformedTagEntry) != 1 {
				t.Errorf("title %q, album %q, warnings %v; want the tag read whole, its declared size alone reported", f.Title, f.Album, doc.Warnings())
			}
			if e := leadingEntry(t, doc); e.Size != len(lead) || !essenceOf(t, src).Equal(essenceOf(t, audio)) {
				t.Errorf("leading tag %+v, want its %d bytes and the clean digest", e, len(lead))
			}
			plan, err := doc.Edit().Set(tag.Artist, "Edited").Prepare(wl.WithVerifyEssence())
			if err != nil {
				t.Fatal(err)
			}
			if planWarns(t, plan, wl.WarnMalformedTagEntryDropped) {
				t.Errorf("plan warnings %v, want nothing dropped", plan.Report().Warnings)
			}
		})
	}
}

// A stray ID3v2.4 tag that ends short of its declared size is read by its legacy view as the chain's
// resolution walked it: its cover's plain frame size stays plain though the same bytes read
// sync-safe meet more known frame IDs. So the cover is whole and nothing of the tag is unread.
func TestStrayClippedTagLegacyViewKeepsItsFrameSizes(t *testing.T) {
	// The picture's 305 bytes read plain. Read sync-safe they are 177, which end on a "TALB" inside
	// the image, and what follows that is no frame.
	head := []byte("\x00image/png\x00\x03\x00")
	img := slices.Concat(testfile.PNG(), make([]byte, 177-len(head)-len(testfile.PNG())), []byte("TALB"), testfile.Syncsafe(50), []byte{0, 0},
		bytes.Repeat([]byte("x"), 50+68))
	apic := slices.Concat([]byte("APIC"), testfile.BE32(len(head)+len(img)), []byte{0, 0}, head, img)
	tagBytes := testfile.ID3v2(4, testfile.TextFrame(4, "TIT2", "Tag Title"), apic)
	for _, s := range taggedStreams(t) {
		if s.own {
			continue
		}
		t.Run(s.name, func(t *testing.T) {
			lead := declaring(tagBytes, len(s.data)+1000)
			doc := mustParseBytes(t, slices.Concat(lead, s.data))
			if e := leadingEntry(t, doc); e.Size != len(lead) || e.Note != "leading, legacy, preserved" {
				t.Errorf("leading tag %+v, want its %d bytes, all of them read", e, len(lead))
			}
			if l := doc.LegacyContent(); len(l) != 1 || len(l[0].Pictures) != 1 || !bytes.Equal(l[0].Pictures[0].Data, img) {
				t.Errorf("legacy content %+v, want the whole %d-byte picture", l, len(img))
			}
			if hasFamily(doc, wl.FamilyID3v2, tag.Album) {
				t.Error("the legacy view reads an album the tag does not hold")
			}
		})
	}
}

// A v2.4 tag in a WAV chunk whose size field places its footer a few bytes past where the chunk
// ends it, or counts the footer, is read as its frames, padding and footer: nothing of it is
// unread, and an edit drops nothing.
func TestFooterAFewBytesShortIsTheTagsFooter(t *testing.T) {
	title := testfile.TextFrame(4, "TIT2", "Wav Title")
	footer := []byte{'3', 'D', 'I', 4, 0, 0x10, 0, 0, 0, 0}
	for _, over := range []int{5, 10} {
		t.Run(fmt.Sprintf("%d bytes on", over), func(t *testing.T) {
			tg := slices.Concat(testfile.ID3v2(4, title), make([]byte, 30), footer)
			tg[5] = 0x10
			copy(tg[6:10], testfile.Syncsafe(len(title)+30+over))
			doc := mustParseBytes(t, testfile.WAV(testfile.WAVFmtPCM(), testfile.WAVData(400), wavID3(tg)))
			if doc.Fields().Title != "Wav Title" || doc.Padding() != 30 || hasWarning(doc, wl.WarnMalformedTagEntry) {
				t.Errorf("title %q, padding %d, warnings %v; want the tag read whole", doc.Fields().Title, doc.Padding(), doc.Warnings())
			}
			plan, err := doc.Edit().Set(tag.Artist, "Edited").Prepare()
			if err != nil {
				t.Fatal(err)
			}
			if planWarns(t, plan, wl.WarnMalformedTagEntryDropped) {
				t.Errorf("plan warnings %v, want nothing dropped", plan.Report().Warnings)
			}
		})
	}
}

// Under an allocation limit a file behind a tag of a wrong size refuses as declared-size-too-large or
// reads what it reads under the default limit: the walk of the tag's frames and the window a stream
// is confirmed in keep to the limit, and neither is cut to fit it.
func TestSmallLimitsRefuseOrReadTagsOfAWrongSizeAlike(t *testing.T) {
	tags := map[string][]byte{
		"frames ending at the stream":        testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "Tag Title"), make([]byte, 2000)),
		"a frame running on into the stream": overrunningTag(3, 100),
	}
	for _, s := range taggedStreams(t) {
		for name, tagBytes := range tags {
			for _, over := range []int{len(s.data) + 1000, len(s.data) / 2} {
				src := slices.Concat(declaring(tagBytes, over), s.data)
				ref := mustParseBytes(t, src)
				for _, limit := range []int64{5, 20, 64, 256, 1024, 4096, 64 << 10} {
					doc, err := wl.Parse(context.Background(), wl.BytesSource(src), wl.WithLimits(wl.Limits{MaxAllocBytes: limit}))
					if err != nil {
						if !errors.Is(err, waxerr.ErrSizeTooLarge) || errors.Is(err, waxerr.ErrInvalidData) {
							t.Errorf("%s, %s, declaring %d more, limit %d: err = %v, want declared size too large", s.name, name, over, limit, err)
						}
						continue
					}
					if drift := limitDrift(ref, doc); len(drift) > 0 {
						t.Errorf("%s, %s, declaring %d more, limit %d reads differently from the default limit: %v", s.name, name, over, limit, drift)
					}
				}
			}
		}
	}
}

// Bytes that are no frame's, between the frames of a tag whose declared size is not believed and
// the stream inside what it declares, end the tag where its frames end: the tag is read, the bytes
// are kept ahead of the stream, and no edit or strip takes audio. The size runs past the end of
// the file or overstates inside it; the tag is the MP3's own or a FLAC's stray one.
func TestBytesBetweenATagOfAWrongSizeAndTheStreamStayAheadOfIt(t *testing.T) {
	tagBytes := testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "Tag Title"), testfile.TextFrame(3, "TALB", "Tag Album"))
	junk := []byte("\x01\x02 bytes no frame holds \xfe")
	for _, s := range taggedStreams(t) {
		if s.name != "FLAC" && s.name != "MP3" {
			continue
		}
		for name, over := range map[string]int{"past the end": len(s.data) + 1000, "overstating inside the file": len(s.data) / 2} {
			t.Run(s.name+"/"+name, func(t *testing.T) {
				lead := declaring(tagBytes, over)
				src := slices.Concat(lead, junk, s.data)
				doc := mustParseBytes(t, src)
				if doc.Format() != mustParseBytes(t, s.data).Format() || !essenceOf(t, src).Equal(essenceOf(t, s.data)) {
					t.Fatalf("format %v, want the stream read with the clean digest", doc.Format())
				}
				if e := leadingEntry(t, doc); e.Size != len(lead) || countWarning(doc.Warnings(), wl.WarnMalformedTagEntry) != 1 || !hasWarning(doc, wl.WarnLeadingBytes) {
					t.Errorf("leading tag %+v, warnings %v; want its %d bytes read, the size reported, and bytes ahead of the stream", e, doc.Warnings(), len(lead))
				}
				plan, err := doc.Edit().Set(tag.Artist, "Edited").Prepare(wl.WithVerifyEssence())
				if err != nil {
					t.Fatal(err)
				}
				edited := applyToBytes(t, src, plan)
				re := mustParseBytes(t, edited)
				if !essenceOf(t, edited).Equal(essenceOf(t, s.data)) || !slices.Equal(re.Fields().Artists, []string{"Edited"}) {
					t.Errorf("after the edit: artists %q, want the edit and the clean digest", re.Fields().Artists)
				}
				if s.own {
					if f := doc.Fields(); f.Title != "Tag Title" || f.Album != "Tag Album" {
						t.Errorf("fields %+v, want the tag's frames read", f)
					}
					if f := re.Fields(); f.Title != "Tag Title" || !bytes.HasSuffix(edited, src[len(lead):]) || planWarns(t, plan, wl.WarnMalformedTagEntryDropped) {
						t.Errorf("after the edit: title %q, plan warnings %v; want the frames kept and every byte behind them", f.Title, plan.Report().Warnings)
					}
					return
				}
				if !bytes.HasPrefix(edited, src[:len(lead)+len(junk)]) {
					t.Error("the edit did not keep the stray tag and the bytes behind it")
				}
				plan, err = doc.Edit().Prepare(wl.WithLegacyPolicy(wl.LegacyStrip), wl.WithVerifyEssence())
				if err != nil {
					t.Fatal(err)
				}
				if stripped := applyToBytes(t, src, plan); !bytes.Equal(stripped, s.data) {
					t.Errorf("the strip wrote %d bytes, want the stream's own %d", len(stripped), len(s.data))
				}
			})
		}
	}
}

// A cover longer than the window a stream is resynced in does not hide the stream behind a tag of
// a wrong size. With bytes that are no frame's between the tag and the stream, the tag ends where
// its frames do and the file reads as itself, whether the size overstates inside the file, where
// the tag was believed and a strip took audio, or runs past its end. With a frame behind the cover
// running on into the stream, the tag is its header alone and the file still reads as itself, as
// does the file whose frames end over a window ahead of the stream; an edit of a stray tag's file
// keeps the tag and every byte up to the stream, and a strip writes the stream alone.
func TestCoverOverTheResyncWindowHidesNoStream(t *testing.T) {
	title := testfile.TextFrame(3, "TIT2", "Tag Title")
	cover := testfile.FrontCover("image/png", append(testfile.PNG(), bytes.Repeat([]byte{0xA5}, 70<<10)...))
	junk := []byte("\x01\x02 bytes no frame holds \xfe")
	for _, s := range taggedStreams(t) {
		if s.name != "WavPack" && s.name != "FLAC" && s.name != "MP3" {
			continue
		}
		clean := mustParseBytes(t, s.data)
		for name, over := range map[string]int{"past the end": len(s.data) + 1000, "overstating inside the file": len(s.data) / 2} {
			t.Run(s.name+"/bytes before the stream/"+name, func(t *testing.T) {
				lead := declaring(testfile.ID3v2(3, title, cover), over)
				src := slices.Concat(lead, junk, s.data)
				doc := mustParseBytes(t, src)
				if doc.Format() != clean.Format() || !essenceOf(t, src).Equal(essenceOf(t, s.data)) {
					t.Fatalf("format %v, want %v read with the clean digest", doc.Format(), clean.Format())
				}
				if e := leadingEntry(t, doc); e.Size != len(lead) || !hasWarning(doc, wl.WarnLeadingBytes) {
					t.Errorf("leading tag %+v, warnings %v; want its %d bytes and the bytes behind it ahead of the stream", e, doc.Warnings(), len(lead))
				}
				if s.own {
					plan, err := doc.Edit().Set(tag.Album, "Edited").Prepare(wl.WithVerifyEssence())
					if err != nil {
						t.Fatal(err)
					}
					if edited := applyToBytes(t, src, plan); doc.Fields().Title != "Tag Title" || !bytes.HasSuffix(edited, src[len(lead):]) {
						t.Errorf("title %q; want the tag's frames read and an edit that keeps every byte behind them", doc.Fields().Title)
					}
					return
				}
				plan, err := doc.Edit().Prepare(wl.WithLegacyPolicy(wl.LegacyStrip), wl.WithVerifyEssence())
				if err != nil {
					t.Fatal(err)
				}
				if stripped := applyToBytes(t, src, plan); !bytes.Equal(stripped, s.data) {
					t.Errorf("the strip wrote %d bytes, want the stream's own %d", len(stripped), len(s.data))
				}
			})
			for shape, lead := range map[string][]byte{
				"a frame running into the stream": declaring(testfile.ID3v2(3, title, cover, []byte("TALB"), testfile.BE32(10+100), []byte{0, 0}, []byte("\x00Tag Album")), over),
				"bytes over the window before it": slices.Concat(declaring(testfile.ID3v2(3, title), over+70<<10), bytes.Repeat([]byte{0xA5}, 70<<10)),
			} {
				t.Run(s.name+"/"+shape+"/"+name, func(t *testing.T) {
					src := slices.Concat(lead, s.data)
					doc := mustParseBytes(t, src)
					if doc.Format() != clean.Format() || !essenceOf(t, src).Equal(essenceOf(t, s.data)) {
						t.Fatalf("format %v, want %v read with the clean digest", doc.Format(), clean.Format())
					}
					if s.own {
						// A rewrite gives the tag a true size, and the audio would lie past where
						// detection looks behind one: the edit is refused when it is prepared.
						if _, err := doc.Edit().Set(tag.Album, "Edited").Prepare(); !errors.Is(err, waxerr.ErrInvalidData) {
							t.Errorf("edit: err = %v, want it refused as invalid data", err)
						}
						return
					}
					plan, err := doc.Edit().Set(tag.Album, "Edited").Prepare(wl.WithVerifyEssence())
					if err != nil {
						t.Fatal(err)
					}
					if out := applyToBytes(t, src, plan); !bytes.HasPrefix(out, lead) {
						t.Error("the edit did not keep the stray tag and every byte up to the stream")
					}
					plan, err = doc.Edit().Prepare(wl.WithLegacyPolicy(wl.LegacyStrip), wl.WithVerifyEssence())
					if err != nil {
						t.Fatal(err)
					}
					if stripped := applyToBytes(t, src, plan); !bytes.Equal(stripped, s.data) {
						t.Errorf("the strip wrote %d bytes, want the stream's own %d", len(stripped), len(s.data))
					}
				})
			}
		}
	}
}

// The stream nearest the tag's header is the one a tag of a wrong size is measured against, also
// where the window that holds its first sync ends before that sync is confirmed and holds a later
// one: an MPEG frame whose next frame lies past the window, with what reads as a FLAC marker inside
// it. A frame of an unknown ID runs 50 bytes into that MPEG frame, so nothing vouches for the
// frame ahead of it, the search starts at the tag's header, and the tag is its header alone.
func TestNearestStreamIsNotPassedOverAtAWindowEnd(t *testing.T) {
	audio := mp3Frames(8)
	copy(audio[60:], "fLaC\x00\x00\x00\x22")
	// The audio starts 100 bytes short of the end of the first window behind the tag's header.
	body := bytes.Repeat([]byte{0xA5}, core.ResyncWindow-100-10-10)
	lead := declaring(testfile.ID3v2(3, testfile.ID3Frame(3, "PRIV", body), []byte("ZZZZ"), testfile.BE32(50), []byte{0, 0}), len(audio)+1000)
	if len(lead) != 10+core.ResyncWindow-100 {
		t.Fatalf("the tag is %d bytes, want the audio 100 bytes short of the window's end", len(lead))
	}
	src := slices.Concat(lead, audio)
	chain, err := core.ResolveLeading(core.BytesSource(src), id3.Leading(bits.DefaultLimits), src[:10])
	if err != nil {
		t.Fatal(err)
	}
	if len(chain.Tags) != 1 || !chain.Tags[0].HeaderOnly || chain.End != 10 {
		t.Errorf("chain %+v, want the tag its header alone: its last frame runs into the audio", chain.Tags)
	}
}

// A frame whose size takes in whole audio frames ends on a frame of the stream, where a stream
// would be confirmed. The stream starts ahead of that, inside the frame, so the tag is its header
// alone and the audio it claims stays audio.
func TestFrameTakingInWholeAudioFramesLeavesTheTagItsHeader(t *testing.T) {
	audio := mp3Frames(8) // 417 bytes each
	lead := declaring(testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "Tag Title"), []byte("PRIV"), testfile.BE32(2*417), []byte{0, 0}), len(audio)+1000)
	src := slices.Concat(lead, audio)
	doc := mustParseBytes(t, src)
	if e := leadingEntry(t, doc); e.Size != 10 || !essenceOf(t, src).Equal(essenceOf(t, audio)) {
		t.Errorf("leading tag %+v, want its header alone and the clean digest", e)
	}
	plan, err := doc.Edit().Set(tag.Album, "Edited").Prepare(wl.WithVerifyEssence())
	if err != nil {
		t.Fatal(err)
	}
	if edited := applyToBytes(t, src, plan); !bytes.HasSuffix(edited, src[10:]) {
		t.Error("the edit did not keep every byte behind the tag's header")
	}
}

// A second tag where the frames of a tag past the end stop, the audio behind both: the first tag is
// read up to the second, which chains as its duplicate.
func TestTagBehindATagPastTheEndChains(t *testing.T) {
	audio := mp3Audio(t)
	first := declaring(testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "Tag Title")), len(audio)+1000)
	second := testfile.ID3v2(3, testfile.TextFrame(3, "TALB", "Second"))
	src := slices.Concat(first, second, audio)
	doc := mustParseBytes(t, src)
	if e := leadingEntry(t, doc); e.Size != len(first) || doc.Fields().Title != "Tag Title" || !hasWarning(doc, wl.WarnDuplicateTagBlock) || hasWarning(doc, wl.WarnLeadingBytes) {
		t.Errorf("leading tag %+v, title %q, warnings %v; want the first tag read and the second its duplicate",
			e, doc.Fields().Title, doc.Warnings())
	}
	if !essenceOf(t, src).Equal(essenceOf(t, audio)) {
		t.Error("the digest differs from the clean file's")
	}
}

// A bare header declaring more than the file holds, the audio right behind it, is a tag that ends
// where its header does: read, empty, and kept at its version by an edit that drops nothing.
func TestBareHeaderPastTheEndIsAnEmptyTag(t *testing.T) {
	audio := mp3Audio(t)
	src := slices.Concat([]byte{'I', 'D', '3', 4, 0, 0}, testfile.Syncsafe(1<<20), audio)
	doc := mustParseBytes(t, src)
	if e := leadingEntry(t, doc); e.Size != 10 || hasWarning(doc, wl.WarnLeadingBytes) || countWarning(doc.Warnings(), wl.WarnMalformedTagEntry) != 1 {
		t.Errorf("leading tag %+v, warnings %v; want its 10 bytes with the size reported", e, doc.Warnings())
	}
	plan, err := doc.Edit().Set(tag.Title, "New").Prepare(wl.WithVerifyEssence())
	if err != nil {
		t.Fatal(err)
	}
	if out := applyToBytes(t, src, plan); out[3] != 4 || planWarns(t, plan, wl.WarnMalformedTagEntryDropped) || !bytes.HasSuffix(out, audio) {
		t.Errorf("version %d, plan warnings %v; want an ID3v2.4 tag ahead of the audio and nothing dropped", out[3], plan.Report().Warnings)
	}
}

// A lone frame header where the frames of a tag past the end stop is no stream, though MP3 sniffs
// one, and none is found behind it: the tag is its header alone.
func TestLoneFrameHeaderBehindATagPastTheEndConfirmsNothing(t *testing.T) {
	lead := declaring(testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "Tag Title")), 5000)
	doc := mustParseBytes(t, slices.Concat(lead, []byte{0xFF, 0xFB, 0x90, 0x00}, bytes.Repeat([]byte("no audio "), 100)))
	if e := leadingEntry(t, doc); e.Size != 10 || doc.Fields().Title != "" {
		t.Errorf("leading tag %+v, title %q; want its header alone, unread", e, doc.Fields().Title)
	}
}

// An MP3 the end of the file cuts inside its tag holds no stream to confirm where the tag ends, so
// the tag is its header and the rest no audio: reported, and a write is refused.
func TestMP3TagCutByTheEndOfTheFile(t *testing.T) {
	tagBytes := testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "Tag Title"), testfile.TextFrame(3, "TALB", strings.Repeat("a", 400)))
	doc := mustParseBytes(t, tagBytes[:len(tagBytes)-100])
	if doc.Format() != wl.FormatMP3 || !hasWarning(doc, wl.WarnMalformedTagEntry) || !hasWarning(doc, wl.WarnNoAudioFrames) {
		t.Errorf("format %v, warnings %v; want an MP3 with its tag reported and no audio", doc.Format(), doc.Warnings())
	}
	if e := leadingEntry(t, doc); e.Size != 10 {
		t.Errorf("leading tag %+v, want its header alone", e)
	}
	if _, err := doc.Edit().Set(tag.Album, "Edited").Prepare(); err == nil {
		t.Error("an edit of a file with no audio was planned, want it refused")
	}
}

// An MP3 or ADTS file whose tag overstates its size inside the file once began its essence at the
// first frame confirmed past the declared size, 5197 bytes into this audio: the frames the tag
// claimed were left out of the digest, and a save dropped them. The essence now begins at the first
// frame, and the digest is the clean stream's. Both values are pinned because the change is
// deliberate: such a file's digest differs from the one the release before computed.
func TestOverstatedTagDigestMovesToTheFirstFrame(t *testing.T) {
	const over, was = 5000, 5197 // what the tag overstates by, and where the essence began
	lead := declaring(testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "Tag Title")), over)
	for _, c := range []struct {
		name          string
		data          []byte
		before, after string
	}{
		{"MP3", mp3Audio(t),
			"sha256/mp3-frames-v2:e2b3e256024597b7aa2b56877fcf728306280ae90c2c307ec2f0a6ec03905d45",
			"sha256/mp3-frames-v2:fc1ba46e88cf81c462669e67133598b94e0fedf97cd37d1ffcc1a7dc1d215dbe"},
		{"ADTS", readFixture(t, notagsAAC),
			"sha256/aac-adts-v2:65e1c074a8beafa8273a50b74b385fab80aac8127405db992b21d9ac36a021df",
			"sha256/aac-adts-v2:67f29f33f65fe86a32b528f70c472723d1e2a041b35138577f05a24fa97755f0"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := essenceOf(t, slices.Concat(lead, c.data)).String(); got != c.after {
				t.Errorf("digest %s, want %s (the release before read %s)", got, c.after, c.before)
			}
			if got := essenceOf(t, c.data).String(); got != c.after {
				t.Errorf("the clean stream's digest %s, want the same %s", got, c.after)
			}
			if got := essenceOf(t, c.data[was:]).String(); got != c.before {
				t.Errorf("the digest of the audio from byte %d on is %s, want the old reading %s", was, got, c.before)
			}
		})
	}
}

// The search for a stream through the region a tag declares is linear in the region, at the
// scans' worst: an MPEG frame header every four bytes, none of which chains. Measured here: 2 MiB in
// about 47 ms and 32 MiB in about 705 ms, 15 times; a search that read each window from the
// region's start again, quadratic, took 60 ms and 4.8 s, 80 times. The bound is 40 times.
//
// The walk of a stream's units is linear too: 7-byte ADTS frames behind a tag past the end of the
// file, walked to that end, 2 MiB in about 4.9 ms and 32 MiB in about 72 ms, 15 times. The bound is
// 40 times. TestUnitWalkReadsWindows pins that the walk reads a window at a time.
//
// A search going on past syncs that do not count reads each window once: 32 MiB of MPEG frame
// pairs, each a stream that stops short, ahead of the stream of a tag past the end of the file or
// inside a tag whose stream sits at its end, took about 65 ms each; reading a window a pair, they
// took 6.5 s, nine times the headers. The bound is twice the headers.
func TestStreamSearchScalesLinearly(t *testing.T) {
	search := func(src []byte) time.Duration {
		best := time.Duration(1<<63 - 1)
		for range 3 {
			start := time.Now()
			if _, err := core.ResolveLeading(core.BytesSource(src), id3.Leading(bits.DefaultLimits), src[:10]); err != nil {
				t.Fatal(err)
			}
			best = min(best, time.Since(start))
		}
		return best
	}
	tg := testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "Tag Title"))
	headers := func(region int) []byte {
		return slices.Concat(declaring(tg, region), []byte{1}, bytes.Repeat([]byte{0xFF, 0xFB, 0x90, 0x00}, region/4))
	}
	small, large := search(headers(2<<20)), search(headers(32<<20))
	if large > 40*small {
		t.Errorf("2 MiB searched in %s, 32 MiB in %s, %.1f times; want it linear in the region", small, large, float64(large)/float64(small))
	}
	adts := func(region int) []byte {
		stream := bytes.Repeat([]byte{0xFF, 0xF1, 0x50, 0x80, 0x00, 0xFF, 0xFC}, region/7)
		return slices.Concat(declaring(tg, len(stream)+1000), stream)
	}
	if small, large := search(adts(2<<20)), search(adts(32<<20)); large > 40*small {
		t.Errorf("2 MiB of ADTS frames walked in %s, 32 MiB in %s, %.1f times; want it linear in the stream", small, large, float64(large)/float64(small))
	}
	frame := slices.Concat([]byte{0xFF, 0xF3, 0x48, 0xC4}, make([]byte, 140)) // 144 bytes
	pairs := bytes.Repeat(slices.Concat(frame, frame[:4], []byte{0}), (32<<20)/149)
	stream := bytes.Repeat(frame, 60)
	for name, src := range map[string][]byte{
		"past the end of the file":     slices.Concat(declaring(tg, len(pairs)+len(stream)+1000), pairs, stream),
		"whose stream sits at its end": slices.Concat(declaring(tg, len(pairs)), pairs, stream),
	} {
		if d := search(src); d > 2*large {
			t.Errorf("a tag %s: 32 MiB of frame pairs searched in %s, 32 MiB of headers in %s; want each window read once", name, d, large)
		}
	}
}

// The walk of a stream's units reads the source a window at a time, not a unit at a time: 4 MiB of
// 7-byte ADTS frames behind a tag past the end of the file, walked to that end, take 67 reads,
// where reading a frame at a time took 599 thousand.
func TestUnitWalkReadsWindows(t *testing.T) {
	stream := bytes.Repeat([]byte{0xFF, 0xF1, 0x50, 0x80, 0x00, 0xFF, 0xFC}, (4<<20)/7)
	src := slices.Concat(declaring(testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "Tag Title")), len(stream)+1000), stream)
	r := &countingSource{ReaderAtSized: core.BytesSource(src)}
	if _, err := core.ResolveLeading(r, id3.Leading(bits.DefaultLimits), src[:10]); err != nil {
		t.Fatal(err)
	}
	if limit := 4 * len(src) / core.ResyncWindow; r.reads > limit {
		t.Errorf("%d reads of a %d-byte source; want at most %d, a window at a time", r.reads, len(src), limit)
	}
}

// A v2.4 tag whose last frame is 128 bytes or more, ahead of bytes no frame holds and then the
// stream, is read with the sync-safe sizes it was written with. Read plain, that frame would run
// 128 bytes on into those bytes and end there, also ahead of the stream; neither reading ends where
// the stream or anything else begins, so the specification's reading stands. The MP3's own tag and
// a FLAC's stray one read the 200-character comment; an edit is refused, as the same bytes written
// with plain sizes read alike (TestTagReadingTwoWaysRefusesAnEdit).
func TestSyncSafeTagAheadOfStaleBytesKeepsItsSizes(t *testing.T) {
	long := strings.Repeat("c", 200)
	tag4 := testfile.ID3v2(4, testfile.TextFrame(4, "TIT2", "Tag Title"), testfile.ID3Frame(4, "COMM", append([]byte("\x00eng\x00"), long...)))
	stale := bytes.Repeat([]byte("stale tag bytes "), 20)
	legacyComment := func(doc *wl.Document) []string {
		for _, f := range doc.Families() {
			if f.Family == wl.FamilyID3v2 && f.Legacy && f.Key == tag.Comment {
				return f.Values
			}
		}
		return nil
	}
	for _, s := range taggedStreams(t) {
		if s.name != "MP3" && s.name != "FLAC" {
			continue
		}
		for name, over := range map[string]int{"past the end": len(s.data) + 1000, "overstating inside the file": len(s.data) / 2} {
			t.Run(s.name+"/"+name, func(t *testing.T) {
				lead := declaring(tag4, over)
				src := slices.Concat(lead, stale, s.data)
				doc := mustParseBytes(t, src)
				if e := leadingEntry(t, doc); e.Size != len(lead) || strings.Contains(e.Note, "non-sync-safe") || !hasWarning(doc, wl.WarnLeadingBytes) {
					t.Errorf("leading tag %+v, warnings %v; want its %d bytes read sync-safe, the stale bytes ahead of the stream", e, doc.Warnings(), len(lead))
				}
				if !s.own {
					if c := legacyComment(doc); !slices.Equal(c, []string{long}) {
						t.Errorf("legacy comment %q, want the %d characters the tag holds", c, len(long))
					}
					return
				}
				if c := doc.Fields().Comment; !slices.Equal(c, []string{long}) {
					t.Errorf("comment %q, want the %d characters the tag holds", c, len(long))
				}
			})
		}
	}
}

// A v2.4 tag ahead of stale bytes whose sync-safe walk steps over more frames of a known ID than
// its plain one, an album behind the 200-character comment, is told apart by that count: an edit
// of the MP3 rewrites it with both, and keeps every byte of the stream.
func TestSyncSafeWalkOverMoreKnownFramesIsRewritten(t *testing.T) {
	long := strings.Repeat("c", 200)
	tag4 := testfile.ID3v2(4, testfile.TextFrame(4, "TIT2", "Tag Title"),
		testfile.ID3Frame(4, "COMM", append([]byte("\x00eng\x00"), long...)), testfile.TextFrame(4, "TALB", "Tag Album"))
	stale := bytes.Repeat([]byte("stale tag bytes "), 30)
	audio := mp3Audio(t)
	for name, over := range map[string]int{"past the end": len(audio) + 1000, "overstating inside the file": len(audio) / 2} {
		t.Run(name, func(t *testing.T) {
			src := slices.Concat(declaring(tag4, over), stale, audio)
			plan, err := mustParseBytes(t, src).Edit().Set(tag.Artist, "Edited").Prepare(wl.WithVerifyEssence())
			if err != nil {
				t.Fatal(err)
			}
			out := applyToBytes(t, src, plan)
			f := mustParseBytes(t, out).Fields()
			if !slices.Equal(f.Comment, []string{long}) || f.Album != "Tag Album" || !bytes.HasSuffix(out, audio) {
				t.Errorf("comment %q, album %q after the edit, stream kept %v; want the tag's own and every stream byte", f.Comment, f.Album, bytes.HasSuffix(out, audio))
			}
		})
	}
}

// The same tag ahead of fewer stale bytes, so that its last frame, read plain, would run on into
// the stream: only the sync-safe reading is left, and an edit of the MP3 rewrites the tag with the
// 200-character comment and keeps every byte of the stream.
func TestSyncSafeTagWhosePlainReadingRunsIntoTheStreamIsRewritten(t *testing.T) {
	long := strings.Repeat("c", 200)
	tag4 := testfile.ID3v2(4, testfile.TextFrame(4, "TIT2", "Tag Title"), testfile.ID3Frame(4, "COMM", append([]byte("\x00eng\x00"), long...)))
	stale := bytes.Repeat([]byte("stale tag bytes "), 6) // 96 bytes, short of the 128 a plain read runs on
	audio := mp3Audio(t)
	for name, over := range map[string]int{"past the end": len(audio) + 1000, "overstating inside the file": len(audio) / 2} {
		t.Run(name, func(t *testing.T) {
			src := slices.Concat(declaring(tag4, over), stale, audio)
			plan, err := mustParseBytes(t, src).Edit().Set(tag.Artist, "Edited").Prepare(wl.WithVerifyEssence())
			if err != nil {
				t.Fatal(err)
			}
			out := applyToBytes(t, src, plan)
			if c := mustParseBytes(t, out).Fields().Comment; !slices.Equal(c, []string{long}) || !bytes.HasSuffix(out, audio) {
				t.Errorf("comment %q after the edit, stream kept %v; want the %d characters and every stream byte", c, bytes.HasSuffix(out, audio), len(long))
			}
		})
	}
}

// A tag whose declared end falls on a frame of the stream is not believed for that alone: its frames
// end where the audio starts, and the frames its size takes in stay audio. An edit keeps them.
func TestFramesATagClaimsUpToAFrameStayAudio(t *testing.T) {
	lead := testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "Tag Title"))
	for _, c := range []struct {
		name  string
		audio []byte
		frame int
	}{
		{"MP3", mp3Frames(40), 417},
		{"ADTS", adtsStream(2, 40, 100), 107},
	} {
		t.Run(c.name, func(t *testing.T) {
			src := slices.Concat(declaring(lead, 4*c.frame), c.audio)
			doc := mustParseBytes(t, src)
			if e := leadingEntry(t, doc); e.Size != len(lead) || !essenceOf(t, src).Equal(essenceOf(t, c.audio)) {
				t.Errorf("leading tag %+v, want its %d bytes and the four frames it claims in the clean digest", e, len(lead))
			}
			plan, err := doc.Edit().Set(tag.Artist, "Edited").Prepare(wl.WithVerifyEssence())
			if err != nil {
				t.Fatal(err)
			}
			if out := applyToBytes(t, src, plan); !bytes.HasSuffix(out, c.audio) || planWarns(t, plan, wl.WarnMalformedTagEntryDropped) {
				t.Errorf("plan warnings %v; want every frame kept and nothing dropped", plan.Report().Warnings)
			}
		})
	}
}

// A tag whose frames cannot be stepped unread (unsynchronised as a whole, of a major version no
// specification defines, or v2.2 with compression set) and whose declared size cannot be right is
// its header alone, and its warning says why. The bytes behind its header stay ahead of the stream.
func TestTagWhoseFramesCannotBeSteppedIsItsHeaderAlone(t *testing.T) {
	frames := slices.Concat(testfile.TextFrame(3, "TIT2", "Tag Title"), testfile.TextFrame(3, "TALB", "Tag Album"))
	unsync := testfile.ID3v2(3, frames)
	unsync[5] = 0x80
	v22c := slices.Concat([]byte{'I', 'D', '3', 2, 0, 0x40}, testfile.Syncsafe(0), textFrame22("TT2", "Tag Title"))
	for _, c := range []struct {
		name, why string
		tag       []byte
	}{
		{"unsynchronised", "unsynchronised", unsync},
		{"version 5", "major version 5", testfile.ID3v2(5, frames)},
		{"v2.2 compression", "compression", v22c},
	} {
		for _, s := range taggedStreams(t) {
			if s.name != "MP3" && s.name != "FLAC" {
				continue
			}
			for name, over := range map[string]int{"past the end": len(s.data) + 1000, "overstating inside the file": len(s.data) / 2} {
				t.Run(c.name+"/"+s.name+"/"+name, func(t *testing.T) {
					src := slices.Concat(declaring(c.tag, over), s.data)
					doc := mustParseBytes(t, src)
					var reasons []string
					for _, w := range doc.Warnings() {
						if w.Code == wl.WarnMalformedTagEntry {
							reasons = append(reasons, w.Message)
						}
					}
					if e := leadingEntry(t, doc); e.Size != 10 || len(reasons) != 1 || !strings.Contains(reasons[0], c.why) || !strings.Contains(reasons[0], "declares") {
						t.Errorf("leading tag %+v, malformed-tag-entry %q; want its header alone and one reason naming %q", e, reasons, c.why)
					}
					if !essenceOf(t, src).Equal(essenceOf(t, s.data)) {
						t.Error("the digest differs from the clean file's")
					}
					plan, err := doc.Edit().Set(tag.Artist, "Edited").Prepare(wl.WithVerifyEssence())
					if err != nil {
						t.Fatal(err)
					}
					out := applyToBytes(t, src, plan)
					if s.own && !bytes.HasSuffix(out, src[10:]) || !s.own && !bytes.HasPrefix(out, src[:len(src)-len(s.data)]) {
						t.Error("the edit did not keep every byte behind the tag's header ahead of the stream")
					}
				})
			}
		}
	}
}

// A sync in the body of a frame the walk stepped over to another frame's header is no stream: an
// MPEG frame pair a PRIV holds leaves the tag its frames, whether its size runs past the end of the
// file or overstates inside it, ahead of a gap no frame holds.
func TestSyncInsideAFrameFollowedByAnotherIsNoStream(t *testing.T) {
	audio := mp3Audio(t)
	frames := slices.Concat(testfile.TextFrame(3, "TIT2", "Tag Title"),
		testfile.ID3Frame(3, "PRIV", slices.Concat([]byte("owner\x00"), mp3Frames(2))), testfile.TextFrame(3, "TALB", "Tag Album"))
	for name, src := range map[string][]byte{
		"past the end":                       slices.Concat(declaring(testfile.ID3v2(3, frames), len(audio)+1000), audio),
		"fitting, bytes no frame holds, gap": slices.Concat(testfile.ID3v2(3, frames, bytes.Repeat([]byte{1}, 40)), make([]byte, 64), audio),
	} {
		t.Run(name, func(t *testing.T) {
			doc := mustParseBytes(t, src)
			if f := doc.Fields(); f.Title != "Tag Title" || f.Album != "Tag Album" || !essenceOf(t, src).Equal(essenceOf(t, audio)) {
				t.Errorf("title %q, album %q; want the tag's frames read and the clean digest", f.Title, f.Album)
			}
			plan, err := doc.Edit().Set(tag.Artist, "Edited").Prepare(wl.WithVerifyEssence())
			if err != nil {
				t.Fatal(err)
			}
			if out := applyToBytes(t, src, plan); !bytes.HasSuffix(out, audio) {
				t.Error("the edit did not keep the audio")
			}
		})
	}
}

// overrunningTag is a tag of TIT2 and a TALB whose size runs x bytes on into whatever follows the
// tag, of major version 2, 3 or 4.
func overrunningTag(major byte, x int) []byte {
	if major == 2 {
		n := 10 + x
		body := slices.Concat(textFrame22("TT2", "Tag Title"), []byte("TAL"), []byte{byte(n >> 16), byte(n >> 8), byte(n)}, []byte("\x00Tag Album"))
		return slices.Concat([]byte{'I', 'D', '3', 2, 0, 0}, testfile.Syncsafe(len(body)), body)
	}
	size := testfile.BE32(10 + x)
	if major == 4 {
		size = testfile.Syncsafe(10 + x)
	}
	return testfile.ID3v2(major, testfile.TextFrame(major, "TIT2", "Tag Title"), slices.Concat([]byte("TALB"), size, []byte{0, 0}, []byte("\x00Tag Album")))
}

// frameLandings are the offsets into stream where a frame header of major version major reads: an
// ID of printable ASCII and a size that fits the room bytes from there on.
func frameLandings(stream []byte, major byte, room func(x int) int) []int {
	printable := func(b []byte) bool {
		for _, c := range b {
			if c < 0x20 || c > 0x7E {
				return false
			}
		}
		return true
	}
	var out []int
	for x := 1; x+10 <= len(stream); x++ {
		var size int64
		var hdr int
		switch major {
		case 2:
			if !printable(stream[x : x+3]) {
				continue
			}
			size, hdr = int64(stream[x+3])<<16|int64(stream[x+4])<<8|int64(stream[x+5]), 6
		case 3:
			if !printable(stream[x : x+4]) {
				continue
			}
			size, hdr = int64(binary.BigEndian.Uint32(stream[x+4:])), 10
		default:
			if !printable(stream[x : x+4]) {
				continue
			}
			size, hdr = int64(stream[x+4]&0x7F)<<21|int64(stream[x+5]&0x7F)<<14|int64(stream[x+6]&0x7F)<<7|int64(stream[x+7]&0x7F), 10
		}
		if size <= int64(room(x)-hdr) {
			out = append(out, x)
		}
	}
	return out
}

// keepsTheStream reads src, which holds stream behind a leading tag, as the clean stream reads, and
// checks that a save of the file's own tag, or a legacy strip of a stray one, keeps every byte of
// the stream. A save may instead be refused as invalid data when it is prepared, as one is whose
// output would read its audio elsewhere.
func keepsTheStream(t *testing.T, src, stream []byte, own bool) {
	t.Helper()
	clean := mustParseBytes(t, stream)
	doc := mustParseBytes(t, src)
	if doc.Format() != clean.Format() || !essenceOf(t, src).Equal(essenceOf(t, stream)) {
		t.Fatalf("format %v, want %v read with the clean digest; leading tag %+v", doc.Format(), clean.Format(), leadingEntry(t, doc))
	}
	if own {
		plan, err := doc.Edit().Set(tag.Artist, "Edited").Prepare(wl.WithVerifyEssence())
		if errors.Is(err, waxerr.ErrInvalidData) {
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		if out := applyToBytes(t, src, plan); !bytes.Contains(out, stream) {
			t.Errorf("the save took bytes of the stream; leading tag %+v", leadingEntry(t, doc))
		}
		return
	}
	plan, err := doc.Edit().Prepare(wl.WithLegacyPolicy(wl.LegacyStrip), wl.WithVerifyEssence())
	if err != nil {
		t.Fatal(err)
	}
	if out := applyToBytes(t, src, plan); !bytes.Equal(out, stream) {
		t.Errorf("the strip wrote %d bytes, want the stream's own %d; leading tag %+v", len(out), len(stream), leadingEntry(t, doc))
	}
}

// A frame that runs on into the stream can land on stream bytes that read as a frame header of a
// size that fits: an MP3's LAME Info header 21 bytes in, WavPack block data. That header is no
// frame's, so nothing behind it vouches for the frame's size: the stream inside the frame is still
// the stream, and neither a save nor a strip takes any of it.
func TestFrameLandingOnStreamBytesTakesNoAudio(t *testing.T) {
	mp3, wv := mp3Audio(t), readFixture(t, sampleWV)
	for _, c := range []struct {
		name   string
		stream []byte
		major  byte
		x      int
		inside bool
		own    bool
	}{
		{"MP3, v2.3, inside", mp3, 3, 21, true, true},
		{"MP3, v2.4, past the end", mp3, 4, 21, false, true},
		{"WavPack, v2.2, inside", wv, 2, 1824, true, false},
		{"WavPack, v2.4, past the end", wv, 4, 32182, false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			over := len(c.stream) + 1000
			if c.inside {
				over = len(c.stream) / 2
			}
			lead := declaring(overrunningTag(c.major, c.x), over)
			keepsTheStream(t, slices.Concat(lead, c.stream), c.stream, c.own)
		})
	}
}

// Every place in the fixtures where a frame running on into the stream lands on bytes that read as
// a frame header of a size that fits, for tags of each major version past the end of the file and
// overstating inside it: each file reads as its stream, and a save or a strip keeps all of it.
func TestNoFrameLandingTakesAudio(t *testing.T) {
	for _, s := range taggedStreams(t) {
		if s.name != "FLAC" && s.name != "WavPack" && s.name != "Monkey's Audio" && s.name != "MP3" {
			continue
		}
		for _, major := range []byte{4, 3, 2} {
			for name, over := range map[string]int{"past the end": len(s.data) + 1000, "overstating inside the file": len(s.data) / 2} {
				tagLen := len(overrunningTag(major, 0))
				room := func(x int) int {
					if over > len(s.data) {
						return len(s.data) - x
					}
					return over - x - 10
				}
				for _, x := range frameLandings(s.data, major, room) {
					t.Run(fmt.Sprintf("%s/v2.%d/%s/%d", s.name, major, name, x), func(t *testing.T) {
						lead := declaring(overrunningTag(major, x), over)
						if len(lead) != tagLen {
							t.Fatalf("tag of %d bytes, want %d", len(lead), tagLen)
						}
						keepsTheStream(t, slices.Concat(lead, s.data), s.data, s.own)
					})
				}
			}
		}
	}
}

// A frame running on into the stream that lands on bytes reading as a frame of an unknown ID, and
// through that one on a frame of a known ID, is vouched for by nothing: the unknown ID breaks the
// chain of headers, so the stream inside the first frame is still the stream.
func TestFrameLandingOnAnUnknownIDIsVouchedForByNothing(t *testing.T) {
	stream := mp3Frames(40)
	copy(stream[21:], slices.Concat([]byte("ZZZZ"), testfile.BE32(10), []byte{0, 0}, make([]byte, 10),
		[]byte("TPE1"), testfile.BE32(5), []byte{0, 0}, []byte("\x00Name")))
	for name, over := range map[string]int{"past the end": len(stream) + 1000, "overstating inside the file": len(stream) / 2} {
		t.Run(name, func(t *testing.T) {
			keepsTheStream(t, slices.Concat(declaring(overrunningTag(3, 21), over), stream), stream, true)
		})
	}
}

// A tag of a true size whose padding is not zeros but holds two stale MPEG frames, the stream right
// at its declared end: the stale frames run on to no stream there, so they are none, and the file
// reads as its stream. Stale frames ending right where the stream begins run on to it, but to a
// stream of another format, which is none of theirs.
func TestStaleFramesInATagOfATrueSizeAreNoStream(t *testing.T) {
	frames := slices.Concat(testfile.TextFrame(3, "TIT2", "Tag Title"), testfile.TextFrame(3, "TALB", "Tag Album"))
	fill := bytes.Repeat([]byte{1}, 40)
	for _, s := range taggedStreams(t) {
		if s.name != "FLAC" && s.name != "WavPack" && s.name != "Monkey's Audio" && s.name != "MP3" {
			continue
		}
		t.Run(s.name, func(t *testing.T) {
			keepsTheStream(t, slices.Concat(testfile.ID3v2(3, frames, fill, mp3Frames(2), fill), s.data), s.data, s.own)
		})
		if !s.own {
			t.Run(s.name+"/ending at the stream", func(t *testing.T) {
				keepsTheStream(t, slices.Concat(testfile.ID3v2(3, frames, fill, mp3Frames(2)), s.data), s.data, s.own)
			})
		}
	}
}

// A tag that fits, whose bytes behind its frames hold stale MPEG frames, two loose or in the body of
// its last frame or five loose, and then a gap of zeros and the stream: the stream past the zeros
// sits at the declared end, the stale frames run on to no stream there, so the file reads as its
// stream.
func TestStaleFramesAheadOfAGapAreNoStream(t *testing.T) {
	pair := mp3Frames(2)
	frames := slices.Concat(testfile.TextFrame(3, "TIT2", "Tag Title"), testfile.TextFrame(3, "TALB", "Tag Album"))
	loose := testfile.ID3v2(3, frames, bytes.Repeat([]byte{1}, 40), pair, bytes.Repeat([]byte{1}, 40))
	five := testfile.ID3v2(3, frames, bytes.Repeat([]byte{1}, 40), mp3Frames(5), bytes.Repeat([]byte{1}, 40))
	inFrame := testfile.ID3v2(3, frames, testfile.ID3Frame(3, "PRIV", slices.Concat([]byte("owner\x00"), pair)), bytes.Repeat([]byte{1}, 40))
	for _, s := range taggedStreams(t) {
		if s.name != "FLAC" && s.name != "WavPack" && s.name != "Monkey's Audio" && s.name != "MP3" {
			continue
		}
		for name, lead := range map[string][]byte{"loose": loose, "five loose": five, "in the last frame": inFrame} {
			t.Run(s.name+"/"+name, func(t *testing.T) {
				keepsTheStream(t, slices.Concat(lead, make([]byte, 64), s.data), s.data, s.own)
			})
		}
	}
}

// A tag overstating inside its MP3 stream, its declared end inside a frame that, eight audio bytes
// on, holds what reads as a FLAC marker: audio lies between, so no stream sits at the declared end
// to measure the stream inside the size by, and that stream is read from its first frame.
func TestForeignSyncPastTheDeclaredEndIsNoStreamThere(t *testing.T) {
	frame := slices.Concat([]byte{0xFF, 0xFB, 0x90, 0x00}, bytes.Repeat([]byte{0x55}, 413))
	stream := bytes.Repeat(frame, 40)
	over := 10*len(frame) + 100
	copy(stream[over+8:], "fLaC\x00\x00\x00\x22")
	keepsTheStream(t, slices.Concat(declaring(testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "Tag Title")), over), stream), stream, true)
}

// A tag of a size in doubt with no stream at its declared end, whose bytes behind its frames hold
// stale MPEG frames, two loose, in the body of its last frame, or the second cut short where the
// stream begins, three or eight loose ones, or two pairs cut short, ahead of a FLAC, WavPack or
// Monkey's Audio stream: the frames stop, also where more of their format follow, where a stream
// of another format is confirmed past them, also more than a window on, so they are none, and the
// file reads as its stream.
func TestStaleFramesAheadOfAnotherStreamAreNoStream(t *testing.T) {
	pair := mp3Frames(2)
	frames := slices.Concat(testfile.TextFrame(3, "TIT2", "Tag Title"), testfile.TextFrame(3, "TALB", "Tag Album"))
	fill := bytes.Repeat([]byte{1}, 40)
	loose := testfile.ID3v2(3, frames, fill, pair, fill)
	inFrame := testfile.ID3v2(3, frames, testfile.ID3Frame(3, "PRIV", slices.Concat([]byte("owner\x00"), pair)), fill)
	cut := testfile.ID3v2(3, frames, fill, pair[:len(pair)/2+14])
	three := testfile.ID3v2(3, frames, fill, mp3Frames(3), fill)
	eight := testfile.ID3v2(3, frames, fill, mp3Frames(8), fill)
	twoCut := testfile.ID3v2(3, frames, fill, pair[:len(pair)/2+14], fill, pair[:len(pair)/2+14])
	type row struct {
		name string
		src  []byte
	}
	for _, s := range taggedStreams(t) {
		if s.name != "FLAC" && s.name != "WavPack" && s.name != "Monkey's Audio" {
			continue
		}
		cases := []row{
			{"loose, past the end", slices.Concat(declaring(loose, len(s.data)+1000), s.data)},
			{"loose, overstating inside the file", slices.Concat(declaring(loose, len(s.data)/2), s.data)},
			{"loose, ahead of bytes no stream holds", slices.Concat(loose, bytes.Repeat([]byte{0xA5}, 1024), s.data)},
			{"in the last frame, past the end", slices.Concat(declaring(inFrame, len(s.data)+1000), s.data)},
			{"in the last frame, overstating inside the file", slices.Concat(declaring(inFrame, len(s.data)/2), s.data)},
			{"cut short by the stream, past the end", slices.Concat(declaring(cut, len(s.data)+1000), s.data)},
			{"cut short by the stream, overstating inside the file", slices.Concat(declaring(cut, len(s.data)/2), s.data)},
			{"cut short by the stream, fitting", slices.Concat(cut, s.data)},
			{"three loose, past the end", slices.Concat(declaring(three, len(s.data)+1000), s.data)},
			{"loose, past the end, a window ahead of the stream", slices.Concat(declaring(loose, len(s.data)+1000), bytes.Repeat([]byte{0xA5}, 70<<10), s.data)},
			{"eight loose, past the end", slices.Concat(declaring(eight, len(s.data)+1000), s.data)},
			{"eight loose, overstating inside the file", slices.Concat(declaring(eight, len(s.data)/2), s.data)},
			{"two pairs cut short, past the end", slices.Concat(declaring(twoCut, len(s.data)+1000), s.data)},
		}
		for _, c := range cases {
			t.Run(s.name+"/"+c.name, func(t *testing.T) {
				keepsTheStream(t, c.src, s.data, s.own)
			})
		}
	}
}

// An MP3 stream behind a tag past the end of the file runs to that end, so it is the stream though
// its last frame holds what reads as a FLAC marker.
func TestStreamRunningToTheEndCountsWhateverItsLastFrameHolds(t *testing.T) {
	frame := slices.Concat([]byte{0xFF, 0xFB, 0x90, 0x00}, bytes.Repeat([]byte{0x55}, 413))
	stream := bytes.Repeat(frame, 40)
	copy(stream[len(stream)-200:], "fLaC\x00\x00\x00\x22")
	keepsTheStream(t, slices.Concat(declaring(testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "Tag Title")), len(stream)+1000), stream), stream, true)
}

// unitStarts is where each unit of an ADTS or WavPack stream begins, up to the first that is none.
func unitStarts(name string, data []byte) []int {
	var starts []int
	for pos := 0; pos+8 <= len(data); {
		var n int
		switch name {
		case "ADTS":
			if data[pos] != 0xFF || data[pos+1]&0xF0 != 0xF0 {
				return starts
			}
			n = int(data[pos+3]&3)<<11 | int(data[pos+4])<<3 | int(data[pos+5]>>5)
		default:
			if string(data[pos:pos+4]) != "wvpk" {
				return starts
			}
			n = int(binary.LittleEndian.Uint32(data[pos+4:])) + 8
		}
		starts = append(starts, pos)
		pos += n
	}
	return starts
}

// A stream whose chain breaks a few units in, a unit's header damaged, is still the stream, and its
// first unit is the nearest sync: a tag whose last frame runs 30 or 200 bytes on into it ends ahead
// of it, past the end of the file, declaring its end on a unit or inside one. MP3 frames with
// bodies of 0x55 or of zeros, the third, fourth or fifth header broken; an ADTS stream likewise;
// a WavPack stream, its second block's header broken. Each reads as the clean stream, and a save
// or a strip keeps every byte of it.
func TestStreamWhoseChainBreaksEarlyIsTheStream(t *testing.T) {
	type stream struct {
		name   string
		data   []byte
		onUnit int // where a declared end on a unit lands
		own    bool
	}
	var streams []stream
	for _, body := range []byte{0x55, 0x00} {
		for _, brk := range []int{2, 3, 4} {
			frames := bytes.Repeat(slices.Concat([]byte{0xFF, 0xFB, 0x90, 0x00}, bytes.Repeat([]byte{body}, 413)), 40)
			copy(frames[brk*417:], []byte{1, 2, 3, 4})
			streams = append(streams, stream{fmt.Sprintf("MP3, bodies %#x, frame %d broken", body, brk), frames, 10 * 417, true})
		}
	}
	for _, brk := range []int{2, 3, 4} {
		data := readFixture(t, notagsAAC)
		units := unitStarts("ADTS", data)
		copy(data[units[brk]:], []byte{1, 2, 3, 4})
		streams = append(streams, stream{fmt.Sprintf("ADTS, frame %d broken", brk), data, units[10], true})
	}
	wv := readFixture(t, sampleWV)
	units := unitStarts("WavPack", wv)
	copy(wv[units[1]:], []byte{1, 2, 3, 4})
	streams = append(streams, stream{"WavPack, block 1 broken", wv, units[2], false})
	for _, s := range streams {
		for _, x := range []int{30, 200} {
			for _, shape := range []struct {
				name string
				over int
			}{{"past the end", len(s.data) + 1000}, {"its end on a unit", s.onUnit}, {"its end inside a unit", s.onUnit + 100}} {
				t.Run(fmt.Sprintf("%s/%d bytes on/%s", s.name, x, shape.name), func(t *testing.T) {
					keepsTheStream(t, slices.Concat(declaring(overrunningTag(3, x), shape.over), s.data), s.data, s.own)
				})
			}
		}
	}
}

// A sync bounds a tag of a wrong size whether or not its stream counts as the audio: an MP3 stream
// whose tenth frame is damaged right ahead of the frame the tag declares its end on is passed over
// for the stream there, and still no reading of the tag, whose last frame runs 30 bytes on into the
// first frame, takes that frame in. The tag is its header, and an edit takes no stream byte.
func TestSyncPassedOverStillBoundsTheTag(t *testing.T) {
	stream := mp3Frames(40)
	copy(stream[9*417:], []byte{1, 2, 3, 4})
	tg := overrunningTag(3, 30)
	src := slices.Concat(declaring(tg, 10*417), stream)
	doc := mustParseBytes(t, src)
	if e := leadingEntry(t, doc); e.Size != 10 {
		t.Errorf("leading tag %+v, want its 10-byte header: the stream's first frame bounds it", e)
	}
	plan, err := doc.Edit().Set(tag.Artist, "Edited").Prepare(wl.WithVerifyEssence())
	if errors.Is(err, waxerr.ErrInvalidData) {
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	if out := applyToBytes(t, src, plan); !bytes.Contains(out, stream) {
		t.Error("the save took bytes of the stream")
	}
}

// wavPackBlocks is n WavPack blocks of one length, bodies of body, the first initial, the last final.
func wavPackBlocks(n int, body byte) []byte {
	var out []byte
	for i := range n {
		flags := uint32(1 | wvRate44k)
		if i == 0 {
			flags |= wvInitial
		}
		if i == n-1 {
			flags |= wvFinal
		}
		out = append(out, wvBlock(flags, 4410, bytes.Repeat([]byte{body}, 400))...)
	}
	return out
}

// Stale WavPack blocks in the padding of a stray tag of a true size, between bytes no block holds,
// do not run on to the stream at its declared end, behind zeros or right there: they are no part
// of it. The file reads as the clean stream, and a strip writes exactly that stream. (Behind a tag
// past the end of the file, with no stream at a declared end, they read as the stream's start, as
// TestStaleFramesOfTheStreamsOwnFormatAreItsStart has it.)
func TestStaleBlocksInAStrayTagAreStrippedWithIt(t *testing.T) {
	wv := readFixture(t, sampleWV)
	title := testfile.TextFrame(3, "TIT2", "Tag Title")
	fill := bytes.Repeat([]byte{1}, 40)
	for _, n := range []int{2, 5} {
		stale := slices.Concat(fill, wavPackBlocks(n, 0x55), fill)
		for name, src := range map[string][]byte{
			"the stream at its end":   slices.Concat(testfile.ID3v2(3, title, stale), wv),
			"the stream behind zeros": slices.Concat(testfile.ID3v2(3, title, stale), make([]byte, 64), wv),
		} {
			t.Run(fmt.Sprintf("%d blocks/%s", n, name), func(t *testing.T) {
				keepsTheStream(t, src, wv, false)
			})
		}
	}
}

// A stream's first frame whose successor is damaged is confirmed by nothing, but its unit runs on,
// across one damaged unit of its own length, to the stream's first confirmed frame: it is the
// stream's start. A tag whose last frame runs 30 or 200 bytes on into it, past the end of the file
// or declaring its end on a unit or inside one, ends ahead of it: MP3 frames of 417 bytes, bodies
// of 0x55 or zeros, the second header broken, ADTS frames of 407 bytes likewise; the ADTS fixture,
// whose frames differ in length; MP3 frames of 417 bytes behind a first one, the damaged second 522
// or 418, lengths a frame of the stream can have at another bitrate or padded;
// and ADTS frames of 407 bytes whose damaged second frame keeps nothing of its header, any length
// up to the 13-bit field being one an ADTS frame can have. Each reads as the clean stream, and an
// edit takes no stream byte.
func TestFirstFrameAheadOfADamagedOneIsTheStream(t *testing.T) {
	type stream struct {
		name   string
		data   []byte
		onUnit int // where a declared end on a unit lands
	}
	var streams []stream
	for _, body := range []byte{0x55, 0x00} {
		mp3 := bytes.Repeat(slices.Concat([]byte{0xFF, 0xFB, 0x90, 0x00}, bytes.Repeat([]byte{body}, 413)), 40)
		copy(mp3[417:], []byte{1, 2, 3, 4})
		frame := adtsStream(2, 1, 400)
		for i := 7; i < len(frame); i++ {
			frame[i] = body
		}
		adts := bytes.Repeat(frame, 40)
		copy(adts[407:], []byte{1, 2, 3, 4})
		streams = append(streams, stream{fmt.Sprintf("MP3, bodies %#x", body), mp3, 10 * 417}, stream{fmt.Sprintf("ADTS, bodies %#x", body), adts, 10 * 407})
	}
	aac := readFixture(t, notagsAAC)
	units := unitStarts("ADTS", aac)
	copy(aac[units[1]:], []byte{1, 2, 3, 4})
	streams = append(streams, stream{"the ADTS fixture", aac, units[10]})
	f128, f160 := slices.Concat([]byte{0xFF, 0xFB, 0x90, 0x00}, bytes.Repeat([]byte{0x55}, 413)), slices.Concat([]byte{0xFF, 0xFB, 0xA0, 0x00}, bytes.Repeat([]byte{0x55}, 518))
	vbr := slices.Concat(f128, f160, bytes.Repeat(f128, 38))
	copy(vbr[417:], []byte{1, 2, 3, 4})
	streams = append(streams, stream{"MP3 of two bitrates", vbr, 417 + 522 + 8*417})
	padded := slices.Concat(f128, slices.Concat([]byte{0xFF, 0xFB, 0x92, 0x00}, bytes.Repeat([]byte{0x55}, 414)), bytes.Repeat(f128, 38))
	copy(padded[417:], []byte{1, 2, 3, 4})
	streams = append(streams, stream{"MP3, the damaged frame padded", padded, 417 + 418 + 8*417})
	blank := bytes.Repeat(adtsStream(2, 1, 400), 40)
	copy(blank[407:], make([]byte, 7))
	streams = append(streams, stream{"ADTS, the second header blank", blank, 10 * 407})
	for _, s := range streams {
		for _, x := range []int{30, 200} {
			for _, shape := range []struct {
				name string
				over int
			}{{"past the end", len(s.data) + 1000}, {"its end on a unit", s.onUnit}, {"its end inside a unit", s.onUnit + 100}} {
				t.Run(fmt.Sprintf("%s/%d bytes on/%s", s.name, x, shape.name), func(t *testing.T) {
					keepsTheStream(t, slices.Concat(declaring(overrunningTag(3, x), shape.over), s.data), s.data, true)
				})
			}
		}
	}
}

// WavPack blocks of one length, the second keeping neither its marker nor its size, ahead of a
// block the stray tag declares its end on: the first block runs on to that one across a gap of its
// own length, so it is the stream's start. The tag, whose last frame runs 30 bytes on into the first
// block, reads as its header, and a strip writes exactly the stream.
func TestBlockAheadOfAWhollyDamagedOneIsTheStream(t *testing.T) {
	blocks := wavPackBlocks(40, 0x55)
	unit := len(blocks) / 40
	copy(blocks[unit:], "xxxxxxxx")
	tg := overrunningTag(3, 30)
	keepsTheStream(t, slices.Concat(declaring(tg, 2*unit), blocks), blocks, false)
}

// A WavPack block whose marker is damaged, ahead of the stream in the bytes a strip of the stray tag
// would drop, is the stream's, so the strip is refused, and an edit keeps the tag and the blocks as
// they are. The tag's last frame runs on into the first block. That block is found by the length it
// still states, which lands on the next block, or, its size damaged too, by the rest of its header:
// the stream's version and flags, and an index that runs on to the next block's. So is the second
// block, its marker and size damaged, ahead of the third, where the tag declares its end: the blocks
// differ in length, so the first does not run on across it.
func TestDamagedBlockAheadOfTheStreamRefusesAStrip(t *testing.T) {
	for _, c := range []struct {
		name    string
		block   int // the block damaged
		damaged int // how many of its bytes
		atBlock int // the block the tag declares its end on, -1 for past the end of the file
	}{
		{"the first block's marker", 0, 4, -1},
		{"the first block's marker and size", 0, 8, -1},
		{"the second block's marker and size", 1, 8, 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			wv := readFixture(t, sampleWV)
			units := unitStarts("WavPack", wv)
			copy(wv[units[c.block]:units[c.block]+c.damaged], "xxxxxxxx")
			over := len(wv) + 1000
			if c.atBlock >= 0 {
				over = units[c.atBlock]
			}
			src := slices.Concat(declaring(overrunningTag(3, 30), over), wv)
			doc := mustParseBytes(t, src)
			if _, err := doc.Edit().Prepare(wl.WithLegacyPolicy(wl.LegacyStrip)); !errors.Is(err, waxerr.ErrInvalidData) || !strings.Contains(err.Error(), "damaged") {
				t.Errorf("strip: err = %v, want it refused as invalid data, a block's marker damaged", err)
			}
			plan, err := doc.Edit().Set(tag.Title, "Edited").Prepare()
			if err != nil {
				t.Fatal(err)
			}
			blocks := wv[:bytes.Index(wv, []byte("APETAGEX"))]
			if out := applyToBytes(t, src, plan); !bytes.HasPrefix(out, src[:len(src)-len(wv)+len(blocks)]) {
				t.Error("the edit did not keep the tag and the blocks as they are")
			}
		})
	}
}

// A whole WavPack block a stray tag of a true size holds, at the end of its last frame where the
// stream begins, is no damaged block of the stream: a strip writes exactly the stream.
func TestWholeBlockInAStrayTagRefusesNoStrip(t *testing.T) {
	wv := readFixture(t, sampleWV)
	tg := testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "Tag Title"), testfile.ID3Frame(3, "PRIV", slices.Concat([]byte("owner\x00"), wavPackBlocks(1, 0x55))))
	keepsTheStream(t, slices.Concat(tg, wv), wv, false)
}

// Tags whose declared size holds what they hold, or is in doubt only for bytes no frame holds, read
// as they always have ahead of an MP3 or ADTS stream: zero padding, none ahead of the stream, junk
// padding, and junk padding behind UTF-16 frames whose byte-order marks open like MPEG headers. The
// frames read, the digest is the clean file's, and an edit keeps every stream byte.
func TestWellFormedTagsReadAsTheyAlwaysHave(t *testing.T) {
	utf16 := func(id, text string) []byte {
		body := []byte{1, 0xFF, 0xFE}
		for _, r := range text {
			body = append(body, byte(r), 0)
		}
		return testfile.ID3Frame(3, id, append(body, 0, 0))
	}
	title := testfile.TextFrame(3, "TIT2", "Tag Title")
	for _, s := range taggedStreams(t) {
		if !s.own {
			continue
		}
		for name, lead := range map[string][]byte{
			"zero padding":        testfile.ID3v2(3, title, make([]byte, 64)),
			"no padding":          testfile.ID3v2(3, title),
			"junk padding":        testfile.ID3v2(3, title, bytes.Repeat([]byte{0xA5}, 64)),
			"UTF-16 frames, junk": testfile.ID3v2(3, utf16("TPE1", "Artist"), utf16("TALB", "Album"), utf16("TIT2", "Title"), bytes.Repeat([]byte{1}, 40)),
		} {
			t.Run(s.name+"/"+name, func(t *testing.T) {
				src := slices.Concat(lead, s.data)
				doc := mustParseBytes(t, src)
				if f := doc.Fields(); f.Title != "Tag Title" && f.Title != "Title" {
					t.Errorf("title %q, want the tag's", f.Title)
				}
				keepsTheStream(t, src, s.data, true)
			})
		}
	}
}

// A UTF-16 byte-order mark opens like an MPEG Layer I header, and one 320 bytes ahead of an MP3
// stream would run on to it across one unit of its own length. It agrees with no frame of the
// Layer III stream, so it starts nothing: the tag past the end of the file that holds it, junk
// behind its frames, reads its frames, as it always has.
func TestByteOrderMarkLandingOnTheStreamStartsNothing(t *testing.T) {
	audio := mp3Frames(40)
	artist := testfile.ID3Frame(3, "TPE1", []byte{1, 0xFF, 0xFE, 'T', 0, 'a', 0, 0, 0})
	tg := testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "Tag Title"), artist)
	bom := len(tg) - len(artist) + 11 // the mark, behind the frame's header and encoding byte
	junk := bytes.Repeat([]byte{1}, 320-(len(tg)-bom))
	src := slices.Concat(declaring(tg, len(junk)+len(audio)+1000), junk, audio)
	doc := mustParseBytes(t, src)
	if e := leadingEntry(t, doc); !strings.HasPrefix(e.Note, "2 frames") {
		t.Errorf("leading tag %+v, want its two frames read", e)
	}
	keepsTheStream(t, src, audio, true)
}

// A chained Ogg file whose second stream begins where the stray tag declares its end: the first
// stream, its first page holding the 30 bytes the tag's last frame runs on into, is the file's
// start, though only the second confirms the declared size. The tag reads as its header, and a
// strip, which a chained file refuses, drops neither stream.
func TestOggStreamAheadOfTheStreamAtTheDeclaredEndIsTheStart(t *testing.T) {
	ogg := readFixture(t, sampleOgg)
	chained := slices.Concat(ogg, ogg)
	tg := overrunningTag(3, 30)
	src := slices.Concat(declaring(tg, len(ogg)), chained)
	doc := mustParseBytes(t, src)
	if e := leadingEntry(t, doc); doc.Format() != wl.FormatOggVorbis || e.Size != 10 {
		t.Fatalf("format %v, leading tag %+v; want Ogg Vorbis behind the tag's 10-byte header", doc.Format(), e)
	}
	plan, err := doc.Edit().Prepare(wl.WithLegacyPolicy(wl.LegacyStrip))
	if err != nil {
		if !strings.Contains(err.Error(), "chained") {
			t.Fatalf("strip: %v, want it refused for the chain only", err)
		}
		return
	}
	if out := applyToBytes(t, src, plan); !bytes.Equal(out, chained) {
		t.Errorf("the strip wrote %d bytes, want the two streams' %d", len(out), len(chained))
	}
}

// Stale frames of the stream's own format ahead of it cannot be told from a stream that a damaged
// unit breaks, so they are read as the stream's start: MPEG frames ahead of MP3, loose, in the
// body of the tag's last frame or cut short where the stream begins; ADTS frames ahead of ADTS;
// five WavPack blocks ahead of WavPack; and, with a stream at the declared end, two MPEG frames
// the stream begins inside of, running on to it. The file reads as its format, and a save or a
// strip keeps every byte of the stream.
func TestStaleFramesOfTheStreamsOwnFormatAreItsStart(t *testing.T) {
	frames := slices.Concat(testfile.TextFrame(3, "TIT2", "Tag Title"), testfile.TextFrame(3, "TALB", "Tag Album"))
	fill := bytes.Repeat([]byte{1}, 40)
	pair := mp3Frames(2)
	mp3, aac, wv := mp3Audio(t), readFixture(t, notagsAAC), readFixture(t, sampleWV)
	var blocks []byte
	for i := range 5 {
		flags := uint32(1 | wvRate44k)
		if i == 4 {
			flags |= wvFinal
		}
		blocks = append(blocks, wvBlock(flags, 4410, make([]byte, 16))...)
	}
	stream := mp3Frames(40)
	for _, c := range []struct {
		name         string
		lead, stream []byte
		own          bool
		over         int // how far past its own bytes the tag declares, 0 for past the end
	}{
		{"MP3, two loose", testfile.ID3v2(3, frames, fill, pair, fill), mp3, true, 0},
		{"MP3, three loose", testfile.ID3v2(3, frames, fill, mp3Frames(3), fill), mp3, true, 0},
		{"MP3, in the last frame", testfile.ID3v2(3, frames, testfile.ID3Frame(3, "PRIV", slices.Concat([]byte("owner\x00"), pair)), fill), mp3, true, 0},
		{"MP3, cut short by the stream", testfile.ID3v2(3, frames, fill, pair[:len(pair)/2+14]), mp3, true, 0},
		{"ADTS, three loose", testfile.ID3v2(3, frames, fill, adtsStream(2, 3, 16), fill), aac, true, 0},
		{"WavPack, five loose", testfile.ID3v2(3, frames, fill, blocks, fill), wv, false, 0},
		{"MP3, running on to the stream at the declared end", testfile.ID3v2(3, frames, fill, pair[:len(pair)/2+14]), stream, true, 2 * 417},
	} {
		overs := map[string]int{"past the end": len(c.stream) + 1000, "overstating inside the file": len(c.stream) / 2}
		if c.over > 0 {
			overs = map[string]int{"overstating to a frame": c.over}
		}
		for name, over := range overs {
			t.Run(c.name+"/"+name, func(t *testing.T) {
				src := slices.Concat(declaring(c.lead, over), c.stream)
				doc := mustParseBytes(t, src)
				if doc.Format() != mustParseBytes(t, c.stream).Format() {
					t.Fatalf("format %v, want the stream's", doc.Format())
				}
				ed, opts := doc.Edit(), []wl.WriteOption{wl.WithVerifyEssence()}
				if c.own {
					ed.Set(tag.Artist, "Edited")
				} else {
					opts = append(opts, wl.WithLegacyPolicy(wl.LegacyStrip))
				}
				plan, err := ed.Prepare(opts...)
				if errors.Is(err, waxerr.ErrInvalidData) {
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if out := applyToBytes(t, src, plan); !bytes.Contains(out, c.stream) {
					t.Errorf("the save took bytes of the stream; leading tag %+v", leadingEntry(t, doc))
				}
			})
		}
	}
}

// The stream the resolution of a tag of a wrong size found is the one detection takes, not a sync
// in the body of a frame it passed over: an MPEG frame pair in a PRIV ahead of a frame that runs on
// into a FLAC or WavPack stream leaves the file that stream.
func TestDetectionTakesTheStreamTheResolutionFound(t *testing.T) {
	frames := slices.Concat(testfile.TextFrame(3, "TIT2", "Tag Title"),
		testfile.ID3Frame(3, "PRIV", slices.Concat([]byte("owner\x00"), mp3Frames(2))),
		[]byte("TALB"), testfile.BE32(10+100), []byte{0, 0}, []byte("\x00Tag Album"))
	for _, s := range taggedStreams(t) {
		if s.name != "FLAC" && s.name != "WavPack" && s.name != "MP3" {
			continue
		}
		for name, over := range map[string]int{"past the end": len(s.data) + 1000, "overstating inside the file": len(s.data) / 2} {
			t.Run(s.name+"/"+name, func(t *testing.T) {
				keepsTheStream(t, slices.Concat(declaring(testfile.ID3v2(3, frames), over), s.data), s.data, s.own)
			})
		}
	}
}

// A v2.4 tag that reads two ways no structure tells apart (its last frame 128 bytes or more, bytes
// no frame holds behind it, neither walk ending where anything begins) cannot be rewritten without
// perhaps writing one of its frames cut short or run on: an edit is refused, the tag kept as it is.
// It does not matter which way the sizes were written.
func TestTagReadingTwoWaysRefusesAnEdit(t *testing.T) {
	long := strings.Repeat("c", 300)
	title := testfile.TextFrame(4, "TIT2", "Tag Title")
	plain := testfile.ID3v2(4, title, slices.Concat([]byte("COMM"), testfile.BE32(5+len(long)), []byte{0, 0}, []byte("\x00eng\x00"), []byte(long)))
	safe := testfile.ID3v2(4, title, testfile.ID3Frame(4, "COMM", append([]byte("\x00eng\x00"), strings.Repeat("c", 200)...)))
	stale := bytes.Repeat([]byte("stale tag bytes "), 30)
	audio := mp3Audio(t)
	for tagName, tagBytes := range map[string][]byte{"plain sizes": plain, "sync-safe sizes": safe} {
		for name, over := range map[string]int{"past the end": len(audio) + 1000, "overstating inside the file": len(audio) / 2} {
			t.Run(tagName+"/"+name, func(t *testing.T) {
				src := slices.Concat(declaring(tagBytes, over), stale, audio)
				doc := mustParseBytes(t, src)
				if !essenceOf(t, src).Equal(essenceOf(t, audio)) {
					t.Error("the digest differs from the clean file's")
				}
				if _, err := doc.Edit().Set(tag.Artist, "Edited").Prepare(); !errors.Is(err, waxerr.ErrInvalidData) || !strings.Contains(err.Error(), "two ways") {
					t.Errorf("edit: err = %v, want it refused as invalid data, the sizes reading two ways", err)
				}
			})
		}
	}
}

// A v2.4 tag in a WAV chunk that ends a few bytes into the tag's own footer, its size true, reads as
// its frames and padding: the cut footer is no footer, and nothing of the tag is unread.
func TestChunkCutInsideItsFooterReadsItsPadding(t *testing.T) {
	title := testfile.TextFrame(4, "TIT2", "Wav Title")
	footer := []byte{'3', 'D', 'I', 4, 0, 0x10, 0, 0, 0, 0}
	for _, keep := range []int{3, 7} {
		t.Run(fmt.Sprintf("%d footer bytes", keep), func(t *testing.T) {
			tg := slices.Concat(testfile.ID3v2(4, title), make([]byte, 30), footer)
			tg[5] = 0x10
			copy(tg[6:10], testfile.Syncsafe(len(title)+30))
			doc := mustParseBytes(t, testfile.WAV(testfile.WAVFmtPCM(), testfile.WAVData(400), wavID3(tg[:len(tg)-10+keep])))
			if doc.Fields().Title != "Wav Title" || doc.Padding() != 30 || hasWarning(doc, wl.WarnMalformedTagEntry) {
				t.Errorf("title %q, padding %d, warnings %v; want the frames and their padding read", doc.Fields().Title, doc.Padding(), doc.Warnings())
			}
			plan, err := doc.Edit().Set(tag.Artist, "Edited").Prepare()
			if err != nil {
				t.Fatal(err)
			}
			if planWarns(t, plan, wl.WarnMalformedTagEntryDropped) {
				t.Errorf("plan warnings %v, want nothing dropped", plan.Report().Warnings)
			}
		})
	}
}

// A leading tag of more frames than the element cap cannot be walked to their end. A stray one is
// still no reason to refuse the stream behind it: its size is judged as that of a tag whose frames
// the walk cannot step over, so the stream reads as itself, its digest the clean file's. A tag the
// format owns is refused, as a parse of its frames is.
func TestLeadingTagOverTheElementCap(t *testing.T) {
	var frames [][]byte
	for i := range 150 {
		frames = append(frames, testfile.TextFrame(3, "TXXX", fmt.Sprint(i)))
	}
	tagged := testfile.ID3v2(3, frames...)
	capped := wl.WithLimits(wl.Limits{MaxElements: 100})
	for _, s := range taggedStreams(t) {
		clean := mustParseBytes(t, s.data)
		essence := essenceOf(t, s.data)
		for _, shape := range []struct {
			name string
			src  []byte
		}{
			{"a true size, then a gap", slices.Concat(tagged, make([]byte, 4), s.data)},
			{"a size past the end", slices.Concat(declaring(tagged, len(s.data)+1000), s.data)},
			{"a size overstating into the stream", slices.Concat(declaring(tagged, 300), s.data)},
		} {
			t.Run(s.name+"/"+shape.name, func(t *testing.T) {
				doc, err := wl.Parse(context.Background(), wl.BytesSource(shape.src), capped)
				if s.own {
					if !errors.Is(err, waxerr.ErrSizeTooLarge) {
						t.Fatalf("parse error %v, want ErrSizeTooLarge for a tag of the format's own over the cap", err)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if doc.Format() != clean.Format() || !reflect.DeepEqual(doc.Properties(), clean.Properties()) {
					t.Fatalf("format %v, properties %+v; want the clean file's %v, %+v", doc.Format(), doc.Properties(), clean.Format(), clean.Properties())
				}
				d, err := doc.HashAudioEssence(context.Background(), wl.WithHashSource(wl.BytesSource(shape.src)))
				if err != nil || !d.Equal(essence) {
					t.Errorf("digest %v (%v), want the clean file's", d, err)
				}
			})
		}
	}
}

// lintFixPrepare prepares the fix lint plans for doc, as lint --fix does.
func lintFixPrepare(doc *wl.Document) (*wl.Plan, error) {
	fix := doc.PlanLintFix()
	return doc.Edit().Apply(fix.Patch).Prepare(fix.Options...)
}

// A file every rewrite of which is refused is read-only, the refusal its reason, and lint marks
// none of its findings fixable: an MP3 or ADTS whose leading tag's sizes read two ways, or whose
// stream a rewrite would leave where detection does not find it. A WavPack whose legacy strip
// would drop a damaged block of the stream holds that block in bytes the stray tag owns as content
// of its own, a value under a key the tags hold or leading bytes, so lint leaves the strip out of
// the fix, which still removes the transcoder stamp.
func TestLintFixesNothingAWriteRefuses(t *testing.T) {
	long := strings.Repeat("c", 300)
	stamp := testfile.TextFrame(4, "TSSE", "Lavf58.76.100")
	twoWays := testfile.ID3v2(4, testfile.TextFrame(4, "TIT2", "Tag Title"), stamp,
		slices.Concat([]byte("COMM"), testfile.BE32(5+len(long)), []byte{0, 0}, []byte("\x00eng\x00"), []byte(long)))
	stale := bytes.Repeat([]byte("stale tag bytes "), 30)
	far := bytes.Repeat([]byte{0x01}, core.ResyncWindow+1500)
	mp3, adts := mp3Audio(t), readFixture(t, notagsAAC)
	for name, c := range map[string]struct {
		src    []byte
		reason string
	}{
		"MP3, sizes read two ways":  {slices.Concat(declaring(twoWays, len(mp3)+1000), stale, mp3), "two ways"},
		"ADTS, sizes read two ways": {slices.Concat(declaring(twoWays, len(adts)+1000), stale, adts), "two ways"},
		"MP3, a stream moved":       {slices.Concat(declaring(testfile.ID3v2(3, testfile.TextFrame(3, "TSSE", "Lavf58.76.100")), len(far)+len(mp3)+1000), far, mp3), "not be found"},
	} {
		t.Run(name, func(t *testing.T) {
			doc := mustParseBytes(t, c.src)
			caps := doc.Capabilities()
			if !caps.ReadOnly || caps.ReadOnlyReason() == nil || !strings.Contains(caps.ReadOnlyReason().Error(), c.reason) {
				t.Errorf("read-only %v, reason %v; want read-only for the refusal naming %q", caps.ReadOnly, caps.ReadOnlyReason(), c.reason)
			}
			fs := doc.Lint()
			if !slices.ContainsFunc(fs, func(f wl.Finding) bool { return f.Code == "inherited-encoder" }) {
				t.Fatalf("findings %+v, want the transcoder stamp found", fs)
			}
			for _, f := range fs {
				if f.Fixable {
					t.Errorf("finding %s is fixable on a file no rewrite of which is planned", f.Code)
				}
			}
			if _, err := lintFixPrepare(doc); !errors.Is(err, waxerr.ErrInvalidData) || !strings.Contains(err.Error(), c.reason) {
				t.Errorf("fix: err = %v, want the refusal", err)
			}
		})
	}

	t.Run("WavPack, a damaged block in the bytes a strip drops", func(t *testing.T) {
		wv := readFixture(t, sampleWV)
		copy(wv[unitStarts("WavPack", wv)[0]:], "xxxx")
		f := mustParseBytes(t, readFixture(t, sampleWV)).Fields()
		// The album's frame runs on into the block, its value ending at a NUL ahead of it.
		album := slices.Concat([]byte("\x00"), []byte(f.Album), []byte{0})
		tg := testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", f.Title), slices.Concat([]byte("TALB"), testfile.BE32(len(album)+30), []byte{0, 0}, album))
		src := slices.Concat(declaring(tg, len(wv)+1000), wv)
		doc := mustParseBytes(t, src)
		if _, err := doc.Edit().Prepare(wl.WithLegacyPolicy(wl.LegacyStrip)); !errors.Is(err, waxerr.ErrInvalidData) {
			t.Fatalf("strip: err = %v, want it refused", err)
		}
		fixable := map[string]bool{}
		for _, f := range doc.Lint() {
			fixable[f.Code] = f.Fixable
		}
		if fix, ok := fixable["stray-leading-id3"]; !ok || fix || !fixable["inherited-encoder"] {
			t.Errorf("fixable %v, want the stray tag found and unfixable and the stamp fixable", fixable)
		}
		plan, err := lintFixPrepare(doc)
		if err != nil {
			t.Fatal(err)
		}
		re := mustParseBytes(t, applyToBytes(t, src, plan))
		if hasWarning(re, wl.WarnInheritedEncoder) || !hasWarning(re, wl.WarnStrayLeadingID3) {
			t.Errorf("after the fix: warnings %v, want the stamp gone and the stray tag kept", re.Warnings())
		}
	})
}

// Every tag of a chain whose declared size is not believed is reported, whatever stream follows:
// a second tag ahead of a stray stream as one ahead of an MP3, read to its frames' end or as its
// header alone.
func TestEveryChainedTagOfAWrongSizeIsReported(t *testing.T) {
	first := testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "Tag Title"))
	for _, s := range taggedStreams(t) {
		for _, c := range []struct {
			name   string
			second []byte
			over   int
		}{
			{"overstating into the stream", testfile.ID3v2(3, testfile.TextFrame(3, "TALB", "Tag Album")), 300},
			{"of a version no tag has", testfile.ID3v2(9, testfile.TextFrame(3, "TALB", "Tag Album")), len(s.data) + 1000},
		} {
			t.Run(s.name+"/"+c.name, func(t *testing.T) {
				doc := mustParseBytes(t, slices.Concat(first, declaring(c.second, c.over), s.data))
				declares := fmt.Sprintf("declares %d bytes", len(c.second)+c.over)
				if !slices.ContainsFunc(doc.Warnings(), func(w wl.Warning) bool { return strings.Contains(w.Message, declares) }) {
					t.Errorf("warnings %v, want the second tag's size reported (%s)", doc.Warnings(), declares)
				}
			})
		}
	}
}

// A parse walks the stream behind a tag whose declared size is in doubt once: the parser takes the
// chain detection resolved, where each resolved it. 4 MiB of MPEG frames behind a tag past the end
// of the file take 68 reads to resolve the chain alone, and the parse, which estimates their
// length, 80, where it took 148.
func TestParseResolvesTheLeadingChainOnce(t *testing.T) {
	frame := make([]byte, 417)
	copy(frame, []byte{0xFF, 0xFB, 0x90, 0x00})
	for i := 4; i < len(frame); i++ {
		frame[i] = byte(i*7 + 1)
	}
	stream := bytes.Repeat(frame, (4<<20)/len(frame))
	src := slices.Concat(declaring(testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "Tag Title")), len(stream)+1000), stream)
	walk := &countingSource{ReaderAtSized: core.BytesSource(src)}
	if _, err := core.ResolveLeading(walk, id3.Leading(bits.DefaultLimits), src[:10]); err != nil {
		t.Fatal(err)
	}
	parse := &countingSource{ReaderAtSized: core.BytesSource(src)}
	if _, err := wl.Parse(context.Background(), parse); err != nil {
		t.Fatal(err)
	}
	if parse.reads >= walk.reads*3/2 {
		t.Errorf("the parse made %d reads, the chain's resolution alone %d; want it resolved once", parse.reads, walk.reads)
	}
}

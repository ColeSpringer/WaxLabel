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
	"time"

	wl "github.com/colespringer/waxlabel"
	"github.com/colespringer/waxlabel/internal/bits"
	"github.com/colespringer/waxlabel/internal/core"
	"github.com/colespringer/waxlabel/internal/id3"
	"github.com/colespringer/waxlabel/internal/mp3"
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
// and padding do, which is reported; an edit keeps the digest and the tag's frames, writing its
// size true, a stray tag otherwise byte for byte; and a legacy strip removes a stray tag and
// nothing else.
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
				if !bytes.HasPrefix(edited, shape.tag) || leadingEntry(t, re) != leadingEntry(t, doc) || hasWarning(re, wl.WarnMalformedTagEntry) {
					t.Errorf("after the edit the leading tag reads %+v, warnings %v; want it kept as %+v, its size true", leadingEntry(t, re), re.Warnings(), leadingEntry(t, doc))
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

// A stray tag that declares more than the file holds is written with the size it is read to, so an
// edit that grows the file past the size it declared leaves it reading as it did, whether its
// frames end at the stream, ahead of it, or one of them runs on into it and the tag is its header
// alone; only the declared size is no longer reported. A legacy strip of the grown file still takes
// no audio.
func TestStrayTagPastTheEndIsWrittenWithItsTrueSize(t *testing.T) {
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
				read := leadingEntry(t, doc).Size
				if len(grown) < len(src)+past || !bytes.HasPrefix(grown, trueSized(lead, read)) {
					t.Fatalf("the edit wrote %d bytes from %d, want past the declared %d and the tag kept with its %d bytes declared",
						len(grown), len(src), len(src)+past, read)
				}
				re := mustParseBytes(t, grown)
				if re.Format() != doc.Format() || !reflect.DeepEqual(re.Properties(), doc.Properties()) || !essenceOf(t, grown).Equal(essenceOf(t, s.data)) {
					t.Errorf("grown: format %v, properties %+v; want %v, %+v and the clean digest", re.Format(), re.Properties(), doc.Format(), doc.Properties())
				}
				if leadingEntry(t, re) != leadingEntry(t, doc) {
					t.Errorf("grown: leading tag %+v, want %+v", leadingEntry(t, re), leadingEntry(t, doc))
				}
				for _, code := range []wl.WarningCode{wl.WarnStrayLeadingID3, wl.WarnLeadingBytes} {
					if got, want := countWarning(re.Warnings(), code), countWarning(doc.Warnings(), code); got != want || code == wl.WarnStrayLeadingID3 && got != 1 {
						t.Errorf("grown: %d %s warning(s), want %d as before: %v", got, code, want, re.Warnings())
					}
				}
				if slices.ContainsFunc(re.Warnings(), func(w wl.Warning) bool { return strings.Contains(w.Message, "bytes but") }) {
					t.Errorf("grown: warnings %v, want the declared size no longer reported", re.Warnings())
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
// stream inside what it declares, is then read up to that frame, whose header and the rest are
// bytes ahead of the stream, and the read says so: an edit of the MP3 or ADTS keeps the tag's
// version and its frames ahead of that one, creating no tag and dropping none, and every byte from
// that frame on; one of the WavPack or FLAC file writes the tag declaring what it is read to and
// keeps the rest; and a legacy strip of either takes the tag up to that frame and what follows as
// leading bytes, no audio with it. Tags of v2.2, v2.3 and v2.4 read alike.
func TestFrameRunningIntoTheStreamEndsTheTagAheadOfIt(t *testing.T) {
	for _, major := range []byte{2, 3, 4} {
		// The last frame declares 100 bytes more than it holds; the title frame ahead of it is 16
		// bytes in v2.2, 20 in the others.
		tagBytes, kept := overrunningTag(major, 100), 30
		if major == 2 {
			kept = 26
		}
		for _, s := range taggedStreams(t) {
			if s.name != "WavPack" && s.name != "FLAC" && s.name != "MP3" && s.name != "ADTS" {
				continue
			}
			for name, over := range map[string]int{"past the end": len(s.data) + 1000, "overstating inside the file": len(s.data) / 2} {
				t.Run(fmt.Sprintf("v2.%d/%s/%s", major, s.name, name), func(t *testing.T) {
					lead := declaring(tagBytes, over)
					src := slices.Concat(lead, s.data)
					doc := mustParseBytes(t, src)
					if doc.Format() != mustParseBytes(t, s.data).Format() || !essenceOf(t, src).Equal(essenceOf(t, s.data)) {
						t.Fatalf("format %v, want the stream read with the clean digest", doc.Format())
					}
					runsOn := slices.ContainsFunc(doc.Warnings(), func(w wl.Warning) bool {
						return w.Code == wl.WarnMalformedTagEntry && strings.Contains(w.Message, "run on into the audio stream")
					})
					if e := leadingEntry(t, doc); e.Size != kept || !runsOn || !hasWarning(doc, wl.WarnLeadingBytes) {
						t.Errorf("leading tag %+v, warnings %v; want its %d bytes ahead of the frame running on, reported, and bytes ahead of the stream", e, doc.Warnings(), kept)
					}
					title := doc.Fields().Title == "Tag Title"
					if !s.own {
						title = slices.ContainsFunc(doc.Families(), func(f wl.FamilyValue) bool {
							return f.Family == wl.FamilyID3v2 && f.Legacy && f.Key == tag.Title && slices.Equal(f.Values, []string{"Tag Title"})
						})
					}
					if !title {
						t.Errorf("title %q, families %+v; want the tag's title read", doc.Fields().Title, doc.Families())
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
						re := mustParseBytes(t, edited)
						if !bytes.HasSuffix(edited, src[kept:]) || re.Fields().Title != "Tag Title" || int(edited[3]) != max(int(major), 3) {
							t.Errorf("after the edit: title %q, version %d; want the tag's frames and version kept and every byte from the frame running on", re.Fields().Title, edited[3])
						}
						if planWarns(t, plan, wl.WarnMalformedTagEntryDropped) || slices.ContainsFunc(plan.Report().Operations, func(op string) bool { return strings.Contains(op, "tag creation") }) {
							t.Errorf("operations %v, warnings %v; want the tag rewritten, not created anew over one ignored", plan.Report().Operations, plan.Report().Warnings)
						}
						return
					}
					if !bytes.HasPrefix(edited, trueSized(lead, kept)) {
						t.Errorf("the edit did not keep the stray tag declaring its %d bytes and the bytes behind it", kept)
					}
					plan, err = doc.Edit().Prepare(wl.WithLegacyPolicy(wl.LegacyStrip), wl.WithVerifyEssence())
					if err != nil {
						t.Fatal(err)
					}
					op := fmt.Sprintf("leading ID3v2 strip (%d bytes + %d leading bytes)", kept, len(lead)-kept)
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
}

// A tag whose frames run on into the stream stays its 10-byte header where no frame lies ahead of
// the one running on, and where its two readings of v2.4 sizes part ahead of that frame: a PRIV
// written with a plain size of 300, which reads 172 sync-safe, where its body holds a TALB header
// running on to where it ends, so both readings step on to the TPE1 behind it, which runs on.
func TestTagWhoseFirstOrPartedFrameRunsOnStaysItsHeader(t *testing.T) {
	alone := testfile.ID3v2(3, slices.Concat([]byte("TALB"), testfile.BE32(10+100), []byte{0, 0}, []byte("\x00Tag Album")))
	parted := slices.Concat(bytes.Repeat([]byte{0xAB}, 172), []byte("TALB"), testfile.Syncsafe(118), []byte{0, 0}, bytes.Repeat([]byte{0xAB}, 118))
	twoWays := testfile.ID3v2(4, testfile.TextFrame(4, "TIT2", "Tag Title"), slices.Concat([]byte("PRIV"), testfile.BE32(300), []byte{0, 0}, parted),
		slices.Concat([]byte("TPE1"), testfile.Syncsafe(10+100), []byte{0, 0}, []byte("\x00Tag Album")))
	for _, s := range taggedStreams(t) {
		if s.name != "FLAC" && s.name != "MP3" {
			continue
		}
		for name, tagBytes := range map[string][]byte{"its first frame running on": alone, "readings parting ahead of the frame running on": twoWays} {
			for shape, over := range map[string]int{"past the end": len(s.data) + 1000, "overstating inside the file": len(s.data) / 2} {
				t.Run(s.name+"/"+name+"/"+shape, func(t *testing.T) {
					src := slices.Concat(declaring(tagBytes, over), s.data)
					doc := mustParseBytes(t, src)
					if e := leadingEntry(t, doc); e.Size != 10 || !essenceOf(t, src).Equal(essenceOf(t, s.data)) {
						t.Errorf("leading tag %+v; want its header alone and the clean digest", e)
					}
				})
			}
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
				if !bytes.HasPrefix(edited, trueSized(src[:len(lead)+len(junk)], len(lead))) {
					t.Error("the edit did not keep the stray tag, its size true, and the bytes behind it")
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
// running on into the stream, the tag ends where that frame begins, the cover in it, the file reads
// as itself, and an edit keeps the cover and the 20 bytes of that frame ahead of the stream. The file
// whose frames end over a window ahead of the stream reads as itself too; behind a tag of a true size
// those bytes would leave the stream past where detection looks, so an edit holds them in a GEOB
// frame of the tag, the file's own or a stray one.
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
			t.Run(s.name+"/a frame running into the stream/"+name, func(t *testing.T) {
				kept := 10 + len(title) + len(cover)
				lead := declaring(testfile.ID3v2(3, title, cover, []byte("TALB"), testfile.BE32(10+100), []byte{0, 0}, []byte("\x00Tag Album")), over)
				src := slices.Concat(lead, s.data)
				doc := mustParseBytes(t, src)
				if e := leadingEntry(t, doc); doc.Format() != clean.Format() || e.Size != kept || !essenceOf(t, src).Equal(essenceOf(t, s.data)) {
					t.Fatalf("format %v, leading tag %+v; want %v read with the clean digest, the tag its %d bytes ahead of the TALB", doc.Format(), e, clean.Format(), kept)
				}
				plan, err := doc.Edit().Set(tag.Album, "Edited").Prepare(wl.WithVerifyEssence())
				if err != nil {
					t.Fatal(err)
				}
				edited := applyToBytes(t, src, plan)
				if pics := mustParseBytes(t, edited).Pictures(); s.own && (len(pics) != 1 || !bytes.HasSuffix(edited, src[kept:])) {
					t.Errorf("%d pictures; want the cover kept and every byte from the TALB on", len(pics))
				}
				if !s.own && !bytes.HasPrefix(edited, trueSized(lead, kept)) {
					t.Errorf("the edit did not keep the stray tag declaring its %d bytes and the bytes behind it", kept)
				}
			})
			t.Run(s.name+"/bytes over the window before it/"+name, func(t *testing.T) {
				junk := bytes.Repeat([]byte{0xA5}, 70<<10)
				src := slices.Concat(declaring(testfile.ID3v2(3, title), over+len(junk)), junk, s.data)
				if s.own {
					editsWithTheBytesInAFrame(t, src, s.data)
					return
				}
				strayHoldsTheBytesInAFrame(t, src, s.data, testfile.ID3v2(3, title, keptFrame(3, junk)), len(junk))
			})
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

// A free-format stream's first frame, its second header damaged, shows its length only in the
// frames behind that one, as far as five frames on: the search holds that span of a unit wherever
// a window of it ends, so the frame is the stream's start however far short of the end of the
// first window behind the tag's header it lies, up to a span. The stream is of 5760-byte frames at
// 8 kHz, behind bytes no frame holds, a frame of an unknown ID running on from the tag's header into
// it and the tag declaring its end on its fourth frame. The answer can change only where a frame's
// header, its 64-byte head or its span crosses the end of a window the search reads from the tag's
// header on, half a window apart: those offsets are tried and 64 either side, and every 97th between.
func TestFreeFormatStreamStartDoesNotDependOnAWindowEnd(t *testing.T) {
	const frame = 5760
	stream := mp3Free8k(6)
	copy(stream[frame:], []byte{1, 2, 3, 4})
	span := (mp3.Codec{}).UnitSpan(stream)
	offsets := map[int]bool{}
	for d := 64; d <= span; d += 97 {
		offsets[d] = true
	}
	for j := range 6 {
		for _, reach := range []int{4, 64, span} {
			for _, end := range []int{0, core.ResyncWindow / 2} {
				for d := max(64, frame*j+reach-end-64); d <= min(span, frame*j+reach-end+64); d++ {
					offsets[d] = true
				}
			}
		}
	}
	runsOn := slices.Concat([]byte("ZZZZ"), testfile.BE32(1<<20), []byte{0, 0})
	for d := range offsets {
		at := 10 + core.ResyncWindow - d
		region := slices.Concat(runsOn, bytes.Repeat([]byte{0xA5}, at-10-len(runsOn)))
		lead := declaring(slices.Concat([]byte{'I', 'D', '3', 3, 0, 0}, testfile.Syncsafe(len(region)), region), 3*frame)
		src := slices.Concat(lead, stream)
		chain, err := core.ResolveLeading(core.BytesSource(src), id3.Leading(bits.DefaultLimits), src[:10])
		if err != nil {
			t.Fatal(err)
		}
		if got, ok, err := chain.StreamStart(core.BytesSource(src), mp3.Codec{}); err != nil || !ok || got != int64(at) || chain.Tags[0].Len != 10 {
			t.Fatalf("the stream %d bytes short of the window's end: found at %d (%v, %v), tag %+v; want %d, the tag its 10 bytes", d, got, ok, err, chain.Tags[0], at)
		}
	}
}

// A frame whose size takes in whole audio frames ends on a frame of the stream, where a stream
// would be confirmed. The stream starts ahead of that, inside the frame, so the tag ends where that
// frame begins, its title kept, and the audio it claims stays audio.
func TestFrameTakingInWholeAudioFramesEndsTheTagAheadOfIt(t *testing.T) {
	audio := mp3Frames(8) // 417 bytes each
	for _, major := range []byte{3, 4} {
		size := testfile.BE32(2 * 417)
		if major == 4 {
			size = testfile.Syncsafe(2 * 417)
		}
		t.Run(fmt.Sprintf("v2.%d", major), func(t *testing.T) {
			lead := declaring(testfile.ID3v2(major, testfile.TextFrame(major, "TIT2", "Tag Title"), []byte("PRIV"), size, []byte{0, 0}), len(audio)+1000)
			src := slices.Concat(lead, audio)
			doc := mustParseBytes(t, src)
			if e := leadingEntry(t, doc); e.Size != 30 || doc.Fields().Title != "Tag Title" || !essenceOf(t, src).Equal(essenceOf(t, audio)) {
				t.Errorf("leading tag %+v, title %q; want its 30 bytes ahead of the PRIV, its title and the clean digest", e, doc.Fields().Title)
			}
			plan, err := doc.Edit().Set(tag.Album, "Edited").Prepare(wl.WithVerifyEssence())
			if err != nil {
				t.Fatal(err)
			}
			if edited := applyToBytes(t, src, plan); !bytes.HasSuffix(edited, src[30:]) || mustParseBytes(t, edited).Fields().Title != "Tag Title" {
				t.Error("the edit did not keep the title and every byte from the PRIV on")
			}
		})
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
//
// Asking whether units are what is left of a stream that a tag writer moved costs a constant per
// byte walked: runs of frame pairs, each asked of seven times, each time of twice the bytes, 2 MiB
// in about 16 ms and 32 MiB in about 186 ms, 12 times; searching the rest of the file each time,
// quadratic, took 360 ms and 106 s, 295 times. The bound is 40 times. Asked at every frame where
// frames chain on, not of twice the bytes, 32 MiB took 1.35 s, two and a half times the 32 MiB of
// frame headers, where it takes about 0.4 times them, and about as long under the race detector.
// The bound is twice the headers' time.
//
// Telling a copy the stream holds again once by the units it holds costs a constant per byte too:
// runs of 16 frames no two alike, 12,000 bytes no frame holds and the same 16 frames, of two
// configurations by turns, each copy's units counted, 2 MiB in about 21 ms and 32 MiB in about
// 322 ms, 15 times; counting the units of the rest of the file each time, quadratic, took 395 ms
// and 100 s, 253 times. The bound is 40 times.
//
// So does finding, by their units, copies that recur further behind than three times their length:
// runs of four frames no two alike, 12,000 bytes no frame holds and the same four frames, 1 MiB in
// about 19 ms and 16 MiB in about 310 ms, 16 times; asking each of the rest of the file, quadratic,
// took 1.0 s for 2 MiB and 16.6 s for 8 MiB, 16 times for four times the bytes. The bound is 40 times.
// Copies that recur further behind than a window, 70 KiB no frame holds between them, are found and
// asked of each likewise: 1 MiB in about 21 ms and 16 MiB in about 330 ms, 16 times; asking each of
// the rest of the file took 78 ms and 15.5 s, 199 times. Copies back to back ahead of the stream,
// each recurring behind all of them, start walks that each run on to where theirs recurs; the asks of
// such copies, bounded by the bytes ahead of the stream, keep them to 1 MiB in about 1.6 ms and 16
// MiB in about 29 ms, 18 times, where asking of every copy took 90 ms and 28.8 s, 322 times.
//
// Asked of runs of units of more than 16 KiB, it reads them apart from the search's window, still
// once a run: runs of three 12 KiB WavPack blocks, a break behind the second, each asked of once,
// 2 MiB in about 5 ms and 32 MiB in about 78 ms, 15 times; reading the rest of the file each time,
// quadratic, took 6.5 ms and 1.7 s, 255 times. The bound is 40 times.
//
// The body of a unit that holds units of its format which do not agree with it is stepped over
// once: 16 MiB of WavPack block headers back to back, each holding all later ones, in about 10 ms;
// stepping into each body sync by sync, quadratic, took 1.1 s for 128 KiB and 67 s for 1 MiB, four
// times a doubling. The bound is the time of the 32 MiB of frame headers, about 70 times the first.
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
	// Runs of 110 frame pairs, no two frames alike, so no run repeats what it holds, each passed over
	// at the ADTS frame pair behind it.
	runs := func(region int) []byte {
		adts := bytes.Repeat([]byte{0xFF, 0xF1, 0x50, 0x80, 0x00, 0xFF, 0xFC}, 2)
		var out []byte
		for i := 0; len(out) < region; {
			for range 110 {
				at := len(out)
				out = append(append(append(out, frame...), frame[:4]...), 0)
				out[at+4], out[at+5], out[at+6], out[at+7] = byte(i>>21)&0x7F, byte(i>>14)&0x7F, byte(i>>7)&0x7F, byte(i)&0x7F
				i++
			}
			out = append(out, adts...)
		}
		return slices.Concat(declaring(tg, len(out)+1000), out)
	}
	runsSmall, runsLarge := search(runs(2<<20)), search(runs(32<<20))
	if runsLarge > 40*runsSmall {
		t.Errorf("2 MiB of runs that repeat nothing searched in %s, 32 MiB in %s, %.1f times; want the repeat asked of each run at a constant per byte", runsSmall, runsLarge, float64(runsLarge)/float64(runsSmall))
	}
	if runsLarge > 2*large {
		t.Errorf("32 MiB of runs that repeat nothing searched in %s, 32 MiB of frame headers in %s; want the repeat asked again only of twice the bytes", runsLarge, large)
	}
	// Runs of three WavPack blocks, no two alike, seven bytes no block holds behind the second, which
	// the third agrees with, each passed over at the ADTS frame pair behind it.
	blockRuns := func(region int) []byte {
		adts := bytes.Repeat([]byte{0xFF, 0xF1, 0x50, 0x80, 0x00, 0xFF, 0xFC}, 2)
		var out []byte
		for i := 0; len(out) < region; i++ {
			for k := range 3 {
				body := make([]byte, 12<<10)
				for j := range body {
					body[j] = byte(j*7 + k + i*3)
				}
				binary.LittleEndian.PutUint32(body, uint32(i))
				if out = append(out, wvGroupBlock(1|wvRate44k|wvInitial|wvFinal, 0xFFFFFFFF, uint32(k*4410), 4410, body)...); k == 1 {
					out = append(out, "JUNKJUN"...)
				}
			}
			out = append(out, adts...)
		}
		return slices.Concat(declaring(tg, len(out)+1000), out)
	}
	if small, large := search(blockRuns(2<<20)), search(blockRuns(32<<20)); large > 40*small {
		t.Errorf("2 MiB of runs of blocks that repeat nothing searched in %s, 32 MiB in %s, %.1f times; want the repeat asked of each run at a constant per byte", small, large, float64(large)/float64(small))
	}
	// Copies the stream holds again once, each a run of frames no two alike, gap bytes no frame holds
	// and the same frames, of two configurations by turns, so that each is asked of and the units of
	// its copy counted.
	copies := func(region, frames, gap int) []byte {
		var out []byte
		id := 0
		for i := 0; len(out) < region; i++ {
			hdr, n := []byte{0xFF, 0xFB, 0x90, 0x00}, 417
			if i%2 == 1 {
				hdr, n = []byte{0xFF, 0xFB, 0x94, 0x00}, 384
			}
			var x []byte
			for range frames {
				f := slices.Concat(hdr, make([]byte, n-4))
				for k := 4; k+2 < len(f); k += 8 {
					f[k], f[k+1], f[k+2] = byte(id), byte(id>>8), byte(id>>16)
				}
				x, id = append(x, f...), id+1
			}
			out = append(append(append(out, x...), make([]byte, gap)...), x...)
		}
		return slices.Concat(declaring(tg, len(out)+1000), out)
	}
	if small, large := search(copies(2<<20, 16, 12000)), search(copies(32<<20, 16, 12000)); large > 40*small {
		t.Errorf("2 MiB of copies the stream holds again searched in %s, 32 MiB in %s, %.1f times; want their units counted at a constant per byte", small, large, float64(large)/float64(small))
	}
	// Copies of four frames, which recur further behind than three times their length, so that each
	// is found by its units and asked of once.
	if small, large := search(copies(1<<20, 4, 12000)), search(copies(16<<20, 4, 12000)); large > 40*small {
		t.Errorf("1 MiB of copies the stream holds again far behind searched in %s, 16 MiB in %s, %.1f times; want each asked of once, at a constant per byte", small, large, float64(large)/float64(small))
	}
	// Copies of four frames that recur further behind than a window, each found by its units and
	// asked of once.
	if small, large := search(copies(1<<20, 4, 70<<10)), search(copies(16<<20, 4, 70<<10)); large > 40*small {
		t.Errorf("1 MiB of copies the stream holds again more than a window behind searched in %s, 16 MiB in %s, %.1f times; want each asked of once, at a constant per byte", small, large, float64(large)/float64(small))
	}
	// Copies of four frames each of the stream's stretches eight frames apart, back to back ahead of it,
	// so that each recurs as far behind as the copies run: each is a walk's start, and each walk runs on
	// to where its copy recurs.
	backToBack := func(region int) []byte {
		var stream []byte
		for i := range region / 2 / 417 {
			f := slices.Concat([]byte{0xFF, 0xFB, 0x90, 0x00}, make([]byte, 413))
			for k := 4; k+2 < len(f); k += 8 {
				f[k], f[k+1], f[k+2] = byte(i), byte(i>>8), byte(i>>16)
			}
			stream = append(stream, f...)
		}
		var out []byte
		for at := 0; at+4*417 <= len(stream); at += 8 * 417 {
			out = append(out, stream[at:at+4*417]...)
		}
		return slices.Concat(declaring(tg, len(out)+len(stream)+1000), out, stream)
	}
	if small, large := search(backToBack(1<<20)), search(backToBack(16<<20)); large > 40*small {
		t.Errorf("1 MiB of copies back to back, each recurring behind all of them, searched in %s, 16 MiB in %s, %.1f times; want the reads bounded by the bytes ahead of the stream", small, large, float64(large)/float64(small))
	}
	// WavPack block headers back to back, all at index 0, each a whole sample group whose length runs
	// past all of them, an ADTS frame pair right behind them, then zeros: each holds every later one
	// in its body, none of which agrees with it.
	const n = (16 << 20) / 32
	block := wvBlock(1|wvRate44k|wvInitial|wvFinal, 4410, nil)
	binary.LittleEndian.PutUint32(block[4:8], uint32(n*32+8))
	blocks := slices.Concat(bytes.Repeat(block, n), bytes.Repeat([]byte{0xFF, 0xF1, 0x50, 0x80, 0x00, 0xFF, 0xFC}, 2), make([]byte, n*32+64))
	if d := search(slices.Concat(declaring(tg, len(blocks)+1000), blocks)); d > large {
		t.Errorf("16 MiB of block headers each holding the rest searched in %s, 32 MiB of frame headers in %s; want a block's body stepped over once", d, large)
	}
}

// A search for where an Ogg stream ahead of the stream ends checksums a bounded number of the pages
// that could end it: a stray tag whose bytes behind its frames hold copies of notags.ogg's first page
// 48 KiB apart, each followed by 16 KiB of page headers ending a stream of its serial number, one
// every 32 bytes, none of whose checksums holds, notags.ogg at the tag's true size, is searched in no
// more than four times what the same bytes take where those headers end no stream, and still reads
// as notags.ogg. Each checksummed, 8 MiB of them took 4.5 s, 49 times as long; bounded, about as long.
func TestOggStreamEndsAreSoughtAmongBoundedPages(t *testing.T) {
	ogg := readFixture(t, notagsOgg)
	first := ogg[:oggPages(ogg)[0].len]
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
	// headers lays out size bytes of copies of the first page, each followed by 16 KiB of page
	// headers flagged flags, inside a stray tag of true size ahead of notags.ogg.
	headers := func(size int, flags byte) []byte {
		var gap []byte
		for len(gap) < 16<<10-64 {
			gap = slices.Concat(gap, []byte("OggS"), []byte{0, flags}, bytes.Repeat([]byte{0xFF}, 8), ogg[14:18],
				[]byte{0xFF, 0xFF, 0xFF, 0xFF, 0, 0, 0, 0, 255}, bytes.Repeat([]byte{0x40}, 5))
		}
		gap = append(gap, make([]byte, 48<<10+100-len(first)-len(gap))...)
		var out []byte
		for len(out) < size {
			out = slices.Concat(out, first, gap)
		}
		return slices.Concat(testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "Tag Title"), bytes.Repeat([]byte{1}, 40), out), ogg)
	}
	keepsTheStream(t, headers(1<<20, 0x04), ogg, false)
	ends, none := search(headers(8<<20, 0x04)), search(headers(8<<20, 0))
	if ends > 4*none {
		t.Errorf("8 MiB of pages that could end a stream searched in %s, of pages that end none in %s, %.1f times; want a bounded number checksummed", ends, none, float64(ends)/float64(none))
	}
}

// The walk of a stream's units reads the source a window at a time, not a unit at a time: 4 MiB of
// 7-byte ADTS frames behind a tag past the end of the file, walked to that end, take 69 reads,
// where reading a frame at a time took 599 thousand. So do free-format MPEG frames, whose length
// shows only in a span of bytes behind each that a window holds: 40-byte frames at 44.1 kHz and
// 5760-byte frames at 8 kHz take 81 and 109 reads, where reading that span at every frame took
// 104863 and 734.
func TestUnitWalkReadsWindows(t *testing.T) {
	for name, stream := range map[string][]byte{
		"ADTS":                      bytes.Repeat([]byte{0xFF, 0xF1, 0x50, 0x80, 0x00, 0xFF, 0xFC}, (4<<20)/7),
		"free-format MPEG":          bytes.Repeat(slices.Concat([]byte{0xFF, 0xFB, 0x00, 0x00}, make([]byte, 36)), (4<<20)/40),
		"free-format MPEG at 8 kHz": mp3Free8k((4 << 20) / 5760),
	} {
		src := slices.Concat(declaring(testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "Tag Title")), len(stream)+1000), stream)
		r := &countingSource{ReaderAtSized: core.BytesSource(src)}
		if _, err := core.ResolveLeading(r, id3.Leading(bits.DefaultLimits), src[:10]); err != nil {
			t.Fatal(err)
		}
		if limit := 4 * len(src) / core.ResyncWindow; r.reads > limit {
			t.Errorf("%s: %d reads of a %d-byte source; want at most %d, a window at a time", name, r.reads, len(src), limit)
		}
	}
}

// A search whose units each state a length that runs far past them reads each window a few times,
// though it asks the stretch they run to and the stretch they lie in by turns: 4 MiB of WavPack
// block headers whose bodies end in a gap of zeros 256 KiB long behind them, an ADTS frame pair at
// its end, each block passed over in turn, take 409 reads (the blocks asked as candidates, the gap
// once a window of them, the blocks again from the stream back to its earliest unit), where reading
// the stretch asked each time took 262 thousand. The bound is eight a window.
func TestUnitsReachingFarReadEachWindowOnce(t *testing.T) {
	const n, gap = (4 << 20) / 32, 256 << 10
	var blocks []byte
	for i := range n {
		b := wvBlock(1|wvRate44k|wvInitial|wvFinal, 4410, nil)
		binary.LittleEndian.PutUint32(b[4:8], uint32(32*n+gap/2-32*i-8))
		blocks = append(blocks, b...)
	}
	blocks = slices.Concat(blocks, make([]byte, gap), bytes.Repeat([]byte{0xFF, 0xF1, 0x50, 0x80, 0x00, 0xFF, 0xFC}, 2), make([]byte, 1000))
	src := slices.Concat(declaring(testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "Tag Title")), len(blocks)+1000), blocks)
	r := &countingSource{ReaderAtSized: core.BytesSource(src)}
	if _, err := core.ResolveLeading(r, id3.Leading(bits.DefaultLimits), src[:10]); err != nil {
		t.Fatal(err)
	}
	if limit := 8 * len(src) / core.ResyncWindow; r.reads > limit {
		t.Errorf("%d reads of a %d-byte source; want at most %d, a few a window", r.reads, len(src), limit)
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
					if s.own && !bytes.HasSuffix(out, src[10:]) || !s.own && !bytes.HasPrefix(out, trueSized(src[:len(src)-len(s.data)], 10)) {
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
// the stream.
func keepsTheStream(t *testing.T, src, stream []byte, own bool) {
	t.Helper()
	clean := mustParseBytes(t, stream)
	doc := mustParseBytes(t, src)
	if doc.Format() != clean.Format() || !essenceOf(t, src).Equal(essenceOf(t, stream)) {
		t.Fatalf("format %v, want %v read with the clean digest; leading tag %+v", doc.Format(), clean.Format(), leadingEntry(t, doc))
	}
	if own {
		plan, err := doc.Edit().Set(tag.Artist, "Edited").Prepare(wl.WithVerifyEssence())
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
// first frame, takes that frame in. The tag ends where that last frame begins, and an edit holds the
// bytes from there to the stream, the frames passed over among them, in a GEOB frame of the tag,
// the stream behind it with the digest it read with.
func TestSyncPassedOverStillBoundsTheTag(t *testing.T) {
	stream := mp3Frames(40)
	copy(stream[9*417:], []byte{1, 2, 3, 4})
	tg := overrunningTag(3, 30)
	src := slices.Concat(declaring(tg, 10*417), stream)
	doc := mustParseBytes(t, src)
	if e := leadingEntry(t, doc); e.Size != 30 {
		t.Errorf("leading tag %+v, want its 30 bytes ahead of the frame running on: the stream's first frame bounds it", e)
	}
	plan, err := doc.Edit().Set(tag.Artist, "Edited").Prepare(wl.WithVerifyEssence())
	if err != nil {
		t.Fatal(err)
	}
	out := applyToBytes(t, src, plan)
	if !bytes.Contains(out, keptFrame(3, src[30:len(tg)+10*417])) || !bytes.HasSuffix(out, stream[10*417:]) || !essenceOf(t, out).Equal(essenceOf(t, src)) {
		t.Error("the save did not hold the bytes ahead of the stream in a GEOB frame, the stream behind it")
	}
}

// wavPackBlocks is n WavPack blocks of one length, bodies of body, the first initial, the last final:
// one sample group at index 0 of a stream stating ten times its samples, which the group does not end.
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
		out = append(out, wvGroupBlock(flags, 10*4410, 0, 4410, bytes.Repeat([]byte{body}, 400))...)
	}
	return out
}

// Stale WavPack blocks in the padding of a stray tag, between bytes no block holds, a group that does
// not reach the total it states, are no part of the stream: of a true size, they do not run on to the
// stream at its declared end, behind zeros or right there; past the end of the file, the stream's
// first block goes back to the index of their group, which their last block closed. The file reads as
// the clean stream, and a strip writes exactly that stream.
func TestStaleBlocksInAStrayTagAreStrippedWithIt(t *testing.T) {
	wv := readFixture(t, sampleWV)
	title := testfile.TextFrame(3, "TIT2", "Tag Title")
	fill := bytes.Repeat([]byte{1}, 40)
	for _, n := range []int{2, 5} {
		stale := slices.Concat(fill, wavPackBlocks(n, 0x55), fill)
		for name, src := range map[string][]byte{
			"the stream at its end":    slices.Concat(testfile.ID3v2(3, title, stale), wv),
			"the stream behind zeros":  slices.Concat(testfile.ID3v2(3, title, stale), make([]byte, 64), wv),
			"past the end of the file": slices.Concat(declaring(testfile.ID3v2(3, title, stale), len(wv)+1000), wv),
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
// ADTS frames of 407 bytes whose damaged second frame keeps nothing of its header, any length
// up to the 13-bit field being one an ADTS frame can have; and free-format MP3 frames of 653 bytes
// and of 5760 at 8 kHz, of the length the headers behind the damaged one show. Each reads as the
// clean stream, and an edit takes no stream byte.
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
	free := bytes.Repeat(slices.Concat([]byte{0xFF, 0xFB, 0x00, 0x00}, make([]byte, 32), bytes.Repeat([]byte{0x55}, 617)), 40)
	copy(free[653:], []byte{1, 2, 3, 4})
	free8k := mp3Free8k(12)
	copy(free8k[5760:], []byte{1, 2, 3, 4})
	streams = append(streams, stream{"MP3, free-format frames of 653 bytes", free, 10 * 653}, stream{"MP3, free-format frames of 5760 bytes at 8 kHz", free8k, 6 * 5760})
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
// own length, so it is the stream's start, and the stream goes on past the damaged block to the
// last. The tag, whose last frame runs 30 bytes on into the first block, ends ahead of it, and a
// strip writes exactly the stream.
func TestBlockAheadOfAWhollyDamagedOneIsTheStream(t *testing.T) {
	blocks := wavPackBlocks(40, 0x55)
	unit := len(blocks) / 40
	copy(blocks[unit:], "xxxxxxxx")
	tg := overrunningTag(3, 30)
	src := slices.Concat(declaring(tg, 2*unit), blocks)
	keepsTheStream(t, src, blocks, false)
	entries := mustParseBytes(t, src).Native().Describe()
	if i := slices.IndexFunc(entries, func(e wl.NativeEntry) bool { return e.Kind == "WavPack blocks" }); i < 0 || entries[i].Size != len(blocks) {
		t.Errorf("native view %+v, want the WavPack blocks %d bytes, every block", entries, len(blocks))
	}
}

// A WavPack block whose marker or size is damaged is the stream's where its header says so: the
// stream's version and the flags its blocks share, and an index that leads into the next whole
// block's, or of a damaged block behind it. The stray tag's last frame runs 30 bytes on into the
// first block. With that block's marker damaged, or its marker and size, or the first two blocks'
// markers, or their markers and sizes, the stream starts there; with the second block's marker and
// size damaged, ahead of the third, where the tag declares its end, it starts at the first and goes
// on past the second. Either way the file reads its 66150 samples and the essence of every
// block, as the blocks read behind a tag of a true size, with the tag ending ahead of the first
// block and a warning naming the damaged block and its samples, and an edit keeps the tag and the
// blocks as they are. A strip that would leave the file opening with the damaged block is refused,
// as such a file is not recognized; one that leaves it opening with a whole block writes the stream.
func TestBlockWithADamagedMarkerIsTheStreams(t *testing.T) {
	for _, c := range []struct {
		name    string
		blocks  []int // the blocks damaged
		damaged int   // how many bytes of each
		atBlock int   // the block the tag declares its end on, -1 for past the end of the file
	}{
		{"the first block's marker", []int{0}, 4, -1},
		{"the first block's marker and size", []int{0}, 8, -1},
		{"the first two blocks' markers", []int{0, 1}, 4, -1},
		{"the first two blocks' markers and sizes", []int{0, 1}, 8, -1},
		{"the second block's marker and size", []int{1}, 8, 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			wv := readFixture(t, sampleWV)
			units := unitStarts("WavPack", wv)
			for _, b := range c.blocks {
				copy(wv[units[b]:units[b]+c.damaged], "xxxxxxxx")
			}
			over := len(wv) + 1000
			if c.atBlock >= 0 {
				over = units[c.atBlock]
			}
			tg := overrunningTag(3, 30)
			src := slices.Concat(declaring(tg, over), wv)
			doc := mustParseBytes(t, src)
			if got := doc.Properties().First().TotalSamples; got != 66150 {
				t.Errorf("TotalSamples %d, want 66150", got)
			}
			if lead, ahead := leadingEntry(t, doc).Size, aheadOfStream(t, doc); lead > len(tg) || ahead != len(tg) {
				t.Errorf("tag of %d bytes and %d ahead of the stream; want the stream at the first block, %d bytes in", lead, ahead, len(tg))
			}
			if want := essenceOf(t, slices.Concat(testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "Tag Title")), wv)); !essenceOf(t, src).Equal(want) {
				t.Error("the essence is not the blocks' as they read behind a tag of a true size")
			}
			if i := slices.IndexFunc(doc.Native().Describe(), func(e wl.NativeEntry) bool { return e.Kind == "WavPack blocks" }); i < 0 ||
				!strings.Contains(doc.Native().Describe()[i].Note, fmt.Sprintf("%d block(s) whose marker or size is damaged", len(c.blocks))) {
				t.Errorf("native view %+v, want the WavPack blocks noting %d damaged", doc.Native().Describe(), len(c.blocks))
			}
			at := fmt.Sprintf("offset %d", len(tg)+units[c.blocks[0]])
			if !slices.ContainsFunc(doc.Warnings(), func(w wl.Warning) bool {
				return w.Code == wl.WarnTrailingBytes && strings.Contains(w.Message, at) && strings.Contains(w.Message, "22050 samples")
			}) {
				t.Errorf("warnings %v, want one naming the damaged block at %s and its samples", doc.Warnings(), at)
			}
			strip, err := doc.Edit().Prepare(wl.WithLegacyPolicy(wl.LegacyStrip))
			r, ok := doc.Native().(core.StripRefuser)
			if !ok {
				t.Fatal("the native document reports no strip refusal")
			}
			if c.blocks[0] == 0 {
				if !errors.Is(err, waxerr.ErrInvalidData) || !strings.Contains(err.Error(), "not recognized") {
					t.Errorf("strip: err = %v, want it refused as invalid data, the file opening with the damaged block", err)
				}
				// Lint asks the same refusal.
				if r.RefuseStrip() == nil || !strings.Contains(r.RefuseStrip().Error(), "not recognized") {
					t.Error("the native document does not report the strip refusal")
				}
			} else if err != nil || r.RefuseStrip() != nil {
				t.Errorf("strip: err = %v, refusal %v; want it written", err, r.RefuseStrip())
			} else if out := applyToBytes(t, src, strip); !bytes.Equal(out, wv) {
				t.Errorf("the strip wrote %d bytes, want the stream's own %d", len(out), len(wv))
			}
			plan, err := doc.Edit().Set(tag.Title, "Edited").Prepare()
			if err != nil {
				t.Fatal(err)
			}
			blocks := wv[:bytes.Index(wv, []byte("APETAGEX"))]
			kept := src[:len(src)-len(wv)+len(blocks)]
			if c.atBlock < 0 {
				kept = trueSized(kept, leadingEntry(t, doc).Size) // its size runs past the end of the file
			}
			if out := applyToBytes(t, src, plan); !bytes.HasPrefix(out, kept) {
				t.Error("the edit did not keep the tag and the blocks as they are")
			}
		})
	}
}

// A WavPack block damaged past its marker and size, its whole header gone, cannot be read: the
// stream starts at the next block, past sample 0, and the samples the index says lie ahead of it
// are in the bytes a strip of the stray tag would drop, so the strip is refused. The tag is of a
// true size or runs 30 bytes on into the damaged block, past the end of the file, or declares a
// size that takes the damaged block in, its frames ending ahead of it, alone or behind another tag:
// the bytes past its frames and padding are no proof of being the tag's.
func TestBlockDamagedPastItsHeaderRefusesAStrip(t *testing.T) {
	wv := readFixture(t, sampleWV)
	copy(wv, bytes.Repeat([]byte("x"), 32))
	block := unitStarts("WavPack", readFixture(t, sampleWV))[1]
	title := testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "Tag Title"))
	for name, tg := range map[string][]byte{
		"a tag of a true size":                        title,
		"a tag running on":                            declaring(overrunningTag(3, 30), len(wv)+1000),
		"a tag whose size takes the block in":         declaring(title, block),
		"a chained tag whose size takes the block in": slices.Concat(title, declaring(testfile.ID3v2(3, testfile.TextFrame(3, "TALB", "Second")), block)),
	} {
		t.Run(name, func(t *testing.T) {
			src := slices.Concat(tg, wv)
			doc := mustParseBytes(t, src)
			if got := doc.Properties().First().TotalSamples; got != 44100 {
				t.Errorf("TotalSamples %d, want the 44100 of the blocks behind the damaged one", got)
			}
			if _, err := doc.Edit().Prepare(wl.WithLegacyPolicy(wl.LegacyStrip)); !errors.Is(err, waxerr.ErrInvalidData) || !strings.Contains(err.Error(), "sample 22050") {
				t.Errorf("strip: err = %v, want it refused as invalid data, the stream starting at sample 22050", err)
			}
			plan, err := doc.Edit().Set(tag.Title, "Edited").Prepare()
			if err != nil {
				t.Fatal(err)
			}
			if out := applyToBytes(t, src, plan); !bytes.Contains(out, wv[:bytes.Index(wv, []byte("APETAGEX"))]) {
				t.Error("the edit did not keep the blocks")
			}
		})
	}
}

// A whole WavPack block ahead of one damaged past its header fields, in sequence by index with the
// block behind that, is the stream's start: with sample.wv's second block's header gone and a stray
// tag whose last frame runs 30 bytes on into the first block declaring its end on the third, the
// file reads its 66150 samples from the first block, with the essence the blocks have behind a tag
// of a true size and a warning naming the damaged block and its samples, and a strip writes exactly
// the stream. A whole block between the damaged bytes and the third, out of sequence, keeps the
// stream at the third, as a walk from the first stops there; one inside the first block is its
// content and changes nothing. With the first block's header gone
// alone, no whole block lies ahead of the second: the first is missing, the stream starts at the
// second, past sample 0, and the strip is refused. With the first two blocks' headers gone, no sync
// lies inside the tag's declared size, which a stream at its end bears out, so the stream starts at
// the third; the damaged blocks lie past the tag's frames, no proof of being its bytes, so the strip
// is refused too.
func TestWholeBlockAheadOfOneDamagedPastItsHeaderIsTheStream(t *testing.T) {
	clean := readFixture(t, sampleWV)
	units := unitStarts("WavPack", clean)
	tg := overrunningTag(3, 30)
	trueTag := testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "Tag Title"))
	for _, c := range []struct {
		name    string
		headers []int // the blocks whose 32 header bytes are gone
		stale   int   // where a copy of the third block's header sits, 0 for nowhere
		start   int   // the block the stream starts at
		samples uint64
		refused string // why the strip is refused, "" where it writes the stream
	}{
		{"the second block's header", []int{1}, 0, 0, 66150, ""},
		{"a block out of sequence behind the damaged bytes", []int{1}, units[1] + 100, 2, 22050, "sample 44100"},
		{"a block out of sequence inside the first", []int{1}, units[0] + 100, 0, 66150, ""},
		{"the first block's header", []int{0}, 0, 1, 44100, "sample 22050"},
		{"the first and second blocks' headers", []int{0, 1}, 0, 2, 22050, "sample 44100"},
	} {
		t.Run(c.name, func(t *testing.T) {
			wv := slices.Clone(clean)
			for _, b := range c.headers {
				copy(wv[units[b]:units[b]+32], make([]byte, 32))
			}
			if c.stale > 0 {
				copy(wv[c.stale:], wv[units[2]:units[2]+32])
			}
			src := slices.Concat(declaring(tg, units[2]), wv)
			doc := mustParseBytes(t, src)
			if got := doc.Properties().First().TotalSamples; got != c.samples {
				t.Errorf("TotalSamples %d, want %d", got, c.samples)
			}
			if ahead := aheadOfStream(t, doc); ahead != len(tg)+units[c.start] {
				t.Errorf("%d bytes ahead of the stream; want it at block %d, %d bytes in", ahead, c.start, len(tg)+units[c.start])
			}
			strip, err := doc.Edit().Prepare(wl.WithLegacyPolicy(wl.LegacyStrip))
			if c.refused != "" {
				if !errors.Is(err, waxerr.ErrInvalidData) || !strings.Contains(err.Error(), c.refused) {
					t.Errorf("strip: err = %v, want it refused, the stream starting at %s", err, c.refused)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if out := applyToBytes(t, src, strip); !bytes.Equal(out, wv[units[c.start]:]) {
				t.Errorf("the strip wrote %d bytes, want the stream's own %d", len(out), len(wv)-units[c.start])
			}
			if c.start > 0 {
				return
			}
			if lead := leadingEntry(t, doc).Size; lead > len(tg) {
				t.Errorf("tag of %d bytes, want it ending ahead of the first block", lead)
			}
			if want := essenceOf(t, slices.Concat(trueTag, wv)); !essenceOf(t, src).Equal(want) {
				t.Error("the essence is not the blocks' as they read behind a tag of a true size")
			}
			at := fmt.Sprintf("offset %d", len(tg)+units[1])
			if !slices.ContainsFunc(doc.Warnings(), func(w wl.Warning) bool {
				return w.Code == wl.WarnTrailingBytes && strings.Contains(w.Message, at) && strings.Contains(w.Message, "22050 samples")
			}) {
				t.Errorf("warnings %v, want one naming the damaged block at %s and its samples", doc.Warnings(), at)
			}
			plan, err := doc.Edit().Set(tag.Title, "Edited").Prepare(wl.WithVerifyEssence())
			if err != nil {
				t.Fatal(err)
			}
			if out := applyToBytes(t, src, plan); !bytes.Contains(out, wv[:apeTagStart(wv)]) {
				t.Error("the edit did not keep the blocks")
			}
		})
	}
}

// A stream cut past sample 0 behind bytes that are the tags' own strips as it always has: behind two
// chained tags, behind a tag whose zero padding runs up to the stream, behind one whose 31 bytes of
// padding, non-zero bytes among them, its frame walk cannot read, too few for a block, and behind a
// tag whose last frame runs 30 bytes on into the stream, past the end of the file, where the 20
// bytes of that frame ahead of the stream could hold no block.
func TestCutStreamBehindItsTagsStrips(t *testing.T) {
	wv := readFixture(t, sampleWV)
	cut := wv[unitStarts("WavPack", wv)[1]:]
	title := testfile.TextFrame(3, "TIT2", "Tag Title")
	for name, lead := range map[string][]byte{
		"two chained tags":          slices.Concat(testfile.ID3v2(3, title), testfile.ID3v2(3, testfile.TextFrame(3, "TALB", "Second"))),
		"zero padding":              testfile.ID3v2(3, title, make([]byte, 100)),
		"31 bytes of dirty padding": testfile.ID3v2(3, title, make([]byte, 20), bytes.Repeat([]byte{0x55}, 11)),
		"a frame running on":        declaring(overrunningTag(3, 30), len(cut)+1000),
	} {
		t.Run(name, func(t *testing.T) {
			src := slices.Concat(lead, cut)
			plan, err := mustParseBytes(t, src).Edit().Prepare(wl.WithLegacyPolicy(wl.LegacyStrip))
			if err != nil {
				t.Fatal(err)
			}
			if out := applyToBytes(t, src, plan); !bytes.Equal(out, cut) {
				t.Errorf("the strip wrote %d bytes, want the stream's own %d", len(out), len(cut))
			}
		})
	}
}

// A stream cut past sample 0 behind a tag of a true size whose 32 bytes of padding, non-zero bytes
// among them, its frame walk cannot read refuses a strip: nothing shows those bytes to be the tag's,
// and a block holding the samples ahead of the stream could lie in them; so does one behind 20
// "FF 00" pairs of a tag unsynchronised as a whole, the 40 bytes the file holds there. One behind a
// tag chained behind another that is too large to read under the allocation limit is refused for
// that limit, which the reason names, and strips without it.
func TestCutStreamBehindUnreadTagBytesRefusesAStrip(t *testing.T) {
	wv := readFixture(t, sampleWV)
	cut := wv[unitStarts("WavPack", wv)[1]:]
	title := testfile.TextFrame(3, "TIT2", "Tag Title")
	refused := func(name string, doc *wl.Document, class error, want string) {
		t.Helper()
		_, err := doc.Edit().Prepare(wl.WithLegacyPolicy(wl.LegacyStrip))
		if !errors.Is(err, class) || !strings.Contains(err.Error(), "sample 22050") || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: strip: err = %v, want it refused as %v, the stream starting at sample 22050, naming %s", name, err, class, want)
		}
	}
	src := slices.Concat(testfile.ID3v2(3, title, make([]byte, 20), bytes.Repeat([]byte{0x55}, 12)), cut)
	refused("dirty padding", mustParseBytes(t, src), waxerr.ErrInvalidData, "the 32 bytes")
	unsync := testfile.ID3v2(3, title, bytes.Repeat([]byte{0xFF, 0x00}, 20))
	unsync[5] |= 0x80
	refused("an unsynchronised tag", mustParseBytes(t, slices.Concat(unsync, cut)), waxerr.ErrInvalidData, "the 40 bytes")
	first := testfile.ID3v2(3, title)
	src = slices.Concat(first, testfile.ID3v2(3, testfile.TextFrame(3, "TALB", "Second"), make([]byte, 100000)), cut)
	refused("a chained tag past the limit", mustParseLimited(t, src, wl.Limits{MaxAllocBytes: 64 << 10}), waxerr.ErrSizeTooLarge, "allocation limit")
	if _, err := mustParseBytes(t, src).Edit().Prepare(wl.WithLegacyPolicy(wl.LegacyStrip)); err != nil {
		t.Errorf("a chained tag within the limit: strip: %v", err)
	}
}

// A WavPack block whose marker is whole but whose size runs past its end, on into the next block,
// to within a header's length of the tags or past them, ends where the block it leads into begins,
// as a block whose marker is damaged does, and one whose size falls short of its end runs on to the
// block whose index continues its own: the stream reads its 66150 samples and every block, a warning
// names the block, and an edit keeps every block. So, behind a tag of a true size or with none, does
// sample.wv with its first or second block's size 100 bytes long or short, its first's short of its
// header, or its second's running on to 8, 20 or 31 bytes short of the tags or 256 MiB long. A
// first block's marker being whole, a strip of the tag ahead of it writes the stream alone.
func TestBlockWhoseSizeIsWrongIsTheStreams(t *testing.T) {
	tg := testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "Tag Title"))
	for _, c := range []struct {
		name  string
		block int
		delta int64
		tag   bool
	}{
		{"the first block 100 bytes long", 0, 100, false},
		{"the first block 100 bytes long, behind a tag", 0, 100, true},
		{"the second block 100 bytes long", 1, 100, false},
		{"the second block 256 MiB long", 1, 1 << 28, false},
		{"the first block 100 bytes short", 0, -100, false},
		{"the first block 100 bytes short, behind a tag", 0, -100, true},
		{"the first block short of its header, behind a tag", 0, 10 - (14744 - 8), true},
		{"the second block 100 bytes short", 1, -100, false},
		{"the second block running on to 8 bytes short of the tags", 1, 56010 - 8 - 35724, false},
		{"the second block running on to 20 bytes short of the tags", 1, 56010 - 20 - 35724, false},
		{"the second block running on to 31 bytes short of the tags", 1, 56010 - 31 - 35724, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			wv := readFixture(t, sampleWV)
			at := unitStarts("WavPack", wv)[c.block]
			blocks := wv[:bytes.Index(wv, []byte("APETAGEX"))]
			binary.LittleEndian.PutUint32(wv[at+4:], uint32(int64(binary.LittleEndian.Uint32(wv[at+4:]))+c.delta))
			src := wv
			if c.tag {
				src, at = slices.Concat(tg, wv), at+len(tg)
			}
			doc := mustParseBytes(t, src)
			if got := doc.Properties().First().TotalSamples; got != 66150 {
				t.Errorf("TotalSamples %d, want 66150", got)
			}
			plan, err := doc.Edit().Set(tag.Title, "Edited").Prepare()
			if err != nil {
				t.Fatal(err)
			}
			if out := applyToBytes(t, src, plan); !bytes.Contains(out, wv[:len(blocks)]) {
				t.Error("the edit did not keep the blocks")
			}
			if c.tag {
				strip, err := doc.Edit().Prepare(wl.WithLegacyPolicy(wl.LegacyStrip))
				if err != nil {
					t.Fatal(err)
				}
				if out := applyToBytes(t, src, strip); !bytes.Equal(out, wv) || !essenceOf(t, out).Equal(essenceOf(t, src)) {
					t.Errorf("the strip wrote %d bytes, want the stream alone, %d, with its digest", len(out), len(wv))
				}
			}
			entries := doc.Native().Describe()
			if i := slices.IndexFunc(entries, func(e wl.NativeEntry) bool { return e.Kind == "WavPack blocks" }); i < 0 || entries[i].Size != len(blocks) {
				t.Errorf("native view %+v, want the WavPack blocks %d bytes, every block", entries, len(blocks))
			}
			if !slices.ContainsFunc(doc.Warnings(), func(w wl.Warning) bool {
				return w.Code == wl.WarnTrailingBytes && strings.Contains(w.Message, fmt.Sprintf("offset %d", at))
			}) {
				t.Errorf("warnings %v, want one naming the block at offset %d", doc.Warnings(), at)
			}
		})
	}
}

// The stream is looked for ahead of its first whole block in windows the allocation limit allows,
// never in one read of the 1 MiB a damaged block may span: under a limit smaller than the first
// block, a file whose first block's marker is damaged still reads from that block and refuses a
// strip of its stray tag, and the file with that block whole, and one whose second block is
// damaged, still parse.
func TestDamagedBlockIsFoundUnderASmallLimit(t *testing.T) {
	const body = 100000
	block := func(index, total uint32) []byte {
		return wvGroupBlock(1|wvRate44k|wvInitial|wvFinal, total, index, 4410, bytes.Repeat([]byte{0x55}, body))
	}
	wv := slices.Concat(block(0, 3*4410), block(4410, 0), block(2*4410, 0))
	limit := wl.Limits{MaxAllocBytes: 80 << 10}
	parse := func(t *testing.T, src []byte) *wl.Document {
		t.Helper()
		doc, err := wl.Parse(context.Background(), wl.BytesSource(src), wl.WithLimits(limit))
		if err != nil {
			t.Fatalf("parse under a limit of %d bytes: %v", limit.MaxAllocBytes, err)
		}
		return doc
	}
	tg := declaring(overrunningTag(3, 30), len(wv)+1000)
	parse(t, slices.Concat(tg, wv))
	second := slices.Clone(wv)
	copy(second[body+32:], "xxxx")
	if got := parse(t, second).Properties().First().TotalSamples; got != 3*4410 {
		t.Errorf("second block damaged: TotalSamples %d, want %d", got, 3*4410)
	}
	first := slices.Clone(wv)
	copy(first, "xxxx")
	doc := parse(t, slices.Concat(tg, first))
	if got := doc.Properties().First().TotalSamples; got != 3*4410 {
		t.Errorf("first block damaged: TotalSamples %d, want %d", got, 3*4410)
	}
	if r, ok := doc.Native().(core.StripRefuser); !ok || r.RefuseStrip() == nil {
		t.Error("first block damaged: a strip of the stray tag is not refused")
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
// start, though only the second confirms the declared size. The tag reads up to its frame that
// runs on, and a strip, which a chained file refuses, drops neither stream.
func TestOggStreamAheadOfTheStreamAtTheDeclaredEndIsTheStart(t *testing.T) {
	ogg := readFixture(t, sampleOgg)
	chained := slices.Concat(ogg, ogg)
	tg := overrunningTag(3, 30)
	src := slices.Concat(declaring(tg, len(ogg)), chained)
	doc := mustParseBytes(t, src)
	if e := leadingEntry(t, doc); doc.Format() != wl.FormatOggVorbis || e.Size != 30 {
		t.Fatalf("format %v, leading tag %+v; want Ogg Vorbis behind the tag's 30 bytes ahead of its frame running on", doc.Format(), e)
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

// A copy of an Ogg stream's first pages inside a stray tag's declared size, as a tag writer that moved
// the stream leaves, is no part of it: the stream begins again behind it, at a page beginning a
// stream of the same serial number, with no page ending that stream among the copy's. Copies of the
// first 100, 1000 and 3000 bytes of Vorbis, Opus and FLAC streams, the last of their pages cut where
// the copy ends, with or without bytes no page holds behind them, the declared size ending where
// the stream starts or 500 bytes into it. The file reads as the clean stream, and a strip writes the
// stream alone. A chained file whose first stream ends with its own last page, the second of the same
// serial number at the declared end, keeps both (TestOggStreamAheadOfTheStreamAtTheDeclaredEndIsTheStart).
func TestCopyOfAnOggStreamsFirstPagesIsNoPartOfIt(t *testing.T) {
	title := testfile.TextFrame(3, "TIT2", "Tag Title")
	for _, path := range []string{notagsOgg, sampleOpus, notagsOggFLAC} {
		stream := readFixture(t, path)
		for _, n := range []int{100, 1000, 3000} {
			for _, gap := range []int{0, 37} {
				for _, over := range []int{0, 500} {
					name := fmt.Sprintf("%s/a copy of %d bytes, %d behind it, %d over", filepath.Base(path), n, gap, over)
					t.Run(name, func(t *testing.T) {
						lead := declaring(testfile.ID3v2(3, title, stream[:n], make([]byte, gap)), over)
						keepsTheStream(t, slices.Concat(lead, stream), stream, false)
					})
				}
			}
		}
	}
}

// markedStreams are streams that open with a marker they hold nowhere else: FLAC, Monkey's Audio of
// the 3.98 layout and of the older one, whose end only its seek table places, and Musepack SV7 and SV8.
// No encoder at hand writes the SV7 stream or the older Monkey's Audio one, so both are built.
func markedStreams(t *testing.T) []taggedStream {
	t.Helper()
	return []taggedStream{
		{"notags.flac", readFixture(t, notagsFLAC), false},
		{"sample.flac", readFixture(t, sampleFLAC), false},
		{"sample.ape", readFixture(t, sampleAPE), false},
		{"Monkey's Audio 3.97", legacyAPEStream(4, 3000, 1), false},
		{"Musepack SV7", mpcSV7Stream(40, 1), false},
		{"chapters.mpc", readFixture(t, chaptersMPC), false},
	}
}

// A copy of the first bytes of a FLAC, Monkey's Audio or Musepack stream inside a stray tag's declared
// size, as a tag writer that moved the stream leaves, is no part of it: the stream's marker follows
// it with no end of the stream between. Copies of the first 100, 1000 and 3000 bytes, with or without
// bytes no stream holds behind them, the declared size ending where the stream starts or 500 bytes
// into it: the file reads as the clean stream, and a strip writes the stream alone.
func TestCopyOfAMarkedStreamsHeadIsNoPartOfIt(t *testing.T) {
	title := testfile.TextFrame(3, "TIT2", "Tag Title")
	for _, s := range markedStreams(t) {
		for _, n := range []int{100, 1000, 3000} {
			for _, gap := range []int{0, 37} {
				for _, over := range []int{0, 500} {
					t.Run(fmt.Sprintf("%s/a copy of %d bytes, %d behind it, %d over", s.name, n, gap, over), func(t *testing.T) {
						lead := declaring(testfile.ID3v2(3, title, s.data[:n], make([]byte, gap)), over)
						keepsTheStream(t, slices.Concat(lead, s.data), s.data, false)
					})
				}
			}
		}
	}
}

// A whole FLAC, Monkey's Audio or Musepack stream joined to another of its format inside a stray tag's
// declared size is the start, though the second holds its first bytes again where the file is joined
// to itself: its end lies ahead of the second's marker. The declared size ends where the second
// starts or 500 bytes into it; the file reads as the joined streams read without the tag, and a strip
// writes both.
func TestWholeMarkedStreamJoinedToAnotherIsTheStart(t *testing.T) {
	title := testfile.TextFrame(3, "TIT2", "Tag Title")
	for _, c := range []struct {
		name          string
		first, second []byte
	}{
		{"notags.flac twice", readFixture(t, notagsFLAC), readFixture(t, notagsFLAC)},
		{"notags.flac, sample.flac", readFixture(t, notagsFLAC), readFixture(t, sampleFLAC)},
		{"notags.ape twice", readFixture(t, notagsAPE), readFixture(t, notagsAPE)},
		{"notags.ape, sample.ape", readFixture(t, notagsAPE), readFixture(t, sampleAPE)},
		{"Monkey's Audio 3.97 twice", legacyAPEStream(4, 3000, 1), legacyAPEStream(4, 3000, 1)},
		{"Musepack SV7 twice", mpcSV7Stream(40, 1), mpcSV7Stream(40, 1)},
		{"Musepack SV7, another", mpcSV7Stream(40, 1), mpcSV7Stream(30, 2)},
		{"chapters.mpc twice", readFixture(t, chaptersMPC), readFixture(t, chaptersMPC)},
		{"chapters.mpc, another", readFixture(t, chaptersMPC), mpcSV8(44100, 0, 0, 2)},
	} {
		joined := slices.Concat(c.first, c.second)
		for _, over := range []int{0, 500} {
			t.Run(fmt.Sprintf("%s, %d over", c.name, over), func(t *testing.T) {
				src := slices.Concat(declaring(testfile.ID3v2(3, title), len(c.first)+over), joined)
				doc := mustParseBytes(t, src)
				if doc.Format() != mustParseBytes(t, joined).Format() || !essenceOf(t, src).Equal(essenceOf(t, joined)) {
					t.Fatalf("format %v, want the joined streams read with their digest; leading tag %+v", doc.Format(), leadingEntry(t, doc))
				}
				plan, err := doc.Edit().Prepare(wl.WithLegacyPolicy(wl.LegacyStrip), wl.WithVerifyEssence())
				if err != nil {
					t.Fatal(err)
				}
				if out := applyToBytes(t, src, plan); !bytes.Equal(out, joined) {
					t.Errorf("the strip wrote %d bytes, want both streams' %d; leading tag %+v", len(out), len(joined), leadingEntry(t, doc))
				}
			})
		}
	}
}

// joinedStream is two streams joined, first and second, what a strip of the joined file behind a
// stray tag writes, kept, and the bytes of both streams an edit keeps together, audio.
type joinedStream struct {
	name                       string
	first, second, kept, audio []byte
}

// readsJoined checks that each of c's files, the streams behind a stray tag declaring the first's
// length and 500 bytes more, reads as the joined streams read without the tag, that a strip writes
// c.kept, and that an edit keeps c.audio.
func readsJoined(t *testing.T, c joinedStream) {
	t.Helper()
	joined := slices.Concat(c.first, c.second)
	clean := mustParseBytes(t, joined)
	for _, over := range []int{0, 500} {
		t.Run(fmt.Sprintf("%s, %d over", c.name, over), func(t *testing.T) {
			src := slices.Concat(declaring(testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "Tag Title")), len(c.first)+over), joined)
			doc := mustParseBytes(t, src)
			if doc.Format() != clean.Format() || doc.Properties().Duration() != clean.Properties().Duration() || !essenceOf(t, src).Equal(essenceOf(t, joined)) {
				t.Fatalf("format %v, %v, want the joined streams read as without the tag, %v, %v; leading tag %+v",
					doc.Format(), doc.Properties().Duration(), clean.Format(), clean.Properties().Duration(), leadingEntry(t, doc))
			}
			strip, err := doc.Edit().Prepare(wl.WithLegacyPolicy(wl.LegacyStrip), wl.WithVerifyEssence())
			if err != nil {
				t.Fatal(err)
			}
			if out := applyToBytes(t, src, strip); !bytes.Equal(out, c.kept) {
				t.Errorf("the strip wrote %d bytes, want %d; leading tag %+v", len(out), len(c.kept), leadingEntry(t, doc))
			}
			edit, err := doc.Edit().Set(tag.Artist, "Edited").Prepare(wl.WithVerifyEssence())
			if err != nil {
				t.Fatal(err)
			}
			if out := applyToBytes(t, src, edit); !bytes.Contains(out, c.audio) {
				t.Errorf("the edit wrote %d bytes without both streams' %d together", len(out), len(c.audio))
			}
		})
	}
}

// wvStream is a WavPack stream of n blocks no two alike, each a sample group of its own of samples
// samples, stating total samples, its flags the configuration's.
func wvStream(n int, flags, samples, total uint32, body int) []byte {
	var out []byte
	for i := range n {
		b := make([]byte, body)
		for j := range b {
			b[j] = byte(j*11 + i*5 + int(flags>>23))
		}
		out = append(out, wvGroupBlock(flags|wvInitial|wvFinal, total, uint32(i)*samples, samples, b)...)
	}
	return out
}

// A whole WavPack stream, its blocks from index 0 reaching the total its first block states, joined
// ahead of another stays the start, however short and wherever the stray tag's declared size ends:
// notags.wv's two blocks ahead of sample.wv, few enough to be stale were they not whole; a stream of
// one 44.1 kHz block of 8 KiB; a stream of another configuration, 48 kHz mono; and a stream over a
// MiB long. The file reads as the joined streams read, a strip keeps both, and an edit keeps both
// together. A rewrite of notags.wv joined to sample.wv drops the APEv2 tag between the streams,
// with or without the stray tag, the last stream's superseding it.
func TestWholeWavPackStreamJoinedAheadIsTheStart(t *testing.T) {
	wv, notags := readFixture(t, sampleWV), readFixture(t, "../testdata/notags.wv")
	blocks := unitStarts("WavPack", notags)
	end := blocks[len(blocks)-1] + 8 + int(binary.LittleEndian.Uint32(notags[blocks[len(blocks)-1]+4:]))
	audio := slices.Concat(notags[:end], wv[:len(wv)-213])
	for _, c := range []joinedStream{
		{"notags.wv, sample.wv", notags, wv, slices.Concat(notags[:end], wv), audio},
		{"one 8 KiB block, sample.wv", wvStream(1, 1|wvRate44k, 4410, 4410, 8<<10), wv, nil, nil},
		{"48 kHz mono, sample.wv", wvStream(3, 1|10<<23|wvMono, 4800, 3*4800, 2000), wv, nil, nil},
		{"over a MiB, sample.wv", movedStreams()[2].data, wv, nil, nil},
	} {
		if c.kept == nil {
			c.kept, c.audio = slices.Concat(c.first, c.second), slices.Concat(c.first, wv[:len(wv)-213])
		}
		readsJoined(t, c)
	}
	// Behind a copy of its first block, whole or cut 1000 bytes short, in the padding of a tag that
	// declares its end where the second stream starts: the copy's block leads on into the whole stream
	// by its length, or runs on past its start.
	for name, copied := range map[string][]byte{"whole": notags[:blocks[1]], "cut short": notags[:blocks[1]-1000]} {
		t.Run("a copy of notags.wv's first block "+name+", notags.wv's blocks, sample.wv", func(t *testing.T) {
			joined := slices.Concat(notags[:end], wv)
			src := slices.Concat(declaring(testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "Tag Title"), copied), end), joined)
			keepsTheStream(t, src, joined, false)
		})
	}
}

// A stream whose header states no end is whole where its units chain whole up to the next stream, as
// a FLAC stream of no total is where its last frame is whole: notags.flac with its total cleared
// ahead of sample.flac, a 3.97 Monkey's Audio stream, whose end only its seek table places, ahead of
// notags.ape, an SV7 stream counting no frames ahead of another, the sample count behind its last
// frame running on into the next word or not, a frame draining the decoder's delay behind it or not,
// and notags.wv's blocks with an unknown total ahead of sample.wv. Each stays the start, a strip
// keeps both, and an edit keeps both together, the FLAC's frames on, past the metadata it rewrites.
func TestStreamStatingNoEndIsWholeUpToTheNext(t *testing.T) {
	flac := slices.Clone(readFixture(t, notagsFLAC))
	flac[21] &= 0xF0
	copy(flac[22:26], make([]byte, 4))
	sv7, sv7Short, sv7Drained := mpcSV7Stream(40, 1), mpcSV7Stream(10, 1), sv7Stream(gapless(mpcSV7(10, 0), 1000), 10, 1)
	for _, s := range [][]byte{sv7, sv7Short, sv7Drained} {
		copy(s[4:8], make([]byte, 4))
	}
	notags := readFixture(t, "../testdata/notags.wv")
	blocks := unitStarts("WavPack", notags)
	wv := slices.Clone(notags[:blocks[len(blocks)-1]+8+int(binary.LittleEndian.Uint32(notags[blocks[len(blocks)-1]+4:]))])
	binary.LittleEndian.PutUint32(wv[12:16], 0xFFFFFFFF)
	sample := readFixture(t, sampleWV)
	frames := 4 // where the frames begin, past the metadata blocks a FLAC edit rewrites
	for last := false; !last; frames += 4 + (int(flac[frames+1])<<16 | int(flac[frames+2])<<8 | int(flac[frames+3])) {
		last = flac[frames]&0x80 != 0
	}
	for _, c := range []joinedStream{
		{"FLAC of no total, sample.flac", flac, readFixture(t, sampleFLAC), nil, slices.Concat(flac[frames:], readFixture(t, sampleFLAC))},
		{"Monkey's Audio 3.97, notags.ape", legacyAPEStream(4, 3000, 1), readFixture(t, notagsAPE), nil, nil},
		{"SV7 of no count, another", sv7, mpcSV7Stream(30, 2), nil, nil},
		{"SV7 of no count, its last frame's count in the next word, another", sv7Short, mpcSV7Stream(30, 2), nil, nil},
		{"SV7 of no count, a frame draining the delay behind its last, another", sv7Drained, mpcSV7Stream(30, 2), nil, nil},
		{"WavPack of an unknown total, sample.wv", wv, sample, nil, slices.Concat(wv, sample[:len(sample)-213])},
	} {
		if c.kept == nil {
			c.kept = slices.Concat(c.first, c.second)
		}
		if c.audio == nil {
			c.audio = c.kept
		}
		readsJoined(t, c)
	}
}

// Units of the stream's own format ahead of it are told from its start by what they are, and a
// stream of a tag past the end of the file, or overstating inside it, reads as its clean self: MPEG
// frames ending where the body of the tag's last frame ends, nothing of theirs behind them, are that
// frame's content, in v2.4 too, where they settle how the frame's size reads; MPEG frames of another
// sample rate, and ADTS frames of another channel layout, are no units of the stream, bytes no unit
// holds behind them or none; five WavPack blocks at index 0, the last closing its group, short of the
// total they state, are followed by the stream's first block at index 0 again, an index that goes
// back, as a copy of the stream's first blocks is, whole or behind bytes no block holds, over 16 KiB
// too; and a copy of the
// stream's bytes the stream holds again once, from its start or from further on, right behind the
// tag's frames, behind a gap, with bytes no frame holds behind it or none, whole frames or not, or
// holding a break of the stream's own however many frames follow the break, is what a tag writer
// that moved the stream left: passed over whole, up to where it and the stream part, or where they
// part by chance past the stream's start, as frame headers of a constant bitrate do, up to the
// stream's first frame. A save or a strip keeps every byte of the stream.
func TestStaleUnitsToldFromTheStreamAreNoPartOfIt(t *testing.T) {
	frames := slices.Concat(testfile.TextFrame(3, "TIT2", "Tag Title"), testfile.TextFrame(3, "TALB", "Tag Album"))
	fill, zeros := bytes.Repeat([]byte{1}, 40), make([]byte, 40)
	pair := mp3Frames(2)
	mp3, aac, wv := mp3Audio(t), readFixture(t, notagsAAC), readFixture(t, sampleWV)
	var blocks []byte
	for i := range 5 {
		flags := uint32(1 | wvRate44k)
		if i == 4 {
			flags |= wvFinal
		}
		blocks = append(blocks, wvGroupBlock(flags, 10*4410, 0, 4410, make([]byte, 16))...)
	}
	at48k := bytes.Repeat(slices.Concat([]byte{0xFF, 0xFB, 0x94, 0x00}, make([]byte, 380)), 3) // 128 kbit/s at 48 kHz, 384 bytes
	frames4 := slices.Concat(testfile.TextFrame(4, "TIT2", "Tag Title"), testfile.TextFrame(4, "TALB", "Tag Album"))
	// Frames no two alike, and the same with seven bytes no frame holds behind the tenth.
	var distinct, broken []byte
	for i := range 60 {
		f := slices.Concat([]byte{0xFF, 0xFB, 0x90, 0x00}, make([]byte, 413))
		for k := 4; k < len(f); k += 8 {
			f[k], f[k+1] = byte(i), byte(i>>8)
		}
		distinct = append(distinct, f...)
		if broken = append(broken, f...); i == 9 {
			broken = append(broken, "JUNKJUN"...)
		}
	}
	// from is the stream's bytes from d on, five frames and 100 bytes of them, as a tag writer that
	// grew a tag in place leaves the old stream's head behind its new frames.
	from := func(stream []byte, d int) []byte { return stream[d : d+5*417+100] }
	// The fixture, whose frames' headers repeat, with seven bytes no frame holds behind its tenth
	// frame, and where each of its first frames ends.
	var ends []int
	for pos := 0; len(ends) < 26; {
		br := []int{0, 32, 40, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320, 0}[mp3[pos+2]>>4]
		pos += 144*br*1000/44100 + int(mp3[pos+2]>>1)&1
		ends = append(ends, pos)
	}
	brokenMP3 := slices.Concat(mp3[:ends[9]], []byte("JUNKJUN"), mp3[ends[9]:])
	// Where each of the ADTS fixture's first frames ends.
	var aacEnds []int
	for pos := 0; len(aacEnds) < 6; {
		pos += int(aac[pos+3]&0x03)<<11 | int(aac[pos+4])<<3 | int(aac[pos+5])>>5
		aacEnds = append(aacEnds, pos)
	}
	// Blocks of a stream, no two alike, the second and third with bytes no block holds between them.
	var wvBroken []byte
	for i, n := range []int{5 << 10, 20 << 10, 20 << 10, 20 << 10, 5 << 10} {
		body := make([]byte, n)
		for k := range body {
			body[k] = byte(k*7 + i)
		}
		if wvBroken = append(wvBroken, wvGroupBlock(1|wvRate44k|wvInitial|wvFinal, 5*4410, uint32(i*4410), 4410, body)...); i == 1 {
			wvBroken = append(wvBroken, "JUNKJUN"...)
		}
	}
	type row struct {
		name         string
		lead, stream []byte
		own          bool
	}
	rows := []row{
		{"MP3, in the last frame", testfile.ID3v2(3, frames, testfile.ID3Frame(3, "PRIV", slices.Concat([]byte("owner\x00"), pair)), fill), mp3, true},
		{"MP3, in the last frame of a v2.4 tag", testfile.ID3v2(4, frames4, testfile.ID3Frame(4, "PRIV", slices.Concat([]byte("owner\x00"), pair)), fill), mp3, true},
		{"MP3, another sample rate", testfile.ID3v2(3, frames, fill, at48k, fill), mp3, true},
		{"MP3, another sample rate, the stream right behind", testfile.ID3v2(3, frames, fill, at48k), mp3, true},
		{"ADTS, another channel layout", testfile.ID3v2(3, frames, fill, adtsStream(2, 3, 16), fill), aac, true},
		{"ADTS, another channel layout, the stream right behind", testfile.ID3v2(3, frames, fill, adtsStream(2, 3, 16)), aac, true},
		{"WavPack, five blocks whose index goes back", testfile.ID3v2(3, frames, fill, blocks, fill), wv, false},
		{"WavPack, five blocks whose index goes back, the stream right behind", testfile.ID3v2(3, frames, fill, blocks), wv, false},
		{"WavPack, a copy of its first block", testfile.ID3v2(3, frames, wv[:14744]), wv, false},
		{"WavPack, a copy of its first two blocks", testfile.ID3v2(3, frames, wv[:35724]), wv, false},
		{"WavPack, a copy of its first two blocks, bytes no block holds behind", testfile.ID3v2(3, frames, wv[:35724], fill), wv, false},
		{"WavPack, a copy of its first blocks holding a break", testfile.ID3v2(3, frames, wvBroken[:5152+20512+7+20512]), wvBroken, false},
		{"MP3, a copy of its first bytes", testfile.ID3v2(3, frames, mp3[:1000]), mp3, true},
		{"MP3, a copy of its first bytes behind a gap", testfile.ID3v2(3, frames, fill, mp3[:1000]), mp3, true},
		{"ADTS, a copy of its first bytes", testfile.ID3v2(3, frames, aac[:1000]), aac, true},
		{"MP3, a copy of its first bytes holding a break", testfile.ID3v2(3, frames, broken[:10*417+7+5*417+100]), broken, true},
		{"MP3, a copy of its bytes from the second frame on holding a break", testfile.ID3v2(3, frames, broken[417:417+10*417+7+5*417+100]), broken, true},
		{"MP3, a copy of its bytes from the second frame on holding a break, ending where a frame ends", testfile.ID3v2(3, frames, broken[417:16*417+7]), broken, true},
		{"the MP3 fixture, a copy of its bytes from the second frame on holding a break", testfile.ID3v2(3, frames, brokenMP3[ends[0]:ends[14]+7+100]), brokenMP3, true},
		{"the MP3 fixture, a copy of its bytes from the second frame on holding a break, ending where a frame ends", testfile.ID3v2(3, frames, brokenMP3[ends[0]:ends[15]+7]), brokenMP3, true},
		{"MP3, a copy of its bytes from 1200 on", testfile.ID3v2(3, frames, from(distinct, 1200)), distinct, true},
		{"MP3, a copy of its bytes from 1251 on", testfile.ID3v2(3, frames, from(distinct, 1251)), distinct, true},
		{"MP3, a copy of its bytes from 1200 on behind a gap", testfile.ID3v2(3, frames, fill, from(distinct, 1200)), distinct, true},
		{"MP3, a copy of its bytes from 1251 on behind a gap", testfile.ID3v2(3, frames, fill, from(distinct, 1251)), distinct, true},
		{"the MP3 fixture, a copy of its bytes from 1200 on", testfile.ID3v2(3, frames, from(mp3, 1200)), mp3, true},
		{"the MP3 fixture, a copy of its bytes from 1251 on behind a gap", testfile.ID3v2(3, frames, fill, from(mp3, 1251)), mp3, true},
		{"MP3, a copy of its bytes from the second frame on holding a break, ending where a frame ends, bytes no frame holds behind it", testfile.ID3v2(3, frames, broken[417:16*417+7], fill), broken, true},
		{"MP3, a copy of its bytes from the second frame on holding a break, ending where a frame ends, zeros behind it", testfile.ID3v2(3, frames, broken[417:16*417+7], zeros), broken, true},
		{"MP3, a copy of its bytes from the second frame on holding a break, ending inside a frame, bytes no frame holds behind it", testfile.ID3v2(3, frames, broken[417:16*417+7+100], fill), broken, true},
		{"MP3, a copy of its bytes from the third frame on holding a break, ending where a frame ends", testfile.ID3v2(3, frames, broken[2*417:16*417+7]), broken, true},
		{"MP3, a copy of its bytes from the second frame on holding a break, ending inside the third frame behind it", testfile.ID3v2(3, frames, broken[417:12*417+7+200]), broken, true},
		{"the MP3 fixture, a copy of its bytes from the second frame on holding a break, ending where a frame ends, bytes no frame holds behind it", testfile.ID3v2(3, frames, brokenMP3[ends[0]:ends[15]+7], fill), brokenMP3, true},
		{"the MP3 fixture, a copy of its bytes from the second frame on holding a break, ending inside a frame, bytes no frame holds behind it", testfile.ID3v2(3, frames, brokenMP3[ends[0]:ends[14]+7+100], fill), brokenMP3, true},
		{"MP3, a copy of its first 16 frames", testfile.ID3v2(3, frames, distinct[:16*417]), distinct, true},
		{"MP3, a copy of its second to 16th frames", testfile.ID3v2(3, frames, distinct[417:16*417]), distinct, true},
		{"MP3, a copy of its second to 16th frames behind a gap", testfile.ID3v2(3, frames, fill, distinct[417:16*417]), distinct, true},
		{"MP3, a copy of its second to 16th frames, bytes no frame holds behind it", testfile.ID3v2(3, frames, distinct[417:16*417], fill), distinct, true},
		{"MP3, a copy of its second and third frames", testfile.ID3v2(3, frames, distinct[417:3*417]), distinct, true},
		{"MP3, a copy of its second and third frames, bytes no frame holds behind it", testfile.ID3v2(3, frames, distinct[417:3*417], fill), distinct, true},
		{"ADTS, a copy of its first five frames", testfile.ID3v2(3, frames, aac[:aacEnds[4]]), aac, true},
		{"ADTS, a copy of its second to sixth frames", testfile.ID3v2(3, frames, aac[aacEnds[0]:aacEnds[5]]), aac, true},
		{"MP3, a copy of its first bytes, bytes no frame holds behind it", testfile.ID3v2(3, frames, mp3[:1000], fill), mp3, true},
		{"ADTS, a copy of its first bytes, bytes no frame holds behind it", testfile.ID3v2(3, frames, aac[:1000], fill), aac, true},
		{"MP3, a copy of its bytes from 1200 on, bytes no frame holds behind it", testfile.ID3v2(3, frames, from(distinct, 1200), fill), distinct, true},
	}
	// Copies holding a break that run on past it as far as they run ahead of it, or further.
	for _, tail := range []int{9, 10, 12, 20} {
		rows = append(rows,
			row{fmt.Sprintf("MP3, a copy of its bytes from the second frame on holding a break, %d frames behind it, ending where a frame ends", tail), testfile.ID3v2(3, frames, broken[417:(10+tail)*417+7]), broken, true},
			row{fmt.Sprintf("MP3, a copy of its bytes from the second frame on holding a break, %d frames behind it, ending inside a frame", tail), testfile.ID3v2(3, frames, broken[417:(10+tail)*417+7+100]), broken, true})
	}
	for _, k := range []int{18, 20, 25} {
		rows = append(rows, row{fmt.Sprintf("the MP3 fixture, a copy of its bytes from the second frame on holding a break, ending where its frame %d ends", k+1), testfile.ID3v2(3, frames, brokenMP3[ends[0]:ends[k]+7]), brokenMP3, true})
	}
	for _, c := range rows {
		for name, over := range map[string]int{"past the end": len(c.stream) + 1000, "overstating inside the file": len(c.stream) / 2} {
			t.Run(c.name+"/"+name, func(t *testing.T) {
				keepsTheStream(t, slices.Concat(declaring(c.lead, over), c.stream), c.stream, c.own)
			})
		}
	}
	// Units the stream does not agree with that run on to it where the tag declares its end.
	for _, c := range []struct {
		name         string
		lead, stream []byte
		own          bool
	}{
		{"MP3, another sample rate", testfile.ID3v2(3, frames, fill, at48k), mp3, true},
		{"ADTS, another channel layout", testfile.ID3v2(3, frames, fill, adtsStream(2, 3, 16)), aac, true},
		{"WavPack, five blocks whose index goes back", testfile.ID3v2(3, frames, fill, blocks), wv, false},
		{"WavPack, a copy of its first block", testfile.ID3v2(3, frames, wv[:14744]), wv, false},
	} {
		t.Run(c.name+"/declaring its end where the stream begins", func(t *testing.T) {
			keepsTheStream(t, slices.Concat(c.lead, c.stream), c.stream, c.own)
		})
	}
}

// A stream resumes behind a damaged unit where the unit it resumes at agrees with one the walk bore
// out, not with the damaged one: an MP3 whose 31st frame states 48 kHz, and the fixture with its
// 41st frame so damaged, read whole behind a tag past the end of the file or overstating inside it,
// and an edit keeps the stream. Units passed over for a resume they do not agree with span 16 KiB at
// most, or two WavPack blocks and 16 KiB more where those blocks span more of their own; a longer run
// is a stream of its own: two MP3 streams joined, 60 frames at 44.1 kHz then 40 at 48 kHz, a tag or
// bytes no frame holds between them, none, or the first's last frame cut short where the second
// starts; two WavPack streams of six 20 KiB blocks, the first's last cut short where the second
// starts, or its second stating a size that runs past it into the second stream, bytes between them;
// and 36,000 bytes of ADTS frames of 8000 bytes, a run of them resuming inside the second's body,
// ahead of frames of another channel layout, read as they read without the leading tag.
func TestStreamAheadOfAResumeItDisagreesWithStaysTheStream(t *testing.T) {
	tg := testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "Tag Title"))
	flipped := mp3Frames(60)
	flipped[30*417+2] = 0x94
	fixture := slices.Clone(mp3Audio(t))
	pos := 0
	for range 40 { // the fixture's frames are MPEG-1 Layer III at 44.1 kHz
		br := []int{0, 32, 40, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320, 0}[fixture[pos+2]>>4]
		pos += 144*br*1000/44100 + int(fixture[pos+2]>>1)&1
	}
	fixture[pos+2] = fixture[pos+2]&^0x0C | 0x04
	for name, stream := range map[string][]byte{"a frame's rate damaged": flipped, "the fixture, a frame's rate damaged": fixture} {
		for shape, over := range map[string]int{"past the end": len(stream) + 1000, "overstating inside the file": len(stream) / 2} {
			t.Run(name+"/"+shape, func(t *testing.T) {
				src := slices.Concat(declaring(tg, over), stream)
				doc := mustParseBytes(t, src)
				if !essenceOf(t, src).Equal(essenceOf(t, stream)) || hasWarning(doc, wl.WarnLeadingBytes) {
					t.Fatalf("warnings %v; want the stream read whole, its digest the clean one", doc.Warnings())
				}
				plan, err := doc.Edit().Set(tag.Artist, "Edited").Prepare(wl.WithVerifyEssence())
				if err != nil {
					t.Fatal(err)
				}
				if out := applyToBytes(t, src, plan); !bytes.HasSuffix(out, stream) {
					t.Error("the edit did not keep the stream")
				}
			})
		}
	}
	part2 := bytes.Repeat(slices.Concat([]byte{0xFF, 0xFB, 0x94, 0x00}, make([]byte, 380)), 40)
	// wvStream is a WavPack stream of six blocks, each a whole sample group of a 20 KiB body, its
	// bytes of seed.
	wvStream := func(seed int) []byte {
		var out []byte
		for i := range 6 {
			body := make([]byte, 20<<10)
			for k := range body {
				body[k] = byte(k*7 + i + 13*seed)
			}
			out = append(out, wvGroupBlock(1|wvRate44k|wvInitial|wvFinal, 6*4410, uint32(i*4410), 4410, body)...)
		}
		return out
	}
	// The first stream's second block states 120 KiB more than it holds, a size that runs on past the
	// stream, which counts for nothing in how long the stream is.
	oversized := wvStream(0)
	binary.LittleEndian.PutUint32(oversized[32+20<<10+4:], binary.LittleEndian.Uint32(oversized[32+20<<10+4:])+120<<10)
	// ADTS frames of 8000 bytes at 0 and 8000, and a run of them from 12000 on, inside the second's
	// body: the two frames the walk bears out span 16,000 bytes of their own.
	adts8000 := make([]byte, 36000)
	for _, at := range []int{0, 8000, 12000, 20000, 28000} {
		copy(adts8000[at:], adtsStream(2, 1, 7993)[:7])
	}
	for name, joined := range map[string][]byte{
		"a tag between":                       slices.Concat(mp3Frames(60), testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "Part Two")), part2),
		"bytes between":                       slices.Concat(mp3Frames(60), []byte("no frame's bytes"), part2),
		"the first's last frame cut":          slices.Concat(mp3Frames(60)[:60*417-200], part2),
		"the second right behind":             slices.Concat(mp3Frames(60), part2),
		"WavPack, the first's last block cut": slices.Concat(wvStream(0)[:6*(32+20<<10)-1000], wvStream(1)),
		"WavPack, the first's second block stating a size past it, bytes between": slices.Concat(oversized, []byte("no block's bytes"), wvStream(1)),
		"ADTS, frames of 8000 bytes, a resume inside the second's body":           slices.Concat(adts8000, adtsStream(3, 40, 200)),
	} {
		alone := mustParseBytes(t, joined)
		for shape, over := range map[string]int{"past the end": len(joined) + 1000, "overstating inside the file": len(joined) / 2} {
			t.Run("joined, "+name+"/"+shape, func(t *testing.T) {
				src := slices.Concat(declaring(tg, over), joined)
				doc := mustParseBytes(t, src)
				if doc.Properties().Duration() != alone.Properties().Duration() || !essenceOf(t, src).Equal(essenceOf(t, joined)) {
					t.Errorf("duration %v, want %v and the digest the joined streams read alone", doc.Properties().Duration(), alone.Properties().Duration())
				}
			})
		}
	}
}

// MPEG frames of the stream's version, layer and sample rate ahead of it, which the stream does not
// hold again or holds more than once, cannot be told from a stream that a damaged unit breaks, so
// they are read as the stream's start: loose, cut short where the stream begins, or a copy of its
// first bytes, or of its first whole frames, where those open it twice, or where it holds them again
// a frame further on; its first frame and the head of a later one, cut short where the stream
// begins, which it holds only the first of; and, with a stream at the declared end, two frames the
// stream begins inside of, running on to it, all of whose frames are alike. The file reads as its
// format, the stale frames in its digest, and a save keeps every byte of the stream.
func TestStaleFramesOfTheStreamsOwnFormatAreItsStart(t *testing.T) {
	frames := slices.Concat(testfile.TextFrame(3, "TIT2", "Tag Title"), testfile.TextFrame(3, "TALB", "Tag Album"))
	fill := bytes.Repeat([]byte{1}, 40)
	pair := mp3Frames(2)
	mp3 := mp3Audio(t)
	twice := slices.Concat(mp3[:1000], mp3)
	stream := mp3Frames(40)
	var distinct []byte // frames no two alike
	for i := range 40 {
		f := slices.Concat([]byte{0xFF, 0xFB, 0x90, 0x00}, make([]byte, 413))
		for k := 4; k < len(f); k += 8 {
			f[k], f[k+1] = byte(i+1), byte((i+1)>>8)
		}
		distinct = append(distinct, f...)
	}
	four := distinct[:4*417]
	// Where each of the fixture's first frames ends.
	var ends []int
	for pos := 0; len(ends) < 6; {
		br := []int{0, 32, 40, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320, 0}[mp3[pos+2]>>4]
		pos += 144*br*1000/44100 + int(mp3[pos+2]>>1)&1
		ends = append(ends, pos)
	}
	for _, c := range []struct {
		name         string
		lead, stream []byte
		over         int // how far past its own bytes the tag declares, 0 for past the end
	}{
		{"two loose", testfile.ID3v2(3, frames, fill, pair, fill), mp3, 0},
		{"three loose", testfile.ID3v2(3, frames, fill, mp3Frames(3), fill), mp3, 0},
		{"cut short by the stream", testfile.ID3v2(3, frames, fill, pair[:len(pair)/2+14]), mp3, 0},
		{"a copy of its first bytes, which open it twice", testfile.ID3v2(3, frames, mp3[:1000]), twice, 0},
		{"a copy of its first whole frames, which open it twice", testfile.ID3v2(3, frames, four), slices.Concat(four, distinct), 0},
		{"a copy of its first whole frames, which it holds again a frame further on", testfile.ID3v2(3, frames, four),
			slices.Concat(four, distinct[4*417:5*417], four, distinct[5*417:]), 0},
		{"its first frame and the head of a later one, cut short by the stream", testfile.ID3v2(3, frames, mp3[:ends[0]], mp3[ends[5]:ends[5]+100]), mp3, 0},
		{"running on to the stream at the declared end", testfile.ID3v2(3, frames, fill, pair[:len(pair)/2+14]), stream, 2 * 417},
	} {
		overs := map[string]int{"past the end": len(c.stream) + 1000, "overstating inside the file": len(c.stream) / 2}
		if c.over > 0 {
			overs = map[string]int{"overstating to a frame": c.over}
		}
		for name, over := range overs {
			t.Run(c.name+"/"+name, func(t *testing.T) {
				src := slices.Concat(declaring(c.lead, over), c.stream)
				doc := mustParseBytes(t, src)
				if doc.Format() != wl.FormatMP3 || essenceOf(t, src).Equal(essenceOf(t, c.stream)) {
					t.Fatalf("format %v; want MP3 with the stale frames in its digest", doc.Format())
				}
				plan, err := doc.Edit().Set(tag.Artist, "Edited").Prepare(wl.WithVerifyEssence())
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

// A stream whose first bytes recur right behind themselves, or more than once, reads whole behind a
// tag past the end of the file or overstating inside it: those bytes settle nothing, as frames of
// silence that open a stream do. MPEG and ADTS streams that open with one to 32 frames alike, or with
// two frames that alternate, twice or three times, then frames no two alike, and an MPEG stream whose
// first four frames recur ten times.
func TestStreamOpeningWithFramesAlikeReadsWhole(t *testing.T) {
	tg := testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "Tag Title"), testfile.TextFrame(3, "TALB", "Tag Album"))
	// Frames no two alike, none alike the frames that open the streams.
	var mpeg, adts []byte
	for i := range 40 {
		f, a := slices.Concat([]byte{0xFF, 0xFB, 0x90, 0x00}, make([]byte, 413)), adtsStream(2, 1, 200)
		for k := 4; k < len(f); k += 8 {
			f[k], f[k+1] = byte(i+1), byte((i+1)>>8)
		}
		for k := 7; k+1 < len(a); k += 8 {
			a[k], a[k+1] = byte(i+1), byte((i+1)>>8)
		}
		mpeg, adts = append(mpeg, f...), append(adts, a...)
	}
	streams := map[string][]byte{"MPEG, its first four frames ten times": slices.Concat(bytes.Repeat(mpeg[:4*417], 10), mpeg[4*417:])}
	for _, n := range []int{1, 2, 3, 4, 5, 8, 16, 32} {
		streams[fmt.Sprintf("MPEG, %d frames alike", n)] = slices.Concat(mp3Frames(n), mpeg)
		streams[fmt.Sprintf("ADTS, %d frames alike", n)] = slices.Concat(adtsStream(2, n, 200), adts)
	}
	// Two frames that alternate, as silence at a low bitrate does, none alike those behind them.
	mpegPair, adtsPair := slices.Concat(markedFrame(false, 500), markedFrame(false, 501)), slices.Concat(adtsStream(2, 1, 200), adtsStream(2, 1, 200))
	adtsPair[len(adtsPair)-8] = 0xAA
	for times, name := range map[int]string{2: "twice", 3: "three times"} {
		streams["MPEG, two frames that alternate, "+name] = slices.Concat(bytes.Repeat(mpegPair, times), mpeg)
		streams["ADTS, two frames that alternate, "+name] = slices.Concat(bytes.Repeat(adtsPair, times), adts)
	}
	for name, stream := range streams {
		for shape, over := range map[string]int{"past the end": len(stream) + 1000, "overstating inside the file": len(stream) / 2} {
			t.Run(name+"/"+shape, func(t *testing.T) {
				keepsTheStream(t, slices.Concat(declaring(tg, over), stream), stream, true)
			})
		}
	}
}

// cutsReadAlone checks that b, MPEG-1 Layer III frames ([mpegFrameStarts]), cut at each of its first
// cuts frames, reads behind a tag past the end of the file, and one overstating inside it, as the cut
// stream alone does.
func cutsReadAlone(t *testing.T, name string, b []byte, cuts int) {
	t.Helper()
	tg := testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "Tag Title"), testfile.TextFrame(3, "TALB", "Tag Album"))
	starts := mpegFrameStarts(b)
	for c, at := range starts[:min(cuts, len(starts))] {
		stream := b[at:]
		want := essenceOf(t, stream)
		for shape, over := range map[string]int{"past the end": len(stream) + 1000, "overstating inside the file": len(stream) / 2} {
			if src := slices.Concat(declaring(tg, over), stream); !essenceOf(t, src).Equal(want) {
				t.Errorf("%s, cut at frame %d, behind a tag %s: read %v, want %v", name, c, shape,
					mustParseBytes(t, src).Properties().Duration(), mustParseBytes(t, stream).Properties().Duration())
			}
		}
	}
}

// markedFrame is an MPEG-1 Layer III frame at 128 kbit/s and 44.1 kHz, padded or not, its body
// zero but for mark, every eight bytes.
func markedFrame(padded bool, mark int) []byte {
	f := slices.Concat([]byte{0xFF, 0xFB, 0x90, 0x64}, make([]byte, 413))
	if padded {
		f[2] |= 0x02
		f = append(f, 0)
	}
	for k := 4; k+1 < len(f); k += 8 {
		f[k], f[k+1] = byte(mark), byte(mark>>8)
	}
	return f
}

// paddedSilence is frames from up to to of silence as an encoder writes it at 128 kbit/s and
// 44.1 kHz with no Xing header: a first frame of its own, then frames alike, but where the padding
// that keeps the bitrate leaves a frame a byte short, every 24 or 25 frames, that one and the frame
// ahead of it differ.
func paddedSilence(from, to int) []byte {
	var b []byte
	for i := from; i < to; i++ {
		short := i%49 == 0 || i%49 == 25
		mark := 0
		switch {
		case i == 0:
			mark = 0xFFFF
		case short:
			mark = 2
		case (i+1)%49 == 0 || (i+1)%49 == 25:
			mark = 1
		}
		b = append(b, markedFrame(!short, mark)...)
	}
	return b
}

// Silence as an encoder writes it ([paddedSilence]), then frames no two alike, cut at any of its
// first 41 frames, reads whole behind a tag of a wrong size, however long the silence: the first or
// the last frame of the bytes asked about recurs in it more than once, or those bytes recur nowhere.
func TestStreamOpeningWithPaddedSilenceReadsWhole(t *testing.T) {
	for _, silent := range []int{30, 45, 55, 60, 70, 75, 100, 140} {
		b := paddedSilence(0, silent)
		for i := silent; i < silent+40; i++ {
			b = append(b, markedFrame(i%49 != 0 && i%49 != 25, 100+i)...)
		}
		cutsReadAlone(t, fmt.Sprintf("%d frames of silence", silent), b, 41)
	}
}

// libmp3lame's silence, 0.5 to 3 s of it ahead of a second of a sine, written with no Xing header,
// reads whole cut at any of its first 41 frames, behind a tag of a wrong size.
func TestStreamOpeningWithEncoderSilenceReadsWhole(t *testing.T) {
	requireTool(t, "ffmpeg")
	dir := t.TempDir()
	for _, d := range []string{"0.5", "0.8", "1.0", "1.2", "1.4", "1.6", "1.8", "2.0", "3.0"} {
		path := ffmpegEncode(t, filepath.Join(dir, "silence"+d+".mp3"), "-f", "lavfi", "-i", "anullsrc=r=44100:cl=stereo:d="+d,
			"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=44100:duration=1",
			"-filter_complex", "[1]aformat=channel_layouts=stereo[t];[0][t]concat=n=2:v=0:a=1",
			"-c:a", "libmp3lame", "-b:a", "128k", "-write_xing", "0", "-id3v2_version", "0")
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		cutsReadAlone(t, d+" s of silence", b, 41)
	}
}

// libmp3lame's silence at 32 kbit/s and 44.1 kHz alternates two frames: 3 s of it ahead of a second
// of a sine, written with no Xing header, reads whole cut at any frame but its last ten, behind a tag
// of a wrong size, though a cut leaves two of its periods ahead of the sine.
func TestStreamOpeningWithTwoFrameEncoderSilenceReadsWhole(t *testing.T) {
	requireTool(t, "ffmpeg")
	path := ffmpegEncode(t, filepath.Join(t.TempDir(), "silence.mp3"), "-f", "lavfi", "-i", "anullsrc=r=44100:cl=stereo:d=3",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=44100:duration=1",
		"-filter_complex", "[1]aformat=channel_layouts=stereo[t];[0][t]concat=n=2:v=0:a=1",
		"-c:a", "libmp3lame", "-b:a", "32k", "-write_xing", "0", "-id3v2_version", "0")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	cutsReadAlone(t, "3 s of silence at 32 kbit/s", b, len(mpegFrameStarts(b))-10)
}

// copiesFound checks that a copy of b's frames from from on, 4 to 70 of them and as few as hold
// three frames in a row that occur nowhere else in b, frames that are not silence, MPEG frames at 128
// kbit/s and 44.1 kHz, behind a tag past the end of the file and one overstating inside it, is no
// part of the stream from from on wherever it holds such frames.
func copiesFound(t *testing.T, name string, b []byte, from int) {
	t.Helper()
	tg := testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "Tag Title"), testfile.TextFrame(3, "TALB", "Tag Album"))
	var starts []int
	for pos := 0; pos+4 <= len(b) && b[pos] == 0xFF; pos += 417 + int(b[pos+2]>>1&1) {
		starts = append(starts, pos)
	}
	starts = append(starts, len(b))
	count := map[string]int{}
	for i := range len(starts) - 1 {
		count[string(b[starts[i]:starts[i+1]])]++
	}
	once := func(i int) bool { return count[string(b[starts[i]:starts[i+1]])] == 1 }
	music := len(starts)
	for i := 0; i+3 < len(starts); i++ {
		if once(i) && once(i+1) && once(i+2) {
			music = i
			break
		}
	}
	stream := b[starts[from]:]
	want := essenceOf(t, stream)
	for _, n := range []int{4, 8, 12, 16, 20, 24, 30, 36, 40, 44, 50, 60, 70, music + 3 - from} {
		if from+n < music+3 || from+n >= len(starts) {
			continue
		}
		for shape, over := range map[string]int{"past the end": len(stream) + 1000, "overstating inside the file": len(stream) / 2} {
			if src := slices.Concat(declaring(testfile.ID3v2(3, tg, b[starts[from]:starts[from+n]]), over), stream); !essenceOf(t, src).Equal(want) {
				t.Errorf("%s, a copy of %d frames, behind a tag %s: read %v, want %v", name, n, shape,
					mustParseBytes(t, src).Properties().Duration(), mustParseBytes(t, stream).Properties().Duration())
			}
		}
	}
}

// A copy of a stream's head behind a tag of a wrong size is no part of the stream wherever it
// holds frames that are not silence, opening in silence or not, ending in silence or not: silence as
// an encoder writes it ([paddedSilence]) then frames no two alike, copied from its first frame or
// its sixth, and frames no two alike, then silence, then more. A copy of nothing but silence, or of
// a frame of its own and silence, is the bytes of a stream whose silence has that period, and either
// reading is the stream's.
func TestCopyOfAStreamsHeadAroundSilenceIsNoPartOfIt(t *testing.T) {
	music := func(from, to int) []byte {
		var b []byte
		for i := from; i < to; i++ {
			b = append(b, markedFrame(i%49 != 0 && i%49 != 25, 1000+i)...)
		}
		return b
	}
	silenceFirst := slices.Concat(paddedSilence(0, 36), music(36, 110))
	copiesFound(t, "silence then frames no two alike", silenceFirst, 0)
	copiesFound(t, "silence then frames no two alike, from its sixth frame", silenceFirst, 5)
	copiesFound(t, "frames no two alike, silence, frames no two alike", slices.Concat(music(0, 21), paddedSilence(21, 56), music(56, 130)), 0)
}

// The same of libmp3lame's output: a second of silence then a second of a sine, copied from its first
// frame or its sixth, and half a second of a sine, a second of silence and a second of a sine.
func TestCopyOfAnEncoderStreamsHeadIsNoPartOfIt(t *testing.T) {
	requireTool(t, "ffmpeg")
	dir := t.TempDir()
	encode := func(name, filter string, inputs ...string) []byte {
		args := []string{}
		for _, in := range inputs {
			args = append(args, "-f", "lavfi", "-i", in)
		}
		args = append(args, "-filter_complex", filter, "-c:a", "libmp3lame", "-b:a", "128k", "-write_xing", "0", "-id3v2_version", "0")
		b, err := os.ReadFile(ffmpegEncode(t, filepath.Join(dir, name), args...))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	sine := func(d string) string { return "sine=frequency=440:sample_rate=44100:duration=" + d }
	silenceFirst := encode("sm.mp3", "[1]aformat=channel_layouts=stereo[t];[0][t]concat=n=2:v=0:a=1", "anullsrc=r=44100:cl=stereo:d=1.0", sine("1"))
	copiesFound(t, "1 s of silence then a sine", silenceFirst, 0)
	copiesFound(t, "1 s of silence then a sine, from its sixth frame", silenceFirst, 5)
	msm := encode("msm.mp3", "[0]aformat=channel_layouts=stereo[a];[2]aformat=channel_layouts=stereo[c];[a][1][c]concat=n=3:v=0:a=1",
		sine("0.5"), "anullsrc=r=44100:cl=stereo:d=1.0", sine("1"))
	copiesFound(t, "a sine, 1 s of silence, a sine", msm, 0)
}

// A copy of a stream's units from partway in, ahead of the stream inside a tag's declared size, that
// the stream holds again once further behind than three times the copy's length, is no part of it:
// five MP3 frames from the sixth to the ninth and ten from the eighth, twentieth or fortieth, the
// first frame the Info frame, in a tag whose size ends where the stream starts; five from the tenth
// in one that overstates into the stream, understates into the copy, or ends past bytes no frame
// holds behind the copy, ahead of the stream with its Info frame or without; and five ADTS frames
// from the twentieth. The file reads as the clean stream, and an edit keeps every byte of it.
func TestCopyOfUnitsFromFurtherInIsNoPartOfTheStream(t *testing.T) {
	mp3, aac := mp3Audio(t), readFixture(t, notagsAAC)
	frames, adts := mpegFrameStarts(mp3), unitStarts("ADTS", aac)
	bare := mp3[frames[1]:]
	title := testfile.TextFrame(3, "TIT2", "Stale")
	type shape struct {
		name   string
		stale  []byte
		stream []byte
		over   int // how far the declared size runs past the bytes the tag holds, short of them where negative
	}
	shapes := []shape{
		{"ADTS, five frames from the twentieth", aac[adts[20]:adts[25]], aac, 0},
		{"ADTS, five frames from the twentieth, overstating", aac[adts[20]:adts[25]], aac, 300},
		{"MP3, five frames from the tenth, overstating", mp3[frames[10]:frames[15]], mp3, 300},
		{"MP3, five frames from the tenth, understating", mp3[frames[10]:frames[15]], mp3, -200},
		{"MP3, five frames from the tenth, overstating, the stream headerless", mp3[frames[10]:frames[15]], bare, 300},
		{"MP3, five frames from the tenth, then bytes no frame holds", slices.Concat(mp3[frames[10]:frames[15]], make([]byte, 50)), mp3, 300},
	}
	for _, from := range []int{6, 7, 8, 9} {
		shapes = append(shapes, shape{fmt.Sprintf("MP3, five frames from the %dth", from), mp3[frames[from]:frames[from+5]], mp3, 0})
	}
	for _, from := range []int{8, 20, 40} {
		shapes = append(shapes, shape{fmt.Sprintf("MP3, ten frames from the %dth", from), mp3[frames[from]:frames[from+10]], mp3, 0})
	}
	for _, c := range shapes {
		t.Run(c.name, func(t *testing.T) {
			keepsTheStream(t, slices.Concat(declaring(testfile.ID3v2(3, title, c.stale), c.over), c.stream), c.stream, true)
		})
	}
}

// A copy of a stream's first 90 frames ahead of it, which the repeat test reads 75 KiB of to settle,
// parses under an allocation limit of 72 KiB: a read the limit refuses settles nothing, so the copy
// reads as the stream's start there, and as no part of it under the default limits.
func TestRepeatReadPastTheLimitSettlesNothing(t *testing.T) {
	frames := slices.Concat(testfile.TextFrame(3, "TIT2", "Tag Title"), testfile.TextFrame(3, "TALB", "Tag Album"))
	var distinct []byte
	for i := range 300 {
		f := slices.Concat([]byte{0xFF, 0xFB, 0x90, 0x00}, make([]byte, 413))
		for k := 4; k < len(f); k += 8 {
			f[k], f[k+1] = byte(i+1), byte((i+1)>>8)
		}
		distinct = append(distinct, f...)
	}
	limit := wl.Limits{MaxAllocBytes: 72 << 10}
	for shape, over := range map[string]int{"past the end": len(distinct) + 1000, "overstating inside the file": len(distinct) / 2} {
		src := slices.Concat(declaring(testfile.ID3v2(3, frames, distinct[:90*417]), over), distinct)
		doc, err := wl.Parse(context.Background(), wl.BytesSource(src), wl.WithLimits(limit))
		if err != nil {
			t.Fatalf("%s: parse under a limit of %d bytes: %v", shape, limit.MaxAllocBytes, err)
		}
		got, err := doc.HashAudioEssence(context.Background(), wl.WithHashSource(wl.BytesSource(src)))
		if err != nil {
			t.Fatal(err)
		}
		if got.Equal(essenceOf(t, distinct)) || !essenceOf(t, src).Equal(essenceOf(t, distinct)) {
			t.Errorf("%s: the copy settled under the limit %v, under the default limits %v; want it settled under the default limits alone",
				shape, got.Equal(essenceOf(t, distinct)), essenceOf(t, src).Equal(essenceOf(t, distinct)))
		}
	}
}

// movedStream is a stream over a MiB long whose units are no two alike, where they start, and whether
// a leading tag is the format's own.
type movedStream struct {
	name   string
	data   []byte
	starts []int
	own    bool
}

// movedStreams are MPEG frames padded as LAME pads them, ADTS frames of lengths that vary, and WavPack
// blocks, each a sample group of its own.
func movedStreams() []movedStream {
	mp3 := mp3PaddedFrames(3000)
	frames := mpegFrameStarts(mp3)
	for i, at := range frames {
		for k := at + 40; k+3 <= at+417; k += 8 {
			mp3[k], mp3[k+1], mp3[k+2] = byte(i), byte(i>>8), 0x55
		}
	}
	var adts []byte
	for i := range 3300 {
		n := 300 + i*53%200
		f := slices.Concat([]byte{0xFF, 0xF1, 0x50, 0x80, byte(n >> 3), byte(n&7)<<5 | 0x1F, 0xFC}, make([]byte, n-7))
		for k := 7; k+3 <= n; k += 8 {
			f[k], f[k+1], f[k+2] = byte(i), byte(i>>8), 0x55
		}
		adts = append(adts, f...)
	}
	var wv []byte
	const blocks, samples = 330, 4410
	for i := range blocks {
		body := make([]byte, 3000+i*37%1000)
		for j := range body {
			body[j] = byte(j*7 + i*3)
		}
		binary.LittleEndian.PutUint32(body, uint32(i))
		wv = append(wv, wvGroupBlock(1|wvRate44k|wvInitial|wvFinal, blocks*samples, uint32(i*samples), samples, body)...)
	}
	return []movedStream{
		{"MPEG", mp3, frames, true},
		{"ADTS", adts, unitStarts("ADTS", adts), true},
		{"WavPack", wv, unitStarts("WavPack", wv), false},
	}
}

// A copy of a stream's first units that the stream holds again far behind them is no part of it, as
// a tag writer that moved the stream 100 KiB or 1 MiB further in leaves its old head in the tag's
// padding: MPEG, ADTS and WavPack streams whose units are no two alike, the copy cut where the stream
// starts, ending on a unit boundary there, or ending on one with zeros behind it up to there, in a tag
// of its true size or of one that understates, ending 200 bytes short of the copy's last whole unit.
// The file reads as the clean stream, and a save of an MP3's or ADTS file's own tag, or a strip of a
// WavPack file's stray one, keeps every byte of the stream.
func TestCopyOfAStreamMovedFarIsNoPartOfIt(t *testing.T) {
	title := testfile.TextFrame(3, "TIT2", "Stale")
	for _, s := range movedStreams() {
		for _, moved := range []int{100 << 10, 1 << 20} {
			i, boundary := slices.BinarySearch(s.starts, moved)
			if !boundary {
				i--
			}
			c, cut := s.starts[i], moved
			if boundary {
				cut++
			}
			for _, shape := range []struct {
				name string
				pad  []byte
			}{
				{"cut where the stream starts", s.data[:cut]},
				{"ending on a unit boundary", s.data[:c]},
				{"ending on a unit boundary, zeros behind it", slices.Concat(s.data[:c], make([]byte, cut-c))},
			} {
				for _, understates := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s moved %d KiB, the copy %s, understating %v", s.name, moved>>10, shape.name, understates), func(t *testing.T) {
						lead := testfile.ID3v2(3, title, shape.pad)
						if understates {
							lead = declaring(lead, c-len(shape.pad)-200)
						}
						keepsTheStream(t, slices.Concat(lead, s.data), s.data, s.own)
					})
				}
			}
		}
	}
}

// A whole MPEG, ADTS or WavPack stream joined to itself behind a tag whose declared size ends where
// the second starts or 500 bytes into it is the start: the second holds the first again, as it would a
// copy of its head, but no more of the stream follows it than the first holds. The file reads as the
// joined streams read without the tag, and a save of an MP3's or ADTS file's own tag, or a strip of a
// WavPack file's stray one, keeps both. The WavPack fixture is taken without its APEv2 tag, which a
// rewrite of the joined file drops where it lies between the streams, a store the last one
// supersedes.
func TestStreamJoinedToItselfIsTheStart(t *testing.T) {
	title := testfile.TextFrame(3, "TIT2", "Tag Title")
	moved := movedStreams()
	wv := readFixture(t, "../testdata/notags.wv")
	blocks := unitStarts("WavPack", wv)
	last := blocks[len(blocks)-1]
	wv = wv[:last+8+int(binary.LittleEndian.Uint32(wv[last+4:]))]
	for _, c := range []struct {
		name   string
		stream []byte
		own    bool
	}{
		{"notags.mp3", mp3Audio(t), true},
		{"MPEG frames no two alike", moved[0].data, true},
		{"notags.aac", readFixture(t, notagsAAC), true},
		{"ADTS frames no two alike", moved[1].data, true},
		{"notags.wv, its blocks", wv, false},
		{"WavPack blocks no two alike", moved[2].data, false},
	} {
		joined := slices.Concat(c.stream, c.stream)
		for _, over := range []int{0, 500} {
			t.Run(fmt.Sprintf("%s, %d over", c.name, over), func(t *testing.T) {
				keepsTheStream(t, slices.Concat(declaring(testfile.ID3v2(3, title), len(c.stream)+over), joined), joined, c.own)
			})
		}
	}
}

// A stray tag whose bytes behind its frames hold the stream's own marker and the header behind it, as
// the stream opens ("fLaC" and its STREAMINFO header, "MAC " and its version, "MP+" and its version,
// "MPCK" and its first packet), is no stream there: the format states no unit lengths that would carry
// the marker on to the stream at the tag's declared end, and where the declared size runs 500 bytes
// into the stream, the stream's marker follows the stale one with no end of a stream between. The
// parse starts at the stream, and the file reads as its clean self.
func TestStaleMarkerInAStrayTagIsNoStreamStart(t *testing.T) {
	fill := bytes.Repeat([]byte{1}, 40)
	for _, s := range taggedStreams(t) {
		if s.name != "FLAC" && s.name != "Monkey's Audio" && s.name != "Musepack SV7" && s.name != "Musepack SV8" {
			continue
		}
		for _, over := range []int{0, 500} {
			t.Run(fmt.Sprintf("%s, %d over", s.name, over), func(t *testing.T) {
				lead := declaring(testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "Tag Title"), fill, s.data[:8], fill), over)
				keepsTheStream(t, slices.Concat(lead, s.data), s.data, false)
			})
		}
	}
}

// Bytes between a stray tag and the stream that hold a marker of the stream's format leave the stream
// where detection finds it by the bytes behind that marker, which a rewrite need not keep: an SV8
// marker whose first packet runs past the end of the file is passed over, until the tag a rewrite
// writes behind the stream lets that packet fit. A rewrite that keeps the tag holds those bytes in a
// frame of it, the stream right behind it; where no tag can hold them, a tag of an undefined version
// here, it is refused and a legacy strip is written. Either output reads back.
func TestStaleMarkerAheadOfTheStreamIsHeldInTheTag(t *testing.T) {
	stream := []byte("MPCKSH\x0f0000\b100\x10000") // an SH packet of 15 bytes and nothing behind it
	ahead := []byte("0MPCK")
	for _, c := range []struct {
		name string
		tag  []byte
		held bool
	}{
		{"an undefined version", []byte("ID300000000"), false},
		{"ID3v2.3", declaring(testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "Tag Title")), 1<<20), true},
	} {
		t.Run(c.name, func(t *testing.T) {
			src := slices.Concat(c.tag, ahead, stream)
			doc := mustParseBytes(t, src)
			if doc.Format() != wl.FormatMusepack || aheadOfStream(t, doc) != len(src)-len(stream) {
				t.Fatalf("format %v, %d bytes ahead of the stream; want Musepack at %d", doc.Format(), aheadOfStream(t, doc), len(src)-len(stream))
			}
			plan, err := doc.Edit().Set(tag.Album, "Edited").Prepare()
			if !c.held {
				if !errors.Is(err, waxerr.ErrInvalidData) || doc.Capabilities().StripOnlyReason() == nil {
					t.Fatalf("an edit keeping the tag: %v, strip-only %v; want it refused and a strip written", err, doc.Capabilities().StripOnlyReason())
				}
				if plan, err = doc.Edit().Set(tag.Album, "Edited").Prepare(wl.WithLegacyPolicy(wl.LegacyStrip)); err != nil {
					t.Fatal(err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			out := applyToBytes(t, src, plan)
			back := mustParseBytes(t, out)
			if back.Fields().Album != "Edited" || !essenceOf(t, out).Equal(essenceOf(t, src)) {
				t.Errorf("the output reads album %q; want the edit and the stream's digest", back.Fields().Album)
			}
			if c.held && (!bytes.Contains(out, ahead) || aheadOfStream(t, back) != bytes.Index(out, stream)) {
				t.Errorf("the output holds the bytes ahead %v, the stream at %d; want them held, the stream at %d", bytes.Contains(out, ahead),
					aheadOfStream(t, back), bytes.Index(out, stream))
			}
		})
	}
}

// A WavPack stream holds a whole block: a block whose marker or size is damaged is the stream's where
// the block it leads into is the stream's too. Behind a stray tag that declares more than the file
// holds, a damaged block whose only witness is a "wvpk" header past the audio, declaring 808 MB and
// running on into the APE tag behind it, which a rewrite replaces, is no stream: the parse refuses the
// file, as it refuses a damaged first block that leads into no block.
func TestDamagedBlockWitnessedOnlyPastTheAudioIsNoStream(t *testing.T) {
	src := []byte("ID3000000000000000\x10\x04\x0000000\x00\x00\x00\x0000008A020000wvpk0000\x10\x04\x0000000\x00\x00\x00\x0000008002APETAGEX00000\x00\x00\x000000000A00000000")
	if _, err := wl.Parse(context.Background(), wl.BytesSource(src)); !errors.Is(err, waxerr.ErrInvalidData) {
		t.Errorf("parse error %v, want invalid data", err)
	}
}

// A WavPack stream whose first block states a size past the end of the file, read short to the block
// it leads into, reads otherwise once the bytes it states are there: a rewrite whose output holds them
// from where the stream starts, the tag it writes behind the stream then read as the block's, is
// refused; one whose output ends short of them goes ahead and reads back, the block still read short,
// as does a no-op. Any rewrite of the first file holds them; notags.wv stating 0x30303030 bytes is
// rewritten; stating 1000 bytes past its end, it takes an edit of its album, not one adding a cover of
// 4 KiB.
func TestWavPackFirstBlockStatingPastTheFileIsRewrittenShortOfIt(t *testing.T) {
	src := []byte("ID300000000wvpk9\x00\x00\x00\x10\x04000000000000000A00000000000000\x10\x040000000000000000000000")
	doc := mustParseBytes(t, src)
	if doc.Format() != wl.FormatWavPack {
		t.Fatalf("format %v, want WavPack", doc.Format())
	}
	if _, err := doc.Edit().Set(tag.Album, "Edited").Prepare(); !errors.Is(err, waxerr.ErrInvalidData) {
		t.Errorf("an edit: %v; want it refused", err)
	}
	if plan, err := doc.Edit().Prepare(); err != nil || !plan.IsNoOp() {
		t.Errorf("a no-op: %v; want it planned", err)
	}

	notags := readFixture(t, "../testdata/notags.wv")
	stating := func(n int) []byte {
		b := slices.Clone(notags)
		binary.LittleEndian.PutUint32(b[4:], uint32(n-8))
		return b
	}
	cover := slices.Concat(testfile.JPEG(), make([]byte, 4<<10))
	for _, c := range []struct {
		name  string
		src   []byte
		edit  func(*wl.Editor) *wl.Editor
		takes bool
	}{
		{"stating 0x30303030 bytes, an album", stating(0x30303038), func(e *wl.Editor) *wl.Editor { return e.Set(tag.Album, "Edited") }, true},
		{"stating 0x30303030 bytes, a cover", stating(0x30303038), func(e *wl.Editor) *wl.Editor {
			return e.AddPicture(wl.Picture{Type: wl.PicFrontCover, Data: cover})
		}, true},
		{"stating 1000 bytes past its end, an album", stating(len(notags) + 1000), func(e *wl.Editor) *wl.Editor { return e.Set(tag.Album, "Edited") }, true},
		{"stating 1000 bytes past its end, a cover", stating(len(notags) + 1000), func(e *wl.Editor) *wl.Editor {
			return e.AddPicture(wl.Picture{Type: wl.PicFrontCover, Data: cover})
		}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			doc := mustParseBytes(t, c.src)
			if doc.Capabilities().ReadOnly {
				t.Fatalf("read-only: %v; want a rewrite planned where its output ends short of the block", doc.Capabilities().ReadOnlyReason())
			}
			plan, err := c.edit(doc.Edit()).Prepare(wl.WithVerifyEssence())
			if !c.takes {
				if !errors.Is(err, waxerr.ErrInvalidData) {
					t.Errorf("the edit: %v; want it refused", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			out := applyToBytes(t, c.src, plan)
			if back := mustParseBytes(t, out); !essenceOf(t, out).Equal(essenceOf(t, c.src)) || back.Properties().First().TotalSamples != doc.Properties().First().TotalSamples {
				t.Errorf("read back %+v; want the stream as the file holds it", back.Properties().First())
			}
		})
	}
}

// A stray tag whose declared size ends on a WavPack marker inside the stream's first block, kept as
// the file holds it, finds the stream at that block only as the file ends: a "wvpk" header the end of
// the file cuts, behind the stream, comes whole once a rewrite writes the APE tag behind it, and the
// tag then reads to the marker inside the block. A rewrite that keeps the tag is refused, and a
// legacy strip is written and reads back.
func TestStrayTagFoundOnlyAsTheFileEndsIsStrippedNotKept(t *testing.T) {
	src := []byte("ID3\x040A\x00\x00\x00$0wvpk0\x00\x00\x00\x10\x040000000000000000000000000wvpk0000\x10\x04000000000000wvpk0000\x10\x04")
	doc := mustParseBytes(t, src)
	if doc.Format() != wl.FormatWavPack || aheadOfStream(t, doc) != 11 {
		t.Fatalf("format %v, %d bytes ahead of the stream; want WavPack at 11", doc.Format(), aheadOfStream(t, doc))
	}
	if _, err := doc.Edit().Set(tag.Album, "Edited").Prepare(); !errors.Is(err, waxerr.ErrInvalidData) || doc.Capabilities().StripOnlyReason() == nil {
		t.Fatalf("an edit keeping the tag: %v; want it refused and a strip written", err)
	}
	plan, err := doc.Edit().Set(tag.Album, "Edited").Prepare(wl.WithLegacyPolicy(wl.LegacyStrip))
	if err != nil {
		t.Fatal(err)
	}
	if back := mustParseBytes(t, applyToBytes(t, src, plan)); back.Fields().Album != "Edited" {
		t.Errorf("the strip reads album %q, want the edit", back.Fields().Album)
	}
}

// A stray tag kept with bytes between it and the stream, under an allocation limit below the window
// detection reads, is written as under the default limits: the check that a tag written behind the
// stream leaves it found where it is reads within the limit, as the parse does. That holds for a tag
// of a true size behind zeros, kept as it is, and for one declaring a size past the end of the file
// behind other bytes, its size written true. The output reads back with the edit and the tag.
func TestStrayTagKeptUnderALimitBelowAWindow(t *testing.T) {
	tg := testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "Tag Title"))
	for _, name := range []string{"notags.ape", "notags.wv", "chapters.mpc"} {
		audio := readFixture(t, filepath.Join("..", "testdata", name))
		for _, c := range []struct {
			shape string
			src   []byte
		}{
			{"true size", slices.Concat(tg, make([]byte, 100), audio)},
			{"size past the end", slices.Concat(declaring(tg, 1<<20), bytes.Repeat([]byte{0xAA}, 100), audio)},
		} {
			want, err := mustParseBytes(t, c.src).Edit().Set(tag.Album, "Edited").Prepare()
			if err != nil {
				t.Fatalf("%s, %s: %v", name, c.shape, err)
			}
			for _, kib := range []int64{24, 40, 60} {
				if int64(len(audio)) > kib<<10 {
					continue // the stream's first block or header is over the limit
				}
				t.Run(fmt.Sprintf("%s, %s, %d KiB", name, c.shape, kib), func(t *testing.T) {
					doc, err := wl.Parse(context.Background(), bytes.NewReader(c.src), wl.WithLimits(wl.Limits{MaxAllocBytes: kib << 10}))
					if err != nil {
						t.Fatal(err)
					}
					plan, err := doc.Edit().Set(tag.Album, "Edited").Prepare()
					if err != nil {
						t.Fatal(err)
					}
					if !slices.Equal(plan.Report().Operations, want.Report().Operations) {
						t.Errorf("operations %v; want %v, as under the default limits", plan.Report().Operations, want.Report().Operations)
					}
					back := mustParseBytes(t, applyToBytes(t, c.src, plan))
					if back.Fields().Album != "Edited" || !slices.ContainsFunc(back.Families(), func(f wl.FamilyValue) bool {
						return f.Family == wl.FamilyID3v2 && f.Legacy && f.Key == tag.Title && slices.Equal(f.Values, []string{"Tag Title"})
					}) {
						t.Errorf("read back album %q, families %+v; want the edit and the stray tag's title", back.Fields().Album, back.Families())
					}
				})
			}
		}
	}
}

// A tag of a true size whose last frame, a TALB, declares 110 bytes and holds 10, behind a PRIV that
// holds two MPEG frames: the TALB's ID bears out the PRIV, so the frames in it are the tag's and bound
// nothing. In v2.4 the PRIV's size reads two ways, and the TALB behind it settles which. The tag
// reads as long as it declares, its title read, and an edit keeps the stream.
func TestFrameAheadOfOneRunningOnIsBorneOutByItsID(t *testing.T) {
	mp3 := mp3Audio(t)
	for _, major := range []byte{3, 4} {
		size := testfile.BE32(110)
		if major == 4 {
			size = testfile.Syncsafe(110)
		}
		tg := testfile.ID3v2(major, testfile.TextFrame(major, "TIT2", "Tag Title"), testfile.ID3Frame(major, "PRIV", slices.Concat([]byte("owner\x00"), mp3Frames(2))),
			[]byte("TALB"), size, []byte{0, 0}, []byte("\x00Tag Album"))
		t.Run(fmt.Sprintf("v2.%d", major), func(t *testing.T) {
			src := slices.Concat(tg, mp3)
			doc := mustParseBytes(t, src)
			if e := leadingEntry(t, doc); e.Size != len(tg) || doc.Fields().Title != "Tag Title" || !essenceOf(t, src).Equal(essenceOf(t, mp3)) {
				t.Errorf("leading tag %+v, title %q; want its %d bytes read and the clean digest", e, doc.Fields().Title, len(tg))
			}
			plan, err := doc.Edit().Set(tag.Artist, "Edited").Prepare(wl.WithVerifyEssence())
			if err != nil {
				t.Fatal(err)
			}
			if out := applyToBytes(t, src, plan); !bytes.HasSuffix(out, mp3) || mustParseBytes(t, out).Fields().Title != "Tag Title" {
				t.Error("the edit did not keep the title and the stream")
			}
		})
	}
}

// A frame whose body holds MPEG frames that end where it ends, nothing of theirs behind them, is the
// tag's, borne out by that content, though no frame of a known ID follows it: behind it a frame of an
// unknown ID runs on into the stream, and the tag ends where that one begins, the PRIV in it, behind
// a title or as the tag's first frame. Free-format frames are so too, ahead of an ordinary stream or
// a free-format one: the last two show their length only by ending where the PRIV does. In v2.4 the
// PRIV's size reads two ways, and its content settles which. An MP3 edit keeps the PRIV in the tag,
// the stream behind it.
func TestFrameHoldingUnitsToItsEndIsTheTags(t *testing.T) {
	for _, c := range []struct {
		name         string
		content, mp3 []byte
	}{
		{"MPEG frames", mp3Frames(2), mp3Audio(t)},
		{"free-format frames", mp3FreeFrames(5, 653, false), mp3Audio(t)},
		{"free-format frames, the last padded", slices.Concat(mp3FreeFrames(4, 653, false), mp3FreeFrames(3, 653, true)[1306:]), mp3Audio(t)},
		{"free-format frames ahead of a free-format stream", mp3FreeFrames(5, 653, false), readFixture(t, freeformatMP3)},
	} {
		for _, major := range []byte{3, 4} {
			title := testfile.TextFrame(major, "TIT2", "Tag Title")
			priv := testfile.ID3Frame(major, "PRIV", slices.Concat([]byte("owner\x00"), c.content))
			size := testfile.BE32(10 + 100)
			if major == 4 {
				size = testfile.Syncsafe(10 + 100)
			}
			runsOn := slices.Concat([]byte("ZZZZ"), size, []byte{0, 0}, make([]byte, 10))
			mp3 := c.mp3
			for lead, frames := range map[string][][]byte{"behind a title": {title, priv, runsOn}, "first": {priv, runsOn}} {
				kept := 10 + len(slices.Concat(frames[:len(frames)-1]...))
				for name, over := range map[string]int{"past the end": len(mp3) + 1000, "overstating inside the file": len(mp3) / 2} {
					t.Run(fmt.Sprintf("%s/v2.%d/%s/%s", c.name, major, lead, name), func(t *testing.T) {
						src := slices.Concat(declaring(testfile.ID3v2(major, frames...), over), mp3)
						doc := mustParseBytes(t, src)
						if e := leadingEntry(t, doc); e.Size != kept || !essenceOf(t, src).Equal(essenceOf(t, mp3)) {
							t.Errorf("leading tag %+v; want its %d bytes, the PRIV in them, and the clean digest", e, kept)
						}
						plan, err := doc.Edit().Set(tag.Artist, "Edited").Prepare(wl.WithVerifyEssence())
						if err != nil {
							t.Fatal(err)
						}
						if out := applyToBytes(t, src, plan); !bytes.HasSuffix(out, src[kept:]) || !bytes.Contains(out, priv) {
							t.Error("the edit did not keep the PRIV in the tag and every byte behind it")
						}
					})
				}
			}
		}
	}
}

// MPEG frames in the body of a tag's last frame that run on to the end of the file are the stream,
// though they end where that frame ends: units that run to the end of the file are the audio. The
// tag, whose size runs past that end, is read up to the frame that holds them, in v2.3 and in v2.4.
func TestFramesInALastFrameRunningToTheEndOfTheFileAreTheStream(t *testing.T) {
	audio := mp3Frames(5)
	for _, major := range []byte{3, 4} {
		src := declaring(testfile.ID3v2(major, testfile.TextFrame(major, "TIT2", "Tag Title"), testfile.ID3Frame(major, "PRIV", slices.Concat([]byte("owner\x00"), audio))), 1000)
		doc := mustParseBytes(t, src)
		if e := leadingEntry(t, doc); doc.Format() != wl.FormatMP3 || e.Size != 30 || !essenceOf(t, src).Equal(essenceOf(t, audio)) {
			t.Errorf("v2.%d: format %v, leading tag %+v; want MP3 read from the frames in the PRIV, the tag its 30 bytes ahead of it", major, doc.Format(), e)
		}
	}
}

// cutMarkerAtDeclaredEnd is a WavPack block behind a leading tag that declares 46 bytes and whose
// frames end at 10; the block opens at 11, runs to the end of the file at 59, and holds a block
// marker at 46 whose header the end of the file cuts short.
var cutMarkerAtDeclaredEnd = []byte("ID3\x04\x00\x00\x00\x00\x00$xwvpk(\x00\x00\x00\x10\x04\x00\x00:\x11\x00\x00\x00\x00\x00\x00:\x11\x00\x00\x01\x10\x80\x08\x00\x00\x02\x00\x00\x00xwvpk(\x00\x00\x00\x10\x04\x00\x00\x00")

// A WavPack whose block holds a marker cut short where the stray tag declares its end reads from that
// block, the stream one byte behind the tag, and so does one whose bytes behind the audio, an APE tag
// or zeros, make that marker's header whole: a marker of the stream's own format inside the body of
// its block that does not agree with the block is the block's content, no stream at the declared
// end. An edit writes and reads back with the audio where it was. With nothing behind the audio the
// edit read back alike before that rule too, as a rewrite writes the stray tag declaring the 10
// bytes it is read to, so the marker is no declared end any more; with bytes behind it, a stream was
// confirmed at the declared end, and the tag is kept as it is.
func TestBlockHoldingACutMarkerAtTheDeclaredEndIsTheStream(t *testing.T) {
	src := cutMarkerAtDeclaredEnd
	block := essenceOf(t, src[11:])
	for _, c := range []struct {
		name   string
		behind []byte
		lead   []byte // what the edit writes ahead of the block
	}{
		{"nothing behind the audio", nil, trueSized(src[:11], 10)},
		{"an APE tag behind the audio", apeTagText(map[string]string{"Title": "Behind"}), src[:11]},
		{"zeros behind the audio", make([]byte, 64), src[:11]},
	} {
		t.Run(c.name, func(t *testing.T) {
			src := slices.Concat(src, c.behind)
			fromBlock := func(doc *wl.Document) bool {
				return slices.ContainsFunc(doc.Warnings(), func(w wl.Warning) bool {
					return w.Code == wl.WarnLeadingBytes && strings.HasPrefix(w.Message, "1 byte(s) sit between")
				})
			}
			doc := mustParseBytes(t, src)
			if e := leadingEntry(t, doc); doc.Format() != wl.FormatWavPack || e.Size != 10 || !fromBlock(doc) {
				t.Fatalf("format %v, leading tag %+v, warnings %v; want WavPack read from the block at 11", doc.Format(), e, doc.Warnings())
			}
			if !essenceOf(t, src).Equal(block) {
				t.Error("the digest is not the block's")
			}
			plan, err := doc.Edit().Set(tag.Title, "Edited").Prepare(wl.WithVerifyEssence())
			if err != nil {
				t.Fatal(err)
			}
			out := applyToBytes(t, src, plan)
			re := mustParseBytes(t, out)
			if re.Fields().Title != "Edited" || !fromBlock(re) || !bytes.HasPrefix(out, c.lead) || !essenceOf(t, out).Equal(block) {
				t.Errorf("after the edit: title %q, warnings %v; want the edit read from the block at 11", re.Fields().Title, re.Warnings())
			}
		})
	}
}

// markerPastTheAudio is a WavPack block of 40 bytes at 11, behind a v2.4 tag that flags an extended
// header and declares its end at 46, and one byte; the block holds at 46 a marker whose header,
// stating a size past the end of the file, runs past the block's end at 51 into 4 bytes of junk and
// an APE tag holding 24 bytes it does not read. FuzzParse found it.
var markerPastTheAudio = []byte("ID3\x040A\x00\x00\x00$0wvpk \x00\x00\x00\x10\x04\x00000000\x00\x00\x00000010010000000wvpk0000\x10\x0400000000000000000000000APETAGEX00008\x00\x00\x000000000A00000000")

// A marker of the stream's own format inside a block's body whose header runs past the block's end,
// into the bytes behind the audio, where no block follows, is the block's content whether or not it
// agrees with the block: a rewrite writes those bytes anew, so judged by them, the stream would start
// at the block before an edit and at the marker after one, as the title written makes it agree. The
// file reads from the block at 11, and an edit writes and reads back with the audio where it was.
func TestMarkerWhoseHeaderRunsPastTheAudioIsItsBlocks(t *testing.T) {
	src := markerPastTheAudio
	block := essenceOf(t, src)
	doc := mustParseBytes(t, src)
	if ahead := aheadOfStream(t, doc); doc.Format() != wl.FormatWavPack || ahead != 11 {
		t.Fatalf("format %v, %d bytes ahead of the stream; want WavPack read from the block at 11", doc.Format(), ahead)
	}
	for _, title := range []string{"Edited", "fuzz"} {
		plan, err := doc.Edit().Set(tag.Title, title).Prepare(wl.WithVerifyEssence())
		if err != nil {
			t.Fatal(err)
		}
		var w writerTo
		if _, _, err := plan.Execute(context.Background(), wl.WriteTo(&w, wl.BytesSource(src))); err != nil {
			t.Errorf("title %q: %v", title, err)
			continue
		}
		re := mustParseBytes(t, w.b)
		if re.Fields().Title != title || aheadOfStream(t, re) != 11 || !essenceOf(t, w.b).Equal(block) {
			t.Errorf("after the edit: title %q, %d bytes ahead of the stream; want %q read from the block at 11, the digest kept",
				re.Fields().Title, aheadOfStream(t, re), title)
		}
	}
}

// A sync inside a frame's stated body whose head reaches past the frame's stated end is still judged
// by its agreement where frames run on from it past there: they are the stream's, not bytes behind
// the audio. MP3 frames of 417 bytes, the second flagging a padding byte it lacks, so the third
// opens a byte short of the end the second states, behind a tag whose last frame runs 30 bytes on
// into the stream past the end of the file, read as the clean stream.
func TestFrameOverstatingItsLengthByAByteIsTheStream(t *testing.T) {
	frames := mp3Frames(40)
	frames[417+2] |= 0x02
	keepsTheStream(t, slices.Concat(declaring(overrunningTag(3, 30), len(frames)+1000), frames), frames, true)
}

// The stream the resolution of a tag of a wrong size found is the one detection takes, not a sync
// in the body of a frame it passed over: an MPEG frame pair in a PRIV ahead of a frame that runs on
// into the stream leaves the file that stream, in v2.4 too, where the PRIV's size reads two ways and
// the frame of a known ID behind it settles which.
func TestDetectionTakesTheStreamTheResolutionFound(t *testing.T) {
	for _, major := range []byte{3, 4} {
		size := testfile.BE32(10 + 100)
		if major == 4 {
			size = testfile.Syncsafe(10 + 100)
		}
		frames := slices.Concat(testfile.TextFrame(major, "TIT2", "Tag Title"),
			testfile.ID3Frame(major, "PRIV", slices.Concat([]byte("owner\x00"), mp3Frames(2))),
			[]byte("TALB"), size, []byte{0, 0}, []byte("\x00Tag Album"))
		for _, s := range taggedStreams(t) {
			if s.name != "FLAC" && s.name != "WavPack" && s.name != "MP3" {
				continue
			}
			for name, over := range map[string]int{"past the end": len(s.data) + 1000, "overstating inside the file": len(s.data) / 2} {
				t.Run(fmt.Sprintf("v2.%d/%s/%s", major, s.name, name), func(t *testing.T) {
					keepsTheStream(t, slices.Concat(declaring(testfile.ID3v2(major, frames), over), s.data), s.data, s.own)
				})
			}
		}
	}
}

// A v2.4 tag that reads two ways no structure tells apart (its last frame 128 bytes or more, bytes
// no frame holds behind it, neither walk ending where anything begins) cannot be rewritten without
// perhaps writing one of its frames cut short or run on, nor written with a true size, which would
// cut one reading's frames short: ahead of an MP3 the file is read-only, and as a stray tag ahead
// of FLAC or WavPack only a legacy strip, which drops it, is written. It does not matter which way
// the sizes were written, and its one read warning says the sizes read two ways. A header of stale
// bytes that neither reading steps over parts nothing. Where the frame at which the two readings
// part settles it (a size byte of 0x80 or more there or ahead of it, a data-length indicator, a
// cover ending where one reading ends, a character the sync-safe reading cuts, zero padding,
// remains of an older tag behind a text frame), the tag reads that way and an edit goes through,
// a stray tag reading the same way once written with its true size.
func TestTagReadingTwoWaysRefusesAnEdit(t *testing.T) {
	long := strings.Repeat("c", 300)
	title := testfile.TextFrame(4, "TIT2", "Tag Title")
	plainFrame := func(id string, flags byte, body []byte) []byte {
		return slices.Concat([]byte(id), testfile.BE32(len(body)), []byte{0, flags}, body)
	}
	cs := func(n int) string { return strings.Repeat("c", n) }
	latin1 := func(text string) []byte { return append([]byte("\x00eng\x00"), text...) }
	euros := strings.Repeat("\xe2\x82\xac", 98) // read sync-safe, its 299-byte frame is cut inside a character
	png := slices.Concat(testfile.PNG(), bytes.Repeat([]byte{0xAB}, 242), []byte("\x00\x00\x00\x00IEND\xae\x42\x60\x82"))
	cover := slices.Concat([]byte("\x00image/png\x00\x03\x00"), png) // 300 bytes: 172 read sync-safe
	// The same cover holding, where its size read sync-safe ends, bytes a codec sniffs as an MPEG frame.
	synced := slices.Concat(cover[:172], []byte("\xff\xf4\xe9\x81\x51\xfc\xa1\xdb\x77\x55\x4e\x22"), cover[184:])
	stale := bytes.Repeat([]byte("stale tag bytes "), 30)
	remains := slices.Concat([]byte{1, 2}, testfile.TextFrame(4, "TPE1", "Old Artist"), testfile.TextFrame(4, "TALB", "Old Album"), stale)
	for _, c := range []struct {
		name    string
		lead    []byte // the tag, then the bytes behind it
		comment string // as read, "" for none
		picture []byte
		refused bool
	}{
		{"plain sizes", slices.Concat(testfile.ID3v2(4, title, plainFrame("COMM", 0, latin1(long))), stale), "", nil, true},
		{"sync-safe sizes", slices.Concat(testfile.ID3v2(4, title, testfile.ID3Frame(4, "COMM", latin1(cs(200)))), stale), "", nil, true},
		{"a data-length indicator beside the unsynchronisation flag", slices.Concat(testfile.ID3v2(4, title,
			testfile.ID3FrameFlags(4, "COMM", [2]byte{0, 0x03}, slices.Concat(testfile.Syncsafe(201), latin1(cs(196))))), stale), "", nil, true},

		{"frames whose sizes read one way, stale bytes behind", slices.Concat(testfile.ID3v2(4, title), stale), "", nil, false},
		{"a 200-byte comment, size byte 0xC8", slices.Concat(testfile.ID3v2(4, title, plainFrame("COMM", 0, latin1(cs(195)))), stale), cs(195), nil, false},
		{"a size byte of 0x80 or more ahead of the frame where the readings part", slices.Concat(testfile.ID3v2(4, title,
			plainFrame("USLT", 0, latin1(cs(195))), plainFrame("COMM", 0, latin1(long[:295]))), stale), long[:295], nil, false},
		{"a size byte of 0x80 or more ahead of a cover holding a sync where the sync-safe reading ends it", slices.Concat(testfile.ID3v2(4, title,
			plainFrame("USLT", 0, latin1(cs(195))), plainFrame("APIC", 0, synced)), stale), "", synced[13:], false},
		{"a data-length indicator", slices.Concat(testfile.ID3v2(4, title,
			testfile.ID3FrameFlags(4, "COMM", [2]byte{0, 0x01}, slices.Concat(testfile.Syncsafe(201), latin1(cs(196))))), stale), cs(196), nil, false},
		{"a cover", slices.Concat(testfile.ID3v2(4, title, plainFrame("APIC", 0, cover)), stale), "", png, false},
		{"a comment cut inside a UTF-8 character", slices.Concat(testfile.ID3v2(4, title, plainFrame("COMM", 0, append([]byte("\x03eng\x00"), euros...))), stale), euros, nil, false},
		{"zero padding behind a 200-character comment", slices.Concat(testfile.ID3v2(4, title, testfile.ID3Frame(4, "COMM", latin1(cs(200)))), make([]byte, 300)), cs(200), nil, false},
		{"remains of a tag behind a text frame", slices.Concat(testfile.ID3v2(4, title, testfile.ID3Frame(4, "COMM", latin1(cs(200)))), remains), cs(200), nil, false},
	} {
		for _, s := range taggedStreams(t) {
			if s.name != "MP3" && s.name != "FLAC" && s.name != "WavPack" {
				continue
			}
			for name, over := range map[string]int{"past the end": len(s.data) + 1000, "overstating inside the file": len(s.data) / 2} {
				t.Run(c.name+"/"+s.name+"/"+name, func(t *testing.T) {
					src := slices.Concat(declaring(c.lead, over), s.data)
					doc := mustParseBytes(t, src)
					if !essenceOf(t, src).Equal(essenceOf(t, s.data)) {
						t.Error("the digest differs from the clean file's")
					}
					if c.refused {
						if ws := doc.Warnings(); countWarning(ws, wl.WarnMalformedTagEntry) != 1 || !slices.ContainsFunc(ws, func(w wl.Warning) bool {
							return w.Code == wl.WarnMalformedTagEntry && strings.Contains(w.Message, "two ways")
						}) {
							t.Errorf("warnings %v, want one reporting the declared size and the sizes reading two ways", ws)
						}
						if !s.own {
							writtenOnlyStripped(t, src, s.data, "two ways")
							return
						}
						if _, err := doc.Edit().Set(tag.Artist, "Edited").Prepare(); !errors.Is(err, waxerr.ErrInvalidData) ||
							!strings.Contains(err.Error(), "two ways") || !strings.HasSuffix(err.Error(), "refusing to rewrite") {
							t.Errorf("edit: err = %v, want it refused as invalid data, the sizes reading two ways", err)
						}
						if caps := doc.Capabilities(); !caps.ReadOnly {
							t.Error("writable, want read-only")
						}
						return
					}
					readsWhole(t, "", doc, c.comment, c.picture)
					plan, err := doc.Edit().Set(tag.Artist, "Edited").Prepare(wl.WithVerifyEssence())
					if err != nil {
						t.Fatal(err)
					}
					out := applyToBytes(t, src, plan)
					re := mustParseBytes(t, out)
					if !slices.Equal(re.Fields().Artists, []string{"Edited"}) || !essenceOf(t, out).Equal(essenceOf(t, s.data)) {
						t.Errorf("after the edit artist %q; want the edit and the clean digest", re.Fields().Artists)
					}
					readsWhole(t, "after the edit: ", re, c.comment, c.picture)
				})
			}
		}
	}
}

// A v2.4 tag of a size in doubt whose last frame's size reads two ways, where one walk ends where a
// stream begins and the other on bytes no frame holds: the frame's own bytes speak ahead of where
// the walks end. A frame written sync-safe, 700 bytes, behind which 640 stale bytes, as many as its
// size read plain adds, end where the stream begins: a cover whose image ends where the sync-safe
// reading ends it, or a comment whose plain reading would take in remains of an older tag, reads
// sync-safe, the stale bytes no part of it. A cover written plain whose sync-safe reading ends on
// bytes a codec sniffs as a stream, its image ending where the plain reading ends it, reads plain.
// The frame reads whole, the digest is the clean file's, and an edit keeps both.
func TestFrameOwnBytesOutrankWhereAWalkEnds(t *testing.T) {
	title := testfile.TextFrame(4, "TIT2", "Tag Title")
	stale := bytes.Repeat([]byte("stale tag bytes "), 40)
	pngEnd := []byte("\x00\x00\x00\x00IEND\xae\x42\x60\x82")
	pic := func(n int) []byte {
		body := slices.Concat([]byte("\x00image/png\x00\x03\x00"), testfile.PNG())
		return slices.Concat(body, bytes.Repeat([]byte{0xAB}, n-len(body)-len(pngEnd)), pngEnd)
	}
	cover := pic(700)
	remains := slices.Concat([]byte{1, 2}, testfile.TextFrame(4, "TPE1", "Old Artist"), testfile.TextFrame(4, "TALB", "Old Album"))
	long := strings.Repeat("c", 695)
	plain := pic(300) // 172 bytes read sync-safe
	synced := slices.Concat(plain[:172], []byte("\xff\xf4\xe9\x81\x51\xfc\xa1\xdb\x77\x55\x4e\x22"), plain[184:])
	for _, c := range []struct {
		name    string
		lead    []byte
		comment string
		picture []byte
	}{
		{"a cover whose image ends where the sync-safe reading ends it", slices.Concat(testfile.ID3v2(4, title, testfile.ID3Frame(4, "APIC", cover)), stale), "", cover[13:]},
		{"a comment whose plain reading takes in remains of an older tag", slices.Concat(testfile.ID3v2(4, title,
			testfile.ID3Frame(4, "COMM", append([]byte("\x00eng\x00"), long...))), remains, stale[len(remains):]), long, nil},
		{"a cover written plain whose sync-safe reading ends on a sync inside it", slices.Concat(testfile.ID3v2(4, title,
			slices.Concat([]byte("APIC"), testfile.BE32(len(synced)), []byte{0, 0}, synced)), stale[:100]), "", synced[13:]},
	} {
		for _, s := range taggedStreams(t) {
			if s.name != "MP3" && s.name != "FLAC" && s.name != "WavPack" {
				continue
			}
			for name, over := range map[string]int{"past the end": len(s.data) + 1000, "overstating inside the file": len(s.data) / 2} {
				t.Run(c.name+"/"+s.name+"/"+name, func(t *testing.T) {
					src := slices.Concat(declaring(c.lead, over), s.data)
					doc := mustParseBytes(t, src)
					if !essenceOf(t, src).Equal(essenceOf(t, s.data)) {
						t.Errorf("the digest differs from the clean file's; leading tag %+v", leadingEntry(t, doc))
					}
					readsWhole(t, "", doc, c.comment, c.picture)
					plan, err := doc.Edit().Set(tag.Artist, "Edited").Prepare(wl.WithVerifyEssence())
					if err != nil {
						t.Fatal(err)
					}
					out := applyToBytes(t, src, plan)
					re := mustParseBytes(t, out)
					if !slices.Equal(re.Fields().Artists, []string{"Edited"}) || !essenceOf(t, out).Equal(essenceOf(t, s.data)) {
						t.Errorf("after the edit artist %q; want the edit and the clean digest", re.Fields().Artists)
					}
					readsWhole(t, "after the edit: ", re, c.comment, c.picture)
				})
			}
		}
	}
}

// A v2.4 tag of a size in doubt whose last frame's size reads two ways, its sync-safe reading ending
// where the stream begins, is not believed for its plain reading's reaching the declared end through
// zeros of the stream's own: a FLAC padding block behind a cover whose image ends where the
// sync-safe reading ends it, or behind a comment, and the zeros of an MP3's Info frame, of 128 kbps
// or free-format, behind a comment. Nothing opens where the size ends. The file reads with the clean
// stream's digest, and an edit keeps the frame whole and the stream, an MP3's byte for byte.
func TestPlainReadingThroughTheStreamsZerosIsNotBelieved(t *testing.T) {
	title := testfile.TextFrame(4, "TIT2", "Tag Title")
	long := strings.Repeat("c", 295)
	comment := testfile.ID3Frame(4, "COMM", append([]byte("\x00eng\x00"), long...)) // 300 bytes: 556 read plain
	jpeg := slices.Concat([]byte("\x00image/jpeg\x00\x03\x00"), testfile.JPEG())
	jpeg = slices.Concat(jpeg, bytes.Repeat([]byte{0xA5}, 600-len(jpeg)-2), []byte{0xFF, 0xD9}) // 600 bytes: 1112 read plain
	flac := readFixture(t, notagsFLAC)
	for _, c := range []struct {
		name     string
		lead     []byte
		stream   []byte
		overs    []int
		comment  string
		picture  []byte
		ownsTags bool
	}{
		{"FLAC, a cover", testfile.ID3v2(4, title, testfile.ID3Frame(4, "APIC", jpeg)), flac, []int{520, 1000, 3000, 8000}, "", jpeg[14:], false},
		{"FLAC, a comment", testfile.ID3v2(4, title, comment), flac, []int{300, 1000, 8000}, long, nil, false},
		{"MP3 of 128 kbps", testfile.ID3v2(4, title, comment), mp3InfoStream(100, 128, 576, 1080), []int{260, 300, 400}, long, nil, true},
		{"free-format MP3", testfile.ID3v2(4, title, comment), readFixture(t, freeformatMP3), []int{300, 400, 600}, long, nil, true},
	} {
		for _, over := range c.overs {
			t.Run(fmt.Sprintf("%s/%d over", c.name, over), func(t *testing.T) {
				src := slices.Concat(declaring(c.lead, over), c.stream)
				doc := mustParseBytes(t, src)
				if clean := mustParseBytes(t, c.stream); doc.Format() != clean.Format() || !essenceOf(t, src).Equal(essenceOf(t, c.stream)) ||
					doc.Properties().Duration() != clean.Properties().Duration() {
					t.Fatalf("format %v, %v; want %v, %v, with the clean digest; leading tag %+v", doc.Format(), doc.Properties().Duration(),
						clean.Format(), clean.Properties().Duration(), leadingEntry(t, doc))
				}
				readsWhole(t, "", doc, c.comment, c.picture)
				plan, err := doc.Edit().Set(tag.Artist, "Edited").Prepare(wl.WithVerifyEssence())
				if err != nil {
					t.Fatal(err)
				}
				out := applyToBytes(t, src, plan)
				if c.ownsTags && !bytes.Contains(out, c.stream) || !essenceOf(t, out).Equal(essenceOf(t, c.stream)) {
					t.Errorf("the edit took bytes of the stream")
				}
				readsWhole(t, "after the edit: ", mustParseBytes(t, out), c.comment, c.picture)
			})
		}
	}
}

// A v2.4 tag as long as it declares, the stream right behind it and none inside it, whose sizes read
// two ways that both end short of that on bytes no frame holds, is read by the reading the frame
// where they part settles, as a tag of a size in doubt is: frames written plain, a comment whose
// sync-safe reading cuts a UTF-8 character, then text. The comment reads whole, the digest is the
// clean file's, and an edit keeps the comment, dropping the text behind it alone.
func TestKeptTagReadingTwoWaysIsReadByItsPartingFrame(t *testing.T) {
	text := strings.Repeat("a\xc3\xa9bcdefgh", 30) // 305 bytes with its fields: 177 read sync-safe
	plain := func(id string, body []byte) []byte {
		return slices.Concat([]byte(id), testfile.BE32(len(body)), []byte{0, 0}, body)
	}
	lead := testfile.ID3v2(4, plain("TIT2", []byte("\x03Title")), plain("COMM", append([]byte("\x03eng\x00"), text...)),
		bytes.Repeat([]byte("More text here, no frame at all. "), 6))
	for _, s := range taggedStreams(t) {
		if s.name != "MP3" && s.name != "FLAC" {
			continue
		}
		t.Run(s.name, func(t *testing.T) {
			src := slices.Concat(lead, s.data)
			doc := mustParseBytes(t, src)
			if !essenceOf(t, src).Equal(essenceOf(t, s.data)) {
				t.Errorf("the digest differs from the clean file's; leading tag %+v", leadingEntry(t, doc))
			}
			readsWhole(t, "", doc, text, nil)
			plan, err := doc.Edit().Set(tag.Artist, "Edited").Prepare(wl.WithVerifyEssence())
			if err != nil {
				t.Fatal(err)
			}
			out := applyToBytes(t, src, plan)
			if !essenceOf(t, out).Equal(essenceOf(t, s.data)) {
				t.Error("the edit changed the digest")
			}
			readsWhole(t, "after the edit: ", mustParseBytes(t, out), text, nil)
		})
	}
}

// A v2.4 tag's two readings part at a cover whose image ends where the plain reading ends the frame,
// while the sync-safe reading ends it inside the image on the header of a known frame: the image's
// own bytes settle the readings ahead of that header. The cover reads whole, the artist behind it is
// read, and an edit keeps both.
func TestCoverEndingWithOneReadingOutranksAFrameIDBehindTheOther(t *testing.T) {
	mp3 := mp3Audio(t)
	pngEnd := []byte("\x00\x00\x00\x00IEND\xae\x42\x60\x82")
	body := slices.Concat([]byte("\x00image/png\x00\x03\x00"), testfile.PNG())
	body = slices.Concat(body, bytes.Repeat([]byte{0xA5}, 300-len(body)-len(pngEnd)), pngEnd)
	copy(body[172:], slices.Concat([]byte("TALB"), testfile.Syncsafe(158), []byte{0, 0})) // where its size read sync-safe ends it
	apic := slices.Concat([]byte("APIC"), testfile.BE32(300), []byte{0, 0}, body)
	unknown := slices.Concat([]byte("ZZZZ"), testfile.Syncsafe(4), []byte{0, 0}, []byte("zzzz"))
	lead := testfile.ID3v2(4, testfile.TextFrame(4, "TIT2", "Title"), apic, unknown, testfile.TextFrame(4, "TPE1", "Artist"), bytes.Repeat([]byte{1}, 40))
	for name, over := range map[string]int{"past the end": len(mp3) + 1000, "overstating inside the file": len(mp3) / 2} {
		t.Run(name, func(t *testing.T) {
			src := slices.Concat(declaring(lead, over), mp3)
			doc := mustParseBytes(t, src)
			readsWhole(t, "", doc, "", body[13:])
			if a := doc.Fields().Artists; !slices.Equal(a, []string{"Artist"}) {
				t.Errorf("artists %q, want the frame behind the cover read", a)
			}
			plan, err := doc.Edit().Set(tag.Album, "Edited").Prepare(wl.WithVerifyEssence())
			if err != nil {
				t.Fatal(err)
			}
			re := mustParseBytes(t, applyToBytes(t, src, plan))
			readsWhole(t, "after the edit: ", re, "", body[13:])
			if a := re.Fields().Artists; !slices.Equal(a, []string{"Artist"}) {
				t.Errorf("after the edit artists %q, want the artist kept", a)
			}
		})
	}
}

// A copy of a stream's head cut short where the stream begins is no part of it, though the stream's
// first unit lies inside the body the copy's last unit states: that unit opens units that run on,
// one after another, past where the cut one's body would end, so the cut one is stale, whatever its
// length, and the stream starts there, as do whole units ahead of it, two WavPack blocks spanning
// more than 16 KiB among them. A WavPack's first block cut 1000 or 5000 bytes short, its first two
// blocks and its third cut 1000 bytes short, first blocks of 20 KiB and 100 KiB cut 1000 bytes
// short, MPEG frames and ADTS frames cut inside the second, and MPEG frames no two alike cut where
// the second's header ends, a header every frame of theirs opens with. A unit inside a body that no
// unit follows stays the body's own (TestBlockHoldingACutMarkerAtTheDeclaredEndIsTheStream).
func TestCutCopyOfAStreamsHeadIsNoStreamStart(t *testing.T) {
	wv, mp3, aac := readFixture(t, sampleWV), mp3Audio(t), readFixture(t, notagsAAC)
	title := testfile.TextFrame(3, "TIT2", "Tag Title")
	// blocks is a WavPack stream of six blocks, each a whole sample group with a body n bytes long.
	blocks := func(n int) []byte {
		var out []byte
		for i := range 6 {
			body := make([]byte, n)
			for k := range body {
				body[k] = byte(k*7 + i)
			}
			out = append(out, wvGroupBlock(1|wvRate44k|wvInitial|wvFinal, 6*4410, uint32(i*4410), 4410, body)...)
		}
		return out
	}
	wv20, wv100 := blocks(20<<10), blocks(100<<10)
	var distinct []byte // frames no two alike
	for i := range 40 {
		f := slices.Concat([]byte{0xFF, 0xFB, 0x90, 0x00}, make([]byte, 413))
		for k := 4; k < len(f); k += 8 {
			f[k], f[k+1] = byte(i+1), byte((i+1)>>8)
		}
		distinct = append(distinct, f...)
	}
	for _, c := range []struct {
		name          string
		stale, stream []byte
		own           bool
	}{
		{"WavPack, its first block cut 1000 bytes short", wv[:14744-1000], wv, false},
		{"WavPack, its first block cut 5000 bytes short", wv[:14744-5000], wv, false},
		{"WavPack, its first two blocks and its third cut 1000 bytes short", wv[:56010-1000], wv, false},
		{"WavPack, its 20 KiB first block cut 1000 bytes short", wv20[:32+20<<10-1000], wv20, false},
		{"WavPack, its 100 KiB first block cut 1000 bytes short", wv100[:32+100<<10-1000], wv100, false},
		{"MP3, its first frames cut inside the second", mp3[:156+100], mp3, true},
		{"ADTS, its first frames cut inside the second", aac[:484+100], aac, true},
		{"MP3 frames no two alike, cut where the second's header ends", distinct[:417+4], distinct, true},
	} {
		for name, over := range map[string]int{"past the end": len(c.stream) + 1000, "overstating inside the file": len(c.stream) / 2} {
			t.Run(c.name+"/"+name, func(t *testing.T) {
				keepsTheStream(t, slices.Concat(declaring(testfile.ID3v2(3, title, c.stale), over), c.stream), c.stream, c.own)
			})
		}
	}
}

// readsWhole checks that doc reads its leading ID3v2 tag's comment and picture as want and pic, the
// format's own or a stray tag's legacy content.
func readsWhole(t *testing.T, when string, doc *wl.Document, want string, pic []byte) {
	t.Helper()
	var comments []string
	var pics []wl.Picture
	if doc.Format() == wl.FormatMP3 {
		comments, pics = doc.Fields().Comment, doc.Pictures()
	} else {
		for _, f := range doc.Families() {
			if f.Family == wl.FamilyID3v2 && f.Legacy && f.Key == tag.Comment {
				comments = f.Values
			}
		}
		if l := doc.LegacyContent(); len(l) == 1 {
			pics = l[0].Pictures
		}
	}
	if want != "" && !slices.Equal(comments, []string{want}) {
		t.Errorf("%scomment %q, want the %d bytes the tag holds", when, comments, len(want))
	}
	if pic != nil && (len(pics) != 1 || !bytes.Equal(pics[0].Data, pic)) {
		t.Errorf("%s%d pictures, want the whole %d-byte cover", when, len(pics), len(pic))
	}
}

// A tag of a true size whose frame sizes read two ways is read by the reading that reaches its end,
// not by a vote that counts the known frame IDs each meets: a PRIV of plain size 305 holds, 177
// bytes in where its size read sync-safe ends, a "TALB" frame that reading would take.
func TestTagReadByTheReadingThatReachesItsEnd(t *testing.T) {
	body := slices.Concat(make([]byte, 177), []byte("TALB"), testfile.Syncsafe(50), []byte{0, 0}, bytes.Repeat([]byte("x"), 118))
	lead := testfile.ID3v2(4, testfile.TextFrame(4, "TIT2", "Tag Title"), slices.Concat([]byte("PRIV"), testfile.BE32(len(body)), []byte{0, 0}, body))
	for _, s := range taggedStreams(t) {
		if s.name != "MP3" && s.name != "FLAC" {
			continue
		}
		t.Run(s.name, func(t *testing.T) {
			doc := mustParseBytes(t, slices.Concat(lead, s.data))
			if e := leadingEntry(t, doc); e.Size != len(lead) || strings.Contains(e.Note, "unparsed") || hasWarning(doc, wl.WarnMalformedTagEntry) {
				t.Errorf("leading tag %+v, warnings %v; want its %d bytes read whole", e, doc.Warnings(), len(lead))
			}
			album := doc.Fields().Album != ""
			if !s.own {
				album = hasFamily(doc, wl.FamilyID3v2, tag.Album)
			}
			if album {
				t.Error("the tag reads an album its PRIV frame holds")
			}
		})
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

// A v2.4 tag in a WAV chunk whose sizes are plain, one of them holding a byte of 0x80 or more, reads
// every frame plain, though its cover read sync-safe would end on ten zero bytes, as padding does:
// a sync-safe writer writes no such byte. An edit keeps the whole cover.
func TestChunkTagWithAHighSizeByteReadsPlain(t *testing.T) {
	plainFrame := func(id string, body []byte) []byte {
		return slices.Concat([]byte(id), testfile.BE32(len(body)), []byte{0, 0}, body)
	}
	comment := slices.Concat([]byte("\x00eng\x00"), bytes.Repeat([]byte("c"), 195)) // 200 bytes: 0xC8
	head := []byte("\x00image/png\x00\x03\x00")
	img := slices.Concat(testfile.PNG(), bytes.Repeat([]byte{0xAB}, 172-len(head)-len(testfile.PNG())), make([]byte, 10),
		bytes.Repeat([]byte{0xCD}, 300-182)) // with the head, 300 bytes
	tg := testfile.ID3v2(4, testfile.TextFrame(4, "TIT2", "Title"), plainFrame("COMM", comment), plainFrame("APIC", slices.Concat(head, img)))
	src := testfile.WAV(testfile.WAVFmtPCM(), wavID3(tg), testfile.WAVData(800))
	doc := mustParseBytes(t, src)
	if pics := doc.Pictures(); len(pics) != 1 || !bytes.Equal(pics[0].Data, img) || hasWarning(doc, wl.WarnMalformedTagEntry) {
		t.Errorf("%d pictures, warnings %v; want the whole %d-byte cover", len(pics), doc.Warnings(), len(img))
	}
	plan, err := doc.Edit().Set(tag.Artist, "Edited").Prepare()
	if err != nil {
		t.Fatal(err)
	}
	if pics := mustParseBytes(t, applyToBytes(t, src, plan)).Pictures(); len(pics) != 1 || !bytes.Equal(pics[0].Data, img) {
		t.Errorf("after the edit %d pictures, want the whole %d-byte cover", len(pics), len(img))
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
// none of its findings fixable: an MP3 or ADTS whose leading tag's sizes read two ways. An MP3 whose
// stream lies over a window past its tag's frames is no such file: its fix holds the bytes ahead of
// the stream in a GEOB frame of the tag and removes the transcoder stamp. A WavPack whose stream opens with
// a block whose marker is damaged refuses a legacy strip, which would leave the file opening with
// it, so lint leaves the strip out of the fix, which still removes the transcoder stamp: behind a
// tag whose frame runs on into the block, kept as bytes ahead of the stream, and right behind a tag
// that holds nothing but the title the tags hold, where only the refusal keeps the strip out.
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
	t.Run("MP3, a stream over a window past the tag's frames", func(t *testing.T) {
		src := slices.Concat(declaring(testfile.ID3v2(3, testfile.TextFrame(3, "TSSE", "Lavf58.76.100")), len(far)+len(mp3)+1000), far, mp3)
		doc := mustParseBytes(t, src)
		if caps := doc.Capabilities(); caps.ReadOnly {
			t.Fatalf("read-only: %v", caps.ReadOnlyReason())
		}
		if fs := doc.Lint(); !slices.ContainsFunc(fs, func(f wl.Finding) bool { return f.Code == "inherited-encoder" && f.Fixable }) {
			t.Errorf("findings %+v, want the transcoder stamp found and fixable", fs)
		}
		plan, err := lintFixPrepare(doc)
		if err != nil {
			t.Fatal(err)
		}
		out := applyToBytes(t, src, plan)
		if re := mustParseBytes(t, out); hasWarning(re, wl.WarnInheritedEncoder) || !bytes.Contains(out, keptFrame(3, far)) || !essenceOf(t, out).Equal(essenceOf(t, mp3)) {
			t.Errorf("after the fix: warnings %v; want the stamp gone, the bytes ahead of the stream in a GEOB and the clean digest", re.Warnings())
		}
	})

	wv := readFixture(t, sampleWV)
	copy(wv[unitStarts("WavPack", wv)[0]:], "xxxx")
	f := mustParseBytes(t, readFixture(t, sampleWV)).Fields()
	// The album's frame runs on into the block, its value ending at a NUL ahead of it.
	album := slices.Concat([]byte("\x00"), []byte(f.Album), []byte{0})
	title := testfile.TextFrame(3, "TIT2", f.Title)
	for name, tg := range map[string][]byte{
		"WavPack, a frame running on into a damaged first block": testfile.ID3v2(3, title, slices.Concat([]byte("TALB"), testfile.BE32(len(album)+30), []byte{0, 0}, album)),
		"WavPack, a damaged first block right behind the tag":    testfile.ID3v2(3, title),
	} {
		t.Run(name, func(t *testing.T) {
			src := slices.Concat(declaring(tg, len(wv)+1000), wv)
			doc := mustParseBytes(t, src)
			if _, err := doc.Edit().Prepare(wl.WithLegacyPolicy(wl.LegacyStrip)); !errors.Is(err, waxerr.ErrInvalidData) || !strings.Contains(err.Error(), "not recognized") {
				t.Fatalf("strip: err = %v, want it refused, the file opening with the damaged block", err)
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
// of the file take 68 reads to resolve the chain alone, and the parse, which takes their length from
// the Info header ahead of them, 79.
func TestParseResolvesTheLeadingChainOnce(t *testing.T) {
	frame := make([]byte, 417)
	copy(frame, []byte{0xFF, 0xFB, 0x90, 0x00})
	for i := 4; i < len(frame); i++ {
		frame[i] = byte(i*7 + 1)
	}
	n := (4 << 20) / len(frame)
	stream := slices.Concat(mp3InfoStream(0, 128, 576, 1080), bytes.Repeat(frame, n))
	mp3Recount(stream, n, len(stream))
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

// A stray tag kept ahead of a WavPack stream, its declared size ending at a block far into the stream,
// is resolved by a parse once over the file and once more over the file followed by what a rewrite
// writes behind the stream ([id3.ReadFrontStray]): beyond the reads the stream alone takes, the parse
// makes fewer than two and a half resolutions' worth.
func TestParseResolvesAKeptStrayChainOnceMore(t *testing.T) {
	const n = 500
	stream := wvStream(n, 1|wvRate44k, 4410, n*4410, 8<<10)
	src := slices.Concat(declaring(testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "Tag Title")), 400*len(stream)/n), stream)
	walk := &countingSource{ReaderAtSized: core.BytesSource(src)}
	l, err := core.ResolveLeading(walk, id3.Leading(bits.DefaultLimits), src[:10])
	if err != nil || len(l.Tags) != 1 || !l.Tags[0].AtStream {
		t.Fatalf("chain %+v, error %v; want one tag, kept, read to where the stream starts", l.Tags, err)
	}
	bare, parse := &countingSource{ReaderAtSized: core.BytesSource(stream)}, &countingSource{ReaderAtSized: core.BytesSource(src)}
	for _, s := range []*countingSource{bare, parse} {
		if _, err := wl.Parse(context.Background(), s); err != nil {
			t.Fatal(err)
		}
	}
	if extra := parse.reads - bare.reads; extra >= walk.reads*5/2 {
		t.Errorf("the parse made %d reads more than the stream alone, the chain's resolution %d; want it resolved twice at most", extra, walk.reads)
	}
}

// A short MP3 joined to itself, as chapters are, behind a tag of a few bytes too many: the search
// that places the stream looks for another behind the second copy, past the end of the file.
func TestShortMP3JoinedToItselfBehindAnOverstatedTag(t *testing.T) {
	src := readFixture(t, notagsMP3)
	starts := mpegFrameStarts(src)
	one := src[starts[1]:starts[61]] // 60 frames, 12.5 KB
	lead := testfile.ID3v2(4, slices.Concat(testfile.TextFrame(4, "TIT2", strings.Repeat("T", 200)), testfile.TextFrame(4, "TPE1", "Band")))
	want := mustParseBytes(t, slices.Concat(one, one)).Properties().First()
	for _, over := range []int{0, 1, 50} {
		doc := mustParseBytes(t, slices.Concat(declaring(lead, len(lead)-10+over), one, one))
		if got := doc.Properties().First(); got != want || doc.Fields().Title == "" {
			t.Errorf("%d bytes too many: %+v, title %q; want %+v", over, got, doc.Fields().Title, want)
		}
	}
}

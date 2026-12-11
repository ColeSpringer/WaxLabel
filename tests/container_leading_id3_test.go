package waxlabel_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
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

// mid3v2Tag is the tag `mid3v2 -t title -a artist` puts ahead of a file that has none: ID3v2.4,
// UTF-8 frames ending in a NUL, padded to a 1076-byte body. version 3 gives the same frames in a
// v2.3 tag.
func mid3v2Tag(version byte, title, artist string) []byte {
	frames := slices.Concat(
		testfile.ID3Frame(version, "TIT2", slices.Concat([]byte{3}, []byte(title), []byte{0})),
		testfile.ID3Frame(version, "TPE1", slices.Concat([]byte{3}, []byte(artist), []byte{0})))
	return testfile.ID3v2(version, frames, make([]byte, 1076-len(frames)))
}

// strayContainers are the containers that own no ID3v2 tag at their start, as fixtures: each format
// a tagger like mid3v2 is pointed at.
var strayContainers = []struct {
	name string
	data func(t *testing.T) []byte
}{
	{"WAV", func(t *testing.T) []byte { return readFixture(t, sampleWAV) }},
	{"RF64", func(t *testing.T) []byte { return readFixture(t, sampleRF64) }},
	{"AIFF", func(t *testing.T) []byte { return readFixture(t, sampleAIFF) }},
	{"AIFC", func(t *testing.T) []byte { return readFixture(t, sampleAIFC) }},
	{"MKA", func(t *testing.T) []byte { return readFixture(t, sampleMKA) }},
	{"WebM", func(t *testing.T) []byte { return readFixture(t, sampleWebM) }},
	{"M4A", func(t *testing.T) []byte { return readFixture(t, sampleMP4) }},
	{"fragmented M4A", func(*testing.T) []byte { return mp4FragAAC() }},
	{"WMA", func(t *testing.T) []byte { return readFixture(t, sampleWMA) }},
}

// A WAV, AIFF, Matroska, MP4 or ASF file behind the tag mid3v2 writes reads as the file it was
// before the tag was put ahead of it: its format, properties, tags, warnings and digest, the tag's
// title and artist in the legacy family, the tag first in the native view at the size it declares.
// An edit keeps the tag byte for byte ahead of what the same edit writes of the clean file, and a
// legacy strip writes what a strip of the clean file writes. A WMA reads and stays read-only.
func TestContainersReadBehindAStrayID3(t *testing.T) {
	for _, c := range strayContainers {
		for _, version := range []byte{4, 3} {
			lead := mid3v2Tag(version, "Title", "Artist")
			t.Run(c.name+"/v2."+string(rune('0'+version)), func(t *testing.T) {
				plain := c.data(t)
				src := slices.Concat(lead, plain)
				want := mustParseBytes(t, plain)
				doc := mustParseBytes(t, src)
				if doc.Format() != want.Format() {
					t.Fatalf("format = %v, want %v found behind the tag", doc.Format(), want.Format())
				}
				if !reflect.DeepEqual(doc.Properties(), want.Properties()) {
					t.Errorf("properties = %+v, want the clean file's %+v", doc.Properties(), want.Properties())
				}
				if !doc.Tags().Equal(want.Tags()) {
					t.Errorf("tags = %v, want the container's own %v", doc.Tags().Keys(), want.Tags().Keys())
				}
				ws := doc.Warnings()
				if len(ws) == 0 || ws[0].Code != wl.WarnStrayLeadingID3 || !slices.EqualFunc(ws[1:], want.Warnings(), func(a, b wl.Warning) bool { return reflect.DeepEqual(a, b) }) {
					t.Errorf("warnings = %v, want stray-leading-id3 then the clean file's %v", ws, want.Warnings())
				}
				fams, wantFams := doc.Families(), want.Families()
				var legacy []string
				for _, f := range fams[min(len(wantFams), len(fams)):] {
					if f.Family == wl.FamilyID3v2 && f.Legacy {
						legacy = append(legacy, string(f.Key)+"="+strings.Join(f.Values, ";"))
					}
				}
				if len(fams) < len(wantFams) || !reflect.DeepEqual(fams[:len(wantFams)], wantFams) ||
					!slices.Equal(legacy, []string{"TITLE=Title", "ARTIST=Artist"}) || len(fams) != len(wantFams)+2 {
					t.Errorf("families = %+v, want the clean file's then the tag's TITLE and ARTIST as legacy ID3v2", fams)
				}
				native := doc.Native().Describe()
				if entry := (wl.NativeEntry{Kind: "ID3v2", Size: len(lead), Note: "leading, legacy, preserved"}); len(native) == 0 || native[0] != entry ||
					!slices.Equal(native[1:], want.Native().Describe()) {
					t.Errorf("native view = %+v, want %+v then the clean file's", native, entry)
				}
				if !essenceOf(t, src).Equal(essenceOf(t, plain)) {
					t.Error("the digest differs from the clean file's")
				}

				noop, err := doc.Edit().Prepare()
				if err != nil {
					t.Fatal(err)
				}
				if !noop.IsNoOp() || !bytes.Equal(applyToBytes(t, src, noop), src) {
					t.Error("an empty edit is not a no-op writing the file as it is")
				}

				edit := func(d *wl.Document, opts ...wl.WriteOption) (*wl.Plan, error) {
					return d.Edit().Set(tag.Album, "Edited").Prepare(opts...)
				}
				strip := func(d *wl.Document) (*wl.Plan, error) {
					return d.Edit().Prepare(wl.WithLegacyPolicy(wl.LegacyStrip))
				}
				switch c.name {
				case "WMA":
					// A tag of the file's own values is one a lint fix strips elsewhere.
					redundant := mustParseBytes(t, slices.Concat(mid3v2Tag(version, want.Fields().Title, strings.Join(want.Fields().Artists, "")), plain))
					i := slices.IndexFunc(redundant.Lint(), func(f wl.Finding) bool { return f.Code == "stray-leading-id3" })
					if !doc.Capabilities().ReadOnly || i < 0 || redundant.Lint()[i].Fixable {
						t.Errorf("read-only %v, lint %+v; want a read-only file whose redundant stray tag is not fixable", doc.Capabilities().ReadOnly, redundant.Lint())
					}
					for name, prepare := range map[string]func(*wl.Document) (*wl.Plan, error){"edit": func(d *wl.Document) (*wl.Plan, error) { return edit(d) }, "strip": strip} {
						if _, err := prepare(doc); !errors.Is(err, waxerr.ErrUnsupportedFormat) {
							t.Errorf("%s: err = %v, want the read-only refusal", name, err)
						}
					}
					return
				case "fragmented M4A":
					if _, err := edit(doc); !errors.Is(err, waxerr.ErrFragmented) {
						t.Errorf("edit: err = %v, want the fragmented refusal", err)
					}
				default:
					plan, err := edit(doc)
					if err != nil {
						t.Fatal(err)
					}
					wantPlan, err := edit(want)
					if err != nil {
						t.Fatal(err)
					}
					edited := applyToBytes(t, src, plan)
					if !bytes.Equal(edited, slices.Concat(lead, applyToBytes(t, plain, wantPlan))) {
						t.Error("an edit did not write the tag byte for byte ahead of what it writes of the clean file")
					}
					re := mustParseBytes(t, edited)
					if re.Fields().Album != "Edited" || !hasWarning(re, wl.WarnStrayLeadingID3) || !essenceOf(t, edited).Equal(essenceOf(t, plain)) {
						t.Errorf("after the edit: album %q, warnings %v; want Edited behind the tag, the digest kept", re.Fields().Album, re.Warnings())
					}
				}

				plan, err := strip(doc)
				if err != nil {
					t.Fatal(err)
				}
				wantPlan, err := strip(want)
				if err != nil {
					t.Fatal(err)
				}
				stripped := applyToBytes(t, src, plan)
				if plan.IsNoOp() || !bytes.Equal(stripped, applyToBytes(t, plain, wantPlan)) {
					t.Errorf("a legacy strip (no-op %v) did not write what a strip of the clean file writes", plan.IsNoOp())
				}
				if ops := plan.Report().Operations; !slices.Contains(ops, "leading ID3v2 strip (1086 bytes)") {
					t.Errorf("strip operations %q, want the leading tag's", ops)
				}
				if re := mustParseBytes(t, stripped); hasWarning(re, wl.WarnStrayLeadingID3) || re.Format() != want.Format() || !essenceOf(t, stripped).Equal(essenceOf(t, plain)) {
					t.Errorf("after the strip: format %v, warnings %v; want %v with no stray tag, the digest kept", re.Format(), re.Warnings(), want.Format())
				}
			})
		}
	}
}

// byteReads counts how often a parse reads each byte of its source.
type byteReads struct {
	wl.ReaderAtSized
	n []int
}

func (s *byteReads) ReadAt(p []byte, off int64) (int, error) {
	n, err := s.ReaderAtSized.ReadAt(p, off)
	for i := range n {
		s.n[off+int64(i)]++
	}
	return n, err
}

// Behind a stray tag a container's metadata is fingerprinted once, as the clean file's is: no byte
// of the container is read more than once more often than a parse of the clean file reads it (the
// tag's frame walk looks past its end), and its last bytes, metadata in most containers, as often.
// The identity is the whole file's: its size, and a fingerprint the tag's bytes move.
func TestStrayID3ContainerMetadataReadOnce(t *testing.T) {
	reads := func(b []byte) ([]int, wl.Identity) {
		s := &byteReads{ReaderAtSized: wl.BytesSource(b), n: make([]int, len(b))}
		doc, err := wl.Parse(context.Background(), s)
		if err != nil {
			t.Fatal(err)
		}
		return s.n, doc.Identity()
	}
	for _, c := range strayContainers {
		t.Run(c.name, func(t *testing.T) {
			lead := mid3v2Tag(4, "Title", "Artist")
			plain := c.data(t)
			src := slices.Concat(lead, plain)
			clean, _ := reads(plain)
			tagged, id := reads(src)
			for o := range plain {
				extra := tagged[len(lead)+o] - clean[o]
				if extra > 1 || o == len(plain)-1 && extra != 0 {
					t.Fatalf("byte %d of the container read %d times behind the tag, %d in the clean file", o, tagged[len(lead)+o], clean[o])
				}
			}
			_, other := reads(slices.Concat(mid3v2Tag(4, "Tytle", "Artist"), plain))
			if id.Size != int64(len(src)) || !id.HasFinger || other.Fingerprint == id.Fingerprint {
				t.Errorf("identity size %d, fingerprinted %v, moved by the tag %v; want %d, true, true",
					id.Size, id.HasFinger, other.Fingerprint != id.Fingerprint, len(src))
			}
		})
	}
}

// A write of a file read behind a stray tag is refused when the file changed in place since the
// parse, in the tag or in the container's metadata, and goes ahead when it did not.
func TestStrayID3ContainerWriteRefusesAChangedSource(t *testing.T) {
	for _, c := range strayContainers {
		if c.name == "WMA" {
			continue // read-only
		}
		t.Run(c.name, func(t *testing.T) {
			lead := mid3v2Tag(4, "Title", "Artist")
			src := slices.Concat(lead, c.data(t))
			for name, at := range map[string]int{"nothing": -1, "the tag": bytes.Index(src, []byte("Title")), "the container": len(lead) + 20} {
				path := writeTempFile(t, "tagged", src)
				doc := mustParseFile(t, path)
				edit := doc.Edit()
				var opts []wl.WriteOption
				if c.name == "fragmented M4A" {
					opts = append(opts, wl.WithLegacyPolicy(wl.LegacyStrip)) // its tags are read-only
				} else {
					edit.Set(tag.Album, "Edited")
				}
				plan, err := edit.Prepare(opts...)
				if err != nil {
					t.Fatal(err)
				}
				if at >= 0 {
					changed := slices.Clone(src)
					changed[at] ^= 0xFF
					f, err := os.OpenFile(path, os.O_WRONLY, 0)
					if err != nil {
						t.Fatal(err)
					}
					_, err = f.WriteAt(changed, 0)
					if cerr := f.Close(); err == nil {
						err = cerr
					}
					if err != nil {
						t.Fatal(err)
					}
				}
				_, _, err = plan.Execute(context.Background(), wl.SaveAsFile(filepath.Join(t.TempDir(), "out")))
				if want := at >= 0; errors.Is(err, waxerr.ErrSourceChanged) != want || !want && err != nil {
					t.Errorf("%s changed: err = %v, want ErrSourceChanged %v", name, err, want)
				}
			}
		})
	}
}

// With the tag ahead of an MP4 that places its audio from the start of the file, by the chunk
// offsets of a sample table or a fragment's base data offset, a player that counts from there
// misreads the audio; the warning says so, and that a legacy strip repairs the file. Fragments based
// on their moof, by its flag or by its place, play either way, and the warning says nothing of it.
// A fragmented MP4 behind the tag takes that strip, and nothing else: its tags are read-only, its
// levels writable.
func TestMP4BehindAStrayID3(t *testing.T) {
	lead := mid3v2Tag(4, "Title", "Artist")
	unbased := mp4FragFile(mp4AACEntry(), testfile.MP4MdhdOf(0, 44100, 0), nil, 0, 0, func(at int) []byte {
		sizes := mp4Sizes(45)
		return testfile.MP4Fragment(at, testfile.TfhdDuration|testfile.TfhdSize|testfile.TfhdSampleFlags, 1024, sizes[0], testfile.MP4Tfdt(0),
			testfile.MP4Run{Flags: testfile.TrunDataOffset | testfile.TrunDuration | testfile.TrunSize, Durations: mp4Frames(45, 1024, 68), Sizes: sizes})
	})
	for _, c := range []struct {
		name      string
		plain     []byte
		misread   bool
		fragments bool
	}{
		{"sample table", readFixture(t, sampleMP4), true, false},
		{"fragments at a base data offset", mp4FragAAC(), true, true},
		{"fragments based on the moof", mp4Frag300(), false, true},
		{"fragments placed from the moof", unbased, false, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			if mustParseBytes(t, c.plain).Properties().First().TotalSamples == 0 {
				t.Fatal("the clean file reads no samples")
			}
			doc := mustParseBytes(t, slices.Concat(lead, c.plain))
			ws := doc.Warnings()
			if len(ws) == 0 || ws[0].Code != wl.WarnStrayLeadingID3 {
				t.Fatalf("warnings %v, want the stray tag's first", ws)
			}
			if named := strings.Contains(ws[0].Message, "offsets count from its first box") && strings.Contains(ws[0].Message, "legacy strip repairs"); named != c.misread {
				t.Errorf("warning %q names the offsets a player misreads and the strip that repairs them: %v, want %v", ws[0].Message, named, c.misread)
			}
			if !c.fragments {
				return
			}
			caps := doc.Capabilities()
			if caps.ReadOnly || !errors.Is(caps.TagsReadOnlyReason(), waxerr.ErrFragmented) || caps.GenericField.Write != wl.AccessFull {
				t.Errorf("read-only %v, tags read-only %v, fields %v; want only the tags read-only", caps.ReadOnly, caps.TagsReadOnlyReason(), caps.GenericField.Write)
			}
			if clean := mustParseBytes(t, c.plain).Capabilities(); !clean.ReadOnly {
				t.Error("the clean fragmented file is no longer read-only")
			}
		})
	}
	wav := mustParseBytes(t, slices.Concat(lead, readFixture(t, sampleWAV)))
	if ws := wav.Warnings(); len(ws) == 0 || strings.Contains(ws[0].Message, "offsets") {
		t.Errorf("a WAV's stray tag warning %v names offsets", ws)
	}
}

// ffmpeg is the witness of the warning: behind the tag it decodes an MP4 to the clean file's
// samples exactly where the warning says nothing of offsets a player misreads. A tagged file it
// refuses misreads too: ffmpeg 6.1's AAC decoder rejects every packet read from the wrong place and
// ffmpeg fails, where 8 decodes them to other samples.
func TestDifferentialMP4OffsetsBehindAStrayID3(t *testing.T) {
	requireTool(t, "ffmpeg")
	lead := mid3v2Tag(4, "Title", "Artist")
	for _, flags := range []string{"faststart", "frag_keyframe", "frag_keyframe+empty_moov", "frag_keyframe+empty_moov+default_base_moof",
		"frag_keyframe+empty_moov+omit_tfhd_offset", "frag_keyframe+empty_moov+dash", "frag_keyframe+empty_moov+cmaf"} {
		t.Run(flags, func(t *testing.T) {
			path := ffmpegSine(t, filepath.Join(t.TempDir(), "clean.m4a"), 1, 44100, "-c:a", "aac", "-b:a", "64k", "-movflags", flags)
			plain := readFixture(t, path)
			src := slices.Concat(lead, plain)
			clean := ffmpegPCM(t, path)
			tagged, err := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-i", writeTempFile(t, "tagged.m4a", src),
				"-map", "0:a:0", "-f", "s16le", "-c:a", "pcm_s16le", "-").Output()
			misread := err != nil || !bytes.Equal(tagged, clean)
			ws := mustParseBytes(t, src).Warnings()
			if named := len(ws) > 0 && strings.Contains(ws[0].Message, "misreads the audio"); named != misread {
				t.Errorf("ffmpeg misreads the audio behind the tag: %v; the warning %v says so: %v", misread, ws, named)
			}
		})
	}
}

// A Matroska file the writer will not rewrite, as mkvpropedit leaves one with a second SeekHead,
// takes a strip of the stray tag ahead of it, which copies it as it is: behind the tag its tags are
// read-only, not the file, and lint --fix of a tag holding the file's own values writes the clean
// file. The clean file stays read-only.
func TestMatroskaRefusingRewritesTakesAStrip(t *testing.T) {
	seek := testfile.El(idSeekHead, nil)
	plain := concat(testfile.EBMLHeader("matroska"), testfile.El(testfile.IDSegment, concat(seek, seek, testfile.AudioCluster(0),
		testfile.El(testfile.IDTags, testfile.El(testfile.IDTag, concat(testfile.El(testfile.IDTargets, testfile.Uint(testfile.IDTgtTypeVal, 50)),
			testfile.SimpleTag("TITLE", "Title"), testfile.SimpleTag("ARTIST", "Artist")))))))
	if !mustParseBytes(t, plain).Capabilities().ReadOnly {
		t.Fatal("the clean file is not read-only")
	}
	src := slices.Concat(mid3v2Tag(4, "Title", "Artist"), plain)
	doc := mustParseBytes(t, src)
	if caps := doc.Capabilities(); caps.ReadOnly || !errors.Is(caps.TagsReadOnlyReason(), waxerr.ErrUnsupportedTag) {
		t.Errorf("read-only %v, tags read-only %v; want only the tags read-only", caps.ReadOnly, caps.TagsReadOnlyReason())
	}
	if _, err := doc.Edit().Set(tag.Album, "Edited").Prepare(); !errors.Is(err, waxerr.ErrUnsupportedTag) {
		t.Errorf("an edit: err = %v, want the rewrite refused", err)
	}
	plan, err := doc.Edit().Prepare(wl.WithLegacyPolicy(wl.LegacyStrip))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(applyToBytes(t, src, plan), plain) {
		t.Error("a strip did not write the clean file")
	}
	i := slices.IndexFunc(doc.Lint(), func(f wl.Finding) bool { return f.Code == "stray-leading-id3" })
	if i < 0 || !doc.Lint()[i].Fixable || !bytes.Equal(applyLintFix(t, src), plain) {
		t.Errorf("lint %+v; want the stray tag fixable, the fix writing the clean file", doc.Lint())
	}
}

// lint --fix drops a stray tag ahead of a WAV or AIFF whose values the file's own tags hold, and
// nothing else: the LIST/INFO and native text chunks stay where they are (a legacy strip asked for
// by hand moves them into an ID3 chunk). A tag holding values of its own is kept, the encoder stamp
// fixed alike either way.
func TestLintFixDropsAStrayTagAloneAheadOfWAVAndAIFF(t *testing.T) {
	lead := mid3v2Tag(4, "Title", "Artist")
	pcm := testfile.WAVData(4000)
	for _, c := range []struct {
		name      string
		plain     []byte
		redundant bool
	}{
		{"WAV", testfile.WAV(testfile.WAVFmtPCM(), testfile.WAVInfo([2]string{"INAM", "Title"}, [2]string{"IART", "Artist"}), pcm), true},
		{"ffmpeg WAV", testfile.WAV(testfile.WAVFmtPCM(), testfile.WAVInfo([2]string{"INAM", "Title"}, [2]string{"IART", "Artist"}, [2]string{"ISFT", "Lavf61.7.100"}), pcm), true},
		{"AIFF", testfile.AIFF("AIFF", aiffText("NAME", "Title"), aiffText("AUTH", "Artist"), stdCOMM(), stdSSND()), true},
		{"ffmpeg WAV, values of its own", testfile.WAV(testfile.WAVFmtPCM(), testfile.WAVInfo([2]string{"ISFT", "Lavf61.7.100"}), pcm), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			src := slices.Concat(lead, c.plain)
			doc := mustParseBytes(t, src)
			i := slices.IndexFunc(doc.Lint(), func(f wl.Finding) bool { return f.Code == "stray-leading-id3" })
			if i < 0 || doc.Lint()[i].Fixable != c.redundant {
				t.Fatalf("lint %+v, want stray-leading-id3 fixable %v", doc.Lint(), c.redundant)
			}
			fixed, clean := applyLintFix(t, src), applyLintFix(t, c.plain)
			switch {
			case c.redundant && !bytes.Equal(fixed, clean):
				t.Error("lint --fix did not write what it writes of the clean file")
			case !c.redundant && !bytes.Equal(fixed, slices.Concat(lead, clean)):
				t.Error("lint --fix did not keep the tag ahead of what it writes of the clean file")
			}
			if c.name == "WAV" && !bytes.Equal(fixed, c.plain) {
				t.Error("lint --fix did not write the clean file byte for byte")
			}
		})
	}
}

// ffmpeg decodes a WAV, AIFF, Matroska, WebM or WMA behind the tag to the clean file's samples. An
// MP4 it does not: it reads the chunk offsets from the tag's start, and the digest is the witness.
func TestDifferentialStrayID3AheadOfContainers(t *testing.T) {
	requireTool(t, "ffmpeg")
	lead := mid3v2Tag(4, "Title", "Artist")
	for _, path := range []string{sampleWAV, sampleRF64, sampleAIFF, sampleAIFC, sampleMKA, sampleWebM, sampleWMA} {
		t.Run(filepath.Base(path), func(t *testing.T) {
			plain := readFixture(t, path)
			want := ffmpegPCM(t, writeTempFile(t, "clean"+filepath.Ext(path), plain))
			got := ffmpegPCM(t, writeTempFile(t, "tagged"+filepath.Ext(path), slices.Concat(lead, plain)))
			if len(want) == 0 || !bytes.Equal(got, want) {
				t.Errorf("ffmpeg decodes %d bytes behind the tag, %d of the clean file; want the same samples", len(got), len(want))
			}
		})
	}
}

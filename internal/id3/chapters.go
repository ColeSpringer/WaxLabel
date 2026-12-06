package id3

import (
	"encoding/binary"
	"fmt"
	"slices"
	"time"

	"github.com/colespringer/waxlabel/internal/core"
	"github.com/colespringer/waxlabel/waxerr"
)

// MaxChapters is the most chapters an ID3 tag can carry because the CTOC entry count is a
// single byte. The editor enforces the same value through Capabilities.Chapters.MaxItems.
const MaxChapters = 255

// CheckChapterCount rejects a chapter list past the CTOC's single-byte count, so a write
// never wraps the count field in encodeCTOC.
func CheckChapterCount(chapters []core.Chapter) error {
	if len(chapters) > MaxChapters {
		return fmt.Errorf("%w: %d chapters exceeds the %d an ID3 CTOC can store",
			waxerr.ErrUnsupportedTag, len(chapters), MaxChapters)
	}
	return nil
}

// ID3v2 chapters are reference-based. CHAP and CTOC are top-level frames: CHAP stores a
// time span and optional subframes, CTOC stores child element IDs. This codec decodes each
// CHAP one subframe level deep for its TIT2 title and uses the selected CTOC only for
// ordering. It does not recurse through child references, so a hostile tag cannot force
// deep traversal. Reimplemented from the ID3v2 Chapter Frame Addendum; reference
// implementations were consulted for design only.

const (
	// chapFieldUnused is the spec's 0xFFFFFFFF "not used" sentinel for a CHAP byte-offset
	// field. Both offset fields always carry it (navigation is by time), and the end-time
	// field reuses it as "no explicit end", so an open-ended chapter (End == 0) round-trips.
	chapFieldUnused uint32 = 0xFFFFFFFF
	// chapTimeMax is the largest stored chapter time: one below the unused sentinel, so a
	// clamped overflow never reads as "no end time".
	chapTimeMax uint32 = 0xFFFFFFFE
)

// ChapterTimeMax is the largest chapter time a CHAP frame stores; the writer clamps a later one.
const ChapterTimeMax = time.Duration(chapTimeMax) * time.Millisecond

// CTOC flag bits (the flags byte is %000000ab: a = top-level, b = ordered).
const (
	ctocOrdered  byte = 0x01
	ctocTopLevel byte = 0x02
)

// Element IDs generated on write. The spec treats them as opaque; these names follow the
// common "toc" plus "chpN" convention.
const (
	ctocElementID     = "toc"
	chapElementPrefix = "chp"
)

// maxChapterSubframes caps how many subframes one CHAP is parsed for. A hostile frame
// could carry many; a real one carries a TIT2.
const maxChapterSubframes = 16

// ProjectChapters decodes a tag's CHAP/CTOC frames into a start-ordered flat chapter list
// plus read warnings (a flattened nested table of contents), or nil when the tag has
// none. Chapters are stable-sorted by start so an out-of-order source projects in time
// order and a load->store round-trip is a no-op, as in the Vorbis and Matroska
// projectors. CTOC/CHAP order only breaks ties between equal starts: the top-level CTOC's
// child list, else the first CTOC, else CHAP file order; a CHAP the chosen CTOC does not
// reference is appended in file order so no chapter is lost.
func ProjectChapters(t *Tag) ([]core.Chapter, []core.Warning) {
	if t == nil {
		return nil, nil
	}
	// CHAP/CTOC are v2.3+; their subframes use the 10-byte header geometry.
	major := max(t.srcVersion, 3)
	// Keep every CHAP in file order rather than keyed by element ID, which would collapse
	// duplicate or empty IDs into one chapter. The TOC walk below consumes one distinct
	// CHAP per reference.
	var chaps []decodedCHAP
	var tocs []ctocFrame
	for _, f := range t.frames {
		// An opaque (compressed or encrypted) body is uninterpretable; the rebuild path
		// preserves it, but it does not project.
		if f.Opaque {
			continue
		}
		switch f.ID {
		case "CHAP":
			if id, ch, _, ok := decodeCHAP(f.Body, major); ok {
				chaps = append(chaps, decodedCHAP{id: id, ch: ch})
			}
		case "CTOC":
			if c, ok := decodeCTOC(f.Body); ok {
				tocs = append(tocs, c)
			}
		}
	}
	if len(chaps) == 0 {
		return nil, nil
	}

	// Index CHAP positions by element ID so the TOC walk is O(1) per child; a crafted tag
	// can hold CHAP frames up to the element cap. byID[id] queues the not-yet-placed
	// indices for that ID in file order and taken[i] marks chaps[i] placed. For each TOC
	// child, take the first un-placed CHAP with that ID; every CHAP the TOC did not
	// reference is appended in file order, including duplicate and empty IDs.
	byID := make(map[string][]int, len(chaps))
	for i, c := range chaps {
		byID[c.id] = append(byID[c.id], i)
	}
	taken := make([]bool, len(chaps))
	ordered := make([]core.Chapter, 0, len(chaps))
	if toc := pickTOC(tocs); toc != nil {
		for _, child := range toc.children {
			q := byID[child]
			if len(q) == 0 {
				continue
			}
			idx := q[0]
			byID[child] = q[1:] // pop the first un-placed CHAP with this ID
			taken[idx] = true
			ordered = append(ordered, chaps[idx].ch)
		}
	}
	for i := range chaps {
		if !taken[i] {
			ordered = append(ordered, chaps[i].ch)
		}
	}
	// Sort by start; the CTOC/file order above breaks ties. Only the projected view
	// changes: a tag-only edit still preserves the on-disk frame order.
	core.SortChaptersByStart(ordered)

	var ws []core.Warning
	if len(tocs) > 1 {
		// More than one CTOC means a nested table-of-contents hierarchy; the flat chapter
		// model keeps a single ordered list, so the nesting is dropped.
		ws = core.Warn(ws, core.WarnChaptersFlattened,
			"ID3 table of contents has a nested hierarchy; chapters were flattened to a single ordered list")
	}
	return ordered, ws
}

// decodedCHAP is one CHAP frame's element ID and projected chapter, kept in file order so
// duplicate or empty element IDs each retain a distinct slot (see ProjectChapters).
type decodedCHAP struct {
	id string
	ch core.Chapter
}

// ctocFrame is a decoded CTOC: its element ID, whether it is the top-level table of
// contents, the ordered child element-ID list, whether that list is whole (listed), and the
// bytes after it, the table's subframes.
type ctocFrame struct {
	id        string
	topLevel  bool
	children  []string
	listed    bool
	subframes []byte
}

// pickTOC selects the table of contents to order by: the first top-level CTOC, else the
// first CTOC, else nil (no CTOC: order by CHAP file order).
func pickTOC(tocs []ctocFrame) *ctocFrame {
	for i := range tocs {
		if tocs[i].topLevel {
			return &tocs[i]
		}
	}
	if len(tocs) > 0 {
		return &tocs[0]
	}
	return nil
}

// decodeCHAP decodes a CHAP frame body into its element ID and a chapter. Layout:
// element-id (NUL-terminated Latin-1), start ms (uint32 BE), end ms (uint32 BE), start
// byte offset (uint32 BE), end byte offset (uint32 BE), then optional subframes. The byte
// offsets are ignored; the title comes from a TIT2 subframe parsed one level deep. An end
// of chapFieldUnused, or one before the start, means "no explicit end". An end at the start
// is kept: chapterFrames bounds a last chapter at or past the duration that way, which the
// format's parse opens ([core.OpenPastDurationEnds]). A start of chapFieldUnused is the
// spec's "time not used" sentinel for a byte-offset-only chapter; with no usable position
// it is reported unrepresentable (ok == false) rather than projected at ~49.7 days, and an
// unrelated edit preserves it verbatim. whole reports whether the chapter carries all of the
// body: its subframes read cleanly to one title of at most one value, or to none.
func decodeCHAP(body []byte, major byte) (id string, ch core.Chapter, whole, ok bool) {
	id, rest, ok := cutLatin1(body)
	if !ok || len(rest) < 16 {
		return "", core.Chapter{}, false, false
	}
	startMs := binary.BigEndian.Uint32(rest[0:4])
	if startMs == chapFieldUnused {
		return "", core.Chapter{}, false, false
	}
	endMs := binary.BigEndian.Uint32(rest[4:8])
	ch = core.Chapter{Start: msToDuration(startMs)}
	if endMs != chapFieldUnused && endMs >= startMs {
		ch.End = msToDuration(endMs)
	}
	subs, _, malformed, _, _, err := parseFrames(rest[16:], major, false, sizesSyncSafe, maxChapterSubframes)
	if err != nil {
		return id, ch, false, true
	}
	for _, sf := range subs {
		if sf.ID == "TIT2" {
			if vals := decodeTextFrame(sf.Body); len(vals) > 0 {
				ch.Title = vals[0]
			}
			break
		}
	}
	whole = malformed == "" && (len(subs) == 0 ||
		len(subs) == 1 && subs[0].ID == "TIT2" && !subs[0].Opaque && len(decodeTextFrame(subs[0].Body)) <= 1)
	return id, ch, whole, true
}

// decodeCTOC decodes a CTOC frame body: element-id (NUL-terminated Latin-1), flags (1),
// entry count (1), then that many child element-ID strings (each NUL-terminated Latin-1).
// Trailing subframes (an optional TOC title) are not read but kept in subframes. Children
// are read flat, never followed, so no recursion through child references occurs.
func decodeCTOC(body []byte) (ctocFrame, bool) {
	id, rest, ok := cutLatin1(body)
	if !ok || len(rest) < 2 {
		return ctocFrame{}, false
	}
	flags := rest[0]
	count := int(rest[1])
	rest = rest[2:]
	c := ctocFrame{id: id, topLevel: flags&ctocTopLevel != 0}
	for range count {
		child, r, cok := cutLatin1(rest)
		if !cok {
			return c, true // truncated child list; keep what parsed
		}
		c.children = append(c.children, child)
		rest = r
	}
	c.subframes, c.listed = rest, true
	return c, true
}

// chapCarried reports whether the chapter model carries all of a CHAP body ([decodeCHAP]'s whole).
func chapCarried(body []byte, major byte) bool {
	_, _, whole, ok := decodeCHAP(body, major)
	return ok && whole
}

// tocCarried reports whether the chapter model carries all of a CTOC body: it is the root table
// ([rootTOC]) and holds its child list and nothing after it, such as a title. Any other table is
// nested in or beside the root one, which the model's flat chapter list does not keep.
func tocCarried(body []byte, root bool) bool {
	c, ok := decodeCTOC(body)
	return ok && root && c.listed && len(c.subframes) == 0
}

// syncSafeChapterSubframes rewrites the subframes of the CHAP and CTOC frames of an ID3v2.4 tag
// with sync-safe sizes where [v24FrameSizesArePlain] finds a frame's own subframe sizes plain, as
// mutagen votes on each frame region, or a subframe's size holds a byte of 0x80 or more: a writer
// that gets the tag's frame sizes wrong gets these wrong too. Every later read of the body then
// walks it as the specification sizes it, and a rewrite that carries the frame writes it sync-safe
// throughout. What the walk cannot read stays as it was.
func syncSafeChapterSubframes(frames []Frame) {
	for i, f := range frames {
		if f.Opaque {
			continue
		}
		at := -1
		switch f.ID {
		case "CHAP":
			if _, rest, ok := cutLatin1(f.Body); ok && len(rest) >= 16 {
				at = len(f.Body) - len(rest) + 16
			}
		case "CTOC":
			if c, ok := decodeCTOC(f.Body); ok && c.listed {
				at = len(f.Body) - len(c.subframes)
			}
		}
		if at < 0 {
			continue
		}
		sizes := sizesSyncSafe
		if v24FrameSizesArePlain(f.Body[at:], maxChapterSubframes) {
			sizes = sizesPlain
		}
		subs, rest, _, _, high, err := parseFrames(f.Body[at:], 4, false, sizes, maxChapterSubframes)
		if err != nil || sizes == sizesSyncSafe && !high {
			continue
		}
		body := slices.Clone(f.Body[:at])
		for _, sf := range subs {
			body = append(body, renderFrame(4, sf)...)
		}
		frames[i].Body = append(body, f.Body[len(f.Body)-rest:]...)
	}
}

// rootTOC is the index in frames of the table of contents [ProjectChapters] orders by, as
// [pickTOC] picks it: the first top-level CTOC, else the first, or -1 with none.
func rootTOC(frames []Frame) int {
	first := -1
	for i, f := range frames {
		if f.Opaque || f.ID != "CTOC" {
			continue
		}
		c, ok := decodeCTOC(f.Body)
		if !ok {
			continue
		}
		if c.topLevel {
			return i
		}
		if first < 0 {
			first = i
		}
	}
	return first
}

// chapterFrames renders a chapter list as CHAP frames (one per chapter, in order) followed
// by one ordered top-level CTOC, and reports whether any time was clamped to the 32-bit
// millisecond field. CHAP frames in chapter order read correctly even when a reader
// ignores the CTOC. Open-ended chapters (End == 0) first get concrete ends, on a clone, so
// a spec-conforming reader sees bounded chapters instead of the 0xFFFFFFFF sentinel
// (~49.7 days): an interior open chapter takes the next chapter's start
// (core.FillInteriorEnds, shared with MP4), and a trailing one takes a bounded end when
// the duration is known. The fill is ID3-local; the core.Chapter{End:0} model is
// unchanged. Precondition: len(chs) <= MaxChapters, since the CTOC count is one byte.
func chapterFrames(chs []core.Chapter, duration time.Duration, version byte) (frames []Frame, overflow bool) {
	filled := core.CloneChapters(chs)
	// Interior open ends take the next chapter's start; the last chapter stays open.
	// FillInteriorEnds requires a strictly greater next start, so two chapters sharing a
	// start (already warned as a duplicate) leave the interior one open rather than an
	// empty interval, while the trailing fill below bounds only the last chapter.
	core.FillInteriorEnds(filled)
	// A trailing open chapter gets a bounded end when the duration is known: End = duration
	// when it is past the last start, else a zero-length End = Start, so encodeCHAP writes
	// endMs == startMs instead of the sentinel a player renders as ~49.7 days. An unknown
	// duration (0) leaves it open.
	if n := len(filled); n > 0 && filled[n-1].End == 0 && duration > 0 {
		filled[n-1].End = max(duration, filled[n-1].Start)
	}
	childIDs := make([]string, len(filled))
	for i, ch := range filled {
		id := fmt.Sprintf("%s%d", chapElementPrefix, i)
		childIDs[i] = id
		body, ov := encodeCHAP(id, ch, version)
		overflow = overflow || ov
		frames = append(frames, Frame{ID: "CHAP", Body: body})
	}
	frames = append(frames, Frame{ID: "CTOC", Body: encodeCTOC(ctocElementID, childIDs)})
	return frames, overflow
}

// encodeCHAP renders a CHAP frame body for the write version. The TIT2 subframe is
// emitted only for a non-empty title, via renderFrame so the subframe is serialized with
// the enclosing tag's version geometry. Byte-offset fields are always the unused sentinel.
func encodeCHAP(id string, ch core.Chapter, version byte) ([]byte, bool) {
	startMs, ov1 := durationToMs(ch.Start, chapTimeMax)
	endMs, ov2 := chapFieldUnused, false
	// A closed chapter writes an explicit end, including a zero-length End == Start
	// (nonzero) so a past/at-duration trailing chapter serializes endMs == startMs. A
	// backwards end (End < Start) or an unset one (End == 0) is open and emits the unused
	// sentinel. A chapter with Start == End == 0 is indistinguishable from unset and stays
	// open.
	if ch.End >= ch.Start && ch.End > 0 {
		endMs, ov2 = durationToMs(ch.End, chapTimeMax)
	}
	out := append(encodeLatin1(id), 0)
	var b [16]byte
	binary.BigEndian.PutUint32(b[0:4], startMs)
	binary.BigEndian.PutUint32(b[4:8], endMs)
	binary.BigEndian.PutUint32(b[8:12], chapFieldUnused)
	binary.BigEndian.PutUint32(b[12:16], chapFieldUnused)
	out = append(out, b[:]...)
	if ch.Title != "" {
		enc := chooseEncoding(version, []string{ch.Title})
		out = append(out, renderFrame(version, Frame{ID: "TIT2", Body: encodeTextFrame(enc, []string{ch.Title})})...)
	}
	return out, ov1 || ov2
}

// encodeCTOC renders a CTOC frame body: the element ID, a top-level+ordered flags byte
// (0x03), the child count, and each child element ID NUL-terminated. The count is a single
// byte, so the caller must pass at most MaxChapters child IDs.
func encodeCTOC(id string, childIDs []string) []byte {
	out := append(encodeLatin1(id), 0)
	out = append(out, ctocTopLevel|ctocOrdered, byte(len(childIDs)))
	for _, c := range childIDs {
		out = append(out, encodeLatin1(c)...)
		out = append(out, 0)
	}
	return out
}

// durationToMs converts a chapter or lyric offset to uint32 milliseconds, clamps
// values past maxMs, and reports the clamp. CHAP passes chapTimeMax, one below
// the reserved "field unused" sentinel; SYLT has no sentinel and uses the full
// uint32 range.
func durationToMs(d time.Duration, maxMs uint32) (uint32, bool) {
	if d < 0 {
		d = 0
	}
	ms := int64(d / time.Millisecond)
	if ms > int64(maxMs) {
		return maxMs, true
	}
	return uint32(ms), false
}

// msToDuration widens a uint32 millisecond field to a duration. The product cannot
// overflow int64 (max ~4.3e9 ms * 1e6 ns/ms is well within range).
func msToDuration(ms uint32) time.Duration { return time.Duration(ms) * time.Millisecond }

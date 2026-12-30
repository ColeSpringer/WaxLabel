// Package id3 reads and writes ID3v2 tags (v2.2, v2.3, v2.4) and reads ID3v1. The
// internal codecs that embed ID3 (MP3, raw AAC, WAV, and AIFF) share it, so the frame
// model, text encodings, unsynchronisation, the numeric-genre table, and the canonical
// projection live here once. It is reimplemented from the ID3v2.2/2.3/2.4 specifications;
// reference implementations were consulted for design only.
//
// The native model is preservation-first: every frame is kept in original order (decoded
// ones in a clean, re-renderable form; compressed, encrypted, and unknown ones verbatim),
// so a tag edit rewrites only the affected frames. v2.2 is read in full, normalised to
// v2.3 frame identifiers, and written back as v2.3; v2.3 and v2.4 round-trip at their own
// version.
package id3

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/colespringer/waxlabel/internal/bits"
	"github.com/colespringer/waxlabel/internal/core"
	"github.com/colespringer/waxlabel/tag"
	"github.com/colespringer/waxlabel/waxerr"
)

// Header flag bits (the ID3v2 header's sixth byte).
const (
	hdrUnsync      = 0x80 // whole-tag (v2.2/v2.3) or all-frames (v2.4) unsynchronisation
	hdrExtHeader   = 0x40 // an extended header follows (v2.3/v2.4)
	hdrCompression = 0x40 // v2.2: compressed by an undefined scheme; the tag is ignored
	hdrFooter      = 0x10 // a 10-byte footer trails the tag (v2.4)
)

// Tag is a parsed ID3v2 tag: the decoded frames in original order plus the version
// metadata needed to write them back. srcVersion records what was read (2, 3, or 4, or any
// major version of a tag ignored whole); writeVersion is the version emitted (3 or 4; a v2.2
// source is modernised to v2.3; 0 for an ignored tag of a version no writer emits).
type Tag struct {
	srcVersion   byte
	writeVersion byte
	revision     byte
	frames       []Frame
	// padding is the free bytes after the last frame inside the tag region, measured on
	// read. Measuring is right for every source shape (a v2.2 tag's 6-byte frame headers,
	// an extended header, a footer), none of which RenderedSize models, since it sizes what
	// the writer emits.
	padding int64
	// malformedID names the frame header the walk stopped at short of the end of the tag
	// (tailCause says why), and malformedTail counts the bytes from that header to the end of
	// the region. The walk cannot read past it, so those bytes are not free padding (padding
	// is 0 for that stop) and a rewrite does not carry them. WithFrames clears all three.
	malformedID   string
	malformedTail int64
	tailCause     tailCause
	// ignored is the reason the whole tag was skipped (a v2.2 compression flag, a major
	// version no specification defines, a declared size that is not believed with no end of its
	// frames to take in its place), empty when it parsed. Its frames are empty and its region is
	// unreadable rather than free.
	ignored string
	// unsure is why a rewrite cannot trust the frames as read, empty when it can: the frame sizes
	// of a tag whose declared size is in doubt read two ways nothing tells apart
	// ([core.LeadingSpan.Unsure]).
	unsure string
	// plainSizes records a v2.4 tag whose frame sizes were read as plain integers
	// ([v24FrameSizesArePlain]), or one of them for a byte of 0x80 or more ([frameSize]); a rewrite
	// writes them sync-safe.
	plainSizes bool
	// behind counts the bytes of the region [ParseTag] read that lie past the tag, unless they
	// are all zero: what a WAV or AIFF chunk longer than its tag holds ([Tag.Behind]).
	behind int64
	// framesAt and framesEnd are where the frames begin, past any extended header, and end in the
	// region parsed, from its start, for a tag not unsynchronised as a whole: what follows them is
	// padding and any footer, or bytes the walk could not read.
	framesAt, framesEnd int64
}

// Behind reports the bytes that follow the tag in the region it was parsed from, 0 when they are
// all zero. A rewrite of that region does not carry them.
func (t *Tag) Behind() int64 {
	if t == nil {
		return 0
	}
	return t.behind
}

// WarnBehind appends the read warning for the bytes a WAV or AIFF chunk holds behind t.
func WarnBehind(ws []core.Warning, t *Tag) []core.Warning {
	if n := t.Behind(); n > 0 {
		ws = core.Warn(ws, core.WarnMalformedTagEntry, fmt.Sprintf(
			"%d byte(s) follow the ID3v2 tag inside its chunk; kept until an edit rewrites the chunk", n))
	}
	return ws
}

// ChunkKept reports whether a rewrite leaves the WAV or AIFF chunk holding src alone: rebuilt,
// the tag rebuilt from it, holds the same frames, so the chunk is copied whole, with its padding
// and whatever its tag could not read.
func ChunkKept(src, rebuilt *Tag) bool {
	return src != nil && rebuilt != nil && FramesEqual(rebuilt.Frames(), src.Frames())
}

// AppendChunkDropped appends the warnings for what a rewrite of src's chunk, or its removal,
// loses: the unreadable tail of its tag ([AppendMalformedTailDropped]) and the bytes behind it.
func AppendChunkDropped(ws []core.Warning, src *Tag, written bool) []core.Warning {
	ws = AppendMalformedTailDropped(ws, src, written)
	if n := src.Behind(); n > 0 {
		ws = core.Warn(ws, core.WarnMalformedTagEntryDropped, fmt.Sprintf(
			"%d byte(s) that follow the ID3v2 tag inside its chunk are not carried into the rewritten file", n))
	}
	return ws
}

// Ignored reports why the whole tag was skipped, or "" when it parsed.
func (t *Tag) Ignored() string {
	if t == nil {
		return ""
	}
	return t.ignored
}

// CheckRewrite refuses a rewrite of t, the tag a file opens with, as invalid data where its frames
// as read cannot be trusted to be written back: their sizes read two ways nothing tells apart.
func CheckRewrite(t *Tag) error {
	if t == nil || t.unsure == "" {
		return nil
	}
	return fmt.Errorf("%w: %s; refusing to rewrite", waxerr.ErrInvalidData, t.unsure)
}

// Padding reports the free bytes inside the tag region, after the last frame.
func (t *Tag) Padding() int64 { return t.padding }

// MalformedTail reports the frame header the frame walk stopped at, short of the end of the
// tag region, and the byte count from it to that end, or ("", 0) when the tag parsed cleanly.
func (t *Tag) MalformedTail() (string, int64) {
	if t == nil {
		return "", 0
	}
	return t.malformedID, t.malformedTail
}

// tailStop describes where the frame walk stopped short of the end of the tag, for the
// warnings about the bytes from there on, with the frame ID it quotes (none for padding).
func (t *Tag) tailStop() (string, []string) {
	id := []string{t.malformedID}
	switch t.tailCause {
	case tailBadID:
		return fmt.Sprintf("a frame ID %q with a byte outside printable ASCII", t.malformedID), id
	case tailCutHeader:
		return fmt.Sprintf("a frame header %q the tag ends inside", t.malformedID), id
	case tailDirtyPad:
		return "padding that holds non-zero bytes", nil
	}
	return fmt.Sprintf("the %q frame, which declares more bytes than the tag holds", t.malformedID), id
}

// SrcVersion reports the ID3v2 major version the tag's header declares (2, 3, or 4 for a tag
// that parsed).
func (t *Tag) SrcVersion() byte { return t.srcVersion }

// WriteVersion reports the version a rewrite will emit (3 or 4), or 0 for an ignored tag of a
// version no writer emits, which [WriteVersionOr] replaces with the format default.
func (t *Tag) WriteVersion() byte { return t.writeVersion }

// WriteVersionOr returns t's write version, or the format default when t is nil or has none. It
// is the one home for which ID3 minor version a codec writes, the v2.3-vs-v2.4 split that
// governs date-frame and numeric-genre fidelity.
func WriteVersionOr(t *Tag, f core.Format) byte {
	if t != nil && t.writeVersion != 0 {
		return t.writeVersion
	}
	return core.DefaultID3Version(f)
}

// id3Doc is the native-document view WriteVersionFor needs: the file's parsed ID3 tag, or
// nil when the file has none. Every ID3-backed codec's *doc implements it with a one-line
// ID3Tag accessor.
type id3Doc interface{ ID3Tag() *Tag }

// WriteVersionFor returns the ID3 minor version codec format f would write for media m: the
// file's own tag version when present, else the format default. m.Native must implement
// id3Doc (each ID3-backed codec's doc does); a nil m or a foreign Native yields the default.
func WriteVersionFor(m *core.Media, f core.Format) byte {
	var t *Tag
	if m != nil {
		if d, ok := m.Native.(id3Doc); ok {
			t = d.ID3Tag()
		}
	}
	return WriteVersionOr(t, f)
}

// Frames returns the decoded frames in order; a nil tag has none.
func (t *Tag) Frames() []Frame {
	if t == nil {
		return nil
	}
	return t.frames
}

// Clone returns a deep copy of the tag.
func (t *Tag) Clone() *Tag {
	c := *t
	c.frames = make([]Frame, len(t.frames))
	for i, f := range t.frames {
		c.frames[i] = f.Clone()
	}
	return &c
}

// WithFrames returns a copy of the tag carrying frames, for building the plan's result.
// The source tag's measured padding describes the on-disk region the rewrite replaces,
// so it is not inherited.
func (t *Tag) WithFrames(frames []Frame) *Tag {
	c := *t
	c.frames = frames
	c.padding = 0
	c.malformedID, c.malformedTail, c.tailCause = "", 0, 0 // a rewritten tag has no unreadable tail
	c.ignored, c.unsure = "", ""
	c.plainSizes = false
	c.behind, c.framesAt, c.framesEnd = 0, 0, 0
	return &c
}

// NewEmpty returns an empty tag that will be written at the given version
// (clamped to v2.3 or v2.4), for files that have no ID3v2 tag yet.
func NewEmpty(writeVersion byte) *Tag {
	if writeVersion != 4 {
		writeVersion = 3
	}
	return &Tag{srcVersion: writeVersion, writeVersion: writeVersion}
}

// TagSize returns the total on-disk length of the ID3v2 tag whose 10-byte header
// begins header, and whether header is a valid ID3v2 header. The size field is
// sync-safe (7 bits per byte) and excludes the 10-byte header; a v2.4 footer
// adds another 10 bytes.
func TagSize(header []byte) (int64, bool) {
	if len(header) < 10 || header[0] != 'I' || header[1] != 'D' || header[2] != '3' {
		return 0, false
	}
	if header[3] == 0xFF || header[4] == 0xFF {
		return 0, false // reserved; not a real version
	}
	if !syncSafeField(header[6:10]) {
		return 0, false
	}
	size := syncSafe(header[6:10])
	total := int64(10) + size
	if header[5]&hdrFooter != 0 {
		total += 10
	}
	return total, true
}

// LeadingDup is an ID3v2 tag in the chain a file opens with other than the one a rewrite keeps,
// Len bytes at Off, of major version Version. A rewrite drops it; [DupLosses] says what that loses,
// from its digest.
type LeadingDup struct {
	Off, Len int64
	Version  byte
	digest   DupDigest
}

// Front is the chain of ID3v2 tags a file opens with, as [ReadFrontAll] reads it: Tag, the one a
// rewrite keeps, Len bytes at Off; the others in file order as duplicates; and where the chain ends.
// A file with no readable leading ID3 has a nil Tag and an End of 0.
type Front struct {
	Tag      *Tag
	Off, Len int64
	Dups     []LeadingDup
	End      int64
	chain    core.LeadingChain // as resolved, for the stream behind it or, with no tag, in the file ([StreamBehindFront])
}

// Leading reads the ID3v2 tags a file opens with for [core.ResolveLeading], within the parse
// limits it is converted from.
type Leading bits.Limits

// Size is [TagSize] and the length of an ID3v2 header.
func (Leading) Size(header []byte) (declared, head int64, ok bool) {
	declared, ok = TagSize(header)
	return declared, 10, ok
}

// ContentEnd is [ContentEnd], within the limits l was converted from.
func (l Leading) ContentEnd(src core.ReaderAtSized, off, bound int64) ([]core.ContentReading, error) {
	return ContentEnd(src, off, bound, bits.Limits(l))
}

// Limits are the limits l was converted from.
func (l Leading) Limits() bits.Limits { return bits.Limits(l) }

// ReadFrontAll reads the chain of ID3v2 tags at the start of src, as [core.ResolveLeading] resolves
// it, so it ends where detection ended it. The tag a rewrite keeps is the first that parses and
// holds frames (the WAV id3-chunk precedent, "first that parses"), else the first; an empty or
// unreadable tag ahead of it is a duplicate like any after it. A tag whose declared size is not
// believed is read up to where its frames end ahead of the stream, or, its frames running on into
// the stream, where the first frame that nothing bears out begins, and reported, or ignored as its
// header alone, as the chain resolves it.
// MP3 and raw AAC, whose authoritative container is a front ID3v2 tag, share it; a codec that only
// preserves a stray leading ID3 reads it with [ReadFrontStray]. size is the source size; limit
// bounds each allocation, header included: a header or tag over it is refused with
// [waxerr.ErrSizeTooLarge], as is a tag of more frames than maxElements. resolved is the chain
// detection resolved ([core.ParseOptions.Leading]), nil to resolve it here; with no tag, it holds
// where the file opens inside a unit of its stream, which nil leaves at the start.
func ReadFrontAll(src core.ReaderAtSized, size, limit int64, maxElements int, resolved *core.LeadingChain) (Front, []core.Warning, error) {
	hdr, _, ok, err := frontHeader(src, 0, size, limit)
	if err != nil {
		return Front{}, nil, err
	}
	if !ok {
		var f Front
		if resolved != nil {
			f.chain = *resolved
		}
		return f, nil, nil
	}
	l, err := resolveFront(src, hdr, limit, maxElements, resolved)
	if err == nil {
		err = l.Capped()
	}
	if err != nil {
		return Front{}, nil, err
	}
	// The chain's tags are kept as parsed until the one a rewrite keeps is known, the first that
	// holds frames; those ahead of it hold none. Every other member is held as its digest only.
	var ws []core.Warning
	var chain []LeadingDup
	var tags []*Tag
	type unread struct {
		tag int
		why string
	}
	var headerOnly []unread
	keep := -1
	for i, span := range l.Tags {
		if i > 0 {
			if hdr, err = bits.ReadSlice(src, span.Off, 10, limit); err != nil {
				return Front{}, nil, err
			}
		}
		tg, err := readSpan(src, span, hdr, size, limit, maxElements)
		if err != nil {
			return Front{}, nil, err
		}
		ws = warnOverstated(ws, span)
		if span.HeaderOnly {
			headerOnly = append(headerOnly, unread{i, tg.Ignored()})
		}
		d := LeadingDup{Off: span.Off, Len: span.Len, Version: hdr[3]}
		if keep >= 0 {
			d.digest = digest(tg)
		} else {
			tags = append(tags, tg)
			if HoldsFrames(tg) {
				keep = i
			}
		}
		chain = append(chain, d)
	}
	keep = max(keep, 0)
	for i, tg := range tags {
		if i != keep {
			chain[i].digest = digest(tg)
		}
	}
	// A tag read as its header says why where it is kept, as an ignored tag does; the rest here.
	for _, u := range headerOnly {
		if u.tag != keep {
			ws = core.Warn(ws, core.WarnMalformedTagEntry, u.why)
		}
	}
	f := Front{Tag: tags[keep], Off: chain[keep].Off, Len: chain[keep].Len, End: l.End, chain: l}
	f.Dups = slices.Delete(slices.Clone(chain), keep, keep+1)
	if len(f.Dups) > 0 {
		ws = core.Warn(ws, core.WarnDuplicateTagBlock, fmt.Sprintf(
			"the file opens with %d chained ID3v2 tags; the first readable one holding frames, else the first, is authoritative and the rest are dropped on rewrite", len(chain)))
	}
	return f, ws, nil
}

// resolveFront is the chain of tags src opens with, the first header hdr: resolved, the chain
// detection resolved from src under the same limits, where it holds a tag, else resolved here.
func resolveFront(src core.ReaderAtSized, hdr []byte, limit int64, maxElements int, resolved *core.LeadingChain) (core.LeadingChain, error) {
	if resolved != nil && len(resolved.Tags) > 0 {
		return *resolved, nil
	}
	return core.ResolveLeading(src, Leading{MaxAllocBytes: limit, MaxElements: maxElements}, hdr)
}

// readSpan reads the tag of the front chain at span, whose header is hdr: nil when it does not
// parse, and ignored, unread, when it is its header alone or of a major version no specification
// defines, the format's default version taking its place on a rewrite. A read over limit, or a
// frame count over maxElements, is refused.
func readSpan(src core.ReaderAtSized, span core.LeadingSpan, hdr []byte, size, limit int64, maxElements int) (*Tag, error) {
	major := hdr[3]
	switch {
	case span.HeaderOnly:
		return &Tag{srcVersion: major, revision: hdr[4], ignored: unbelieved(span, hdr, size)}, nil
	case major < 2 || major > 4:
		return &Tag{srcVersion: major, revision: hdr[4], ignored: undefinedVersion(major)}, nil
	}
	raw, err := bits.ReadSlice(src, span.Off, span.Len, limit)
	if err != nil {
		return nil, err
	}
	tg, err := parseSpan(raw, span, maxElements)
	if errors.Is(err, waxerr.ErrSizeTooLarge) {
		return nil, err
	}
	if tg != nil && span.Unsure {
		tg.unsure = unsureReason(span)
	}
	return tg, nil
}

// unsureReason is why a rewrite of the tag of the chain at span, which is [core.LeadingSpan.Unsure],
// is refused.
func unsureReason(span core.LeadingSpan) string {
	return fmt.Sprintf("the leading ID3v2 tag declares %d bytes, more than its frames fill, and their v2.4 sizes read two ways, sync-safe and plain, both ending short of the stream; nothing in the file tells which, so a rewrite could write a frame cut short or run on",
		span.Declared)
}

// undefinedVersion is the reason a tag of major version major, which no ID3v2 specification
// defines, is ignored.
func undefinedVersion(major byte) string {
	return fmt.Sprintf("the tag declares ID3v2 major version %d, which no ID3v2 specification defines; the tag is ignored", major)
}

// parseSpan parses raw, the bytes of the tag of the front chain at span, as the chain's resolution
// read them: a tag ending short of its declared size, where its frames end or where the first frame
// that nothing bears out begins, believed for a reading of its v2.4 frame sizes that reaches it, or
// kept as declared and read by the reading its parting frame or its walk settles, with those sizes
// read the way its end was found or that reading reads them ([parseClipped]).
func parseSpan(raw []byte, span core.LeadingSpan, maxElements int) (*Tag, error) {
	if span.Clipped || span.RunsOn || span.Reached || span.Settled {
		return parseClipped(raw, span.Alt, maxElements)
	}
	return ParseTag(raw, maxElements)
}

// unbelieved is the reason a tag of a file of size bytes is unread that is its header alone
// ([core.LeadingSpan.HeaderOnly]), hdr being that header: a size past the end of the file, or a
// stream inside it, and frames that run on into the stream or cannot be stepped over unread.
func unbelieved(span core.LeadingSpan, hdr []byte, size int64) string {
	head := fmt.Sprintf("the leading ID3v2 tag declares %d bytes but a stream starts inside them", span.Declared)
	if left := size - span.Off; span.Declared > left {
		head = fmt.Sprintf("the leading ID3v2 tag declares %d bytes but the file holds %d", span.Declared, left)
	}
	switch major, flags := hdr[3], hdr[5]; {
	case major < 2 || major > 4:
		return fmt.Sprintf("%s, and it declares ID3v2 major version %d, which no ID3v2 specification defines, so where its frames end is not known; the tag is ignored",
			head, major)
	case major == 2 && flags&hdrCompression != 0:
		return head + ", and it sets the ID3v2.2 compression flag, for which v2.2 defines no scheme, so where its frames end is not known; the tag is ignored"
	case major != 4 && flags&hdrUnsync != 0:
		return head + ", and its frames are unsynchronised as a whole, so they cannot be stepped over to where they end without being read; the tag could not be read"
	case span.Declared > size-span.Off:
		return head + "; the tag could not be read"
	}
	return head + ", ahead of where its frames end; the tag could not be read"
}

// warnOverstated appends the read warning for a tag of the front chain that ends short of its
// declared size, where its frames do ([core.LeadingSpan.Clipped]), saying where they end read the
// other way for one whose v2.4 frame sizes read two ways nothing tells apart
// ([core.LeadingSpan.Unsure]), or, its frames running on into the stream, where the first frame
// that nothing bears out begins ([core.LeadingSpan.RunsOn]); any other span adds nothing. It is
// raised by the readers of the chain, not by [ParseTag], which WAV and AIFF also hand regions cut
// short.
func warnOverstated(ws []core.Warning, span core.LeadingSpan) []core.Warning {
	if span.RunsOn {
		return core.Warn(ws, core.WarnMalformedTagEntry, fmt.Sprintf(
			"the leading ID3v2 tag declares %d bytes but its frames run on into the audio stream; the tag is read up to its frame %d bytes in, the first whose size nothing bears out",
			span.Declared, span.Len))
	}
	if !span.Clipped {
		return ws
	}
	msg := fmt.Sprintf("the leading ID3v2 tag declares %d bytes but its frames and padding end after %d, ahead of the audio stream; the tag is read as those %d bytes",
		span.Declared, span.Len, span.Len)
	if span.Unsure {
		msg += fmt.Sprintf(", its v2.4 frame sizes sync-safe, though they read two ways and read plain end after %d; nothing in the file tells which", span.AltLen)
	}
	return core.Warn(ws, core.WarnMalformedTagEntry, msg)
}

// HoldsFrames reports whether t parsed, is not ignored and holds frames: of several tags a file
// holds where one counts (a chain of front tags, WAV and AIFF id3 chunks), the first such tag is
// the one that counts, else the first that parses.
func HoldsFrames(t *Tag) bool {
	return t != nil && t.ignored == "" && len(t.frames) > 0
}

// PickTag picks, of n ID3v2 tags a file holds where one counts (the id3 chunks of a WAV or AIFF
// file), the one that does: the first that parses and holds frames ([HoldsFrames]), else the first
// that parses, or -1 when none does. body reads tag i, each tag is read once, and only the picked
// tag is kept as parsed; digests holds every other tag's digest. A failed read of a tag up to the
// picked one refuses, as does a tag over the maxElements cap wherever it sits; behind the picked
// one, a short read or a tag that does not parse digests as unreadable, and a fault or a read over
// the allocation limit refuses.
func PickTag(n int, body func(i int) ([]byte, error), maxElements int) (pick int, picked *Tag, digests []DupDigest, err error) {
	tags := make([]*Tag, 0, n)
	first := -1
	pick = -1
	for i := range n {
		b, err := body(i)
		if err != nil {
			return -1, nil, nil, err
		}
		tg, err := ParseTag(b, maxElements)
		// A MaxElements cap breach is a hard error, not "this chunk is not a tag": swallowing
		// it would treat a valid tag as absent and rewrite without it.
		if errors.Is(err, waxerr.ErrSizeTooLarge) {
			return -1, nil, nil, err
		}
		tags = append(tags, tg)
		if tg != nil && first < 0 {
			first = i
		}
		if HoldsFrames(tg) {
			pick = i
			break
		}
	}
	if pick < 0 {
		pick = first
	}
	if pick < 0 {
		return -1, nil, nil, nil
	}
	digests = make([]DupDigest, n)
	for i := range n {
		if i == pick {
			continue
		}
		if i < len(tags) {
			digests[i] = digest(tags[i])
			continue
		}
		b, err := body(i)
		if fatal := bits.Fatal(err); fatal != nil {
			return -1, nil, nil, fatal
		}
		var tg *Tag
		if err == nil {
			if tg, err = ParseTag(b, maxElements); bits.Fatal(err) != nil {
				return -1, nil, nil, err
			}
		}
		digests[i] = digest(tg)
	}
	return pick, tags[pick], digests, nil
}

// Stray is a stray leading ID3v2 tag as [ReadFrontStray] reads it.
type Stray struct {
	// Raw is the tag as the file holds it.
	Raw []byte
	// span is the tag as the chain's resolution resolved it, which its legacy view parses it by.
	span core.LeadingSpan
	// sizes are what a rewrite writes over the size fields of the chain's tags, in file order
	// ([Stray.Head]): of each whose declared size is not believed, and of the one that holds the
	// bytes ahead of the stream in a frame.
	sizes []sizeField
	// kept is that frame, where the tags written with true sizes and those bytes behind them would
	// leave the stream where detection does not find it ([movedOnRewrite]).
	kept keptObject
	// refusal is why a rewrite that keeps the tags is refused, as class, "" where it is not.
	refusal string
	class   error
	// ops name, for a plan's report, what a rewrite writes that the file does not hold.
	ops []string
	// stream names the stream the tag precedes, in its warning ([Stray.Warning]).
	stream string
	// chained are the lengths of the tags chained behind it, as read.
	chained []int64
	// end is where the chain of tags ends as read, and last the chain's last tag
	// ([Stray.FramesEnd]).
	end  int64
	last core.LeadingSpan
}

// keptObject is a GEOB frame a rewrite writes at at, inside the tag of the chain that ends at end,
// ahead of the padding and footer there: head, its header and fields, then as its object the bytes
// from end up to the stream. head is nil for none.
type keptObject struct {
	at, end int64
	head    []byte
}

// FramesEnd is where the frames and padding of the last tag of the chain the file opens with end as
// read: where the chain ends, short of the bytes of that tag its legacy view cannot read
// ([unreadOf]), which nothing shows to be the tag's. The bytes from there to the stream are no tag's
// but for a frame of that tag that runs on past where it is read to. src holds the chain; limit and
// maxElements bound the read of a tag chained behind the first and its parse. One that limit keeps
// from being read is none of its bytes read: FramesEnd is where it starts, with an error of
// [waxerr.ErrSizeTooLarge] that names it. Any other read that fails is that error.
func (s Stray) FramesEnd(src core.ReaderAtSized, limit int64, maxElements int) (int64, error) {
	raw := s.Raw
	if s.last.Off > 0 {
		var err error
		if raw, err = bits.ReadSlice(src, s.last.Off, s.last.Len, limit); err != nil {
			if errors.Is(err, waxerr.ErrSizeTooLarge) {
				return s.last.Off, fmt.Errorf("%w: the leading ID3v2 tag of %d bytes at offset %d is over the allocation limit of %d bytes",
					waxerr.ErrSizeTooLarge, s.last.Len, s.last.Off, limit)
			}
			return 0, err
		}
	}
	_, unread := unreadOf(raw, s.last, maxElements)
	return s.end - unread, nil
}

// Clone returns s with a copy of Raw of its own.
func (s Stray) Clone() Stray {
	s.Raw, s.chained = slices.Clone(s.Raw), slices.Clone(s.chained)
	return s
}

// Entries lists s for a native view, the stream starting at streamAt: the tag, with what reading it
// could not take, each tag chained behind it, and the bytes behind those up to the stream.
func (s Stray) Entries(read StrayRead, streamAt int64) []core.NativeEntry {
	var out []core.NativeEntry
	end := int64(len(s.Raw))
	if end > 0 {
		out = append(out, core.LeadingID3Entry(len(s.Raw), read.Unread, len(read.Frames)))
		out = append(out, read.Frames...)
		for _, n := range s.chained {
			out, end = append(out, core.ChainedID3Entry(n)), end+n
		}
	}
	if gap := streamAt - end; gap > 0 {
		out = append(out, core.LeadingBytesEntry(gap))
	}
	return out
}

// Operations names, for a plan's report, what [Stray.Head] writes that the file does not hold: the
// true sizes, and the bytes ahead of the stream moved into a GEOB frame.
func (s Stray) Operations() []string { return s.ops }

// sizeField is what a rewrite writes over the bytes at off: a tag's flags and size, or its footer's
// size.
type sizeField struct {
	off int64
	b   []byte
}

// Head returns the segments a rewrite writes in place of the bytes of the file ahead of its stream,
// which starts at streamAt, where [ReadFrontStray] places it: those bytes, each tag of the chain
// whose declared size is not believed written to declare the bytes it is read to ([trueSize]), so
// that its read takes in nothing the rewrite writes behind it ([core.ResolveLeading]). A tag whose
// size is believed is written as the file holds it, and so is every tag of a chain whose sizes not
// believed all end where a stream starts ([core.LeadingSpan.AtStream]). Where the tags so written
// and the bytes behind them would leave the stream where detection does not find it, a tag of the
// chain holds those bytes in a GEOB frame ([keptHolder]): its header and any extended header, then
// in v2.4 the GEOB and its frames, in v2.2 and v2.3 its frames and the GEOB ([keptFirst]), then its
// padding and footer as the file holds them, its size true, and the stream right behind it, where
// every reader finds it; any tag behind it is in the GEOB's object.
func (s Stray) Head(streamAt int64) []bits.Segment {
	k := s.kept
	if k.head == nil {
		return s.patched(0, streamAt)
	}
	segs := append(s.patched(0, k.at), bits.Lit(k.head), bits.Copy(k.end, streamAt-k.end))
	return append(segs, s.patched(k.at, k.end)...)
}

// patched returns the segments that write the bytes of the file from from up to to, each size field
// of s among them written over.
func (s Stray) patched(from, to int64) []bits.Segment {
	var segs []bits.Segment
	at := from
	for _, f := range s.sizes {
		if f.off < from || f.off >= to {
			continue
		}
		if f.off > at {
			segs = append(segs, bits.Copy(at, f.off-at))
		}
		segs = append(segs, bits.Lit(f.b))
		at = f.off + int64(len(f.b))
	}
	if to > at {
		segs = append(segs, bits.Copy(at, to-at))
	}
	return segs
}

// Refusals says which rewrites of a file that holds s are refused, strip being why the codec refuses
// a legacy strip of it, nil where it does not. A rewrite that keeps the tags is refused where they
// cannot be written as [Stray.Head] writes them: one of them reads two ways, so the size written
// could cut one reading's frames short or run past them, as [CheckRewrite] refuses for a tag a
// format owns; written with their true sizes, they would leave the stream where detection does not
// find it, and no tag of the chain can hold the bytes ahead of it in a frame ([keptHolder]); or the
// frame that holds them would overrun a size field. A strip, which drops the tags, writes no size of
// them: where it is not refused, only a write that keeps them is (stripOnly); where it is, every
// write is (readOnly, with both reasons). Both are nil where a rewrite can keep the tags.
func (s Stray) Refusals(strip error) (readOnly, stripOnly error) {
	switch {
	case s.refusal == "":
		return nil, nil
	case strip != nil:
		return fmt.Errorf("%w: %s; refusing a rewrite that keeps the tag, and %s", s.class, s.refusal, core.RefusalText(strip)), nil
	}
	return nil, fmt.Errorf("%w: %s; refusing a rewrite that keeps the tag, which a legacy strip drops", s.class, s.refusal)
}

// Warning is the warning a file that holds s raises for it: that it precedes the stream and is kept,
// or, where only a legacy strip is written, that and why. refused is why the codec refuses a strip
// of the file, a refusal of every write or of the strip, nil where it writes one. ok is false where
// the file holds no stray tag.
func (s Stray) Warning(refused error) (w core.Warning, ok bool) {
	if len(s.Raw) == 0 {
		return core.Warning{}, false
	}
	tags, them := fmt.Sprintf("ID3v2 tag of %d bytes", len(s.Raw)), "it"
	if len(s.chained) > 0 {
		tags, them = tags+fmt.Sprintf(", with %d more chained behind it,", len(s.chained)), "them"
	}
	msg := fmt.Sprintf("%s precedes the %s stream; preserved", tags, s.stream)
	if s.refusal != "" && refused == nil {
		msg = fmt.Sprintf("%s precedes the %s stream; only a legacy strip, which drops %s, is written: %s", tags, s.stream, them, s.refusal)
	}
	return core.Warning{Code: core.WarnStrayLeadingID3, Message: msg}, true
}

// trueSize returns what a rewrite writes over the tag of the chain at span, whose header is hdr, for
// it to declare the span.Len bytes it was read to: its flags, the footer flag clear unless that read
// took in a footer, and its size; then, where it did, the footer's size.
func trueSize(span core.LeadingSpan, hdr []byte) []sizeField {
	return sizeFields(span, hdr[5], span.Footer, span.Len, 0)
}

// sizeFields returns what a rewrite writes over the tag of the chain at span for it to declare n
// bytes, extra of them added behind its frames: its flags, the footer flag clear unless footer
// says it holds one, and its size; then the footer's size, where it holds one.
func sizeFields(span core.LeadingSpan, flags byte, footer bool, n, extra int64) []sizeField {
	n -= 10
	if footer {
		n -= 10
	} else {
		flags &^= hdrFooter
	}
	head := make([]byte, 5)
	head[0] = flags
	putSyncSafe(head[1:], n+extra)
	fields := []sizeField{{off: span.Off + 5, b: head}}
	if footer {
		foot := make([]byte, 4)
		putSyncSafe(foot, n+extra)
		fields = append(fields, sizeField{off: span.Off + span.Len - 4, b: foot})
	}
	return fields
}

// ReadFrontStray reads the stray leading ID3v2 tag of a codec that only preserves one (FLAC, Ogg,
// WavPack, Monkey's Audio, Musepack, and through [ReadFronted] WAV, AIFF, Matroska, MP4 and ASF):
// the tag, Raw nil when src has none, of the length [core.ResolveLeading] gives the first tag of
// the chain, and streamAt, where c's stream starts behind the chain
// ([core.LeadingChain.StrayStreamStart]). Bytes between the two (chained tags, a
// gap, what follows a tag that is its header alone) go with the tag, and a rewrite writes them as
// [Stray.Head] does. The warnings report each declared size that is not believed and the bytes ahead
// of the stream; the tag's own is [Stray.Warning], stream naming the stream there and in the
// refusals ([Stray.Refusals]). size, limit and maxElements bound the reads, and resolved stands for
// the chain, as for [ReadFrontAll]. behind is what a rewrite may write past the end of the file, nil
// for nothing: where the stream is found over src followed by it, or as much of it as keeps the reads
// within limit, decides as over src alone what a rewrite that keeps the tags writes
// ([Stray.keptOver], [Stray.writeSizes]).
func ReadFrontStray(src core.ReaderAtSized, size, limit int64, maxElements int, c core.Codec, stream string, resolved *core.LeadingChain, behind []byte) (s Stray, streamAt int64, ws []core.Warning, err error) {
	hdr, _, ok, err := frontHeader(src, 0, size, limit)
	if err != nil || !ok {
		return Stray{}, 0, nil, err
	}
	head := hdr
	l, err := resolveFront(src, hdr, limit, maxElements, resolved)
	if err != nil {
		return Stray{}, 0, nil, err
	}
	first := l.Tags[0]
	raw, err := bits.ReadSlice(src, 0, first.Len, limit)
	if err != nil {
		return Stray{}, 0, nil, err
	}
	s = Stray{Raw: raw, span: first, stream: stream, end: l.End, last: l.Tags[len(l.Tags)-1]}
	for _, span := range l.Tags[1:] {
		s.chained = append(s.chained, span.Len)
	}
	// A tag kept as the file holds it reads as it does here only where no byte inside its size
	// changes, a size written true among them.
	keep := !slices.ContainsFunc(l.Tags, func(span core.LeadingSpan) bool {
		return (span.Clipped || span.RunsOn || span.HeaderOnly) && !span.AtStream
	})
	streamAt = first.Len
	for i, span := range l.Tags {
		if !span.Clipped && !span.RunsOn && !span.HeaderOnly {
			continue
		}
		if i > 0 {
			if hdr, err = bits.ReadSlice(src, span.Off, 10, limit); err != nil {
				return Stray{}, 0, nil, err
			}
		}
		if span.HeaderOnly {
			ws = core.Warn(ws, core.WarnMalformedTagEntry, unbelieved(span, hdr, size))
		}
		ws = warnOverstated(ws, span)
	}
	at, ok, err := l.StrayStreamStart(src, c)
	if err != nil {
		return Stray{}, 0, nil, err
	}
	if ok && at > streamAt {
		if at > l.End {
			ws = core.Warn(ws, core.WarnLeadingBytes, fmt.Sprintf(
				"%d byte(s) sit between the leading ID3v2 tag and the %s stream; preserved with the tag", at-l.End, stream))
		}
		streamAt = at
	}
	// A rewrite of a stream whose tag store follows it writes past the end of the file, so the stream
	// must be found where it is whatever lies there: detection is asked again over the file followed by
	// such bytes. Its reads are windows of [core.ResyncWindow] at most, cut where the bytes end; under a
	// limit less than that, as many follow the file as keep them within it.
	var ext core.ReaderAtSized
	n := int64(len(behind))
	if limit < core.ResyncWindow {
		n = min(n, max(limit-size, 0))
	}
	if n > 0 {
		ext = bits.NewSegmentsReader(src, []bits.Segment{bits.Copy(0, size), bits.Lit(behind[:n])})
	}
	if keep {
		if ext != nil {
			if err = s.keptOver(ext, head, limit, maxElements, c, at, ok); err != nil {
				return Stray{}, 0, nil, err
			}
		}
		return s, streamAt, ws, nil
	}
	if err = s.writeSizes(src, ext, l, limit, maxElements, streamAt, c); err != nil {
		return Stray{}, 0, nil, err
	}
	return s, streamAt, ws, nil
}

// keptOver sets the refusal of a rewrite that keeps the tags as the file holds them where, over ext,
// the file followed by what a rewrite writes behind the stream, the chain resolves to a stream start
// other than at, found as ok says: the tags would read otherwise behind the tag the rewrite writes.
// head is the first tag's header. A read the limits refuse over ext refuses such a rewrite too, as
// that refusal is classed; one that faults is an error.
func (s *Stray) keptOver(ext core.ReaderAtSized, head []byte, limit int64, maxElements int, c core.Codec, at int64, ok bool) error {
	l, err := resolveFront(ext, head, limit, maxElements, nil)
	var at2 int64
	ok2 := false
	if err == nil {
		at2, ok2, err = l.StrayStreamStart(ext, c)
	}
	switch {
	case bits.IsFault(err):
		return err
	case err != nil:
		s.refusal, s.class = fmt.Sprintf("where the %s stream is found behind a tag a rewrite writes past it is not known: %v", s.stream, err), waxerr.ErrInvalidData
		if errors.Is(err, waxerr.ErrSizeTooLarge) {
			s.class = waxerr.ErrSizeTooLarge
		}
	case ok2 != ok || at2 != at:
		s.refusal, s.class = fmt.Sprintf("the %s stream is found where it is only as the file ends there: with a tag written behind the stream, as a rewrite writes one, the leading ID3v2 tag reads to elsewhere", s.stream), waxerr.ErrInvalidData
	}
	return nil
}

// writeSizes sets what a rewrite writes over the chain l ahead of c's stream, at streamAt: each tag
// whose declared size is not believed with its true size; and, where the tags so written and the
// bytes behind them would leave the stream where detection does not find it, in src or in ext, src
// followed by what a rewrite writes behind the stream, nil for nothing ([movedOnRewrite]), a GEOB
// frame holding those bytes in the last tag that can take one ([keptHolder]), any tags behind it in
// its object. Where none can, or the frame would overrun a size field, a rewrite that keeps the tags
// is refused, as it is where a tag whose size it writes reads two ways that nothing tells apart
// ([core.LeadingSpan.Unsure]); one in the GEOB's object is walked by no reading once written. limit
// and maxElements bound the reads.
func (s *Stray) writeSizes(src, ext core.ReaderAtSized, l core.LeadingChain, limit int64, maxElements int, streamAt int64, c core.Codec) error {
	moved, err := movedOnRewrite(src, l, c, streamAt)
	if err != nil {
		return err
	}
	if !moved && ext != nil {
		// Over ext a read the limits refuse leaves where the stream is found unknown, as moved.
		m, err := movedOnRewrite(ext, l, c, streamAt)
		if bits.IsFault(err) {
			return err
		}
		moved = m || err != nil
	}
	tags := l.Tags
	var hold []sizeField
	if moved {
		i, k, fields, why, err := keptHolder(src, l, s.Raw, limit, maxElements, streamAt)
		switch {
		case err != nil:
			return err
		case i < 0:
			s.refusal, s.class = fmt.Sprintf("the %s stream lies %d bytes past the leading ID3v2 tag, where it would not be found once a rewrite gives the tag a true size, and no tag ahead of it can hold the bytes between in a frame: %s",
				s.stream, streamAt-l.End, why), waxerr.ErrInvalidData
		case fields == nil:
			s.refusal, s.class = fmt.Sprintf("the %d bytes between the leading ID3v2 tag and the %s stream, which a rewrite holds in a frame of the tag, are more than its size fields can hold",
				streamAt-k.end, s.stream), waxerr.ErrContentTooLarge
		default:
			tags, s.kept, hold = l.Tags[:i+1], k, fields
		}
	}
	var sized []string
	unsure := ""
	for i, span := range tags {
		if !span.Clipped && !span.RunsOn && !span.HeaderOnly {
			continue
		}
		if span.Unsure && span.AltLen != span.Len && unsure == "" {
			unsure = unsureReason(span)
		}
		sized = append(sized, fmt.Sprintf("%d declared, %d read", span.Declared, span.Len))
		if i == len(tags)-1 && hold != nil {
			break
		}
		hdr, err := bits.ReadSlice(src, span.Off, 10, limit)
		if err != nil {
			return err
		}
		s.sizes = append(s.sizes, trueSize(span, hdr)...)
	}
	s.sizes = append(s.sizes, hold...)
	if len(sized) > 0 {
		s.ops = append(s.ops, "leading ID3v2 size corrected ("+strings.Join(sized, "; ")+")")
	}
	if s.kept.head != nil {
		s.ops = append(s.ops, keptOp(streamAt-s.kept.end))
	}
	if s.refusal == "" && unsure != "" {
		s.refusal, s.class = unsure, waxerr.ErrInvalidData
	}
	return nil
}

// keptHolder finds the tag of the chain l, whose first tag's bytes are first, that a rewrite adds a
// GEOB frame to, to hold the bytes from where that tag ends up to the stream at streamAt: the last
// that can take a frame. That is a tag of a version the specifications define read as its header
// alone, its flags then written clear, or one whose frames a reader steps over without undoing an
// unsynchronisation (v2.2 and v2.3 apply it to the whole tag, v2.4 under a header flag to every
// frame) or a v2.2 compression, and that opens with no extended header stating a CRC of its frames
// or restrictions on them, which a frame added would break. One that cannot be read within limit and
// maxElements takes none, where its frames end not being known. Its GEOB goes ahead of its frames in
// v2.4, behind them in v2.2 and v2.3 ([keptFirst]), either way ahead of its padding and footer, its
// size encoded as the reading the tag was read by encodes theirs ([keptHead]). i is the tag's index,
// -1 for none, with why, of the nearest tag, it can take none; fields are what a rewrite writes over
// its size fields, nil where the frame would overrun one: the 24-bit size of a v2.2 frame, the 28-bit
// size of a tag or of a v2.4 frame.
func keptHolder(src core.ReaderAtSized, l core.LeadingChain, first []byte, limit int64, maxElements int, streamAt int64) (i int, k keptObject, fields []sizeField, why string, err error) {
	none := func(reason string) {
		if why == "" {
			why = reason
		}
	}
	const overLimits = "the nearest cannot be read within the parse limits"
	for i = len(l.Tags) - 1; i >= 0; i-- {
		span := l.Tags[i]
		raw := first
		if i > 0 {
			n := int64(10)
			if !span.HeaderOnly {
				n = span.Len
			}
			raw, err = bits.ReadSlice(src, span.Off, n, limit)
			if errors.Is(err, waxerr.ErrSizeTooLarge) {
				none(overLimits)
				continue
			}
			if err != nil {
				return -1, keptObject{}, nil, "", err
			}
		}
		major, flags := raw[3], raw[5]
		if major < 2 || major > 4 {
			none(fmt.Sprintf("the nearest declares ID3v2 major version %d, which no specification lays frames out for", major))
			continue
		}
		k = keptObject{at: span.Off + 10, end: span.Off + span.Len}
		footer := false
		if !span.HeaderOnly {
			switch {
			case major == 4 && flags&hdrUnsync != 0:
				none("the nearest flags every frame unsynchronised, as the bytes a frame would hold are not")
				continue
			case flags&hdrUnsync != 0:
				none("the nearest is unsynchronised as a whole, as the bytes a frame would hold are not")
				continue
			case major == 2 && flags&hdrCompression != 0:
				none("the nearest sets the ID3v2.2 compression flag, so its frames are not read")
				continue
			case major != 2 && flags&hdrExtHeader != 0 && extHeaderBinds(raw[10:], major):
				none("the nearest's extended header states a CRC of its frames or restrictions on them, which a frame added would break")
				continue
			}
			t, err := parseSpan(raw, span, maxElements)
			if errors.Is(err, waxerr.ErrSizeTooLarge) {
				none(overLimits)
				continue
			}
			if t == nil || t.malformedID != "" {
				none("the nearest's frames are not read to their end")
				continue
			}
			k.at = span.Off + t.framesEnd
			if keptFirst(major) {
				k.at = span.Off + t.framesAt
			}
			footer = major == 4 && flags&hdrFooter != 0 && (span.Footer || !span.Clipped && !span.RunsOn)
		} else {
			flags = 0
		}
		n := streamAt - k.end
		k.head = keptHead(major, span.Alt, n)
		extra, size := int64(len(k.head))+n, span.Len-10+int64(len(k.head))+n
		if footer {
			size -= 10
		}
		frame := extra - 10 // the GEOB's size field: its body, the data-length indicator with it
		if major == 2 {
			frame = extra - 6
		}
		if major == 2 && frame > 1<<24-1 || major == 4 && !span.Alt && frame > maxFrameSize || size > maxFrameSize {
			return i, k, nil, "", nil
		}
		fields = sizeFields(span, flags, footer, span.Len, extra)
		if footer && !opensFooter(raw[len(raw)-10:]) {
			fields = fields[:1] // zeros where the header flags a footer stay zeros
		}
		return i, k, fields, "", nil
	}
	return -1, keptObject{}, nil, why, nil
}

// extHeaderBinds reports whether the extended header b opens with, of a tag of major version major,
// states a CRC of the frames or, in v2.4, restrictions on them, or is too short to say.
func extHeaderBinds(b []byte, major byte) bool {
	if len(b) < 6 {
		return true
	}
	if major == 3 {
		return b[4]&0x80 != 0
	}
	return b[5]&0x30 != 0
}

// StreamBehindFront finds where c's stream starts behind front, the ID3v2 tags a file opens with
// ([ReadFrontAll]), as [core.LeadingChain.StreamStart] finds it past chained tags: where they end,
// past a gap, or where their resolution found it further on. With no stream confirmed there, scan,
// unless nil, finds it on the codec's own terms at or past from, the tags' end. Bytes between the
// tags and the stream warn leading-bytes, naming unit (the codec's first audio unit). Without a
// front tag the stream starts where detection found it: at 0, or past the rest of a unit the file
// opens inside, which warns alike. ok is false when no stream is found behind the tags; the start is
// then their end.
func StreamBehindFront(src core.ReaderAtSized, front Front, c core.Codec, unit string, scan func(from int64) (int64, bool, error)) (at int64, ok bool, ws []core.Warning, err error) {
	at, ok, err = front.chain.StreamStart(src, c)
	if err != nil {
		return 0, false, nil, err
	}
	where := "between the ID3v2 tag and"
	switch {
	case front.End == 0:
		ok, where = true, "ahead of"
	case !ok && scan != nil:
		if at, ok, err = scan(front.End); err != nil {
			return 0, false, nil, err
		}
	}
	if !ok || at <= front.End {
		return front.End, ok, nil, nil
	}
	ws = core.Warn(nil, core.WarnLeadingBytes, fmt.Sprintf(
		"%d byte(s) sit %s the first %s; preserved", at-front.End, where, unit))
	return at, true, ws, nil
}

// OpensWithoutFront reports whether c's stream starts at at, where [StreamBehindFront] placed it,
// past a gap behind front's tags that is the rest of a unit a recording opens inside: with the tags
// taken off, detection finds the stream there.
func OpensWithoutFront(src core.ReaderAtSized, front Front, c core.Codec, at int64, limits bits.Limits) (bool, error) {
	if front.End == 0 || at <= front.End {
		return false, nil
	}
	_, l, _, err := core.DetectLeading(core.SourceAt(src, front.End), Leading(limits))
	if err != nil || l == nil {
		return false, err
	}
	found, ok := l.Resolved(c)
	return ok && found == at-front.End, nil
}

// MovedOnRewrite reports whether a rewrite of front that wrote its tag with a true size and the bytes
// between the tags and c's stream, where [StreamBehindFront] places it, behind the tag would leave
// the stream where detection does not find it ([movedOnRewrite]). Such a rewrite holds those bytes
// in a frame of the tag instead ([FrontTagEdit.InFrame]), which the parse decides, as a plan reads
// no source.
func MovedOnRewrite(src core.ReaderAtSized, front Front, c core.Codec) (bool, error) {
	at, _ := front.chain.Resolved(c)
	return movedOnRewrite(src, front.chain, c, at)
}

// movedOnRewrite reports whether a rewrite that gives the tags of l true sizes, keeping every byte
// behind them, would leave c's stream, which the parse placed at at, where detection does not find
// it. Only a stream the resolution of a tag's size found can be so left
// ([core.LeadingChain.Resolved]): behind tags of true sizes detection looks no further than
// [core.ResyncWindow], and takes the sync it meets first.
func movedOnRewrite(src core.ReaderAtSized, l core.LeadingChain, c core.Codec, at int64) (bool, error) {
	if _, resolved := l.Resolved(c); !resolved {
		return false, nil
	}
	t, found, err := l.TrueSizeStream(src)
	return err == nil && !(found && t == at), err
}

// DupLosses says what dropping each of dups loses, for [core.AppendDuplicateBlockDropped]: before
// and after are the media as parsed and as the rewrite reads, and frames the kept tag's frames as
// parsed and as written ([NewDupGrader]).
func DupLosses(dups []LeadingDup, before, after *core.Media, frames ...[]Frame) []core.DuplicateContent {
	if len(dups) == 0 {
		return nil
	}
	g := NewDupGrader(before, after, frames...)
	out := make([]core.DuplicateContent, len(dups))
	for i, d := range dups {
		out[i] = g.Loss(d.digest, fmt.Sprintf("unreadable ID3v2.%d tag(s)", d.Version))
	}
	return out
}

// DupDigest is what grading a duplicate tag a rewrite drops needs, taken as the tag is read so a
// file of large duplicate tags holds hashes rather than their bodies: its values, its comment and
// lyrics items and its chapters, the hashes of its pictures and synced lyric sets, the IDs and
// hashes of the frames the canonical view does not carry, and how many of its bytes the frame walk
// could not read. A tag that does not parse, or is ignored whole, digests as unreadable. A digest
// is never modified, so copies share it.
type DupDigest struct {
	readable bool
	tags     tag.TagSet
	comments []core.TextItem
	lyrics   []core.TextItem
	chapters []core.Chapter
	pictures []uint64
	synced   []uint64
	frames   []frameDigest
	unread   int64
}

// frameDigest is a frame's ID and its [frameHash].
type frameDigest struct {
	id   string
	hash uint64
}

// digest takes the [DupDigest] of t, a duplicate tag as parsed, nil when it does not parse.
func digest(t *Tag) DupDigest {
	if t == nil || t.ignored != "" {
		return DupDigest{}
	}
	p := Project(t)
	d := DupDigest{readable: true, tags: p.Tags, comments: p.Comments, lyrics: p.Lyrics, chapters: p.Chapters}
	for _, pic := range p.Pictures {
		d.pictures = append(d.pictures, core.PictureHash(pic))
	}
	for _, l := range p.SyncedLyrics {
		d.synced = append(d.synced, lyricsHash(l))
	}
	for _, f := range t.uncarried() {
		d.frames = append(d.frames, frameDigest{id: f.ID, hash: frameHash(f)})
	}
	// What the tag could not read, and what its chunk holds behind it.
	_, d.unread = t.MalformedTail()
	d.unread += t.behind
	return d
}

// DupGrader grades the duplicate tags a rewrite drops against what the file holds apart from them:
// the frames of the tag it keeps, as parsed and as written (a duplicate frame byte-identical to
// either was the file's own, so dropping it is the edit's doing), and the pictures, chapters and
// synced lyric sets of the media before and after the edit. Each is indexed once, on first need, so
// grading is linear in what the duplicates hold and costs nothing without one. WAV and AIFF grade a
// dropped id3 chunk with it too.
type DupGrader struct {
	before, after *core.Media
	frameSets     [][]Frame

	indexed                  bool
	frames, pictures, synced core.HashSet
	chapters                 map[core.Chapter]bool
	// comments and lyrics hold each item of the media, and its text alone under a bare item.
	comments, lyrics map[core.TextItem]bool
}

// NewDupGrader grades against before and after and the frame lists frames.
func NewDupGrader(before, after *core.Media, frames ...[]Frame) *DupGrader {
	return &DupGrader{before: before, after: after, frameSets: frames}
}

// index builds the indexes the first time a duplicate needs them.
func (g *DupGrader) index() {
	if g.indexed {
		return
	}
	g.indexed = true
	g.frames, g.synced, g.chapters = core.HashSet{}, core.HashSet{}, map[core.Chapter]bool{}
	g.comments, g.lyrics = map[core.TextItem]bool{}, map[core.TextItem]bool{}
	for _, fs := range g.frameSets {
		for _, f := range fs {
			g.frames.Add(frameHash(f))
		}
	}
	g.pictures = core.PictureHashes(g.before, g.after)
	for _, m := range []*core.Media{g.before, g.after} {
		for _, c := range m.Chapters {
			g.chapters[c] = true
		}
		for _, l := range m.SyncedLyrics {
			g.synced.Add(lyricsHash(l))
		}
		for _, it := range m.Comments {
			g.comments[plainLanguage(it)], g.comments[core.TextItem{Text: it.Text}] = true, true
		}
		for _, it := range m.Lyrics {
			g.lyrics[plainLanguage(it)], g.lyrics[core.TextItem{Text: it.Text}] = true, true
		}
	}
}

// Loss says what dropping a duplicate tag, digested as d, loses. An unreadable one loses all it
// holds, counted as one of unreadable, its kind. Else it loses its values, graded by
// [core.AppendDuplicateBlockDropped], the pictures, chapters and synced lyric sets the file holds
// nowhere else, the description and language of a comment or lyric whose text the file holds
// under others, the frames the canonical view does not carry that the kept tag holds neither as
// parsed nor as written, and the bytes its frame walk could not read. Its chapters are compared as
// a read gives them, a last one starting past the end opened up ([core.OpenPastDurationEnds]).
func (g *DupGrader) Loss(d DupDigest, unreadable string) core.DuplicateContent {
	if !d.readable {
		return core.DuplicateContent{Other: []core.ContentCount{{Kind: unreadable, N: 1}}}
	}
	g.index()
	c := core.DuplicateContent{Tags: d.tags}
	for _, h := range d.pictures {
		if !g.pictures.Has(h) {
			c.Pictures++
		}
	}
	for _, ch := range core.ChaptersOpenedPastDuration(slices.Clone(d.chapters), g.before.Properties.Duration()) {
		if !g.chapters[ch] {
			c.Chapters++
		}
	}
	for _, h := range d.synced {
		if !g.synced.Has(h) {
			c.SyncedLyrics++
		}
	}
	var other core.Tally
	for _, q := range []struct {
		kind  string
		items []core.TextItem
		held  map[core.TextItem]bool
	}{{"comment", d.comments, g.comments}, {"lyrics", d.lyrics, g.lyrics}} {
		for _, it := range q.items {
			// A text the file does not hold at all is a lost value, graded with the tags.
			if !q.held[plainLanguage(it)] && q.held[core.TextItem{Text: it.Text}] {
				other.Add(q.kind+" description or language", 1)
			}
		}
	}
	for _, f := range d.frames {
		if !g.frames.Has(f.hash) {
			other.Add(fmt.Sprintf("%q frame(s)", f.id), 1)
		}
	}
	if d.unread > 0 {
		other.Add("unreadable byte(s)", d.unread)
	}
	c.Other = other.Counts()
	return c
}

// plainLanguage returns it with the default language cleared: every ID3 writer fills that one
// in, so losing it against an undefined one loses nothing.
func plainLanguage(it core.TextItem) core.TextItem {
	if it.Language == DefaultLanguage {
		it.Language = ""
	}
	return it
}

// frameHash hashes a frame's ID and body.
func frameHash(f Frame) uint64 {
	h := core.ContentHash()
	h.WriteString(f.ID)
	h.Write(f.Body)
	return h.Sum64()
}

// lyricsHash hashes what [core.EqualSyncedLyrics] compares.
func lyricsHash(l core.SyncedLyrics) uint64 {
	h := core.ContentHash()
	fmt.Fprintf(h, "%s\x00%s\x00", l.Language, l.Description)
	for _, line := range l.Lines {
		fmt.Fprintf(h, "%d\x00%s\x00", line.Time, line.Text)
	}
	return h.Sum64()
}

// SplitDups splits dups at off into those before it and those after it.
func SplitDups(dups []LeadingDup, off int64) (before, after []LeadingDup) {
	i := slices.IndexFunc(dups, func(d LeadingDup) bool { return d.Off > off })
	if i < 0 {
		return dups, nil
	}
	return dups[:i], dups[i:]
}

// DupEntries are the native-view entries of the duplicates.
func DupEntries(dups []LeadingDup) []core.NativeEntry {
	out := make([]core.NativeEntry, len(dups))
	for i, d := range dups {
		out[i] = core.NativeEntry{Kind: fmt.Sprintf("ID3v2.%d", d.Version), Size: int(d.Len), Note: "duplicate, dropped on rewrite"}
	}
	return out
}

// JoinedTagSize is the length the tag head opens with declares, as a file joined behind another
// opens with one ([PassJoint]): an ID3v1 tag where head holds its 128 bytes, else an ID3v2 tag by
// its header.
func JoinedTagSize(head []byte) (int64, bool) {
	if len(head) >= 128 && LooksLikeID3v1(head[:128]) {
		return 128, true
	}
	return TagSize(head)
}

// OpensJoint reports whether head opens with what [PassJoint] may pass: a tag ([JoinedTagSize]), or
// a block it takes for one by what stands behind it ([BareV1]).
func OpensJoint(head []byte) bool {
	_, ok := JoinedTagSize(head)
	return ok || BareV1(head)
}

// WarnJoinedTags reports, once, the n ID3 tags found between joined streams of the named kind, as
// [PassJoint] or a walk by its rule passes them, which stay in the audio unread; none adds nothing.
func WarnJoinedTags(ws []core.Warning, n int, stream string) []core.Warning {
	if n == 0 {
		return ws
	}
	return core.Warn(ws, core.WarnTrailingBytes, fmt.Sprintf(
		"%d ID3 tag(s) between joined %s streams stay in the audio essence; preserved verbatim, not read", n, stream))
}

// frontHeader reads the ID3v2 header at off in src: the header and the tag's total length, or false
// when src holds less than a header there or none. A header over limit is refused, and a read of it
// that fails with a device error is that error.
func frontHeader(src core.ReaderAtSized, off, size, limit int64) ([]byte, int64, bool, error) {
	hdr, err := bits.ReadSlice(src, off, max(min(size-off, 10), 0), limit)
	if fatal := bits.Fatal(err); fatal != nil {
		return nil, 0, false, fatal
	}
	if err != nil {
		return nil, 0, false, nil // a short read: no front tag
	}
	total, ok := TagSize(hdr)
	return hdr, total, ok, nil
}

// syncSafe decodes a 28-bit sync-safe integer from four bytes (each contributes
// its low 7 bits).
func syncSafe(b []byte) int64 {
	return int64(b[0]&0x7F)<<21 | int64(b[1]&0x7F)<<14 | int64(b[2]&0x7F)<<7 | int64(b[3]&0x7F)
}

func syncSafeByte(b byte) bool { return b&0x80 == 0 }

// putSyncSafe writes v as a 28-bit sync-safe integer into a 4-byte slice.
func putSyncSafe(dst []byte, v int64) {
	dst[0] = byte(v>>21) & 0x7F
	dst[1] = byte(v>>14) & 0x7F
	dst[2] = byte(v>>7) & 0x7F
	dst[3] = byte(v) & 0x7F
}

// ParseTag decodes a complete ID3v2 tag region (starting at the "ID3" header).
// It tolerates truncation (parsing what is present) but rejects a missing or
// reserved header. The caller bounds the size of data when reading it from the
// source; maxElements additionally caps the frame count (0 = unlimited) so a body
// of minimum-size frames cannot accumulate descriptors past the shared limit.
func ParseTag(data []byte, maxElements int) (*Tag, error) {
	return parseTag(data, maxElements, nil)
}

// parseClipped is [ParseTag] for a tag ended by [ContentEnd], data being the tag up to the end it
// found for it with its v2.4 frame sizes read plain or sync-safe. Told which, it reads the frames
// that walk stepped over and cannot decide otherwise.
func parseClipped(data []byte, plain bool, maxElements int) (*Tag, error) {
	sizes := sizesSyncSafe
	if plain {
		sizes = sizesPlainOnly
	}
	return parseTag(data, maxElements, &sizes)
}

// parseTag is [ParseTag], with the v2.4 frame sizes read as told says, or as
// [v24FrameSizesArePlain] finds them when it is nil.
func parseTag(data []byte, maxElements int, told *frameSizes) (*Tag, error) {
	size, ok := TagSize(data)
	if !ok {
		return nil, fmt.Errorf("%w: not an ID3v2 header", waxerr.ErrInvalidData)
	}
	major := data[3]
	if major < 2 || major > 4 {
		// TagSize already matched an "ID3" header, so an out-of-range major version is a
		// corrupt tag: invalid data (exit 4), not an unsupported format (exit 3), matching
		// the "not an ID3v2 header" sibling above.
		return nil, fmt.Errorf("%w: ID3v2 major version %d out of range", waxerr.ErrInvalidData, major)
	}
	flags := data[5]

	end := size
	if flags&hdrFooter != 0 {
		end -= 10 // the footer is not part of the frame region
	}
	// A v2.4 region that ends short of where its header places the footer may still end in one,
	// however few bytes short, so its end is taken where it holds a footer. One [ContentEnd] ended
	// is all the tag's, wherever the header places things.
	cut := told != nil || end > int64(len(data)) ||
		size > int64(len(data)) && major == 4 && flags&hdrFooter != 0 && len(data) >= 20 && opensFooter(data[len(data)-10:])
	cutFooter := major == 4 && flags&hdrFooter != 0 && cut
	if cut {
		end = int64(len(data))
	}
	body := data[10:end]

	t := &Tag{srcVersion: major, revision: data[4]}
	if rest := data[min(size, int64(len(data))):]; len(bytes.TrimRight(rest, "\x00")) > 0 {
		t.behind = int64(len(rest))
	}
	t.writeVersion = major
	if major == 2 {
		t.writeVersion = 3 // modernise obsolete v2.2 on write
	}

	if major == 2 && flags&hdrCompression != 0 {
		t.ignored = "the ID3v2.2 tag sets the compression flag, for which v2.2 defines no scheme; the tag is ignored"
		return t, nil
	}

	// v2.2/v2.3 unsynchronisation covers the whole tag; undo it before parsing.
	// v2.4 signals unsynchronisation per frame (the header bit, if set, means it
	// applies to all frames; handled in parseFrames).
	tagUnsync := flags&hdrUnsync != 0
	raw := body
	if major <= 3 && tagUnsync {
		body = deunsync(body)
	}
	undone := len(body)
	if (major == 3 || major == 4) && flags&hdrExtHeader != 0 {
		body = body[extHeaderLen(body, major, int64(len(body))):]
	}

	sizes := sizesSyncSafe
	switch {
	case told != nil:
		sizes = *told
	case major == 4 && v24FrameSizesArePlain(body, maxElements):
		sizes = sizesPlain
	}
	frames, rest, malformed, cause, high, err := parseFrames(body, major, tagUnsync, sizes, maxElements)
	if err != nil {
		return nil, err
	}
	t.framesAt, t.framesEnd = end-int64(len(body)), end-int64(rest)
	t.plainSizes = major == 4 && (sizes != sizesSyncSafe || high)
	if cutFooter && rest >= 10 && opensFooter(body[len(body)-10:]) && allZero(body[len(body)-rest:len(body)-10]) {
		// The footer, where [ContentEnd] takes it: behind the frames and their padding.
		rest, malformed = rest-10, ""
	}
	if major == 4 {
		syncSafeChapterSubframes(frames)
	}
	t.frames = frames
	if malformed != "" {
		// The remainder is a region the walk could not read, not free space a rewrite may
		// reuse. Counting it as padding would let dump report it as room the file has. It is
		// counted in the file's bytes: where unsynchronisation was undone, an "FF 00" the walk
		// read as one byte is two.
		tail := rest
		if major <= 3 && tagUnsync {
			tail = len(raw) - rawLen(raw, undone-rest)
		}
		t.malformedID, t.malformedTail, t.tailCause = malformed, int64(tail), cause
	} else {
		t.padding = int64(rest)
	}
	return t, nil
}

package core

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/colespringer/waxlabel/internal/bits"
	"github.com/colespringer/waxlabel/waxerr"
)

// Codec parses to [Media], plans rewrites, and reports capabilities from one implementation.
type Codec interface {
	Format() Format
	// Extensions are the lowercase file extensions (with dot) this codec claims, for ExtensionsFor:
	// the CLI's directory walk, format names and -o extension warning. Detection only sniffs.
	Extensions() []string
	// Sniff reports whether header, up to [SniffWindow] leading bytes, looks like this format.
	Sniff(header []byte) bool
	// Parse reads metadata from src into a Media.
	Parse(ctx context.Context, src ReaderAtSized, opts ParseOptions) (*Media, error)
	// Plan computes rewrite from parsed Media only; Execute reads source bytes.
	Plan(ctx context.Context, base, edited *Media, opts WriteOptions) (*WritePlan, error)
	// Capabilities reports support; m is parsed file or nil for format-level query.
	Capabilities(m *Media, opts WriteOptions) Capabilities
	// EssenceExtent returns digest version and decoder-critical config bytes.
	EssenceExtent(m *Media) (version string, config []byte)
}

// WriteReport describes a planned write; matches execution.
type WriteReport struct {
	Format       Format
	NoOp         bool
	BytesBefore  int64
	BytesAfter   int64
	PaddingAfter int64
	Operations   []string
	Warnings     []Warning
}

// String renders human-readable plan summary. Warnings via [Warning.String] (sanitized).
func (r WriteReport) String() string {
	if r.NoOp {
		// No-op may still carry discard warnings (value-dropped, etc.).
		return NoChangesReport(NoChangesLine(HasDiscardWarning(r.Warnings)), r.Warnings)
	}
	var lines []string
	if len(r.Operations) == 0 {
		lines = append(lines, "  - rewrite metadata")
	}
	for _, op := range r.Operations {
		lines = append(lines, "  - "+op)
	}
	lines = append(lines, fmt.Sprintf("  size:    %s -> %s", bits.HumanBytes(r.BytesBefore), bits.HumanBytes(r.BytesAfter)))
	if r.PaddingAfter > 0 {
		lines = append(lines, fmt.Sprintf("  padding: %s", bits.HumanBytes(r.PaddingAfter)))
	}
	for _, x := range r.Warnings {
		lines = append(lines, "  warning: "+x.String())
	}
	return strings.Join(lines, "\n")
}

// NoChangesReport renders the summary of a plan that writes nothing: headline, then its warnings.
func NoChangesReport(headline string, ws []Warning) string {
	lines := []string{headline}
	for _, x := range ws {
		lines = append(lines, "  warning: "+x.String())
	}
	return strings.Join(lines, "\n")
}

// WritePlan is plan output: segments, report, post-write Media.
type WritePlan struct {
	Segments []bits.Segment
	NoOp     bool
	Report   WriteReport
	// Result holds what a parse of the written file reads for its tags, pictures, chapters,
	// synced lyrics, first-track output gain and essence ranges. Nothing reads its other
	// fields, which a codec may leave unset.
	Result *Media
}

// NoOpPlan builds unchanged write plan (SaveBack skips; SaveAsFile still writes file). The
// padding it reports is what result, the file as parsed, holds.
func NoOpPlan(report WriteReport, size int64, result *Media) *WritePlan {
	report.NoOp = true
	report.BytesAfter = size
	report.Operations = []string{"no changes"}
	if p, ok := result.Native.(PaddingReporter); ok {
		report.PaddingAfter = p.PaddingBytes()
	}
	return &WritePlan{
		Segments: []bits.Segment{bits.Copy(0, size)},
		NoOp:     true,
		Report:   report,
		Result:   result,
	}
}

// PaddingOp formats the operation line of a padding-only edit: the padding before it and after it.
func PaddingOp(padBefore, padAfter int64) string {
	return fmt.Sprintf("padding %d -> %d", padBefore, padAfter)
}

// LeadingStripOp formats the legacy-strip line for a leading ID3v2 of tagLen bytes and the bytes
// after it up to streamAt, which go with it.
func LeadingStripOp(tagLen, streamAt int64) string {
	if gap := streamAt - tagLen; gap > 0 {
		return fmt.Sprintf("leading ID3v2 strip (%d bytes + %d leading bytes)", tagLen, gap)
	}
	return fmt.Sprintf("leading ID3v2 strip (%d bytes)", tagLen)
}

// EncodingRewriteOp formats encoding-only rewrite line (e.g. numeric genre).
func EncodingRewriteOp(what string) string {
	return what + " encoding rewrite"
}

// DowngradeNoOp returns no-op plan when projected result equals base and no structural change.
// Re-attaches input-loss warnings from priorWarnings; omits write-mechanics warnings.
func DowngradeNoOp(format Format, size int64, base, result *Media, tagsEqual, structuralChange bool, priorWarnings []Warning) *WritePlan {
	if structuralChange || !tagsEqual {
		return nil
	}
	if !EqualPictures(base.Pictures, result.Pictures) || !EqualChapters(base.Chapters, result.Chapters) ||
		!EqualSyncedLyrics(base.SyncedLyrics, result.SyncedLyrics) || !EqualTextItems(base, result) {
		return nil
	}
	np := NoOpPlan(WriteReport{Format: format, BytesBefore: size}, size, base)
	np.Report.Warnings = append(np.Report.Warnings, WarningsWithCode(priorWarnings, WarnValueDropped, WarnValueCoerced, WarnValueReduced, WarnPictureMetadataDropped, WarnPictureUnsupported, WarnNumericGenre, WarnChapterTitleTruncated, WarnChapterMetadataDropped, WarnChapterStartOverflow, WarnChaptersFlattened, WarnSyncedLyricsMetadataDropped, WarnSyncedLyricsTimestampClamped, WarnLegacyStripDropped)...)
	return np
}

// CheckPlanResult refuses a plan whose result holds a different number of chapters, pictures or
// synced lyric sets than edited asks for, unless the report names a discard ([IsDiscardWarning]):
// the write would otherwise lose a requested item silently. A nil result is not checked.
func CheckPlanResult(edited, result *Media, report WriteReport) error {
	if result == nil || HasDiscardWarning(report.Warnings) {
		return nil
	}
	if items, planned, requested, differ := ItemCountDiff(result, edited); differ {
		return fmt.Errorf("%w: the planned write does not hold the requested %s (%d planned, %d requested)",
			waxerr.ErrInvalidData, items, planned, requested)
	}
	return nil
}

// ItemCountDiff names the first of chapters, pictures and synced lyric sets whose count differs
// between a and b, with both counts; differ is false when all three agree.
func ItemCountDiff(a, b *Media) (items string, na, nb int, differ bool) {
	for _, c := range []struct {
		items  string
		na, nb int
	}{
		{"chapters", len(a.Chapters), len(b.Chapters)},
		{"pictures", len(a.Pictures), len(b.Pictures)},
		{"synced lyrics", len(a.SyncedLyrics), len(b.SyncedLyrics)},
	} {
		if c.na != c.nb {
			return c.items, c.na, c.nb, true
		}
	}
	return "", 0, 0, false
}

// Detection windows and bounds.
const (
	// SniffWindow is how many leading bytes detection hands [Codec.Sniff].
	SniffWindow = 1 << 10
	// MaxLeadingTags bounds the chain of leading tags detection resolves ([ResolveLeading]); tags
	// chained past it are passed by their declared sizes where a tag or a stream opens at the end
	// they declare ([LeadingChain.pastBound]).
	MaxLeadingTags = 8
	// ResyncWindow is how far past the end of the leading tags detection looks for a stream that does
	// not start right there, and the window a stream is resynced in.
	ResyncWindow = 64 << 10
	// MaxStatedUnit is how far ahead of a unit one whose marker or length is damaged is looked for
	// ([UnitStater]); how far behind such a unit the unit it leads into is looked for where the length
	// it states lands on none, a length that does being taken whatever it is; how far behind bytes
	// that open no unit, a unit damaged past its header fields, the next whole unit in sequence is
	// looked for; and how far behind a whole unit the unit it leads into is looked for past the end
	// its length states. Short of that end the search runs up to it, or to where the tags begin where
	// the end lies past them.
	MaxStatedUnit = 1 << 20
)

// Resyncer is implemented by a codec that can find its stream behind leading ID3v2 tags and a gap:
// Resync returns the offset in window of the first stream unit its own structure confirms inside
// window (chained frames, or a marker and the first check its parser makes).
type Resyncer interface {
	Resync(window []byte) (off int, ok bool)
}

// StartResyncer marks a [Resyncer] whose sync a checksum confirms. Detection trusts it at the
// start of a file too, behind bytes no codec knows, where a sync by shape alone would be a guess.
type StartResyncer interface {
	Resyncer
	ChecksummedSync()
}

// StreamNamer is a [StartResyncer] whose sync opens a unit that names the stream it begins, as an Ogg
// page beginning a stream names it by its serial number, and whose stream holds a unit that ends it,
// as an Ogg page that ends a stream does. StreamName returns the name, ok false where window opens no
// unit that begins a stream; Ends reports whether window holds a unit that ends the stream of name.
type StreamNamer interface {
	StartResyncer
	StreamName(window []byte) (name uint32, ok bool)
	Ends(window []byte, name uint32) bool
}

// HeadMarker is a [Resyncer] whose sync is the marker its stream opens with and holds nowhere else, as
// FLAC's "fLaC", Monkey's Audio's "MAC " and Musepack's "MP+" and "MPCK" are. Whole reports whether
// b, bytes from such a marker on up to the next of its format, hold its stream to its end: the unit
// that ends it, or the end its header states, or, where the header states none, units that chain whole
// up to there.
type HeadMarker interface {
	Resyncer
	Whole(b []byte) bool
}

// Codec registry (init registration; not user-extensible).
var registry []Codec

// Register adds a codec. It is called from codec package initializers.
func Register(c Codec) { registry = append(registry, c) }

// Codecs returns all registered codecs.
func Codecs() []Codec { return registry }

// ForFormat returns the codec for f, if registered.
func ForFormat(f Format) (Codec, bool) {
	for _, c := range registry {
		if c.Format() == f {
			return c, true
		}
	}
	return nil, false
}

// Detect picks codec by header sniff. header may be short.
func Detect(header []byte) (Codec, bool) {
	for _, c := range registry {
		if c.Sniff(header) {
			return c, true
		}
	}
	return nil, false
}

// LeadingTags reads the tags a file opens with ahead of its stream, which detection looks past.
// id3 implements it for ID3v2; core cannot import id3.
type LeadingTags interface {
	// Size is the length of the tag header opens with, as its size field declares it, and of its
	// header alone. ok is false when header opens with no tag.
	Size(header []byte) (declared, head int64, ok bool)
	// ContentEnd reads what the tag at off in src holds, its frames and the padding behind them, with
	// no frame taken past bound: by each reading of its frame sizes, the likelier first. It returns
	// none when the frames cannot be stepped over unread.
	ContentEnd(src ReaderAtSized, off, bound int64) ([]ContentReading, error)
	// Limits are the parse limits the reads keep to.
	Limits() bits.Limits
}

// ContentReading is one reading of what a tag holds ([LeadingTags.ContentEnd]): End, where its
// frames, the padding behind them and any footer end, and Last, where the first frame whose size
// nothing bears out begins. Each frame ahead of that one is followed by the header of a frame of a
// known ID, which a frame that runs on into a stream lands on too seldom to count, so the bodies
// up to Last hold no stream. LastEnd is where the frame at Last ends by its size, 0 where its ID
// is no known one. Borne reports at least one frame ahead of Last. Part is where the frame begins
// at which the readings part, the first whose size reads two ways that one of them steps over, 0
// where they read alike: up to it every reading steps the same frames. Landed reports a reading
// whose End is the bound or where a stream or another tag begins. Alt marks the reading other than
// the format's own. Hard marks a first reading that leads the next on hard evidence, a byte of the
// tag no writer of the other reading writes or the bytes of the frame where they part bearing out
// its size alone, or that leads one whose walk alone ends at the bound or where a stream or another
// tag begins, on those bytes or on remains of an older tag in the bytes only that one takes; Tied,
// one that leads it on the format's default alone, no byte of the tag telling them apart. Footer
// marks a reading whose End takes in a footer.
type ContentReading struct {
	End, Last, LastEnd, Part               int64
	Borne, Landed, Alt, Hard, Tied, Footer bool
}

// LeadingSpan is one tag of the chain a file opens with, as [ResolveLeading] resolves it: Len bytes
// at Off, where its header declares Declared.
type LeadingSpan struct {
	Off, Len, Declared int64
	// Clipped reports a declared size that is not believed, the tag ending short of it where its
	// frames and padding do; Reached, a declared size believed because one of two readings of
	// [LeadingTags.ContentEnd] ends there, the likelier where both do; Settled, a declared size kept,
	// no stream lying inside it, that the likelier of two readings is read by where it leads on its
	// frame's own bytes ([ContentReading.Hard]), or where neither ends there and something tells them
	// apart ([ContentReading.Tied]); Alt, that the reading it ends or is read by is the alternate one;
	// Footer, that Len takes in the footer that reading ends by.
	Clipped, Reached, Settled, Alt, Footer bool
	// HeaderOnly reports a declared size that is not believed with no end of the frames to take
	// in its place: the tag is its header, unread, and what follows is no part of it.
	HeaderOnly bool
	// RunsOn reports a declared size that is not believed whose frames run on past the nearest
	// sync: the tag ends where the frame at [ContentReading.Last] begins or, where units of a stream
	// in that frame's body end where it ends and so bear it out, where it ends
	// ([ContentReading.LastEnd]); the frames behind and what follows them are no part of it.
	RunsOn bool
	// Unsure reports a tag read by the first of two readings, the format's own, that both end ahead
	// of the nearest sync and that nothing tells apart ([ContentReading.Tied]): a rewrite that keeps
	// the tag could write a frame cut short, and is refused. AltLen is, for such a tag, the length
	// the other reading gives it.
	Unsure bool
	AltLen int64
	// AtStream reports a declared size that is not believed which ends where a stream starts,
	// behind zeros only: resolved again, the tag reads as it does here whatever follows that
	// stream's first unit.
	AtStream bool
}

// Chainer is implemented by a [Resyncer] whose stream is a chain of units each of a length it
// states or its stream shows, as MPEG audio frames, ADTS frames and WavPack blocks are: UnitLen is
// the length of the unit window opens with, ok false where it opens with none or one whose length
// window does not show ([UnitSpanner]). SameStream reports whether the units a and b open with, a
// ahead of b, agree as units of one stream do.
type Chainer interface {
	UnitLen(window []byte) (n int, ok bool)
	SameStream(a, b []byte) bool
}

// StreamEnder is a [Chainer] whose units say where their stream begins and ends, as WavPack blocks
// do: OpensStream reports whether the unit window opens with begins a stream; EndsStream, whether the
// unit window opens with ends the stream whose first unit first opens with, at the end first states,
// stated false where first states none.
type StreamEnder interface {
	Chainer
	OpensStream(window []byte) bool
	EndsStream(first, window []byte) (ends, stated bool)
}

// UnitStater is a [Chainer] whose unit still says, where its marker or length is damaged, what its
// header says past them, as a WavPack block does: StatedLen is the length it states, ok false where
// the rest of its header is no unit's either. DamagedAhead reports whether window opens with such a
// unit that its header places gap bytes ahead of the unit head opens with, in that unit's stream
// and leading into it, head maybe such a unit too; or with a whole unit of that stream, head whole
// too, ending short of it, whose header places it ahead of it with a unit between, damaged past the
// fields that would place it.
type UnitStater interface {
	Chainer
	StatedLen(window []byte) (n int, ok bool)
	DamagedAhead(window, head []byte, gap int) bool
}

// UnitFitter is implemented by a [Chainer] whose units of one stream take only some lengths, as
// MPEG frames of one version, layer and sample rate do, and ADTS frames up to the 13-bit field:
// Fits reports whether a unit of the stream prev opens with could be n bytes long.
type UnitFitter interface {
	Fits(prev []byte, n int) bool
}

// UnitSpanner is implemented by a [Chainer] whose unit's length, or what it fits ([UnitFitter]),
// shows only in bytes past the 64 its header lies in, as a free-format MPEG frame's length shows in
// the frames behind it: UnitSpan is how many bytes of the unit head opens with those read, head
// holding 64 bytes of it at least, or as many as the source does. The search for a stream hands them
// that many, so what it reads of a unit does not depend on where a window ends; fewer only where
// the range the unit lies in ends, the source or a tag's frame whose body the search reads
// ([streamSearch.borneOut]), which a unit may end. A span is at most half [ResyncWindow], which a
// window holds behind any sync the search takes ([streamSearch.within]).
type UnitSpanner interface {
	UnitSpan(head []byte) int
}

// InsideOpener is a [Chainer] a recording can open inside a unit of, as one of a radio stream opens
// wherever the server had got to: LongestUnit is the length of the longest unit the stream window
// opens with can hold, 0 for a stream no recording opens inside; EndsUnits reports whether rest, the
// last bytes of a stream and too few to show how long the unit they open with is, are units of that
// stream to their end, which may cut the last one short, in its header too; and StreamEnd is where the
// stream of src that starts at from or behind it ends, ahead of the tags put behind it.
type InsideOpener interface {
	Resyncer
	Chainer
	LongestUnit(window []byte) int
	EndsUnits(window, rest []byte) bool
	StreamEnd(src ReaderAtSized, from, limit int64) (int64, error)
}

// LeadingChain is the chain of tags a file opens with: the tags in file order, where the chain ends
// (0 with no tag), the sniff window there, the reader that resolved it, and the stream the last
// search through a tag counted as the audio, at stream, of codec (nil with none), with the
// earliest unit of that stream the search met, first, at stream or ahead of it
// ([streamSearch.firstOf]); with no tag, that is the stream the file opens inside a unit of
// ([opensInside]). Where no search counted one, found is the codec whose stream detection found
// behind the tags, at foundAt ([LeadingChain.behind]). capped is the first refusal a walk of a tag's
// frames met under the limits.
type LeadingChain struct {
	Tags          []LeadingSpan
	End           int64
	window        []byte
	tags          LeadingTags
	stream, first int64
	codec         Codec
	found         Codec
	foundAt       int64
	capped        error
}

// Capped is the refusal the walk of a tag's frames met under the limits, nil where none did. The
// chain is resolved without that walk; a reader of tags the format owns refuses with it, as a parse
// of their frames does.
func (l LeadingChain) Capped() error { return l.capped }

// DetectLeading picks the codec for src from its first [SniffWindow] bytes. Behind leading tags,
// chained as [ResolveLeading] resolves them, the inner format wins: the stream the resolution of a
// tag's size found, else the one found where the tags end or behind them ([LeadingChain.behind]).
// No inner stream keeps the outer codec. When no codec knows the first bytes and they open no archive
// ([holdsFiles]), a [StartResyncer] may still confirm its stream within [ResyncWindow] of the start,
// and else the file may open inside a unit of a stream ([opensInside]), as it may where the bytes it
// opens with look like a unit's header ([LeadingChain.opensOnRest]). A window over the limit is
// refused, and a window read that fails inside src is an error, classified as [bits.FillWithin]
// classifies it; ok is false with no error when no format matches. The chain it resolved is returned
// for the parse of src to take ([ParseOptions.Leading]), nil where it resolved none.
func DetectLeading(src ReaderAtSized, tags LeadingTags) (Codec, *LeadingChain, bool, error) {
	header, err := readWindow(src, 0, SniffWindow)
	if err != nil {
		return nil, nil, false, err
	}
	outer, ok := Detect(header)
	if !ok {
		if holdsFiles(header) {
			return nil, nil, false, nil
		}
		var checksummed []Codec
		for _, c := range registry {
			if _, ok := c.(StartResyncer); ok {
				checksummed = append(checksummed, c)
			}
		}
		window, err := readWindow(src, 0, ResyncWindow)
		if err != nil {
			return nil, nil, false, err
		}
		if c, _, ok := nearestSync(window, checksummed); ok {
			return c, nil, true, nil
		}
		c, at, ok, err := opensInside(src, 0, window, tags.Limits().MaxAllocBytes, registry)
		if err != nil || !ok {
			return nil, nil, false, err
		}
		return c, &LeadingChain{window: header, tags: tags, stream: at, first: at, codec: c}, true, nil
	}
	l, err := ResolveLeading(src, tags, header)
	if err != nil {
		return nil, nil, false, err
	}
	if l.End == 0 {
		if c, at, ok, err := l.opensOnRest(src, outer, registry); err != nil || ok {
			l.stream, l.first, l.codec = at, at, c
			return c, &l, err == nil, err
		}
	}
	c, err := l.detect(src, outer)
	return c, &l, err == nil, err
}

// holdsFiles reports whether head, the first bytes of a source, open an archive, a compressed file,
// which stores what does not get shorter as it is, or a container no codec here reads, that can hold an
// audio file whole behind a header shorter than one of its units: the audio is its member's, and a tag
// written ahead of it would leave it none of its kind.
func holdsFiles(head []byte) bool {
	opens := func(off int, marks ...string) bool {
		return len(head) > off && slices.ContainsFunc(marks, func(m string) bool { return bytes.HasPrefix(head[off:], []byte(m)) })
	}
	return opens(0, "PK\x03\x04", "Rar!\x1A\x07", "7z\xBC\xAF\x27\x1C", "07070", "caff", "riff\x2E\x91\xCF\x11") || // 07070 cpio's, the last W64's
		opens(0, "\x1F\x8B\x08", "\xFD7zXZ\x00", "\x28\xB5\x2F\xFD", "\x50\x2A\x4D\x18", // gzip, xz, zstd and pzstd
			"\x04\x22\x4D\x18", "\x02\x21\x4C\x18", "\x89LZO\x00\r\n\x1A\n") || // lz4 and its first format, lzop
		opens(4, "mdat", "moov", "wide", "free", "skip") || // QuickTime with no ftyp, as before version 6
		opensTar(head)
}

// opensTar reports whether head opens a tar archive of any kind, the first ones' without a magic too:
// with a header of 512 bytes that holds, in octal at 148, the sum of its bytes, those of the sum
// itself counted as spaces.
func opensTar(head []byte) bool {
	const size, at, end = 512, 148, 156
	if len(head) < size {
		return false
	}
	sum := (end - at) * int(' ')
	for i, b := range head[:size] {
		if i < at || i >= end {
			sum += int(b)
		}
	}
	stated, err := strconv.ParseInt(strings.Trim(string(head[at:end]), " \x00"), 8, 64)
	return err == nil && stated == int64(sum)
}

// opensOnRest returns the stream of one of cs that src opens inside a unit of where l ends
// ([opensInside]), though the bytes there open with what looks like a unit's header of c: the rest
// of a unit spells one now and then. ok is false where c is no [InsideOpener] or no header of its
// opens there, where a unit follows it, or the stream found runs on from it across a damaged one
// ([streamSearch.lands]), and where none is found.
func (l LeadingChain) opensOnRest(src ReaderAtSized, c Codec, cs []Codec) (Codec, int64, bool, error) {
	o, isOpener := c.(InsideOpener)
	if !isOpener || !o.SameStream(l.window, l.window) {
		return nil, 0, false, nil
	}
	if n, ok := o.UnitLen(l.window); ok {
		next, err := readWindow(src, l.End+int64(n), unitHead)
		if err != nil || o.SameStream(next, next) {
			return nil, 0, false, err
		}
	}
	window, err := readWindow(src, l.End, ResyncWindow)
	if err != nil {
		return nil, 0, false, err
	}
	if i, ok := o.Resync(window); ok && i == 0 {
		return nil, 0, false, nil // its unit's length shows past the sniff window ([UnitSpanner])
	}
	limit := l.tags.Limits().MaxAllocBytes
	in, at, ok, err := opensInside(src, l.End, window, limit, cs)
	if err != nil || !ok {
		return nil, 0, false, err
	}
	if in.Format() == c.Format() && o.SameStream(window, window[at:]) {
		s := streamSearch{src: src, limit: limit}
		if first, _, _, err := s.lands(o, l.End, l.End+at); err != nil || first {
			return nil, 0, false, err
		}
	}
	return in, l.End + at, true, nil
}

// opensInside returns where a stream of one of cs starts in window, the bytes of src from start, its
// first or those behind its tags, that they open inside a unit of, and its codec: at the first sync an
// [InsideOpener] confirms with fewer bytes ahead of it than a unit of its stream can hold, whose
// units run on from it, each agreeing with the first ([runsOn]), to the end of window, or of the
// stream where that lies in window, which may cut the last of them short. The units alone say that such
// a file is audio, so a unit's length of other bytes ahead of them, a break among them, as in a
// container that interleaves them, or too few of them are no such stream.
func opensInside(src ReaderAtSized, start int64, window []byte, limit int64, cs []Codec) (Codec, int64, bool, error) {
	for _, c := range cs {
		o, isOpener := c.(InsideOpener)
		if !isOpener {
			continue
		}
		if _, ok := o.Resync(window); !ok {
			continue // and the end of src goes unread
		}
		end, err := o.StreamEnd(src, start, limit)
		if err != nil {
			return nil, 0, false, err
		}
		w, ends := window, end-start <= int64(len(window))
		if ends {
			w = w[:end-start]
		}
		met := map[int]bool{}
		for from := 0; ; {
			i, ok := o.Resync(w[from:])
			if !ok {
				break
			}
			at := from + i
			if at < o.LongestUnit(w[at:]) && runsOn(o, w, at, ends, met) {
				return c, int64(at), true, nil
			}
			from = at + 1
		}
	}
	return nil, 0, false, nil
}

// insideUnits is how many whole units a stream a source opens inside runs on for at least, about a
// tenth of a second: two headers a unit apart are what a small file of numbers spells by chance.
const insideUnits = 4

// runsOn reports whether [insideUnits] whole units of o or more follow one another from the one at at
// to the end of w, each agreeing with it: to the last whose length w shows, or, where the stream ends
// there, to one that end cuts short, in its header too, or that its codec tells ends it. met holds
// the units of the runs walked before, none of which did: one that meets them ends as they do.
func runsOn(o InsideOpener, w []byte, at int, ends bool, met map[int]bool) bool {
	sp, isSpanner := o.(UnitSpanner)
	whole := 0
	for pos := at; pos < len(w); {
		unit := w[pos:]
		if !ends && (len(unit) < unitHead || isSpanner && len(unit) < sp.UnitSpan(unit)) {
			break
		}
		n, ok := o.UnitLen(unit)
		if !ok || !o.SameStream(w[at:], unit) {
			if ends && o.EndsUnits(w[at:], unit) {
				break
			}
			return false
		}
		if met[pos] {
			return false
		}
		met[pos] = true
		if n <= len(unit) {
			whole++
		}
		pos += n
	}
	return whole >= insideUnits
}

// detect picks the codec behind l, of src, whose first bytes outer sniffs, as [DetectLeading] does,
// and keeps where it finds that codec's stream behind the tags.
func (l *LeadingChain) detect(src ReaderAtSized, outer Codec) (Codec, error) {
	if l.End == 0 || l.End >= src.Size() {
		return outer, nil
	}
	if l.codec != nil {
		return l.codec, nil
	}
	c, at, ok, err := l.behind(src, registry)
	switch {
	case err != nil:
		return nil, err
	case !ok:
		return outer, nil
	}
	l.found, l.foundAt = c, at
	return c, nil
}

// StreamStart returns where c's stream starts in src behind the chain l: where the resolution of a
// tag's size counted c's stream as the audio, or the file opens inside a unit of it, or where
// [DetectLeading] found it behind the tags, else where [LeadingChain.behind] finds c's. ok is false
// when c finds no stream, or l holds neither a tag nor a stream of c's. A window over the limit is
// refused, and one that fails to read is an error as for [DetectLeading].
func (l LeadingChain) StreamStart(src ReaderAtSized, c Codec) (int64, bool, error) {
	return l.streamStart(src, c, l.stream)
}

// StrayStreamStart is [LeadingChain.StreamStart] for a codec that only preserves a leading tag,
// whose strip drops the bytes ahead of the stream: where the resolution counted c's stream, it
// starts at the earliest unit of that stream the search met ([streamSearch.firstOf]), so none is
// dropped with the tag.
func (l LeadingChain) StrayStreamStart(src ReaderAtSized, c Codec) (int64, bool, error) {
	return l.streamStart(src, c, l.first)
}

// streamStart is [LeadingChain.StreamStart], resolved being where the resolution's stream starts.
func (l LeadingChain) streamStart(src ReaderAtSized, c Codec, resolved int64) (int64, bool, error) {
	switch {
	case l.codec != nil && l.codec.Format() == c.Format():
		return resolved, true, nil
	case l.End == 0:
		return 0, false, nil
	case l.found != nil && l.found.Format() == c.Format():
		return l.foundAt, true, nil
	}
	_, at, ok, err := l.behind(src, []Codec{c})
	return at, ok, err
}

// Resolved reports where the resolution of a tag's size found c's stream, or the file opening
// inside a unit of it, as [LeadingChain.StreamStart] takes it; ok is false where it found none of
// c's.
func (l LeadingChain) Resolved(c Codec) (int64, bool) {
	return l.stream, l.codec != nil && l.codec.Format() == c.Format()
}

// TrueSizeStream returns where detection finds a stream behind l once its tags' sizes are true, as
// a rewrite writes them, and as it finds one behind tags whose sizes are believed
// ([LeadingChain.behind]). ok is false where none is found. A window over the limit is refused, and
// one that fails to read is an error as for [DetectLeading].
func (l LeadingChain) TrueSizeStream(src ReaderAtSized) (int64, bool, error) {
	_, at, ok, err := l.behind(src, registry)
	return at, ok, err
}

// behind returns which of cs detection finds behind the chain l of src, and where, with no search
// through a tag's size: where the chain ends when, no tag opening there, one of cs sniffs there,
// the first in order, or where the stream starts that the bytes there are the rest of a unit of
// ([LeadingChain.opensOnRest]); else at the nearest sync one of them confirms within [ResyncWindow] of where
// the search starts, or at the earliest of a run of units ahead of that sync that lead into it
// damaged, or whole across damage ([streamSearch.damagedAhead]). A tag opening where the chain
// ends, past its bound, is no stream start, though a codec may sniff it as one: the search starts
// past the tags chained there that end where a tag or a stream opens ([LeadingChain.pastBound]). ok
// is false where none is found. A window over the limit is refused, and one that fails to read is
// an error as for [DetectLeading].
func (l LeadingChain) behind(src ReaderAtSized, cs []Codec) (Codec, int64, bool, error) {
	from := l.End
	if _, _, tag := l.tags.Size(l.window); !tag {
		for _, c := range cs {
			if c.Sniff(l.window) {
				if in, at, ok, err := l.opensOnRest(src, c, cs); err != nil || ok {
					return in, at, ok, err
				}
				return c, l.End, true, nil
			}
		}
	} else {
		var err error
		if from, err = l.pastBound(src, cs); err != nil {
			return nil, 0, false, err
		}
	}
	limit := l.tags.Limits().MaxAllocBytes
	if err := bits.CheckAlloc(min(ResyncWindow, max(src.Size()-from, 0)), limit); err != nil {
		return nil, 0, false, err
	}
	c, at, ok, err := resync(src, from, cs)
	if err != nil || !ok {
		return nil, at, false, err
	}
	if st, isStater := c.(UnitStater); isStater {
		s := streamSearch{src: src, limit: limit}
		if at, err = s.damagedAhead(st, from, at); err != nil {
			return nil, 0, false, err
		}
	}
	return c, at, true, nil
}

// pastBound returns where the search for a stream of one of cs starts behind the tags chained from
// the end of l, past the bound of the chain [ResolveLeading] resolves. Each tag that opens within
// [ResyncWindow] of the chain's end is passed by its declared size where another tag or a stream one
// of cs sniffs opens at the end it declares, the evidence a tag whose frames are not walked is
// believed by inside the bound; the search starts at the first that is not. So it does not run
// through their bytes, where a unit of another format they hold would outrank the stream behind them,
// nor start past the stream's start where a tag overstates its size.
func (l LeadingChain) pastBound(src ReaderAtSized, cs []Codec) (int64, error) {
	at, window, limit := l.End, l.window, l.tags.Limits().MaxAllocBytes
	for at-l.End < ResyncWindow {
		declared, _, ok := l.tags.Size(window)
		if !ok || declared <= 0 || declared > src.Size()-at {
			break
		}
		next, err := sniffWindow(src, at+declared, limit)
		if err != nil {
			return 0, err
		}
		if _, _, tag := l.tags.Size(next); !tag && !slices.ContainsFunc(cs, func(c Codec) bool { return c.Sniff(next) }) {
			break
		}
		at, window = at+declared, next
	}
	return at, nil
}

// ResolveLeading resolves the chain of up to MaxLeadingTags tags src opens with, given header, its
// first bytes, the first tag's header at least. It is the one walk of that chain, so detection and
// the parsers place its end alike.
//
// A tag ends where its header declares when its frames and padding reach that far
// ([LeadingTags.ContentEnd]), by the likelier reading of their sizes where they read two ways, or by
// the other where another tag or a stream a codec sniffs sits there ([LeadingSpan.Reached]): the
// likelier then ends short of it where a stream or another tag begins, or leads on its frame's own
// bytes, and the other may reach that far through a stream's own zeros. A tag whose frames cannot be
// stepped over unread or within the limits ends there when another tag or a stream a codec sniffs sits
// there. Any other declared size is in doubt. Streams are then looked for through the size declares,
// as believing it would take a stream anywhere in it, or for a size past the end of src through the
// rest of src, past the frames each followed by the header of a frame of a known ID
// ([ContentReading.Last]), and past the frame behind them where its body holds units of a stream that
// end where it ends, short of the end of src, nothing of theirs behind them: its own content. The
// nearest sync a [Resyncer] confirms there bounds the tag, whatever stream it opens: the tag ends
// where its frames and padding do, by the likelier reading of their sizes that does not run past
// that sync, and what lies between is bytes ahead of the stream. Where that reading leads the next
// on the format's default alone and both end short of the sync, the tag is [LeadingSpan.Unsure].
// Where every reading runs on past the sync, the tag ends where the first frame that nothing bears
// out begins, behind frames that every reading steps alike ([LeadingSpan.RunsOn]);
// where no frame lies ahead of that one, the readings part ahead of it, or none can be read, it is its
// header alone. With no sync found, a tag past the end of src is its header alone, and any other is as
// long as it declares, read where its sizes read two ways by the likelier where its frame's bytes
// settle it or where no reading reaches its end and something tells them apart
// ([LeadingSpan.Settled]), else by one that reaches it.
//
// Which stream is the audio is chosen apart ([streamSearch.counts]): the nearest at or past the
// bound that counts, or the stream at the declared end where none inside does, from the earliest of
// a run of units ahead of it whose marker or length is damaged that lead into it, or that are whole
// and come ahead of it across a unit damaged past the header fields that would place it
// ([streamSearch.damagedAhead]), which bounds the tag where it lies ahead of the sync. A unit so
// damaged with no whole unit so ahead of it leads into none and cannot be read: the stream starts
// behind it, past its first sample, and its codec refuses a strip that would drop it.
// Detection and [LeadingChain.StreamStart] take the stream chosen, and
// [LeadingChain.StrayStreamStart] its earliest unit at or past the bound ([streamSearch.firstOf]).
//
// So no byte counts as a tag's that is not its header, a frame the walk stepped over short of the
// nearest sync, zero padding or a footer, unless the tag fits and no sync is found inside it, or
// its frames cannot be read and a tag or a stream sits where it declares it ends.
//
// The read of a tag whose declared size is not believed takes in bytes past the stream's start,
// which a rewrite writes anew: a frame or an extended header that ran past the end of the file
// comes to fit, or padding completes the frame walk to the declared end. So a rewrite writes such a
// tag with the size it is read to, which reads alike whatever follows; a chain of stray tags whose
// sizes not believed all end where a stream starts ([LeadingSpan.AtStream]) keeps them, their read
// taking in nothing past that stream's first unit.
//
// A size that understates is not looked for: the frames behind it read as bytes ahead of the
// stream, which every rewrite keeps.
//
// A window over the limit is refused, and one that fails to read is an error as for
// [DetectLeading].
func ResolveLeading(src ReaderAtSized, tags LeadingTags, header []byte) (LeadingChain, error) {
	l := LeadingChain{window: header, tags: tags}
	size, limit := src.Size(), tags.Limits().MaxAllocBytes
	search := streamSearch{src: src, limit: limit}
	for len(l.Tags) < MaxLeadingTags {
		declared, head, ok := tags.Size(l.window)
		if !ok {
			break
		}
		span := LeadingSpan{Off: l.End, Len: declared, Declared: declared}
		end := span.Off + declared
		fits := declared <= size-span.Off
		var next []byte
		var err error
		if fits {
			if next, err = sniffWindow(src, end, limit); err != nil {
				return LeadingChain{}, err
			}
		}
		// Frames the walk refuses under the limits are judged as frames it cannot step over are, and
		// the refusal is kept for the reader of a tag the format owns ([LeadingChain.Capped]).
		sniffed := fits && opensTagOrStream(tags, next)
		readings, err := tags.ContentEnd(src, span.Off, min(end, size))
		if errors.Is(err, waxerr.ErrSizeTooLarge) {
			if l.capped == nil {
				l.capped = err
			}
			readings, err = nil, nil
		}
		if err != nil {
			return LeadingChain{}, err
		}
		// The first reading, the likelier, that ends where the tag declares it ends.
		reached := slices.IndexFunc(readings, func(r ContentReading) bool { return r.End >= end })
		if believed := reached == 0 || reached > 0 && sniffed; !fits || !believed && (len(readings) > 0 || !sniffed) {
			stop := size // a size past the end of src claims all of it
			if fits {
				stop = end
				if search.end, search.endCodec, err = streamAtEnd(src, end, limit); err != nil {
					return LeadingChain{}, err
				}
			} else {
				search.endCodec = nil
			}
			pick, cut, found, at, first, stream, unsure, err := pickEnd(&search, readings, span.Off+head, stop)
			switch {
			case err != nil:
				return LeadingChain{}, err
			case cut > 0:
				span.Len, span.RunsOn, span.Alt = cut-span.Off, true, readings[pick].Alt
			case pick >= 0:
				r := readings[pick]
				span.Len, span.Clipped, span.Alt, span.Footer, span.Unsure = r.End-span.Off, true, r.Alt, r.Footer, unsure
				if unsure {
					span.AltLen = readings[1].End - span.Off
				}
			case found || !fits:
				span.Len, span.HeaderOnly = head, true
			case len(readings) > 1 && reached > 0 && !readings[0].Hard:
				span.Reached, span.Alt = true, readings[reached].Alt
			case len(readings) > 1 && !readings[0].Tied:
				span.Settled, span.Alt = true, readings[0].Alt
			}
			span.AtStream = (span.Clipped || span.RunsOn || span.HeaderOnly) && search.endCodec != nil
			if stream != nil {
				l.stream, l.first, l.codec = at, first, stream
			}
			if span.Len != declared {
				if next, err = sniffWindow(src, span.Off+span.Len, limit); err != nil {
					return LeadingChain{}, err
				}
			}
		} else if len(readings) > 1 {
			span.Reached, span.Alt = true, readings[reached].Alt
		}
		l.Tags = append(l.Tags, span)
		l.End, l.window = span.Off+span.Len, next
		if l.stream < l.End {
			l.codec = nil
		}
	}
	return l, nil
}

// pickEnd picks where a tag whose declared size is in doubt ends short of it. head is where the
// tag's header ends; each reading is searched from its Last, or from where the frame at Last ends
// where that frame's body holds units of a stream that end where it ends ([streamSearch.borneOut]),
// or with none from head, short of stop. Where two readings part ([ContentReading.Part]) and what
// lies about the parting frame bears it out by one of them only (a frame of a known ID right behind
// it, units of a stream in its body that end where it ends, or its walk ending where a stream or
// another tag begins, [ContentReading.Landed]), that one settles them and the other is not asked,
// unless the first leads on hard evidence ([ContentReading.Hard]). The nearest sync any codec
// confirms where the readings are searched bounds every reading, whether it counts or not, so no
// reading ends past a sync: pick is the first of readings, likelier first, that ends at or short of
// it, else the first whose frames ahead of where it is searched from are all borne out, read alike
// by every reading, where that is at or short of the bound, which is then where the tag ends, cut;
// pick is -1 for none, and found reports a bound. The stream [streamSearch.stream] counts as the
// audio is returned apart, at at, of codec stream (nil with none): looked for on past stop without
// a stream at the declared end, as the audio may lie past it, and the stream there where none
// inside counts; of a [StreamNamer], past copies of its first units ([streamSearch.anew]), and of a
// [HeadMarker], past copies of its head ([streamSearch.pastCopies]). A unit of that stream at the
// bound that a unit ahead runs on to across a damaged one ([streamSearch.cutOff]) moves both there;
// where none does, a run of units ahead of the stream whose marker or length is damaged that lead
// into it, or whole ones ahead of it across a unit damaged past its header
// ([streamSearch.damagedAhead]), is its start, and the bound moves back to the earliest where that
// lies ahead of it, so no reading takes one in. first is where the stream's earliest unit at or past
// the bound starts, at at or ahead of it ([streamSearch.firstOf]). unsure reports a pick
// [ContentReading.Tied] to a next reading that ends short of the bound too.
func pickEnd(search *streamSearch, readings []ContentReading, head, stop int64) (pick int, cut int64, found bool, at, first int64, stream Codec, unsure bool, err error) {
	// asked are the readings in play, each searched from from, past its frame at Last where moved.
	type asked struct {
		i     int
		from  int64
		moved bool
	}
	in := []asked{{i: -1, from: head}}
	if len(readings) > 0 {
		in = in[:0]
		for i, r := range readings {
			a := asked{i: i, from: max(head, r.Last)}
			if r.LastEnd > a.from {
				if a.moved, err = search.borneOut(a.from, r.LastEnd); err != nil {
					return -1, 0, false, 0, 0, nil, false, err
				}
				if a.moved {
					a.from = r.LastEnd
				}
			}
			in = append(in, a)
		}
	}
	settled := false
	if len(in) == 2 && readings[0].Part > 0 && !readings[0].Hard {
		borne := func(a asked) bool {
			r := readings[a.i]
			return r.Last > r.Part || r.Last == r.Part && (a.moved || r.Landed)
		}
		if b := borne(in[0]); b != borne(in[1]) {
			if settled = true; b {
				in = in[:1]
			} else {
				in = in[1:]
			}
		}
	}
	var bound int64
	for _, a := range in {
		b, c, err := search.within(a.from, stop)
		if err != nil {
			return -1, 0, false, 0, 0, nil, false, err
		}
		if c != nil && (!found || b < bound) {
			bound, found = b, true
		}
	}
	if !found {
		return -1, 0, false, 0, 0, nil, false, nil
	}
	counted := search.src.Size()
	if search.endCodec != nil {
		counted = stop
	}
	for _, a := range in {
		s, c, err := search.stream(a.from, counted)
		if err != nil {
			return -1, 0, false, 0, 0, nil, false, err
		}
		if c != nil && (stream == nil || s < at) {
			at, stream = s, c
		}
	}
	if stream == nil && search.endCodec != nil {
		at, stream = search.end, search.endCodec
	}
	if search.endCodec == nil {
		var a int64
		ok := false
		switch m := stream.(type) {
		case StreamNamer:
			a, ok, err = search.anew(stream, m, at, min(stop, at+ResyncWindow))
		case HeadMarker:
			a, ok, err = search.pastCopies(stream, m, at, min(stop, at+ResyncWindow))
		}
		if err != nil {
			return -1, 0, false, 0, 0, nil, false, err
		}
		if ok {
			at = a
		}
	}
	if chain, isChain := stream.(Chainer); isChain {
		lo := in[0].from
		for _, a := range in {
			lo = min(lo, a.from)
		}
		cut := false
		if at == bound {
			h, ok, err := search.cutOff(chain, max(lo, bound-2*maxUnit), bound)
			if err != nil {
				return -1, 0, false, 0, 0, nil, false, err
			}
			if ok {
				bound, at, cut = h, h, true
			}
		}
		if st, isStater := chain.(UnitStater); isStater && !cut {
			p, err := search.damagedAhead(st, lo, at)
			if err != nil {
				return -1, 0, false, 0, 0, nil, false, err
			}
			bound, at = min(bound, p), p
		}
	}
	if first, err = search.firstOf(stream, bound, at); err != nil {
		return -1, 0, false, 0, 0, nil, false, err
	}
	if len(readings) == 0 {
		return -1, 0, true, at, first, stream, false, nil
	}
	for k, a := range in {
		if r := readings[a.i]; r.End <= bound {
			unsure = k == 0 && r.Tied && len(in) > 1 && readings[in[1].i].End <= bound
			return a.i, 0, true, at, first, stream, unsure, nil
		}
	}
	for _, a := range in {
		r := readings[a.i]
		alike := settled || r.Part == 0 || r.Part >= r.Last
		if alike && (r.Borne || a.moved) && a.from <= bound {
			return a.i, a.from, true, at, first, stream, false, nil
		}
	}
	return -1, 0, true, at, first, stream, false, nil
}

// streamAtEnd returns where, at end or past it behind zeros only, within [ResyncWindow], the nearest
// stream a [Resyncer] confirms starts, and that codec, nil with none.
func streamAtEnd(src ReaderAtSized, end, limit int64) (int64, Codec, error) {
	if err := bits.CheckAlloc(min(ResyncWindow, max(src.Size()-end, 0)), limit); err != nil {
		return 0, nil, err
	}
	window, err := readWindow(src, end, ResyncWindow)
	if err != nil {
		return 0, nil, err
	}
	c, at, ok := nearestSync(window, registry)
	if !ok || len(bytes.TrimLeft(window[:at], "\x00")) > 0 {
		return 0, nil, nil
	}
	return end + int64(at), c, nil
}

// opensTagOrStream reports whether window opens with a tag or with a stream a codec sniffs.
func opensTagOrStream(tags LeadingTags, window []byte) bool {
	if _, _, ok := tags.Size(window); ok {
		return true
	}
	_, ok := Detect(window)
	return ok
}

// sniffWindow reads the sniff window of src at off. One over limit is refused.
func sniffWindow(src ReaderAtSized, off, limit int64) ([]byte, error) {
	if err := bits.CheckAlloc(min(SniffWindow, max(src.Size()-off, 0)), limit); err != nil {
		return nil, err
	}
	return readWindow(src, off, SniffWindow)
}

// resync returns the codec among cs, of those that implement [Resyncer], whose first confirmed sync
// within ResyncWindow of at comes first, and that sync's offset in src, or the failure of the
// window's read.
func resync(src ReaderAtSized, at int64, cs []Codec) (Codec, int64, bool, error) {
	window, err := readWindow(src, at, ResyncWindow)
	if err != nil {
		return nil, 0, false, err
	}
	best, off, ok := nearestSync(window, cs)
	return best, at + int64(off), ok, nil
}

// nearestSync returns the codec among cs, of those that implement [Resyncer], whose first confirmed
// sync in window comes first, and that sync's offset.
func nearestSync(window []byte, cs []Codec) (best Codec, bestOff int, ok bool) {
	for _, c := range cs {
		r, ok := c.(Resyncer)
		if !ok {
			continue
		}
		if off, ok := r.Resync(window); ok && (best == nil || off < bestOff) {
			best, bestOff = c, off
		}
	}
	return best, bestOff, best != nil
}

// streamStep is how far apart the windows [streamSearch.within] resyncs in lie: half their length.
const streamStep = ResyncWindow / 2

// streamSearch looks for the stream behind the tags of one chain. It keeps the sync it last found,
// found, the nearest to any later start between where it searched from and that sync, and the
// window it last read, at winAt, with the first sync each codec confirms there past where it last
// looked. A search from inside a stretch already searched, as a tag chained inside the region of
// one before it makes, or going on past a sync that does not count, is so answered without reading
// or resyncing that stretch again: a crafted chain of tags inside one region, or of syncs that do
// not count, would otherwise cost a read of it each. beyond is the same for [streamSearch.past].
// spare is the window read before the last, swapped back in rather than read again: units that
// each state a length running far past them ask that stretch and the one they lie in by turns.
// apart holds bytes read past what a window holds ([streamSearch.bytesOf]). end and endCodec are the
// stream [streamAtEnd] found at the declared end of the tag searched, endCodec nil with none.
// farRead and farAhead are what the asks of copies recurring a window or more behind have read, and
// the furthest place one of them recurs ([streamSearch.farAsk]).
type streamSearch struct {
	src           ReaderAtSized
	limit         int64
	found, beyond foundSync
	win           []byte
	winAt         int64
	syncs         []windowSync // by index in registry
	spare         searchWindow
	apart         []byte
	end           int64
	endCodec      Codec
	heads         map[headKey]int64 // where a walk first met each unit ([copyRun])
	headKeys      []headKey         // the keys heads holds
	farRead       int64
	farAhead      int64
}

// searchWindow is a window of a [streamSearch] put aside: its bytes, where they are read from, and
// the first sync each codec confirms there.
type searchWindow struct {
	win   []byte
	at    int64
	syncs []windowSync
}

// swap puts the search's window aside and takes the one put aside before it.
func (s *streamSearch) swap() {
	s.win, s.spare.win = s.spare.win, s.win
	s.winAt, s.spare.at = s.spare.at, s.winAt
	s.syncs, s.spare.syncs = s.spare.syncs, s.syncs
}

// foundSync is where the nearest sync at or past from, up to the end of src, starts, at, and of
// which codec, nil for none; ok where it holds an answer.
type foundSync struct {
	from, at int64
	codec    Codec
	ok       bool
}

// windowSync is the first sync a codec confirms in the window of a [streamSearch] at or past from:
// at, where ok, and none up to the window's end where not.
type windowSync struct {
	from, at int64
	ok       bool
}

// stream returns where the nearest stream at or past off, short of stop, that [streamSearch.counts]
// as the audio starts, and its codec, nil with none. A sync that does not count is passed over, to
// just past where the last unit walked from it begins, as nothing bears out that unit's length and
// the stream may begin inside it, or to where a stream starts that holds the units walked again.
func (s *streamSearch) stream(off, stop int64) (int64, Codec, error) {
	for off < stop {
		at, c, err := s.within(off, stop)
		if err != nil || c == nil {
			return at, c, err
		}
		next, ok, err := s.counts(at, c)
		if err != nil || ok {
			return at, c, err
		}
		off = next
	}
	return 0, nil, nil
}

// counts reports whether the stream of codec c at at is the audio. Units walked by their lengths,
// each agreeing with the one ahead of it as units of one stream do ([Chainer.SameStream]), count
// where they run to the end of src or, with a stream of c's format at the tag's declared end, on to
// that one exactly. Where they stop, at a unit that does not agree or at none, the stream resumes
// at the next sync confirmed past where the last of them begins if that is of c's format (short of
// the declared end, with a stream there) and its unit agrees with one the walk bore out: the unit
// ahead of the last, whose length led to it, else the first. It is walked on from there, as past a
// damaged unit; it counts where nothing follows it, and not where a stream of another format, or
// the stream at the declared end, does. A sync of c's format inside the body of the last of them
// whose unit does not agree is that unit's content, and the stream is looked for again past where
// that unit ends: so bytes behind the audio that make a marker in the last unit whole, as a tag
// appended to the file does, start no stream there. So is one whose span, the bytes its unit's
// length and agreement are read from ([streamSearch.span]), reaches past where the last unit ends
// with no chain of units from it on past there ([streamSearch.runsPast]), whether it agrees or not:
// what it is read by lies behind the audio, where a rewrite writes a tag anew. Unless units follow
// one another from that sync on past where the last one ends ([streamSearch.runsPast]) and those
// ahead of the last are few enough to be stale ([staleUnits]): then the last one, whatever its
// length, is a stale unit cut short, as a tag writer that moved the stream leaves a copy of its
// head, and it and the units ahead are passed over; a longer run ahead is a stream of its own, its
// last unit cut. Units ahead of a resume that does not agree with them are passed over where they
// and the bytes up to the resume are few enough to be stale, as units a tag writer leaves are,
// unless they are a whole stream ([streamSearch.wholeStream]); a longer run is a stream of its own,
// another joined behind it, and counts. Nor do units count whose bytes from the first of them, few
// enough to be stale, a stream holds again once behind them ([streamSearch.repeats]), asked where
// units chain on, two or more of them walked, and where they stop, up to where the last of them
// ends or the stream resumes inside it: they are what a tag writer that moved the stream left of
// it, whether they hold a break of its own, bytes no unit holds behind them, or neither. Behind
// them is within three times those bytes or, for a copy of units from further into the stream or
// one the stream holds further behind, where the walk meets its units again, three in a row as far
// behind each ([copyRun]): on the walk, or in the stream at the declared end, or in the one a
// resume that does not agree with a longer run finds, each met as walked into for as far as the
// bytes ahead of it ([streamSearch.meetStream]), a stream moved by no more than it lies into the
// file. The asks of copies that recur a window or more behind read together no more than a constant
// times the bytes ahead of where they recur ([streamSearch.farAsk]). Units the stream holds again
// whole are no copy but a stream joined to itself, which counts, as is a run ahead of a resume that
// does not agree with it, few enough to be stale, that the stream at the resume so holds
// ([streamSearch.joinedToItself]). So stale frames ahead of a stream of another format or kind,
// ahead of the stream at the declared end, cut short where the stream starts inside the last of
// them, or that the stream repeats, are no stream, while frames of the stream's own ahead of it
// otherwise, which a stream broken by a damaged unit cannot be told from, count. With a stream at
// the declared end, a sync of another format or of no unit lengths does not count. next is where
// the search goes on: just past where the last unit walked begins or, past units a stream holds
// again, where it starts: where they and the stream from where it holds them again part
// ([streamSearch.repeats]), or at the last unit start ahead of there from which units chain on past
// it ([streamSearch.lastSync], [streamSearch.reaches]), as the copy's last bytes may match the
// stream's first by chance, a frame header of a constant bitrate. Where whole units match, as
// frames of silence do, no byte tells where the copy ends, and the stream
// starts at the last.
func (s *streamSearch) counts(at int64, c Codec) (next int64, ok bool, err error) {
	chain, isChain := c.(Chainer)
	switch {
	case s.endCodec != nil && (!isChain || c.Format() != s.endCodec.Format()):
		return at + 1, false, nil
	case !isChain:
		return 0, true, nil
	}
	size, limit := s.src.Size(), s.src.Size()
	if s.endCodec != nil {
		limit = s.end
	}
	// units is the length of the first [staleUnits] units walked whose lengths are borne out, by a
	// unit, or a resume at or past where they end: a run of units up to to is few enough to be stale
	// where short. A length that leads nowhere, which a damaged unit may state, counts for nothing.
	var units int64
	borne := 0
	bear := func(n int64) {
		if borne < staleUnits {
			units, borne = units+n, borne+1
		}
	}
	short := func(to int64) bool { return to-at <= repeatCap || units > repeatCap && to-at <= units+repeatCap }
	// settle asks the repeat of the bytes from at up to b, recurring within reach of at where that is
	// more than three times them, and returns where the search goes on past a copy it finds.
	settle := func(b, reach int64) (next int64, found bool, err error) {
		again, part, once, err := s.repeats(chain, at, b, reach)
		if err != nil || !once {
			return 0, false, err
		}
		if whole, err := s.joinedToItself(chain, c, at, part, again); err != nil || whole {
			return 0, false, err
		}
		if part == again {
			return again, true, nil
		}
		u, err := s.lastSync(c, b, part)
		if err != nil {
			return 0, false, err
		}
		if reaches, err := s.reaches(chain, u, part); err != nil || !reaches {
			return part, err == nil, err
		}
		return u, true, nil
	}
	// The repeat is asked again only of twice the bytes last asked about, so it costs a constant per
	// byte walked. An ask sees a copy that recurs within three times its own length behind it, so a
	// copy of units from further into the stream, which none of a length up to the copy's sees, is
	// found by its units instead ([copyRun]).
	var asked int64
	// stale asks the repeat of the bytes from at up to b.
	stale := func(b int64) (next int64, found bool, err error) {
		if !short(b) || b-at < 2*asked {
			return 0, false, nil
		}
		asked = b - at
		return settle(b, 0)
	}
	run := copyRun{s: s, at: at}
	defer run.forget()
	// far asks the repeat of the bytes up to where a run of units the walk met again ends, where the
	// unit of n bytes at pos, whose head holds its first bytes, ends one.
	far := func(pos, n int64, head []byte) (next int64, found bool, err error) {
		b, reach, ok, err := run.meet(pos, n, head)
		if err != nil || !ok || !short(b) || reach >= ResyncWindow && !s.farAsk(at+reach, 2*(reach+b-at)) {
			return 0, false, err
		}
		return settle(b, reach)
	}
	walked := 0
	for pos := at; ; {
		ref, last := pos, pos
		var prev [unitHead]byte
		held, parted := 0, false
		for pos < limit {
			n, ok, err := s.unitLen(chain, pos)
			if err != nil {
				return 0, false, err
			}
			if !ok {
				break
			}
			if parted = held > 0 && !chain.SameStream(prev[:held], s.win[pos-s.winAt:]); parted {
				break
			}
			if held > 0 {
				bear(pos - last)
			}
			// Asked where units chain on, two or more of them walked, up to repeatCap: longer units,
			// whose copy their order tells ([Chainer.SameStream]), are asked about where they stop.
			if held > 0 && walked >= 2 && pos-at <= repeatCap {
				if next, found, err := stale(pos); err != nil || found {
					return next, false, err
				}
				if ok, err := s.unit(chain, pos); !ok {
					return 0, false, err
				}
			}
			held = copy(prev[:], s.win[pos-s.winAt:])
			if next, found, err := far(pos, n, prev[:held]); err != nil || found {
				return next, false, err
			}
			ref, last, pos = last, pos, pos+n
			walked++
		}
		if s.endCodec != nil && pos == s.end && held > 0 {
			agrees, err := s.agrees(chain, prev[:held], pos)
			if err != nil {
				return 0, false, err
			}
			parted = !agrees
		}
		if !parted && s.endCodec != nil && pos == s.end {
			if next, found, err := s.meetStream(chain, &run, s.end, far); err != nil || found {
				return next, false, err
			}
		}
		if !parted && (s.endCodec != nil && pos == s.end || s.endCodec == nil && pos >= size) {
			return 0, true, nil
		}
		if held, err := s.window(ref); !held {
			return 0, false, err
		}
		var unit [unitHead]byte
		n := copy(unit[:], s.win[ref-s.winAt:])
		from := last + 1
		resumed, other, err := s.within(from, size)
		if err != nil {
			return 0, false, err
		}
		first := resumed
		same := func() bool { return other != nil && other.Format() == c.Format() }
		agrees := false
		if same() {
			judged := true
			if resumed < pos {
				reach, err := s.span(chain, resumed)
				if err == nil && resumed+reach > pos {
					judged, err = s.runsPast(chain, resumed, pos)
				}
				if err != nil {
					return 0, false, err
				}
			}
			if judged {
				if agrees, err = s.agrees(chain, unit[:n], resumed); err != nil {
					return 0, false, err
				}
			}
		}
		if same() && !agrees && resumed < pos {
			if short(last) {
				if cut, err := s.runsPast(chain, resumed, pos); err != nil || cut {
					return from, false, err
				}
			}
			if resumed, other, err = s.past(pos); err != nil {
				return 0, false, err
			}
			if same() {
				if agrees, err = s.agrees(chain, unit[:n], resumed); err != nil {
					return 0, false, err
				}
			}
		}
		if resumed >= pos && held > 0 {
			bear(pos - last)
		}
		switch {
		case other == nil:
			return 0, true, nil
		case other.Format() != c.Format(), s.endCodec != nil && resumed >= s.end:
			return from, false, nil
		case !agrees && short(resumed):
			whole, _, err := s.wholeStream(chain, at, first)
			if err == nil && !whole {
				whole, err = s.recursAt(chain, c, at, first)
			}
			return from, whole, err
		case !agrees:
			if next, found, err := s.meetStream(chain, &run, first, far); err != nil || found {
				return next, false, err
			}
			return from, true, nil
		}
		if next, found, err := stale(min(pos, resumed)); err != nil || found {
			return next, false, err
		}
		pos = resumed
	}
}

// staleUnits is how many units a run of units of a stream may hold and be few enough to be stale
// where they are longer together than [repeatCap], with up to repeatCap more bytes in the run: two,
// the first whose lengths are borne out, by a unit or a resume where they end. No two MPEG or ADTS
// units are longer together than 16 KiB (ADTS frames of the 13-bit field's longest, 8191 bytes,
// make 16,382; MPEG frames are shorter), so those streams keep repeatCap, a second of 128 kbit/s
// MPEG, while two WavPack blocks, which run to tens of KiB each, hold about a second at the
// encoder's default block length: a copy of a few is judged as one of a few MPEG frames is. So the
// first of two WavPack streams joined behind a tag of a wrong size is read as stale where the run
// ahead of where it stops spans no more than 16 KiB, or than its first two whole blocks and 16 KiB
// more.
const staleUnits = 2

// lastSync returns where the last sync of c's format a codec confirms at or past from, at or short of
// to, starts: the last unit start there from which units chain on; from where none is.
func (s *streamSearch) lastSync(c Codec, from, to int64) (int64, error) {
	last := from
	for off := from; off <= to; {
		at, o, err := s.within(off, to+1)
		if err != nil || o == nil {
			return last, err
		}
		if o.Format() == c.Format() {
			last = at
		}
		off = at + 1
	}
	return last, nil
}

// past is within(pos, the end of src), remembering its answer apart from within's own: the bodies
// of units back to back, which each hold the rest, end alike, and each candidate stepping over its
// body would otherwise search past it again.
func (s *streamSearch) past(pos int64) (int64, Codec, error) {
	if b := s.beyond; b.ok && b.from <= pos && pos <= b.at {
		return b.at, b.codec, nil
	}
	size := s.src.Size()
	at, c, err := s.within(pos, size)
	if err != nil {
		return 0, nil, err
	}
	if c == nil {
		at = size
	}
	s.beyond = foundSync{pos, at, c, true}
	return at, c, nil
}

// agrees reports whether the unit of chain at pos agrees with unit, the head of an earlier unit, as
// units of one stream do.
func (s *streamSearch) agrees(chain Chainer, unit []byte, pos int64) (bool, error) {
	if held, err := s.window(pos); !held {
		return false, err
	}
	return chain.SameStream(unit, s.win[pos-s.winAt:]), nil
}

// runsPast reports whether units of chain follow one another from pos, at least two and each whole
// in src, on past end.
func (s *streamSearch) runsPast(chain Chainer, pos, end int64) (bool, error) {
	for k := 0; k < 2 || pos <= end; k++ {
		n, ok, err := s.unitLen(chain, pos)
		if err != nil || !ok || pos+n > s.src.Size() {
			return false, err
		}
		pos += n
	}
	return true, nil
}

// reaches reports whether units of chain follow one another from pos on past end, each found where
// the one ahead of it ends, one of them starting past end.
func (s *streamSearch) reaches(chain Chainer, pos, end int64) (bool, error) {
	for pos <= end {
		n, ok, err := s.unitLen(chain, pos)
		if err != nil || !ok {
			return false, err
		}
		pos += n
	}
	_, ok, err := s.unitLen(chain, pos)
	return ok, err
}

// joinedToItself reports whether the bytes from at, which a stream of chain, c's format, holds again
// from again on up to where they part, part, are that stream whole, joined to itself: the last of its
// units there ends by part, and no sync of its format lies between part and again, nor within a window
// past where the stream holds them again. A copy of a stream's head is cut short or has more of the
// stream behind where it recurs, and one of its last units has the stream's head between it and where
// it recurs.
func (s *streamSearch) joinedToItself(chain Chainer, c Codec, at, part, again int64) (bool, error) {
	last, err := s.lastSync(c, at, part-1)
	if err != nil {
		return false, err
	}
	if n, ok, err := s.unitLen(chain, last); err != nil || !ok || last+n > part {
		return false, err
	}
	if _, between, err := s.syncOf(c, part, again-1); err != nil || between {
		return false, err
	}
	end := again + part - at
	_, behind, err := s.syncOf(c, end, end+ResyncWindow-1)
	return err == nil && !behind, err
}

// wholeStream reports whether the units of chain that follow one another from p, each agreeing with
// the one ahead of it, are a whole stream short of to, where the next stream begins ([StreamEnder]):
// the first begins a stream and one of them ends it as the first states or, where the first states
// no end, they chain whole up to where they stop, none running past to. end is where its walk
// stopped.
func (s *streamSearch) wholeStream(chain Chainer, p, to int64) (whole bool, end int64, err error) {
	ender, isEnder := chain.(StreamEnder)
	if !isEnder {
		return false, p, nil
	}
	if held, err := s.unit(chain, p); !held {
		return false, p, err
	}
	var first, prev [unitHead]byte
	nf := copy(first[:], s.win[p-s.winAt:])
	if !ender.OpensStream(first[:nf]) {
		return false, p, nil
	}
	_, stated := ender.EndsStream(first[:nf], first[:nf])
	held, pos := 0, p
	for pos < to {
		n, ok, err := s.unitLen(chain, pos)
		if err != nil {
			return false, pos, err
		}
		if !ok {
			break
		}
		w := s.win[pos-s.winAt:]
		if held > 0 && !chain.SameStream(prev[:held], w) {
			break
		}
		if pos+n > to {
			return false, pos, nil
		}
		if ends, _ := ender.EndsStream(first[:nf], w); ends {
			return true, pos + n, nil
		}
		held, pos = copy(prev[:], w), pos+n
	}
	return !stated && held > 0, pos, nil
}

// wholeOn returns where, of the units of chain that follow one another by their lengths from p short
// of end, the first lies that begins a whole stream short of to ([streamSearch.wholeStream]), whole
// false where none does. A stream on the chain runs to where a unit does not agree with it, which may
// begin the next; each unit is walked once.
func (s *streamSearch) wholeOn(chain Chainer, p, end, to int64) (q int64, whole bool, err error) {
	if _, isEnder := chain.(StreamEnder); !isEnder {
		return to, false, nil
	}
	for q = p; q < end; {
		whole, e, err := s.wholeStream(chain, q, to)
		if err != nil || whole {
			return q, whole, err
		}
		if e == q {
			n, ok, err := s.unitLen(chain, q)
			if err != nil || !ok {
				return to, false, err
			}
			e = q + n
		}
		q = e
	}
	return to, false, nil
}

// recursAt reports whether the bytes from p up to at, a stream of chain, c's format, recur from at on,
// a whole stream joined to itself ([streamSearch.joinedToItself]).
func (s *streamSearch) recursAt(chain Chainer, c Codec, p, at int64) (bool, error) {
	b, err := s.bytesOf(p, min(2*at-p, s.src.Size()))
	if err != nil || int64(len(b)) < 2*(at-p) || !bytes.Equal(b[:at-p], b[at-p:]) {
		return false, err
	}
	return s.joinedToItself(chain, c, p, at, at)
}

// headKey is a unit by its length and its head: its first [unitHead] bytes, or as many as it or the
// source holds.
type headKey struct {
	head [unitHead]byte
	n    int64
}

// keyOf is the key of the unit of n bytes whose head holds the bytes of it from its start, up to
// [unitHead] of them.
func keyOf(head []byte, n int64) headKey {
	k := headKey{n: n}
	copy(k.head[:], head[:min(int64(len(head)), n)])
	return k
}

// copyRun finds a copy of a stream's units ahead of it that the stream holds again further behind
// than [streamSearch.counts]' asks see, three times the bytes asked about: among the units a walk
// from at meets, three in a row it met before, one behind another, the first of them in the first
// [repeatCap] bytes, each as far behind. Silence, units alike, meets the first of them again at
// every unit, so makes no such run. The bytes up to where the first run found ends are asked about,
// once a walk ([streamSearch.repeats]): a copy recurs once, and units looping twice or more settle
// nothing. Where a walk's first three units lie is held back until a fourth comes, as most walks
// end sooner, and their heads are read then.
type copyRun struct {
	s         *streamSearch
	at        int64
	first     [3]struct{ at, n int64 }
	held      int   // how many of first are held back, past len(first) where heads holds them
	off, next int64 // how far behind the run's units lie those met before, and where the next of those is
	n         int   // how many units the run holds
	asked     bool
}

// meet takes the unit of n bytes at pos, the next unit the walk meets, whose head holds its first
// bytes, and returns, where it is the third of a run, where the units met before end, b, and how far
// behind them the run lies, reach. A read of a unit held back that fails is the error.
func (r *copyRun) meet(pos, n int64, head []byte) (b, reach int64, ok bool, err error) {
	switch {
	case r.asked:
		return 0, 0, false, nil
	case r.held < len(r.first):
		r.first[r.held].at, r.first[r.held].n = pos, n
		r.held++
		return 0, 0, false, nil
	case r.held == len(r.first):
		key := keyOf(head, n)
		r.held++
		if r.s.heads == nil {
			r.s.heads = map[headKey]int64{}
		}
		for _, u := range r.first {
			h, err := r.s.bytesOf(u.at, min(u.at+unitHead, u.at+u.n, r.s.src.Size()))
			if h == nil {
				return 0, 0, false, err
			}
			r.take(u.at, keyOf(h, u.n)) // three units end no run of units met before
		}
		b, reach, ok = r.take(pos, key)
		return b, reach, ok, nil
	}
	b, reach, ok = r.take(pos, keyOf(head, n))
	return b, reach, ok, nil
}

// take is [copyRun.meet] past the units held back.
func (r *copyRun) take(pos int64, key headKey) (b, reach int64, ok bool) {
	q, met := r.s.heads[key]
	switch {
	case !met:
		r.n = 0
		if pos-r.at < repeatCap {
			r.s.heads[key] = pos
			r.s.headKeys = append(r.s.headKeys, key)
		}
		return 0, 0, false
	case r.n > 0 && pos-q == r.off && q == r.next:
		r.n++
	default:
		r.n, r.off = 1, pos-q
	}
	if r.next = q + key.n; r.n < 3 {
		return 0, 0, false
	}
	r.asked = true
	return r.next, r.off, true
}

// forget clears what the walk met, for the next.
func (r *copyRun) forget() {
	for _, k := range r.s.headKeys {
		delete(r.s.heads, k)
	}
	r.s.headKeys = r.s.headKeys[:0]
}

// meetStream meets the units of chain that follow one another from the stream at p as a walk into
// them would ([copyRun]), handing each to meet, for as far as the bytes ahead of p or a window,
// whichever is more: a copy of a moved stream recurs as far behind as the stream moved, which is no
// further than the stream lies into the file. It stops where they stop, once the walk has asked, or
// at the unit that settles a copy, meet reporting next and found.
func (s *streamSearch) meetStream(chain Chainer, run *copyRun, p int64, meet func(pos, n int64, head []byte) (int64, bool, error)) (next int64, found bool, err error) {
	var head [unitHead]byte
	for pos := p; pos-p < max(ResyncWindow, p) && !run.asked; {
		n, ok, err := s.unitLen(chain, pos)
		if err != nil || !ok {
			return 0, false, err
		}
		held := copy(head[:], s.win[pos-s.winAt:])
		if next, found, err := meet(pos, n, head[:held]); err != nil || found {
			return next, found, err
		}
		pos += n
	}
	return 0, false, nil
}

// farAsk reports whether the search may ask of a copy that recurs at where, a window or more behind
// it, with a read of up to read bytes, and counts the read: such asks together read no more than four
// times the bytes ahead of the furthest place one of them recurs. A walk runs on as far as its copy
// recurs and its ask reads about twice that, so walks that each find such a copy, one starting behind
// another, cost a constant per byte ahead of the stream however many there are; past the bound such
// a copy settles nothing.
func (s *streamSearch) farAsk(where, read int64) bool {
	s.farAhead = max(s.farAhead, where)
	if s.farRead+read > 4*s.farAhead {
		return false
	}
	s.farRead += read
	return true
}

// repeatCap is the most bytes a run of units ahead of where it stops may span and be stale, but for
// one of units longer than MPEG frames ([staleUnits]): the most [streamSearch.repeats] asks about,
// the four times as many it searches then one window of the search, which it reads past, up to
// eight times as many, or for a copy found further behind ([copyRun]) twice as far as it recurs,
// within the search's bound on such asks ([streamSearch.farAsk]), only where they recur; and the
// most that units ahead of a resume that does not agree with them may span to be passed over, a
// unit the stream starts inside not counted: stale units a tag writer leaves are no longer.
const repeatCap = ResyncWindow / 4

// repeats reports whether the n bytes of src from at up to b recur exactly once close behind them, as
// what a tag writer that moved a stream left of it recurs in that stream, and where they recur, again:
// first at or past b, starting within 3n bytes of at, or within reach where that is farther, and
// nowhere else up to twice as far from at, the n bytes and a unit more, where a loop of that length
// recurs again, or one that drifts by a unit, as silence that repeats with the padding of its bitrate
// does. Bytes that recur inside themselves or more than once settle nothing. part is where the bytes
// from at on first differ from those from again on, again where every byte from at up to again recurs
// right behind it: they copy the head of a stream that starts there. The copy, the bytes up to part,
// settles it only where it holds units of chain that occur nowhere but there and k behind, in those
// bytes ([oneOffUnits]). Silence is units alike, a few units that alternate, or units alike but for
// one or two in a row that recur once a period, around a frame its bitrate's padding leaves a byte
// short. So a copy of nothing but silence, or of silence and a unit or two of its own, is the bytes of
// a stream whose silence has that period, and one or two whole units right ahead of where they recur
// are those of a stream whose first units loop twice: they settle nothing. The bytes are read through
// the search's window, or apart where they are more than it holds; a read the limit refuses settles
// nothing.
func (s *streamSearch) repeats(chain Chainer, at, b, reach int64) (again, part int64, once bool, err error) {
	n, size := b-at, s.src.Size()
	if n <= 0 {
		return 0, 0, false, nil
	}
	reach = max(reach, 3*n)
	buf, err := s.bytesOf(at, min(at+reach+n, size))
	if buf == nil {
		return 0, 0, false, err
	}
	k := int64(bytes.Index(buf[1:], buf[:n])) + 1
	if k < n || k > reach {
		return 0, 0, false, nil
	}
	u := n
	if l, ok := chain.UnitLen(buf); ok && int64(l) < n {
		u = int64(l)
	}
	if end := min(at+max(reach+n, 2*k+n+u), size); end > at+int64(len(buf)) {
		if buf, err = s.bytesOf(at, end); buf == nil {
			return 0, 0, false, err
		}
	}
	if bytes.Contains(buf[k+1:], buf[:n]) {
		return 0, 0, false, nil
	}
	j := n
	for j < k && k+j < int64(len(buf)) && buf[j] == buf[k+j] {
		j++
	}
	if !oneOffUnits(chain, buf, j, k) {
		return 0, 0, false, nil
	}
	return at + k, at + j, true, nil
}

// oneOffUnits reports whether the whole units of chain in the first end bytes of b, a copy that b
// holds again from k on, hold three in a row, bytes that open none between them or not, whose bytes
// occur in b twice, where they are and k behind, and nowhere else; or, where they are fewer, all of
// them so, with bytes between the copy and where it recurs or a unit its end cuts: one or two whole
// units right ahead of where they recur are the bytes of a stream whose first units loop twice. The
// units are read in one pass from the copy's start, from its end up to k and from k on, each past
// any bytes that open none, so that a unit the copy's end cuts takes in none behind it.
func oneOffUnits(chain Chainer, b []byte, end, k int64) bool {
	type unit struct{ at, n int64 }
	var copied []unit
	seen := map[string]int{}
	read := func(from, to int64, inCopy bool) {
		for at := from; at < to; {
			n, ok := chain.UnitLen(b[at:])
			if !ok || n <= 0 || at+int64(n) > to {
				at++
				continue
			}
			if inCopy {
				copied = append(copied, unit{at, int64(n)})
			}
			seen[string(b[at:at+int64(n)])]++
			at += int64(n)
		}
	}
	read(0, end, true)
	read(end, k, false)
	read(k, int64(len(b)), false)
	run := 0
	for _, u := range copied {
		if run++; seen[string(b[u.at:u.at+u.n])] != 2 {
			run = 0
		}
		if run == 3 {
			return true
		}
	}
	if len(copied) == 0 || run != len(copied) {
		return false
	}
	last := copied[len(copied)-1]
	return end < k || last.at+last.n < end
}

// bytesOf returns the bytes of src from from up to to, which it holds: the search's window where
// it holds as many, read there where needed, else a buffer of their own. It returns nil with no
// error where the source holds none at from, and where they are more than a window holds and the
// limit refuses a buffer that long.
func (s *streamSearch) bytesOf(from, to int64) ([]byte, error) {
	if to-from > ResyncWindow {
		if bits.CheckAlloc(to-from, s.limit) != nil {
			return nil, nil
		}
		s.apart = slices.Grow(s.apart[:0], int(to-from))[:to-from]
		if ok, err := bits.FillWithin(s.src, s.apart, from); !ok {
			return nil, err
		}
		return s.apart, nil
	}
	holds := func() bool { return s.win != nil && from >= s.winAt && to <= s.winAt+int64(len(s.win)) }
	if !holds() {
		if s.swap(); !holds() {
			if ok, err := s.read(from); !ok {
				return nil, err
			}
		}
	}
	return s.win[from-s.winAt : to-s.winAt], nil
}

// borneOut reports whether the body of a tag's frame from last to lastEnd holds, from the first
// sync in it, units of a stream that end exactly where the frame ends, short of the end of src,
// and no unit of theirs behind them: the frame's own content, which bears out its size. Units that
// run on, or to the end of src, are a stream's. The units are read as ending with the frame, so a
// unit whose length shows only where its range ends does so there ([UnitSpanner]); the last, which
// nothing behind it measures, is one of their stream that the unit ahead of it fits up to that end
// ([streamSearch.endsOn]).
func (s *streamSearch) borneOut(last, lastEnd int64) (bool, error) {
	if lastEnd >= s.src.Size() {
		return false, nil
	}
	at, c, err := s.within(last, lastEnd)
	chain, isChain := c.(Chainer)
	if err != nil || !isChain {
		return false, err
	}
	for pos, prev := at, int64(-1); pos != lastEnd; {
		n, ok, err := s.unitLenIn(chain, pos, lastEnd)
		switch {
		case err != nil:
			return false, err
		case !ok:
			if ends, err := s.endsOn(chain, prev, pos, lastEnd); err != nil || !ends {
				return false, err
			}
			pos = lastEnd
		case pos+n > lastEnd:
			return false, nil
		default:
			prev, pos = pos, pos+n
		}
	}
	_, behind, err := s.unitLen(chain, lastEnd)
	return !behind && err == nil, err
}

// endsOn reports whether the unit of chain at pos, whose length the search cannot read, is the last
// of a range that ends at end, behind the unit at prev (none where negative): one that agrees with
// that unit ([Chainer.SameStream]) and is of a length it fits ([UnitFitter]), each read up to end.
func (s *streamSearch) endsOn(chain Chainer, prev, pos, end int64) (bool, error) {
	f, isFitter := chain.(UnitFitter)
	if !isFitter || prev < 0 {
		return false, nil
	}
	if held, err := s.window(pos); !held {
		return false, err
	}
	var head [unitHead]byte
	n := copy(head[:], s.unitIn(pos, end))
	if held, err := s.unit(chain, prev); !held {
		return false, err
	}
	w := s.unitIn(prev, end)
	return chain.SameStream(w, head[:n]) && f.Fits(w, int(end-pos)), nil
}

// unitLen is the length of the unit of chain at pos in the source, read through the search's
// window; ok is false where none opens there.
func (s *streamSearch) unitLen(chain Chainer, pos int64) (int64, bool, error) {
	return s.unitLenIn(chain, pos, s.src.Size())
}

// unitLenIn is [streamSearch.unitLen] of a unit whose range ends at end.
func (s *streamSearch) unitLenIn(chain Chainer, pos, end int64) (int64, bool, error) {
	if ok, err := s.unit(chain, pos); !ok {
		return 0, false, err
	}
	n, ok := chain.UnitLen(s.unitIn(pos, end))
	return int64(n), ok && n > 0, nil
}

// unitIn is what the search's window holds from pos, which it holds, up to end at most.
func (s *streamSearch) unitIn(pos, end int64) []byte {
	return s.win[pos-s.winAt : min(end, s.winAt+int64(len(s.win)))-s.winAt]
}

// maxUnit bounds the length of a chained unit a damaged one cuts off: MPEG and ADTS frames are
// shorter.
const maxUnit = 8 << 10

// lands reports whether the units of chain at at run on to the stream at to: unit by unit to it,
// the last agreeing with the unit at to as units of one stream do ([Chainer.SameStream]) unless that
// one is damaged, or to where one damaged unit lies, its length the last unit's, one a unit of that
// stream can have ([UnitFitter]) or the one it still states ([UnitStater]). end is where the walk
// stopped, and lastAt where the last unit it walked starts, -1 where it walked none.
func (s *streamSearch) lands(chain Chainer, at, to int64) (ok bool, end, lastAt int64, err error) {
	pos, lastAt, last := at, int64(-1), int64(0)
	for pos < to {
		n, ok, err := s.unitLen(chain, pos)
		if err != nil {
			return false, pos, lastAt, err
		}
		if !ok {
			break
		}
		lastAt, last, pos = pos, n, pos+n
	}
	switch {
	case pos == to:
		if _, whole, err := s.unitLen(chain, to); err != nil || !whole {
			return err == nil, pos, lastAt, err
		}
		if held, err := s.window(lastAt); !held {
			return false, pos, lastAt, err
		}
		var head [unitHead]byte
		agrees, err := s.agrees(chain, head[:copy(head[:], s.win[lastAt-s.winAt:])], to)
		return agrees, pos, lastAt, err
	case pos > to:
		return false, pos, lastAt, nil
	case last > 0 && pos+last == to:
		return true, pos, lastAt, nil
	}
	if f, isFitter := chain.(UnitFitter); isFitter && last > 0 {
		if held, err := s.unit(chain, lastAt); !held {
			return false, pos, lastAt, err
		}
		if f.Fits(s.win[lastAt-s.winAt:], int(to-pos)) {
			return true, pos, lastAt, nil
		}
	}
	if st, isStater := chain.(UnitStater); isStater {
		if held, err := s.window(pos); !held {
			return false, pos, lastAt, err
		}
		n, ok := st.StatedLen(s.win[pos-s.winAt:])
		return ok && pos+int64(n) == to, pos, lastAt, nil
	}
	return false, pos, lastAt, nil
}

// cutOff returns where, in [from, bound), a unit of chain opens that agrees with the stream at
// bound and runs on to it across one damaged unit ([streamSearch.lands]): a stream's first frame,
// confirmed by nothing as its successor is damaged, which is the stream's start.
func (s *streamSearch) cutOff(chain Chainer, from, bound int64) (int64, bool, error) {
	if held, err := s.window(bound); !held {
		return 0, false, err
	}
	head := slices.Clone(s.win[bound-s.winAt : min(bound-s.winAt+unitHead, int64(len(s.win)))])
	for p := max(from, 0); p < bound; p++ {
		_, ok, err := s.unitLen(chain, p)
		if err != nil {
			return 0, false, err
		}
		if !ok || !chain.SameStream(s.win[p-s.winAt:], head) {
			continue
		}
		if lands, _, _, err := s.lands(chain, p, bound); err != nil || lands {
			return p, lands, err
		}
	}
	return 0, false, nil
}

// damagedAhead returns where the earliest of a run of units of st ahead of the unit at at opens, at
// or past lo: each the nearest from at most [MaxStatedUnit] ahead of the unit behind it that leads
// into it with its marker or length damaged, or that is whole and comes ahead of it across a unit
// damaged past the fields that would place it ([UnitStater.DamagedAhead]). A whole one counts only
// where no other whole unit opens between its end and that unit, so a walk of the stream from it
// meets that unit next. It is at where none does. The bytes are read back in windows of the search,
// one at a time, none longer than the window a search forward from lo reads.
func (s *streamSearch) damagedAhead(st UnitStater, lo, at int64) (int64, error) {
	floor := max(lo, at-MaxStatedUnit)
	if floor >= at {
		return at, nil
	}
	if held, err := s.window(at); !held {
		return at, err
	}
	head := slices.Clone(s.win[at-s.winAt : min(at-s.winAt+unitHead, int64(len(s.win)))])
	nearest := at // the nearest whole unit ahead of at not taken, at for none
	for p := at - 1; p >= floor; p-- {
		if p < s.winAt {
			if ok, err := s.read(max(floor, p+1+unitHead-ResyncWindow)); !ok {
				return at, err
			}
		}
		w := s.win[p-s.winAt:]
		n, whole := st.UnitLen(w)
		if st.DamagedAhead(w, head, int(at-p)) && (!whole || nearest == at || nearest < p+int64(n)) {
			at, head, floor, nearest = p, append(head[:0], w[:min(unitHead, len(w))]...), max(lo, p-MaxStatedUnit), p
		} else if whole && nearest == at {
			nearest = p
		}
	}
	return at, nil
}

// firstOf returns where the earliest unit of the stream at at, of codec stream, at or past bound
// starts, at at or ahead of it: for a [Chainer], the earliest sync of its format whose units land on
// it ([streamSearch.lands]), or the earliest unit that begins a whole stream ahead of it, on the chain
// of units walked from such a sync or inside the last of them ([streamSearch.wholeOn]), so stale
// units ahead of it, which are neither, are no part of it; for a [StartResyncer], whose sync a
// checksum confirms, the earliest sync of its format, or, for a [StreamNamer], the earliest that is
// no copy of the stream's first units ([streamSearch.anew]); for a [HeadMarker], the earliest marker
// of a whole stream joined ahead of it ([streamSearch.wholeAhead]). A [Chainer]'s last sync whose
// units land on no stream starts the stream where its bytes up to at are the stream at at whole,
// joined to itself ([streamSearch.recursAt]). Any other format's units state nothing that would carry
// a stale marker on to the stream, which starts at at.
func (s *streamSearch) firstOf(stream Codec, bound, at int64) (int64, error) {
	chain, isChain := stream.(Chainer)
	if namer, named := stream.(StreamNamer); named && !isChain {
		first, ok, err := s.anew(stream, namer, bound, at)
		if err != nil || !ok {
			return at, err
		}
		return first, nil
	}
	if marker, marked := stream.(HeadMarker); marked && !isChain {
		return s.wholeAhead(stream, marker, bound, at)
	}
	if _, checked := stream.(StartResyncer); !isChain && !checked {
		return at, nil
	}
	last := int64(-1) // the last sync walked whose units land on no stream
	for off := bound; off < at; {
		p, c, err := s.within(off, at)
		if err != nil {
			return at, err
		}
		if c == nil {
			break
		}
		off = p + 1
		if c.Format() != stream.Format() {
			continue
		}
		if !isChain {
			return p, nil
		}
		lands, end, lastAt, err := s.lands(chain, p, at)
		if err != nil || lands {
			return p, err
		}
		if q, whole, err := s.wholeOn(chain, p, end, at); err != nil || whole {
			return q, err
		}
		off, last = max(off, end), p
		// A stream that starts inside the last unit walked, as one does behind a copy of its head cut
		// there, is met by no later sync: the walk went past its start.
		if lastAt < 0 {
			continue
		}
		q, inside, err := s.syncOf(stream, lastAt+1, min(end, at)-1)
		if err != nil || !inside {
			if err != nil {
				return at, err
			}
			continue
		}
		lands, e, _, err := s.lands(chain, q, at)
		if err != nil || lands {
			return q, err
		}
		if w, whole, err := s.wholeOn(chain, q, e, at); err != nil || whole {
			return w, err
		}
		off = max(off, e)
	}
	if last >= 0 {
		if whole, err := s.recursAt(chain, stream, last, at); err != nil || whole {
			return last, err
		}
	}
	return at, nil
}

// anew returns where, of the syncs of stream's format the search confirms at or past from and at or
// short of to, the earliest that is no copy lies: a sync whose stream a later one begins again within
// [ResyncWindow] of it, no unit ending that stream lying between, is a copy of its first units, as a
// tag writer that moved the stream leaves, and it and every sync up to there are passed over. A stream
// that ends ahead of where a stream of its name begins is one of a chain. ok is false where it
// confirms none.
func (s *streamSearch) anew(stream Codec, namer StreamNamer, from, to int64) (int64, bool, error) {
	at, err := s.syncsOf(stream, from, to)
	if err != nil {
		return 0, false, err
	}
	type named struct {
		at   int64
		name uint32
	}
	var syncs []named
	for _, p := range at {
		if held, err := s.window(p); !held {
			return 0, false, err
		}
		if name, ok := namer.StreamName(s.win[p-s.winAt:]); ok {
			syncs = append(syncs, named{p, name})
		}
	}
	if len(syncs) == 0 {
		return 0, false, nil
	}
	// next is where the stream each sync opens begins again, -1 where it does not.
	next, later := make([]int, len(syncs)), map[uint32]int{}
	for i := len(syncs) - 1; i >= 0; i-- {
		next[i] = -1
		if j, ok := later[syncs[i].name]; ok {
			next[i] = j
		}
		later[syncs[i].name] = i
	}
	i := 0
	for j := next[i]; j >= 0 && syncs[j].at-syncs[i].at <= ResyncWindow; j = next[i] {
		b, err := s.bytesOf(syncs[i].at, syncs[j].at)
		if err != nil {
			return 0, false, err
		}
		if b == nil || namer.Ends(b, syncs[i].name) {
			break
		}
		i = j
	}
	return syncs[i].at, true, nil
}

// markerLen is how many bytes a [HeadMarker]'s marker spans, the version byte behind Musepack's
// "MP+" among them, so that two markers of one kind open with the same.
const markerLen = 4

// pastCopies returns where, of the markers of stream's format the search confirms at or past from
// and at or short of to, the first that opens a stream lies. A marker that a second of its kind
// follows within [ResyncWindow], no end of its stream lying between ([HeadMarker.Whole]), opens none:
// it is a copy of the stream's head, cut where its bytes part from the stream's, as a tag writer that
// moved the stream leaves, a stream of the format cut short, or a marker left ahead of bytes no stream
// holds, and it is passed over. A whole stream joined to another, or to itself, opens one. ok is false
// where it confirms no marker.
func (s *streamSearch) pastCopies(stream Codec, marker HeadMarker, from, to int64) (int64, bool, error) {
	syncs, err := s.syncsOf(stream, from, to)
	if err != nil || len(syncs) == 0 {
		return 0, false, err
	}
	i := 0
	for ; i+1 < len(syncs) && syncs[i+1]-syncs[i] <= ResyncWindow; i++ {
		n := syncs[i+1] - syncs[i]
		b, err := s.bytesOf(syncs[i], min(syncs[i+1]+markerLen, s.src.Size()))
		if err != nil {
			return 0, false, err
		}
		if int64(len(b)) < n+markerLen || !bytes.Equal(b[:markerLen], b[n:n+markerLen]) || marker.Whole(b[:n]) {
			break
		}
	}
	return syncs[i], true, nil
}

// wholeAhead returns where the earliest marker of stream's format at or past from, short of at,
// lies whose bytes up to the next marker of that format, or up to at, hold its stream to its end
// ([HeadMarker.Whole]): a whole stream joined ahead of the stream at at, which no write drops. It
// is at where there is none: a marker ahead of the stream whose stream does not end there is a copy
// of its head, a stream of the format cut short, or a marker left ahead of bytes no stream holds.
func (s *streamSearch) wholeAhead(stream Codec, marker HeadMarker, from, at int64) (int64, error) {
	p, ok, err := s.syncOf(stream, from, at-1)
	for err == nil && ok {
		next, more, err := s.syncOf(stream, p+1, at-1)
		if err != nil {
			return at, err
		}
		if !more {
			next = at
		}
		b, err := s.bytesOf(p, next)
		if err != nil {
			return at, err
		}
		if b != nil && marker.Whole(b) {
			return p, nil
		}
		p, ok = next, more
	}
	return at, err
}

// syncsOf returns where the syncs of stream's format the search confirms at or past from and at or
// short of to start, in order.
func (s *streamSearch) syncsOf(stream Codec, from, to int64) ([]int64, error) {
	var syncs []int64
	for {
		p, ok, err := s.syncOf(stream, from, to)
		if err != nil || !ok {
			return syncs, err
		}
		syncs, from = append(syncs, p), p+1
	}
}

// syncOf returns where the first sync of stream's format the search confirms at or past from and at
// or short of to starts; ok is false where there is none.
func (s *streamSearch) syncOf(stream Codec, from, to int64) (int64, bool, error) {
	for off := from; off <= to; {
		p, c, err := s.within(off, to+1)
		if err != nil || c == nil {
			return 0, false, err
		}
		if c.Format() == stream.Format() {
			return p, true, nil
		}
		off = p + 1
	}
	return 0, false, nil
}

// unitHead is how many bytes of a chained unit its header lies in: what [Chainer.SameStream] reads,
// and its length but for a [UnitSpanner]'s, which states its span.
const unitHead = 64

// window reports whether the search's window holds the unit header at pos, taking back the window
// put aside where that one does, else reading one there; false past the end of src. A read that
// fails is the error.
func (s *streamSearch) window(pos int64) (bool, error) { return s.hold(pos, unitHead) }

// unit is [streamSearch.window] for the unit of chain at pos, holding its span.
func (s *streamSearch) unit(chain Chainer, pos int64) (bool, error) {
	n, err := s.span(chain, pos)
	if err != nil {
		return false, err
	}
	return s.hold(pos, n)
}

// span is how many bytes from pos the unit of chain there is read from: its head, or the span a
// [UnitSpanner] states for it where that is longer.
func (s *streamSearch) span(chain Chainer, pos int64) (int64, error) {
	sp, isSpanner := chain.(UnitSpanner)
	if !isSpanner {
		return unitHead, nil
	}
	if held, err := s.window(pos); !held {
		return unitHead, err
	}
	return min(max(unitHead, int64(sp.UnitSpan(s.win[pos-s.winAt:]))), ResyncWindow), nil
}

// hold is [streamSearch.window] for need bytes from pos, or all there are up to the end of src.
func (s *streamSearch) hold(pos, need int64) (bool, error) {
	size := s.src.Size()
	if pos >= size {
		return false, nil
	}
	holds := func() bool {
		end := s.winAt + int64(len(s.win))
		return s.win != nil && pos >= s.winAt && (pos+need <= end || end >= size)
	}
	if holds() {
		return true, nil
	}
	if s.swap(); holds() {
		return true, nil
	}
	return s.read(pos)
}

// within returns where the nearest stream of a [Resyncer] starts in src at or past off, short of
// stop, and that codec, nil with none. It resyncs in windows [streamStep] apart and takes a sync
// from the first half of one: the next window finds a later one, with any sync ahead of it that
// needs more of the stream behind it to be confirmed. So it sees every sync that half a window
// confirms. A stop past the end of src is its end. A window over the limit is refused.
func (s *streamSearch) within(off, stop int64) (int64, Codec, error) {
	stop = min(stop, s.src.Size())
	if f := s.found; f.ok && f.from <= off && off <= f.at {
		if f.at >= stop {
			return 0, nil, nil
		}
		return f.at, f.codec, nil
	}
	firstHalf := func() bool { return s.win != nil && off >= s.winAt && off < s.winAt+streamStep }
	for from := off; off < stop; off = s.winAt + streamStep {
		if !firstHalf() {
			if s.swap(); !firstHalf() {
				if ok, err := s.read(off); !ok {
					return 0, nil, err
				}
			}
		}
		var best Codec
		var bestAt int64
		for i, c := range registry {
			r, ok := c.(Resyncer)
			if !ok {
				continue
			}
			if w := &s.syncs[i]; off < w.from || w.ok && w.at < off {
				o, ok := r.Resync(s.win[off-s.winAt:])
				*w = windowSync{off, off + int64(o), ok}
			}
			if w := s.syncs[i]; w.ok && w.at < s.winAt+streamStep && (best == nil || w.at < bestAt) {
				best, bestAt = c, w.at
			}
		}
		if best != nil {
			if bestAt >= stop {
				return 0, nil, nil
			}
			s.found = foundSync{from, bestAt, best, true}
			return bestAt, best, nil
		}
	}
	return 0, nil, nil
}

// read reads the window of the search at off, which no codec has yet resynced in. ok is false
// with no error past the end of src.
func (s *streamSearch) read(off int64) (bool, error) {
	n := min(ResyncWindow, s.src.Size()-off)
	if n <= 0 {
		return false, nil
	}
	if err := bits.CheckAlloc(n, s.limit); err != nil {
		return false, err
	}
	if int64(cap(s.win)) < n {
		s.win = make([]byte, n)
	}
	s.win, s.winAt = s.win[:n], off
	if ok, err := bits.FillWithin(s.src, s.win, off); !ok {
		s.win = nil
		return false, err
	}
	if s.syncs == nil {
		s.syncs = make([]windowSync, len(registry))
	}
	for i := range s.syncs {
		s.syncs[i] = windowSync{from: math.MaxInt64}
	}
	return true, nil
}

// readWindow reads up to n bytes of src at off, fewer at its end. A read that fails is an error: a
// short read is invalid data, and a device error keeps its own cause.
func readWindow(src ReaderAtSized, off, n int64) ([]byte, error) {
	n = min(n, src.Size()-off)
	if n <= 0 {
		return nil, nil
	}
	b := make([]byte, n)
	if ok, err := bits.FillWithin(src, b, off); !ok {
		return nil, err
	}
	return b, nil
}

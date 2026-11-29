package core

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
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
	// SkipsLeadingID3: parser accepts leading ID3v2 ([DetectLeading]).
	SkipsLeadingID3() bool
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
	// MaxLeadingTags bounds the chained leading tags detection skips.
	MaxLeadingTags = 8
	// ResyncWindow is how far past the end of the leading tags detection looks for a stream that does
	// not start right there, and the window a stream is resynced in.
	ResyncWindow = 64 << 10
)

// Resyncer is implemented by a codec that skips leading ID3v2 and can find its stream behind a gap:
// Resync returns the offset in window of the first stream unit its own structure confirms inside
// window (two chained frames, or a marker and the first check its parser makes).
type Resyncer interface {
	Resync(window []byte) (off int, ok bool)
}

// StartResyncer marks a [Resyncer] whose sync a checksum confirms. Detection trusts it at the
// start of a file too, behind bytes no codec knows, where a sync by shape alone would be a guess.
type StartResyncer interface {
	Resyncer
	ChecksummedSync()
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
// up to Last hold no stream. Alt marks the reading other than the format's own. Tied marks a first
// reading that leads the next on the format's default alone.
type ContentReading struct {
	End, Last int64
	Alt, Tied bool
}

// LeadingSpan is one tag of the chain a file opens with, as [ResolveLeading] resolves it: Len bytes
// at Off, where its header declares Declared.
type LeadingSpan struct {
	Off, Len, Declared int64
	// Clipped reports a declared size that is not believed, the tag ending short of it where its
	// frames and padding do; Alt, that the reading of [LeadingTags.ContentEnd] it ends by is the
	// alternate one.
	Clipped, Alt bool
	// HeaderOnly reports a declared size that is not believed with no end of the frames to take
	// in its place: the tag is its header, unread, and what follows is no part of it.
	HeaderOnly bool
	// Unsure reports a tag read by the first of two readings that both end ahead of the nearest
	// sync and that nothing tells apart ([ContentReading.Tied]): a rewrite could write a frame cut
	// short.
	Unsure bool
}

// Chainer is implemented by a [Resyncer] whose stream is a chain of units each stating its length,
// as MPEG audio frames, ADTS frames and WavPack blocks do: UnitLen is the length of the unit window
// opens with, ok false where it opens with none or one that states no length. SameStream reports
// whether the units a and b open with agree as units of one stream do.
type Chainer interface {
	UnitLen(window []byte) (n int, ok bool)
	SameStream(a, b []byte) bool
}

// UnitStater is implemented by a [Chainer] whose unit still states its length where its marker is
// damaged, as a WavPack block does: StatedLen is that length, ok false where the rest of its header
// is no unit's either.
type UnitStater interface {
	StatedLen(window []byte) (n int, ok bool)
}

// UnitFitter is implemented by a [Chainer] whose units of one stream take only some lengths, as
// MPEG frames of one version, layer and sample rate do, and ADTS frames up to the 13-bit field:
// Fits reports whether a unit of the stream prev opens with could be n bytes long.
type UnitFitter interface {
	Fits(prev []byte, n int) bool
}

// LeadingChain is the chain of tags a file opens with: the tags in file order, where the chain ends
// (0 with no tag), the sniff window there, the reader that resolved it, and the stream the last
// search through a tag counted as the audio, at stream, of codec (nil with none), with the
// earliest sync of codec's format that search met, first, at stream or ahead of it. capped is the
// first refusal a walk of a tag's frames met under the limits.
type LeadingChain struct {
	Tags          []LeadingSpan
	End           int64
	window        []byte
	tags          LeadingTags
	stream, first int64
	codec         Codec
	capped        error
}

// Capped is the refusal the walk of a tag's frames met under the limits, nil where none did. The
// chain is resolved without that walk; a reader of tags the format owns refuses with it, as a parse
// of their frames does.
func (l LeadingChain) Capped() error { return l.capped }

// DetectLeading picks the codec for src from its first [SniffWindow] bytes. Behind leading tags,
// chained as [ResolveLeading] resolves them, the inner format wins when its codec skips leading ID3:
// the stream the resolution of a tag's size found, else one sniffed where the tags end, else the
// nearest stream a [Resyncer] confirms within [ResyncWindow] of that end. Another inner format is
// unsupported, and no inner stream keeps the outer codec. When no codec knows the first bytes, a
// [StartResyncer] may still confirm its stream within [ResyncWindow] of the start. A window read
// that fails inside src is an error, classified as [bits.FillWithin] classifies it; ok is false
// with no error when no format matches. The chain it resolved is returned for the parse of src to
// take ([ParseOptions.Leading]), nil where it resolved none.
func DetectLeading(src ReaderAtSized, tags LeadingTags) (Codec, *LeadingChain, bool, error) {
	header, err := readWindow(src, 0, SniffWindow)
	if err != nil {
		return nil, nil, false, err
	}
	outer, ok := Detect(header)
	if !ok {
		var checksummed []Codec
		for _, c := range registry {
			if _, ok := c.(StartResyncer); ok {
				checksummed = append(checksummed, c)
			}
		}
		c, _, ok, err := resync(src, 0, checksummed)
		return c, nil, ok, err
	}
	l, err := ResolveLeading(src, tags, header)
	if err != nil {
		return nil, nil, false, err
	}
	c, ok, err := l.detect(src, outer)
	return c, &l, ok, err
}

// detect picks the codec behind l, of src, whose first bytes outer sniffs, as [DetectLeading] does.
func (l LeadingChain) detect(src ReaderAtSized, outer Codec) (Codec, bool, error) {
	if l.End == 0 || l.End >= src.Size() {
		return outer, true, nil
	}
	if l.codec != nil {
		return l.codec, true, nil
	}
	if c, ok := Detect(l.window); ok {
		switch {
		case c.Format() == outer.Format():
			return outer, true, nil
		case c.SkipsLeadingID3():
			return c, true, nil
		}
		return nil, false, nil
	}
	c, _, ok, err := resync(src, l.End, registry)
	switch {
	case err != nil:
		return nil, false, err
	case ok:
		return c, true, nil
	}
	return outer, true, nil
}

// StreamStart returns where c's stream starts in src behind the chain l, found as [DetectLeading]
// finds it: where the resolution of a tag's size counted c's stream as the audio, else where the
// chain ends when c sniffs there, else at c's first sync confirmed within [ResyncWindow] of that
// end. A tag past the chain's bound is no stream start, though c may sniff it as one. ok is false
// when l holds no tag or c finds no stream. A window over the limit is refused, and one that fails
// to read is an error as for [DetectLeading].
func (l LeadingChain) StreamStart(src ReaderAtSized, c Codec) (int64, bool, error) {
	return l.streamStart(src, c, l.stream)
}

// StrayStreamStart is [LeadingChain.StreamStart] for a codec that only preserves a leading tag,
// whose strip drops the bytes ahead of the stream: where the resolution counted c's stream, it
// starts at the earliest sync of c's format the search met, so no unit of the stream's own format
// is dropped with the tag.
func (l LeadingChain) StrayStreamStart(src ReaderAtSized, c Codec) (int64, bool, error) {
	return l.streamStart(src, c, l.first)
}

// streamStart is [LeadingChain.StreamStart], resolved being where the resolution's stream starts.
func (l LeadingChain) streamStart(src ReaderAtSized, c Codec, resolved int64) (int64, bool, error) {
	switch {
	case l.End == 0:
		return 0, false, nil
	case l.codec != nil && l.codec.Format() == c.Format():
		return resolved, true, nil
	}
	if _, _, tag := l.tags.Size(l.window); !tag && c.Sniff(l.window) {
		return l.End, true, nil
	}
	if err := bits.CheckAlloc(min(ResyncWindow, src.Size()-l.End), l.tags.Limits().MaxAllocBytes); err != nil {
		return 0, false, err
	}
	_, off, ok, err := resync(src, l.End, []Codec{c})
	return off, ok, err
}

// Resolved reports where the resolution of a tag's size found c's stream, as
// [LeadingChain.StreamStart] takes it; ok is false where it found none of c's.
func (l LeadingChain) Resolved(c Codec) (int64, bool) {
	return l.stream, l.codec != nil && l.codec.Format() == c.Format()
}

// TrueSizeStream returns where detection finds a stream behind l once its tags' sizes are true, as
// a rewrite writes them: where the chain ends when a codec sniffs there, else at the nearest sync a
// codec that skips leading ID3 confirms within [ResyncWindow] of that end. ok is false where none
// does. A window over the limit is refused, and one that fails to read is an error as for
// [DetectLeading].
func (l LeadingChain) TrueSizeStream(src ReaderAtSized) (int64, bool, error) {
	if _, _, tag := l.tags.Size(l.window); !tag {
		if _, ok := Detect(l.window); ok {
			return l.End, true, nil
		}
	}
	if err := bits.CheckAlloc(min(ResyncWindow, max(src.Size()-l.End, 0)), l.tags.Limits().MaxAllocBytes); err != nil {
		return 0, false, err
	}
	_, at, ok, err := resync(src, l.End, registry)
	return at, ok, err
}

// ResolveLeading resolves the chain of up to MaxLeadingTags tags src opens with, given header, its
// first bytes, the first tag's header at least. It is the one walk of that chain, so detection and
// the parsers place its end alike.
//
// A tag ends where its header declares when its frames and padding reach that far
// ([LeadingTags.ContentEnd]), or, for a tag whose frames cannot be stepped over unread or within
// the limits, when another tag or a stream a codec sniffs sits there. Any other declared size is
// in doubt. Streams are then looked for through the size declares, as believing it would take a
// stream anywhere in it, or for a size past the end of src through the rest of src, past the frames
// each followed by the header of a frame of a known ID ([ContentReading.Last]). The nearest sync a
// [Resyncer] of a codec that skips leading ID3 confirms there bounds the tag, whatever stream it
// opens: the tag ends where its frames and padding do, by the likelier reading of their sizes that
// does not run past that sync, and what lies between is bytes ahead of the stream. Where that
// reading leads the next on the format's default alone and both end short of the sync, the tag is
// [LeadingSpan.Unsure]. Where every reading runs on past the sync, or none can be read, the tag is
// its header alone. With no sync found, a tag past the end of src is its header alone, and any
// other is as long as it declares.
//
// Which stream is the audio is chosen apart ([streamSearch.counts]): the nearest at or past the
// bound that counts, or the stream at the declared end where none inside does. Detection and
// [LeadingChain.StreamStart] take it, and [LeadingChain.StrayStreamStart] the earliest sync of its
// format at or past the bound.
//
// So no byte counts as a tag's that is not its header, a frame the walk stepped over short of the
// nearest sync, zero padding or a footer, unless the tag fits and no sync is found inside it, or
// its frames cannot be read and a tag or a stream sits where it declares it ends.
//
// A tag kept as it is keeps a wrong size, and an edit that grows the file moves the end of the
// file past that size: the tag then reads as it did, unless its frames cannot be read and a tag or
// a stream sniffs where the size points, which the read-back of a write checks.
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
		if !fits || !reaches(readings, end) && (len(readings) > 0 || !sniffed) {
			stop := size // a size past the end of src claims all of it
			if fits {
				stop = end
				if search.end, search.endCodec, err = streamAtEnd(src, end, limit); err != nil {
					return LeadingChain{}, err
				}
			} else {
				search.endCodec = nil
			}
			pick, found, at, first, stream, unsure, err := pickEnd(&search, readings, span.Off+head, stop)
			switch {
			case err != nil:
				return LeadingChain{}, err
			case pick >= 0:
				span.Len, span.Clipped, span.Alt, span.Unsure = readings[pick].End-span.Off, true, readings[pick].Alt, unsure
			case found || !fits:
				span.Len, span.HeaderOnly = head, true
			}
			if stream != nil {
				l.stream, l.first, l.codec = at, first, stream
			}
			if span.Len != declared {
				if next, err = sniffWindow(src, span.Off+span.Len, limit); err != nil {
					return LeadingChain{}, err
				}
			}
		}
		l.Tags = append(l.Tags, span)
		l.End, l.window = span.Off+span.Len, next
		if l.stream < l.End {
			l.codec = nil
		}
	}
	return l, nil
}

// reaches reports whether one of readings ends at end, where the tag declares it ends.
func reaches(readings []ContentReading, end int64) bool {
	for _, r := range readings {
		if r.End >= end {
			return true
		}
	}
	return false
}

// pickEnd picks where a tag whose declared size is in doubt ends short of it. head is where the
// tag's header ends; each reading is searched from its Last, or with none from head, short of stop.
// The nearest sync any codec confirms there bounds every reading, whether it counts or not, so no
// reading ends past a sync: pick is the first of readings, likelier first, that ends at or short
// of it, -1 for none, and found reports one. The stream [streamSearch.stream] counts as the audio
// is returned apart, at at, of codec stream (nil with none): looked for on past stop without a
// stream at the declared end, as the audio may lie past it, and the stream there where none inside
// counts. first is where the earliest sync of its format at or past the bound starts, at at or
// ahead of it. unsure reports a pick [ContentReading.Tied] to a next reading that ends short of
// the bound too.
func pickEnd(search *streamSearch, readings []ContentReading, head, stop int64) (pick int, found bool, at, first int64, stream Codec, unsure bool, err error) {
	from := []int64{head}
	if len(readings) > 0 {
		from = from[:0]
		for _, r := range readings {
			from = append(from, max(head, r.Last))
		}
	}
	var bound int64
	for _, f := range from {
		b, c, err := search.within(f, stop)
		if err != nil {
			return -1, false, 0, 0, nil, false, err
		}
		if c != nil && (!found || b < bound) {
			bound, found = b, true
		}
	}
	if !found {
		return -1, false, 0, 0, nil, false, nil
	}
	counted := search.src.Size()
	if search.endCodec != nil {
		counted = stop
	}
	for _, f := range from {
		s, c, err := search.stream(f, counted)
		if err != nil {
			return -1, false, 0, 0, nil, false, err
		}
		if c != nil && (stream == nil || s < at) {
			at, stream = s, c
		}
	}
	if stream == nil && search.endCodec != nil {
		at, stream = search.end, search.endCodec
	}
	if chain, isChain := stream.(Chainer); isChain && at == bound {
		h, cut, err := search.cutOff(chain, max(slices.Min(from), bound-2*maxUnit), bound)
		if err != nil {
			return -1, false, 0, 0, nil, false, err
		}
		if cut {
			bound, at = h, h
		}
	}
	if first, err = search.firstOf(stream, bound, at); err != nil {
		return -1, false, 0, 0, nil, false, err
	}
	pick = -1
	for i, r := range readings {
		if r.End <= bound {
			pick, unsure = i, i == 0 && r.Tied && len(readings) > 1 && readings[1].End <= bound
			break
		}
	}
	return pick, true, at, first, stream, unsure, nil
}

// streamAtEnd returns where, at end or past it behind zeros only, within [ResyncWindow], the nearest
// stream a codec that skips leading ID3 confirms starts, and that codec, nil with none.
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

// resync returns the codec among cs, of those skipping leading ID3 that implement [Resyncer], whose
// first confirmed sync within ResyncWindow of at comes first, and that sync's offset in src, or the
// failure of the window's read.
func resync(src ReaderAtSized, at int64, cs []Codec) (Codec, int64, bool, error) {
	window, err := readWindow(src, at, ResyncWindow)
	if err != nil {
		return nil, 0, false, err
	}
	best, off, ok := nearestSync(window, cs)
	return best, at + int64(off), ok, nil
}

// nearestSync returns the codec among cs, of those skipping leading ID3 that implement [Resyncer],
// whose first confirmed sync in window comes first, and that sync's offset.
func nearestSync(window []byte, cs []Codec) (best Codec, bestOff int, ok bool) {
	for _, c := range cs {
		r, ok := c.(Resyncer)
		if !ok || !c.SkipsLeadingID3() {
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
// at, from start, the nearest to any later start between the two, and the window it last read, at
// winAt, with the first sync each codec confirms there past where it last looked. A search from
// inside a stretch already searched, as a tag chained inside the region of one before it makes, or
// going on past a sync that does not count, is so answered without reading or resyncing that
// stretch again: a crafted chain of tags inside one region, or of syncs that do not count, would
// otherwise cost a read of it each. end and endCodec are the stream [streamAtEnd] found at the
// declared end of the tag searched, endCodec nil with none.
type streamSearch struct {
	src       ReaderAtSized
	limit     int64
	start, at int64
	codec     Codec
	win       []byte
	winAt     int64
	syncs     []windowSync // by index in registry
	end       int64
	endCodec  Codec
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
// the stream may begin inside it.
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

// counts reports whether the stream of codec c at at is the audio. Units that each state a length
// count where they run to the end of src or, with a stream of c's format at the tag's declared end,
// on to that one exactly. Where they stop, the stream resumes at the next sync confirmed past where
// the last of them begins if that is of c's format (short of the declared end, with a stream
// there), as past a damaged unit, and is walked on; it counts where nothing follows it, and not
// where a stream of another format does, or the stream at the declared end. So stale frames ahead
// of a stream of another format, or ahead of the stream at the declared end, are no stream, while
// frames of the stream's own format ahead of it, which a stream broken by a damaged unit cannot be
// told from, count. With a stream at the declared end, a sync of another format or of no unit
// lengths does not count. next is just past where the last unit walked begins.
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
	for pos := at; ; {
		last := pos
		for pos < limit {
			n, ok, err := s.unitLen(chain, pos)
			if err != nil {
				return 0, false, err
			}
			if !ok {
				break
			}
			last, pos = pos, pos+n
		}
		if s.endCodec != nil && pos == s.end || s.endCodec == nil && pos >= size {
			return 0, true, nil
		}
		from := last + 1
		resumed, other, err := s.within(from, size)
		switch {
		case err != nil:
			return 0, false, err
		case other == nil:
			return 0, true, nil
		case other.Format() != c.Format(), s.endCodec != nil && resumed >= s.end:
			return from, false, nil
		}
		pos = resumed
	}
}

// unitLen is the length of the unit of chain at pos in the source, read through the search's
// window; ok is false where none opens there.
func (s *streamSearch) unitLen(chain Chainer, pos int64) (int64, bool, error) {
	if ok, err := s.window(pos); !ok {
		return 0, false, err
	}
	n, ok := chain.UnitLen(s.win[pos-s.winAt:])
	return int64(n), ok && n > 0, nil
}

// maxUnit bounds the length of a chained unit a damaged one cuts off: MPEG and ADTS frames are
// shorter.
const maxUnit = 8 << 10

// lands reports whether the units of chain at at run on to the stream at to: unit by unit to it,
// or to where one damaged unit lies, its length the last unit's, one a unit of that stream can
// have ([UnitFitter]) or the one it still states ([UnitStater]). end is where the walk stopped.
func (s *streamSearch) lands(chain Chainer, at, to int64) (ok bool, end int64, err error) {
	pos, lastAt, last := at, int64(0), int64(0)
	for pos < to {
		n, ok, err := s.unitLen(chain, pos)
		if err != nil {
			return false, pos, err
		}
		if !ok {
			break
		}
		lastAt, last, pos = pos, n, pos+n
	}
	switch {
	case pos == to:
		return true, pos, nil
	case pos > to:
		return false, pos, nil
	case last > 0 && pos+last == to:
		return true, pos, nil
	}
	if f, isFitter := chain.(UnitFitter); isFitter && last > 0 {
		if held, err := s.window(lastAt); !held {
			return false, pos, err
		}
		if f.Fits(s.win[lastAt-s.winAt:], int(to-pos)) {
			return true, pos, nil
		}
	}
	if st, isStater := chain.(UnitStater); isStater {
		if held, err := s.window(pos); !held {
			return false, pos, err
		}
		n, ok := st.StatedLen(s.win[pos-s.winAt:])
		return ok && pos+int64(n) == to, pos, nil
	}
	return false, pos, nil
}

// cutOff returns where, in [from, bound), a unit of chain opens that agrees with the stream at
// bound and runs on to it across one damaged unit ([streamSearch.lands]): a stream's first frame,
// confirmed by nothing as its successor is damaged, which is the stream's start.
func (s *streamSearch) cutOff(chain Chainer, from, bound int64) (int64, bool, error) {
	if held, err := s.window(bound); !held {
		return 0, false, err
	}
	head := slices.Clone(s.win[bound-s.winAt : min(bound-s.winAt+64, int64(len(s.win)))])
	for p := max(from, 0); p < bound; p++ {
		_, ok, err := s.unitLen(chain, p)
		if err != nil {
			return 0, false, err
		}
		if !ok || !chain.SameStream(s.win[p-s.winAt:], head) {
			continue
		}
		if lands, _, err := s.lands(chain, p, bound); err != nil || lands {
			return p, lands, err
		}
	}
	return 0, false, nil
}

// firstOf returns where the earliest sync of stream's format at or past bound starts, at at, of
// codec stream, or ahead of it: for a [Chainer], the earliest whose units land on it
// ([streamSearch.lands]), so stale units ahead of it, which do not, are no part of it.
func (s *streamSearch) firstOf(stream Codec, bound, at int64) (int64, error) {
	chain, isChain := stream.(Chainer)
	for off := bound; stream != nil && off < at; {
		p, c, err := s.within(off, at)
		if err != nil || c == nil {
			return at, err
		}
		off = p + 1
		if c.Format() != stream.Format() {
			continue
		}
		if !isChain {
			return p, nil
		}
		lands, end, err := s.lands(chain, p, at)
		if err != nil || lands {
			return p, err
		}
		off = max(off, end)
	}
	return at, nil
}

// window reports whether the search's window holds the unit header at pos, reading the window
// there if not; false past the end of src. A read that fails is the error.
func (s *streamSearch) window(pos int64) (bool, error) {
	const head = 64 // every chained unit states its length within this many bytes
	size := s.src.Size()
	if pos >= size {
		return false, nil
	}
	if end := s.winAt + int64(len(s.win)); s.win == nil || pos < s.winAt || pos+head > end && end < size {
		return s.read(pos)
	}
	return true, nil
}

// within returns where the nearest stream of a codec that skips leading ID3 starts in src at or
// past off, short of stop, and that codec, nil with none. It resyncs in windows [streamStep] apart
// and takes a sync from the first half of one: the next window finds a later one, with any sync
// ahead of it that needs more of the stream behind it to be confirmed. So it sees every sync that
// half a window confirms. A window over the limit is refused.
func (s *streamSearch) within(off, stop int64) (int64, Codec, error) {
	if s.codec != nil && s.start <= off && off <= s.at {
		if s.at >= stop {
			return 0, nil, nil
		}
		return s.at, s.codec, nil
	}
	for from := off; off < stop; off = s.winAt + streamStep {
		if s.win == nil || off < s.winAt || off >= s.winAt+streamStep {
			if ok, err := s.read(off); !ok {
				return 0, nil, err
			}
		}
		var best Codec
		var bestAt int64
		for i, c := range registry {
			r, ok := c.(Resyncer)
			if !ok || !c.SkipsLeadingID3() {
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
			s.start, s.at, s.codec = from, bestAt, best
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

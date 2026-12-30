package tail

import (
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/colespringer/waxlabel/internal/ape"
	"github.com/colespringer/waxlabel/internal/bits"
	"github.com/colespringer/waxlabel/internal/core"
	"github.com/colespringer/waxlabel/internal/id3"
	"github.com/colespringer/waxlabel/tag"
	"github.com/colespringer/waxlabel/waxerr"
)

// Trailer is the tail of a stream whose APE tag is its tag store (WavPack, Monkey's Audio, Musepack),
// as [ScanTrailer] found it. The APE tag nearest the end of the file is the store, and any other is a
// duplicate a rewrite drops. The ID3v1 tags and Lyrics3 blocks are legacy, kept unless stripped, and
// the junk is kept ahead of the store.
type Trailer struct {
	Layout

	// moved is why every rewrite is refused ([Trailer.RewriteRefusal]).
	moved string
}

// ScanTrailer scans as [Scan] does, but for its strip read, the tail of a stream whose APE tag is its
// tag store, then reads it again as a rewrite lays it out ([TrailerPlan.Segments]) where that is
// otherwise than the file holds it ([relay]): the junk ahead of the tags, no duplicate, and the ID3v1
// tags and Lyrics3 blocks behind the store. Where that layout is refused, for a reason [reread] names,
// no rewrite is planned ([Trailer.RewriteRefusal]). Else, where there are ID3v1 tags or Lyrics3
// blocks to strip and the rewrite lays the tail out anew or the scan took as many tags as it takes,
// it is read as a strip leaves it, without them, and a strip whose layout is so refused is refused
// ([Layout.StripRefusal]). The store is the file's, or a bare footer where it holds none. end is
// asked over the file first, then over each layout.
func ScanTrailer(src core.ReaderAtSized, size, start, floor, limit int64, maxElements int, end AudioEnd) (Trailer, error) {
	l, err := scan(src, size, start, floor, limit, maxElements, end, nil, false, false)
	if err != nil {
		return Trailer{}, err
	}
	t := Trailer{Layout: l}
	r := t.relays()
	if r.any() {
		why, err := t.relaidWhy(src, start, floor, limit, maxElements, end, false)
		if err != nil {
			return Trailer{}, err
		}
		if why != "" {
			t.moved = "once a rewrite " + andList(r.phrases(false)) + ", " + why
			return t, nil
		}
	}
	if t.Without(KindAPEv2, KindJunk).HasTags() && (r.any() || t.spent) {
		why, err := t.relaidWhy(src, start, floor, limit, maxElements, end, true)
		if err != nil {
			return Trailer{}, err
		}
		if why != "" {
			t.stripMoves = "once a strip " + andList(r.phrases(true)) + ", " + why
		}
	}
	return t, nil
}

// relay is what a rewrite of a trailer lays out otherwise than the file holds it, between the audio
// and the store.
type relay struct {
	junk  bool // junk behind a tag goes ahead of the tags
	dups  bool // the duplicate APE tags go
	ahead bool // ID3v1 tags or Lyrics3 blocks ahead of the store go behind it
}

// relays says what a rewrite of t lays out otherwise than t holds it; none of it where a rewrite
// leaves what lies between the audio and the store as it is.
func (t Trailer) relays() relay {
	store := t.Tag()
	var r relay
	var tagged, stored bool
	for _, g := range t.Regions {
		switch {
		case g.Kind == KindJunk:
			r.junk = r.junk || tagged
		case g.Kind == KindAPEv2 && g.Tag == store:
			stored = true
		case g.Kind == KindAPEv2:
			r.dups = true
		case store != nil && !stored:
			r.ahead = true
		}
		tagged = tagged || g.Kind != KindJunk
	}
	return r
}

func (r relay) any() bool { return r.junk || r.dups || r.ahead }

// phrases words r for a refusal. A strip takes the ID3v1 tags and Lyrics3 blocks out rather than
// putting them behind the store.
func (r relay) phrases(strip bool) []string {
	var out []string
	if strip {
		out = append(out, "takes out the ID3v1 tags and Lyrics3 blocks")
	}
	if r.junk {
		out = append(out, "moves the trailing bytes ahead of the tags")
	}
	if r.dups {
		out = append(out, "drops the duplicate APE tags")
	}
	if r.ahead && !strip {
		out = append(out, "puts the ID3v1 tags and Lyrics3 blocks behind the APE tag")
	}
	return out
}

// relaidWhy reads src as a rewrite of t lays it out, with strip as a strip does, and says how the
// audio, from start, would then read where that is not as the rewrite plans; "" where it is.
func (t Trailer) relaidWhy(src core.ReaderAtSized, start, floor, limit int64, maxElements int, end AudioEnd, strip bool) (string, error) {
	read, why, err := reread(t.rewritten(src, strip), start, floor, limit, maxElements, end, nil, false)
	if err != nil || why != "" {
		return why, err
	}
	return t.movedEnd(read, start), nil
}

// rewritten is src as a rewrite of t lays it out: the bytes up to Start, the junk in file order, the
// store, then unless strip the ID3v1 tags and Lyrics3 blocks in file order.
func (t Trailer) rewritten(src core.ReaderAtSized, strip bool) *view {
	v := t.stripped(src)
	if s := t.Tag(); s != nil {
		v.add(s.Offset, s.Size)
	} else {
		v.addLit(bareFooter)
	}
	if !strip {
		for _, r := range t.Without(KindAPEv2, KindJunk).Regions {
			v.add(r.Off, r.Len)
		}
	}
	return v
}

// Behind is what a rewrite of a stream whose APE tag is its tag store may write past the end of the
// file, for [id3.ReadFrontStray] to ask detection over: a store as the writer lays one out where the
// file holds none, its header first, then zeros up to [core.ResyncWindow], as far as detection looks.
var Behind = sync.OnceValue(func() []byte {
	b, err := ape.Render(nil, ape.WriteVersion, true, 0)
	if err != nil {
		panic(err) // a tag of no item is within every limit Render checks
	}
	return append(b, make([]byte, core.ResyncWindow-len(b))...)
})

// bareFooter is an APE tag of no item, the store a rewrite adds where the file holds none.
var bareFooter = func() []byte {
	b, err := ape.Render(nil, ape.WriteVersion, false, 0)
	if err != nil {
		panic(err) // a tag of no item is within every limit Render checks
	}
	return b
}()

// andList joins phrases as English lists them: "a", "a and b", "a, b and c".
func andList(phrases []string) string {
	if n := len(phrases); n > 1 {
		return strings.Join(phrases[:n-1], ", ") + " and " + phrases[n-1]
	}
	return strings.Join(phrases, "")
}

// RewriteRefusal is why no rewrite of t is planned: the tail as one lays it out is refused, for a
// reason [reread] names. nil when it is not.
func (t Trailer) RewriteRefusal() error {
	if t.moved == "" {
		return nil
	}
	return fmt.Errorf("%w: %s; refusing to rewrite", waxerr.ErrInvalidData, t.moved)
}

// Clone deep-copies t so a Document holding it stays detached.
func (t Trailer) Clone() Trailer { return Trailer{Layout: t.Layout.Clone(), moved: t.moved} }

// Capabilities is [ape.Capabilities] for a stream whose APE tag is its tag store, graded against the
// items the store of m's file holds: m's native document says where it is (TrailingWrite). m may be
// nil, for a destination with no file. A file no rewrite of which is planned is read-only, the
// refusal its reason ([Trailer.RewriteRefusal], [id3.Stray.Refusals]); where only a rewrite that
// keeps the stray leading tag is refused, a write under opts that keeps it is refused and one that
// strips it is not ([core.Capabilities.StripOnlyReason]).
func Capabilities(f core.Format, m *core.Media, opts core.WriteOptions) core.Capabilities {
	var items []ape.Item
	var refusal, stripOnly error
	if m != nil {
		if h, ok := m.Native.(interface{ TrailingWrite() TrailingWrite }); ok {
			w := h.TrailingWrite()
			items, refusal = w.Trailer.Items(), w.Trailer.RewriteRefusal()
			if refusal == nil {
				refusal, stripOnly = w.Leading.Refusals(w.stripRefusal())
			}
		}
	}
	if opts.Legacy == core.LegacyStrip {
		stripOnly = nil
	}
	caps := ape.Capabilities(f, items)
	caps.ReadOnly = refusal != nil
	return caps.WithReadOnlyReason(refusal).WithStripOnlyReason(stripOnly)
}

// Items returns the store's items, or nil without a store.
func (t Trailer) Items() []ape.Item {
	if s := t.Tag(); s != nil {
		return s.Items
	}
	return nil
}

// Warnings reports t as [Warnings] does, and a store the element limit cut short or whose item
// bytes run past the items read.
func (t Trailer) Warnings(subject string) []core.Warning {
	ws := Warnings(t.Layout, subject)
	s := t.Tag()
	if s == nil {
		return ws
	}
	return unreadWarnings(ws, s, true)
}

// unreadWarnings appends what reading t left unread: items past the element limit, and item bytes
// past the items read. For the store it adds what an edit of the tag does with them; a legacy tag
// is kept or stripped whole, so no edit refuses or drops anything there.
func unreadWarnings(ws []core.Warning, t *ape.Tag, store bool) []core.Warning {
	capped, unread := "", ""
	if store {
		capped, unread = ", and an edit of the tag is refused", ", and an edit of the tag drops them"
	}
	if t.Truncated {
		ws = core.Warn(ws, core.WarnElementCap,
			"the APE tag has more items than the element limit allows; the rest are not read"+capped)
	}
	if t.UnreadTail > 0 {
		ws = core.Warn(ws, core.WarnMalformedTagEntry, fmt.Sprintf(
			"the APE tag holds %d byte(s) past the %d item(s) read: its footer counts fewer items than it holds, or an item does not parse; they are not read",
			t.UnreadTail, len(t.Items))+unread)
	}
	return ws
}

// LegacyFamilies projects t's ID3v1 tags into legacy family entries, none promoted into auth, and
// reports whether t holds legacy content nothing carries: a Lyrics3 block. The store is projected
// as the canonical set; a duplicate is not projected.
func LegacyFamilies(auth tag.TagSet, t Trailer) ([]core.FamilyValue, bool) {
	legacy := t.Without(KindAPEv2)
	return Families(auth, legacy), legacy.Uncarried()
}

// Project fills m from t, the leading ID3v2 tag kept ahead of the stream at streamAt and the bytes
// between them: the essence, the store's tags and pictures, the family view, where the ID3
// containers are legacy only, and the leading tag's legacy content, the only legacy container
// that holds any. It returns the store's warnings and the leading tag's, how many bytes the essence
// covers, the figure an average bitrate counts, and what reading the leading tag could not take, for
// [Trailer.Describe].
func (t Trailer) Project(m *core.Media, leading id3.Stray, streamAt int64, maxElements int) (ws []core.Warning, audioLen int64, read id3.StrayRead) {
	audioLen = t.SetEssence(m, streamAt)
	store := t.Tag()
	proj := ape.Project(store)
	m.Tags, m.Pictures = proj.Tags, proj.Pictures
	ws = slices.Concat(proj.Warnings, ape.EncoderNoise(t.Items()), ape.ItemWarnings(store))
	trailing, lyrics3 := LegacyFamilies(m.Tags, t)
	lead := id3.LegacyV2Families(m.Tags, leading, maxElements)
	m.Families = slices.Concat(proj.Families, trailing, lead.Families)
	m.Legacy = lead.Content
	behind := streamAt > int64(len(leading.Raw)) // tags chained behind the leading one, or bytes kept with it
	m.LegacyOpaqueContent = lyrics3 || lead.Opaque || behind
	m.LegacyUncarried = lyrics3 || lead.Uncarried || behind
	return append(ws, lead.Warnings...), audioLen, lead.Read
}

// Describe lists t for the native view: the stray leading ID3v2 tag if any, with what reading it could
// not take ([Trailer.Project]), the tags chained behind it, and the bytes after them up to streamAt
// ([id3.Stray.Entries]), the audio from streamAt (named audioKind), then each region after it in file
// order, the store's items under it.
func (t Trailer) Describe(leading id3.Stray, read id3.StrayRead, streamAt int64, audioKind, codec string) []core.NativeEntry {
	out := append(leading.Entries(read, streamAt), core.NativeEntry{Kind: audioKind, Size: int(t.Start - streamAt), Note: codec})
	store := t.Tag()
	for _, r := range t.Regions {
		if r.Kind != KindAPEv2 {
			out = append(out, r.entries()...)
			continue
		}
		e := core.NativeEntry{Kind: fmt.Sprintf("APEv%d", r.Tag.Version/1000), Size: int(r.Len),
			Note: fmt.Sprintf("%d items", len(r.Tag.Items))}
		if r.Tag != store {
			e.Note += ", duplicate, dropped on rewrite"
			out = append(out, e)
			continue
		}
		if store.ReadOnly() {
			e.Note += ", read-only"
		}
		e.Note += core.UnparsedNote(int64(store.UnreadTail))
		out = append(out, e)
		for _, it := range r.Tag.Items {
			out = append(out, core.NativeEntry{Kind: "  " + it.Key, Size: len(it.Payload()), Note: it.TypeNote()})
		}
	}
	return out
}

// TrailerPlan is a rebuilt trailer: the items the rewritten store holds and their rendering, nil when
// none remain, which drops the store, or when the store is copied as it is; the operations to
// report; what the rebuild could not write; and how many item bytes the store held unread
// ([ape.Tag.UnreadTail]) that go with a store rendered anew.
type TrailerPlan struct {
	Items         []ape.Item
	Bytes         []byte
	Operations    []string
	Rebuild       ape.RebuildInfo
	UnreadDropped int

	trailer Trailer
	strip   bool // the Lyrics3 blocks and ID3v1 tags go
	copied  bool // the store is copied as the file holds it, not rendered
}

// Rewrite says what a rewrite of a trailer changes: the tags, the pictures, the Lyrics3 blocks and
// ID3v1 tags a legacy strip drops, and the cover items that did not decode, which a clear of the
// pictures removes.
type Rewrite struct {
	Tags, Pictures, StripLegacy, ClearCovers bool
}

// RebuildTrailer rebuilds t's store from the edit in the store's version, header shape and flags,
// and plans the rest of the trailer: the junk goes ahead of the rebuilt store, the duplicates go, and
// stripLegacy drops the Lyrics3 blocks and ID3v1 tags. A rebuild that leaves the store's items as
// they are copies the store as the file holds it; any other renders it anew, and the item bytes it
// held unread go, counted in the plan. A store the element limit cut short is copied or refused,
// since rendering it would lose the items that were not read.
func RebuildTrailer(t Trailer, base, edited tag.TagSet, pictures []core.Picture, what Rewrite) (TrailerPlan, error) {
	store := t.Tag()
	p := TrailerPlan{trailer: t, strip: what.StripLegacy}
	p.Items, p.Rebuild = ape.Rebuild(t.Items(), base, edited, pictures, what.Pictures)
	cleared := 0
	if what.ClearCovers {
		cleared = len(p.Items)
		p.Items = slices.DeleteFunc(slices.Clone(p.Items), ape.UndecodableCover)
		cleared -= len(p.Items)
	}
	// A rebuild that leaves the store's items as they are, an edit it refused or a strip of the tags
	// around it, copies the store as the file holds it, with what was not read of it.
	p.copied = store != nil && len(store.Items)+store.UnreadTail > 0 && ape.SameItems(p.Items, store.Items)
	if store != nil && store.Truncated && !p.copied {
		return TrailerPlan{}, fmt.Errorf("%w: the APE tag has more items than the element limit allows; "+
			"rewriting it would drop the ones that were not read (raise the limit to edit this file)",
			waxerr.ErrSizeTooLarge)
	}
	if !p.copied {
		if what.Tags {
			p.Operations = append(p.Operations, "APEv2 rewrite")
		}
		if what.Pictures {
			// Count written covers only (slot-dropped are warned, not claimed).
			p.Operations = append(p.Operations, fmt.Sprintf("pictures: %d", len(pictures)-len(p.Rebuild.SlotDroppedCovers)))
		}
		if cleared > 0 {
			p.Operations = append(p.Operations, fmt.Sprintf("undecodable Cover Art items removed: %d", cleared))
		}
	}
	switch {
	case p.copied: // nothing to render
	case len(p.Items) > 0:
		// Keep the store's version, header shape and flags (APEv1 must not be relabelled APEv2).
		version, hasHeader, flags := ape.WriteVersion, true, uint32(0)
		if store != nil {
			version, hasHeader, flags = store.Version, store.HasHeader, store.Flags
		}
		var err error
		if p.Bytes, err = ape.Render(p.Items, version, hasHeader, flags); err != nil {
			return TrailerPlan{}, err
		}
	case store != nil:
		p.Operations = append(p.Operations, "APEv2 drop (no items remain)")
	}
	if store != nil && store.UnreadTail > 0 && !p.copied {
		p.UnreadDropped = store.UnreadTail
		p.Operations = append(p.Operations, fmt.Sprintf("APEv2 unread item bytes drop (%d bytes)", p.UnreadDropped))
	}
	var moved int64
	for _, r := range t.Regions {
		switch r.Kind {
		case KindAPEv2:
			if r.Tag != store {
				p.Operations = append(p.Operations, "duplicate APE tag drop")
			}
		case KindJunk:
			if store != nil && (p.Bytes != nil || p.copied) && r.Off > store.Offset {
				moved += r.Len
			}
		}
	}
	if moved > 0 {
		p.Operations = append(p.Operations, fmt.Sprintf("trailing bytes moved ahead of the APE tag (%d bytes)", moved))
	}
	if what.StripLegacy {
		p.Operations = append(p.Operations, Operations(t.Without(KindAPEv2, KindJunk), true)...)
	}
	return p, nil
}

// Segments copies what follows the audio in the rewritten file: the junk, the rebuilt store, then the
// Lyrics3 blocks and ID3v1 tags in file order unless stripped. No duplicate is copied.
func (p TrailerPlan) Segments() []bits.Segment {
	segs := Segments(p.trailer.Without(KindAPEv2, KindLyrics3v1, KindLyrics3v2, KindID3v1), false)
	switch store := p.trailer.Tag(); {
	case p.copied:
		segs = append(segs, bits.Copy(store.Offset, store.Size))
	case p.Bytes != nil:
		segs = append(segs, bits.Lit(p.Bytes))
	}
	return append(segs, Segments(p.trailer.Without(KindAPEv2, KindJunk), p.strip)...)
}

// duplicates is what each APE tag but the store holds that the file holds nowhere else, for the
// warning a rewrite that drops them owes: its values (graded by [core.AppendDuplicateBlockDropped]),
// the pictures neither before nor after holds, the items the canonical view does not carry that
// the store holds neither as parsed nor as written, and its item bytes no item was read from.
// Pictures and items are indexed once, by hash.
func (t Trailer) duplicates(written []ape.Item, before, after *core.Media) []core.DuplicateContent {
	store := t.Tag()
	var pictures, items core.HashSet
	var out []core.DuplicateContent
	for _, r := range t.Regions {
		if r.Kind != KindAPEv2 || r.Tag == store {
			continue
		}
		if pictures == nil {
			pictures, items = core.PictureHashes(before, after), core.HashSet{}
			for _, it := range slices.Concat(t.Items(), written) {
				items.Add(itemHash(it))
			}
		}
		p := ape.Project(r.Tag)
		c := core.DuplicateContent{Tags: p.Tags}
		for _, pic := range p.Pictures {
			if !pictures.Has(core.PictureHash(pic)) {
				c.Pictures++
			}
		}
		var other core.Tally
		for _, it := range r.Tag.Items {
			if !ape.Carried(it) && !items.Has(itemHash(it)) {
				other.Add(fmt.Sprintf("%q item(s)", it.Key), 1)
			}
		}
		if r.Tag.UnreadTail > 0 {
			other.Add("unread item byte(s)", int64(r.Tag.UnreadTail))
		}
		c.Other = other.Counts()
		out = append(out, c)
	}
	return out
}

// itemHash hashes an APE item's name, flags and payload.
func itemHash(it ape.Item) uint64 {
	h := core.ContentHash()
	fmt.Fprintf(h, "%s\x00%d\x00", it.Key, it.Flags)
	h.Write(it.Payload())
	return h.Sum64()
}

// TrailingWrite is what [PlanTrailingWrite] rewrites: an optional stray leading ID3v2 tag (Leading)
// and the bytes after it up to StreamAt, which a legacy strip drops together and any other rewrite
// writes as [id3.Stray.Head] does, the audio from StreamAt up to the trailer, and the trailer.
// LeadingStripRefusal is why a strip may not drop those bytes, for a block of the stream they hold,
// nil where it may. Overrun is how many bytes the stream's first block states where they run past the
// end of the file, which it is read short of, 0 for none: a rewrite whose output holds as many from
// where the stream starts in it is refused, as the tags written behind the stream would read as that
// block's.
type TrailingWrite struct {
	Format              core.Format
	Trailer             Trailer
	Leading             id3.Stray
	StreamAt            int64
	LeadingStripRefusal error
	Overrun             int64
}

// stripRefusal is why a legacy strip of w is refused: for the bytes it would drop with the leading
// tag, or for the trailer as it lays it out ([Trailer.StripRefusal]).
func (w TrailingWrite) stripRefusal() error {
	if w.LeadingStripRefusal != nil {
		return w.LeadingStripRefusal
	}
	return w.Trailer.StripRefusal()
}

// PlanTrailingWrite plans the rewrite of a stream whose APE tag is its tag store: the audio copied
// verbatim, then the trailer as [TrailerPlan.Segments] lays it out. A no-op keeps every byte, the
// duplicates included. result builds the codec's plan result from the rebuilt trailer and the
// output's essence, [audioStart, audioEnd): the audio and, while the audio end is unknown, the junk
// the rewrite moves up to it. It is not called for a no-op.
func PlanTrailingWrite(w TrailingWrite, base, edited *core.Media, opts core.WriteOptions,
	result func(tp TrailerPlan, audioStart, audioEnd int64) *core.Media) (*core.WritePlan, error) {

	tagsChanged := !base.Tags.Equal(edited.Tags)
	picturesChanged := !core.EqualPictures(base.Pictures, edited.Pictures)
	strip := opts.Legacy == core.LegacyStrip
	stripLeading := strip && len(w.Leading.Raw) > 0
	stripTrailing := strip && len(w.Trailer.Without(KindAPEv2, KindJunk).Regions) > 0

	report := core.WriteReport{Format: w.Format, BytesBefore: edited.Identity.Size}

	// A clear of the pictures also removes the cover items that did not decode.
	clearCovers := opts.PicturesCleared && slices.ContainsFunc(w.Trailer.Items(), ape.UndecodableCover)

	// No-op: verbatim copy flagged NoOp. APE has no chapter/synced-lyrics write.
	if !tagsChanged && !picturesChanged && !stripLeading && !stripTrailing && !clearCovers {
		return core.NoOpPlan(report, edited.Identity.Size, base), nil
	}
	if err := w.Trailer.RewriteRefusal(); err != nil {
		return nil, err
	}
	readOnly, stripOnly := w.Leading.Refusals(w.stripRefusal())
	switch {
	case readOnly != nil:
		return nil, readOnly
	case stripLeading && w.LeadingStripRefusal != nil:
		return nil, w.LeadingStripRefusal
	case !stripLeading && stripOnly != nil:
		return nil, stripOnly
	}
	if stripTrailing {
		if err := w.Trailer.StripRefusal(); err != nil {
			return nil, err
		}
	}

	if picturesChanged {
		if err := ape.CheckCoverFormats(edited.Pictures); err != nil {
			return nil, err
		}
	}
	tp, err := RebuildTrailer(w.Trailer, base.Tags, edited.Tags, edited.Pictures,
		Rewrite{Tags: tagsChanged, Pictures: picturesChanged, StripLegacy: stripTrailing, ClearCovers: clearCovers})
	if err != nil {
		return nil, err
	}
	report.Operations = append(report.Operations, tp.Operations...)
	report.Warnings = ape.RebuildWarnings(report.Warnings, tp.Rebuild)
	if tp.UnreadDropped > 0 {
		report.Warnings = core.Warn(report.Warnings, core.WarnMalformedTagEntryDropped, fmt.Sprintf(
			"%d byte(s) the APE tag held past the items read were dropped with the rewrite", tp.UnreadDropped))
	}
	// Warn on a description or an unnamed role (same predicate as transfer).
	if picturesChanged && core.PicturesLoseMetadata(edited.Pictures, core.PictureLossDescriptionOnly) {
		report.Warnings = core.Warn(report.Warnings, core.WarnPictureMetadataDropped,
			"a Cover Art item stores a picture's role and image only: descriptions are dropped, and a role the convention has no name for is stored as Other")
	}

	var segs []bits.Segment
	switch {
	case stripLeading:
		report.Operations = append(report.Operations, core.LeadingStripOp(int64(len(w.Leading.Raw)), w.StreamAt))
	case w.StreamAt > 0:
		segs = w.Leading.Head(w.StreamAt)
		report.Operations = append(report.Operations, w.Leading.Operations()...)
	}
	newLeadingLen := bits.OutputLen(segs)
	segs = append(segs, bits.Copy(w.StreamAt, w.Trailer.Start-w.StreamAt))
	segs = append(segs, tp.Segments()...)
	report.BytesAfter = bits.OutputLen(segs)

	res := result(tp, newLeadingLen, newLeadingLen+covered(w.Trailer.Essence(w.StreamAt)))
	report.Warnings = core.AppendDuplicateBlockDropped(report.Warnings, "APE tag", base.Tags, res.Tags, w.Trailer.duplicates(tp.Items, base, res))
	// Downgrade only catches rebuild drops; a legacy strip or a removed cover item is structural change.
	if np := core.DowngradeNoOp(w.Format, edited.Identity.Size, base, res,
		base.Tags.Equal(res.Tags), stripLeading || stripTrailing || clearCovers, report.Warnings); np != nil {
		return np, nil
	}
	if w.Overrun > 0 && newLeadingLen+w.Overrun <= report.BytesAfter {
		return nil, fmt.Errorf("%w: the %s stream's first block, at offset %d, states %d bytes, past the end of the file, and is read short of them; "+
			"the %d bytes the rewrite writes hold them, the tags behind the stream then read as the block's; refusing to rewrite",
			waxerr.ErrInvalidData, w.Format, w.StreamAt, w.Overrun, report.BytesAfter)
	}
	return &core.WritePlan{Segments: segs, NoOp: false, Report: report, Result: res}, nil
}

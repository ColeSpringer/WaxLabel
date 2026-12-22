package mp4

import (
	"cmp"
	"fmt"
	"slices"

	"github.com/colespringer/waxlabel/internal/core"
	"github.com/colespringer/waxlabel/internal/id3"
	"github.com/colespringer/waxlabel/internal/mpeg4audio"
	"github.com/colespringer/waxlabel/waxerr"
)

// item is one decoded ilst child: the four-character atom name and its raw payload
// (everything after the 8-byte atom header).
type item struct {
	name    [4]byte
	payload []byte
	// key is the mdta key name this item resolved to through the meta's "keys" index,
	// empty for an ordinary four-character iTunes item.
	key string
}

func (it item) id() string { return string(it.name[:]) }

// mdta reports whether this item is keyed by a "keys" index rather than a four-character
// atom name.
func (it item) mdta() bool { return it.key != "" }

// metaStore is the tag store of one meta box: its atoms and the items of its ilst.
type metaStore struct {
	meta, ilst, keys, free *atomRef
	handler                string
	keyNames               []string
	items                  []item
}

func (s *metaStore) clone() *metaStore {
	if s == nil {
		return nil
	}
	c := *s
	c.meta, c.ilst, c.keys, c.free = cloneRef(s.meta), cloneRef(s.ilst), cloneRef(s.keys), cloneRef(s.free)
	c.keyNames, c.items = slices.Clone(s.keyNames), cloneItems(s.items)
	return &c
}

// trackStore is a tag store in the sound track's own udta, where GStreamer's mp4mux and qtmux put a
// file's tags, with the atoms around it, alone saying its meta is all the udta holds.
type trackStore struct {
	metaStore
	udta, trak atomRef
	alone      bool
}

func (s *trackStore) clone() *trackStore {
	if s == nil {
		return nil
	}
	c := *s
	c.metaStore = *s.metaStore.clone()
	return &c
}

func cloneItems(items []item) []item {
	out := make([]item, len(items))
	for i, it := range items {
		it.payload = slices.Clone(it.payload)
		out[i] = it
	}
	return out
}

// doc is the MP4 native document: the top-level atom layout, references to the tag-path
// atoms (moov / udta / meta / ilst) and an adjacent free padding atom, the decoded ilst
// items, every chunk-offset table (for media-offset fixups when the metadata is
// resized), and the mdat essence ranges.
type doc struct {
	topLevel []atomRef // every top-level atom in order

	moov *atomRef // the movie box read, the first (required for a tagged/writable file)
	udta *atomRef // moov.udta, if present
	// The tag store read and written: moov.udta.meta's, else the one under moov.meta that Apple's
	// recorders write (metaAtMoov). A meta with no ilst is one only under udta, where an ilst is
	// created.
	meta       *atomRef
	ilst       *atomRef // its ilst, if present
	keys       *atomRef // its keys, if present (an mdta-handler store)
	free       *atomRef // a free or skip padding atom adjacent to ilst inside meta, if present (reusable)
	metaAtMoov bool
	// second is the store under moov.meta when moov.udta.meta holds one too. It shows in the
	// families, fills the keys the first lacks, and follows every tag write.
	second *metaStore
	// trackStore is the store in the sound track, if any. It fills the keys, and the cover, the
	// stores of the movie lack; a write moves them there and removes it.
	trackStore *trackStore
	// chpl is the Nero chapter list read: the first chpl under moov.udta holding chapters, else
	// the first. chplDups are the others, which a chapter edit removes.
	chpl     *atomRef
	chplDups []atomRef

	// QuickTime chapter-write refs: the chapter text track is a moov trak other traks name in a
	// tref "chap" entry.
	chapRefs    []trefChap // the traks a chapter write may rewrite the "chap" list of
	chapTrak    *atomRef   // the chapter text trak, if any
	chapTrackID uint32     // its track id (reused when the track is rebuilt)

	mvhd           *atomRef
	movieTimescale uint32 // mvhd timescale (the chapter track's edit list and tkhd use it; 0 if unread)
	movieDuration  uint64 // mvhd duration in movie units (where an open last chapter ends)
	nextTrackID    uint32 // a track id free for a new chapter track
	nextTrackIDOff int64  // absolute offset of mvhd's next_track_ID field (0 if unread)

	items []item // decoded ilst children (nil when no ilst)
	// read is how items are read, settled once at parse; nil in a document a result is built from.
	read *reading
	// metaHandler is the meta's hdlr handler_type ("mdir" for iTunes, "mdta" for a
	// keys-indexed store, "" when there is no meta or no readable hdlr). keyNames is the
	// decoded "keys" index, entry i naming ilst index i+1.
	metaHandler string
	keyNames    []string
	// udtaTexts holds the classic QuickTime text atoms decoded from direct moov.udta
	// children (a plain .mov's whole tag store), one per name with its duplicates.
	udtaTexts []udtaText
	udtaKids  []atomRef
	offTables []offsetTable // every stbl stco/co64 in moov, in document order
	// auxTables holds every stbl saio in moov, kept apart from offTables because a saio
	// locates sample auxiliary information (CENC) rather than a media chunk.
	auxTables []offsetTable
	mdats     [][2]int64 // mdat payload ranges (offset, length), in document order
	// soundChunks holds the byte ranges [start, end) of every sound track's chunks, ascending and
	// merged. They are the audio essence when sampleExtent is set: each sound track's sample
	// tables were read and place a chunk in the file. Otherwise the mdats are (essenceMdats).
	soundChunks  [][2]int64
	sampleExtent bool
	// chapMdats names, by ascending payload offset, the mdats the chapter track's samples fill
	// end to end.
	chapMdats []int64
	// mdatTruncated records that an mdat atom's declared size overran EOF and was
	// clamped (a truncated file). Set from the atom walk's own clamp, so a 64-bit mdat
	// size that would overflow an offset+size computation never reaches one.
	mdatTruncated bool
	fragmented    bool // a top-level moof: readable, but Plan refuses the rewrite
	auxUnknown    bool // a saio with an unrecognized version: offsets cannot be patched
	// hasIloc records an iloc item-location box inside moov.udta.meta. Its absolute file
	// offsets sit in the very region an ilst rewrite replaces, so a write is refused.
	hasIloc bool
	// mdatOpenEnded records a final mdat of declared size 0, running to the end of the file.
	mdatOpenEnded bool
	// moovUnsized records that the moov read reaches the end of the file by a declared size of
	// 0 or a clamp.
	moovUnsized bool

	// udtaRaw is the verbatim moov.udta payload (nil when there is no udta). A
	// chapter rewrite splices the new ilst/chpl byte ranges into it and copies
	// every other udta byte unchanged, so unknown user-data siblings survive.
	udtaRaw []byte

	cfg   fmtCfg
	track core.AudioTrack
	size  int64
	// preSkip is the samples at 48 kHz an Opus track's dOps says decode ahead of its audio.
	preSkip int
	// asc is an AAC track's AudioSpecificConfig, nil for another codec or one that does not parse.
	asc *mpeg4audio.Config
	// appendAt is where a new top-level atom goes: behind the last whole one, ahead of stray
	// bytes and of a final atom, neither an mdat nor the moov read, that reaches the end of the
	// file only by a declared size of 0 or a clamp and would take in anything written after it.
	appendAt   int64
	majorBrand string // ftyp major brand (e.g. "M4A ", "M4B "), for the native view

	// Chapter model.
	chapters      []core.Chapter
	chplVersion   uint8
	chplCount     int // chapters in the chpl atom specifically (for the native view)
	hasQTChapters bool
	// legacyTitles names the code page the titles shown were read through when one of them was
	// not UTF-8, and is empty otherwise.
	legacyTitles string
	// oversizedAtom names a final top-level atom whose declared size overran EOF and was
	// clamped, which is also what bytes appended after the last atom look like. mdat, moof and
	// moov are excluded: they carry their own truncated-audio warnings.
	oversizedAtom string
	// cutInside names where the end of the file cuts the moov below its own children, behind the
	// sound track's boxes; empty when it does not.
	cutInside string

	// ahead is the stray leading ID3v2 tag ahead of the first box, which every offset counts from.
	ahead id3.StrayAhead
	// offsetsFromStart: the audio is placed from the start of the file, by a sound track's chunk
	// offsets or a base data offset of its fragments, not from a moof.
	offsetsFromStart bool
}

func (d *doc) Format() core.Format { return core.FormatMP4 }

// setStore makes s the store read and written.
func (d *doc) setStore(s metaStore) {
	d.meta, d.ilst, d.keys, d.free = s.meta, s.ilst, s.keys, s.free
	d.metaHandler, d.keyNames, d.items = s.handler, s.keyNames, s.items
	rd := readItems(d.items)
	d.read = &rd
}

// reading returns how the items are read.
func (d *doc) reading() reading {
	if d.read != nil {
		return *d.read
	}
	return readItems(d.items)
}

// secondItems returns the items of the store beside the one written, nil when there is none.
func (d *doc) secondItems() []item {
	if d.second == nil {
		return nil
	}
	return d.second.items
}

// trackItems returns the items of the sound track's own store, nil when there is none.
func (d *doc) trackItems() []item {
	if d.trackStore == nil {
		return nil
	}
	return d.trackStore.items
}

// sourceItems returns the items a write rebuilds the store written from: its own, then those of the
// sound track's store, which move there.
func (d *doc) sourceItems() []item { return slices.Concat(d.items, d.trackItems()) }

// tagAncestors returns the atoms enclosing the ilst read, outermost first.
func (d *doc) tagAncestors() []atomRef {
	if d.metaAtMoov {
		return []atomRef{*d.moov, *d.meta}
	}
	return []atomRef{*d.moov, *d.udta, *d.meta}
}

// chunkTable returns the chunk-offset table read from stbl. The tables lie in file order.
func (d *doc) chunkTable(stbl node) (offsetTable, bool) {
	if i, ok := d.chunkTableAt(stbl); ok {
		return d.offTables[i], true
	}
	return offsetTable{}, false
}

// chunkTableAt is chunkTable's index into d.offTables.
func (d *doc) chunkTableAt(stbl node) (int, bool) {
	i, _ := slices.BinarySearchFunc(d.offTables, stbl.offset, func(t offsetTable, off int64) int { return cmp.Compare(t.offset, off) })
	return i, i < len(d.offTables) && d.offTables[i].offset < stbl.end()
}

// ilstRegion returns the span a rebuilt ilst may fill: the ilst and the padding beside it.
func (d *doc) ilstRegion() (start, end int64) {
	start, end = d.ilst.offset, d.ilst.end()
	if d.free != nil {
		start, end = min(start, d.free.offset), max(end, d.free.end())
	}
	return start, end
}

// storePath names the meta read, for reports and the native view.
func (d *doc) storePath() string {
	if d.metaAtMoov {
		return "moov.meta"
	}
	return "moov.udta.meta"
}

// refuseWrite reports why this document cannot be rewritten at all, or nil when it can.
func (d *doc) refuseWrite() error {
	switch {
	case d.fragmented:
		return fmt.Errorf("%w: refusing to rewrite a fragmented MP4; a metadata resize cannot fix up a movie fragment's sample offsets (tags are readable)",
			waxerr.ErrFragmented)
	case d.auxUnknown:
		return fmt.Errorf("%w: MP4 has a saio box this codec cannot decode; its sample auxiliary offsets cannot be shifted safely",
			waxerr.ErrUnsupportedFormat)
	case d.hasIloc:
		// An iloc holds absolute file offsets that nothing patches, so any rewrite that
		// moves bytes strands them. Nothing audio-shaped carries one (it is a HEIF/MPEG-21
		// box), so refuse on presence rather than parse its nibble-packed extent table.
		return fmt.Errorf("%w: MP4 carries an iloc item-location box this codec cannot relocate",
			waxerr.ErrUnsupportedFormat)
	case d.cutInside != "":
		return fmt.Errorf("%w: the file ends inside %s; a rewrite would have to rebuild what the cut leaves",
			waxerr.ErrInvalidData, d.cutInside)
	}
	return nil
}

// Clone deep-copies the document so Document accessors stay detached.
func (d *doc) Clone() core.NativeDoc {
	c := *d
	c.topLevel = slices.Clone(d.topLevel)
	c.moov = cloneRef(d.moov)
	c.udta = cloneRef(d.udta)
	c.meta = cloneRef(d.meta)
	c.ilst = cloneRef(d.ilst)
	c.free = cloneRef(d.free)
	c.chpl = cloneRef(d.chpl)
	c.chplDups = slices.Clone(d.chplDups)
	c.keys = cloneRef(d.keys)
	c.keyNames = slices.Clone(d.keyNames)
	c.udtaKids = slices.Clone(d.udtaKids)
	c.udtaTexts = make([]udtaText, len(d.udtaTexts))
	for i, u := range d.udtaTexts {
		c.udtaTexts[i] = u.clone()
	}
	c.chapRefs = make([]trefChap, len(d.chapRefs))
	for i, r := range d.chapRefs {
		r.tref, r.raw, r.video = cloneRef(r.tref), slices.Clone(r.raw), slices.Clone(r.video)
		c.chapRefs[i] = r
	}
	c.chapTrak = cloneRef(d.chapTrak)
	c.mvhd = cloneRef(d.mvhd)
	c.chapters = core.CloneChapters(d.chapters)
	c.udtaRaw = slices.Clone(d.udtaRaw)
	c.items = cloneItems(d.items) // c.read stays the source's: it is never written, and reads the same
	c.second = d.second.clone()
	c.trackStore = d.trackStore.clone()
	c.offTables = make([]offsetTable, len(d.offTables))
	for i, t := range d.offTables {
		t.entries = slices.Clone(t.entries)
		c.offTables[i] = t
	}
	c.auxTables = make([]offsetTable, len(d.auxTables))
	for i, t := range d.auxTables {
		t.entries = slices.Clone(t.entries)
		c.auxTables[i] = t
	}
	c.mdats = slices.Clone(d.mdats)
	c.soundChunks = slices.Clone(d.soundChunks)
	c.chapMdats = slices.Clone(d.chapMdats)
	c.ahead = d.ahead.Clone()
	return &c
}

// StrayAhead is the stray leading tag ahead of the first box ([id3.FrontedDoc]).
func (d *doc) StrayAhead() *id3.StrayAhead { return &d.ahead }

// CopyRefusal is nil: the boxes, copied as the file holds them, read alike behind no tag, their
// offsets counting from the first box, whatever keeps them from being rewritten ([id3.FrontedDoc]).
func (d *doc) CopyRefusal() error { return nil }

func cloneRef(r *atomRef) *atomRef {
	if r == nil {
		return nil
	}
	c := *r
	return &c
}

// PaddingBytes reports the payload of the free/skip atom adjacent to ilst: the only
// padding this codec reuses in place, and the number a plan reports as PaddingAfter.
func (d *doc) PaddingBytes() int64 {
	if d.free == nil {
		return 0
	}
	return max(0, d.free.size-freeAtomHeaderLen)
}

// Describe summarizes the native atom structure for the dump/native views, a stray leading tag
// first.
func (d *doc) Describe() []core.NativeEntry {
	out := d.ahead.Entries()
	dups := d.duplicateOffsets()
	for _, a := range d.topLevel {
		note := "preserved"
		switch a.id() {
		case "moov":
			note = "movie box"
			if d.moov != nil && a.offset != d.moov.offset {
				note = "duplicate"
			}
		case "mdat":
			// The sample entry's four-cc, not d.track.Codec: the native view shows container
			// structure, and an entry whose codec configuration names an object type would
			// otherwise print that instead of the box's own spelling.
			note = "media data"
			if d.cfg.codec != ([4]byte{}) {
				note = string(d.cfg.codec[:]) + " media data"
			}
		case "moof":
			// Fragmented files are dumpable, so name the box rather than let it fall
			// through to "preserved", which would imply inert padding.
			note = "movie fragment"
		case "ftyp":
			note = "file type"
			if d.majorBrand != "" {
				note = "file type (" + d.majorBrand + ")"
			}
		default:
			// reusablePadding (free/skip) decides both the dump label and in-place reuse, so
			// the two cannot disagree on which atoms count as padding.
			if reusablePadding(a.id()) {
				note = "padding"
			}
		}
		out = append(out, core.NativeEntry{Kind: a.id(), Size: int(a.size), Note: note})
	}
	if len(d.udtaKids) > 0 {
		out = append(out, core.NativeEntry{
			Kind: "moov.udta", Size: int(d.udta.size),
			Note: fmt.Sprintf("%d atom%s", len(d.udtaKids), pluralS(len(d.udtaKids))),
		})
		for _, c := range d.udtaKids {
			note := "preserved"
			switch {
			case dups[c.offset]:
				note = "duplicate"
			case c.id() == "meta":
				note = "metadata"
				if d.metaHandler != "" {
					note = "metadata (" + d.metaHandler + " handler)"
				}
			case c.id() == "chpl":
				note = "Nero chapter list"
			case d.udtaTextNamed(c.name) != nil:
				note = "" // a decoded QuickTime text atom, like an owned ilst item
			}
			out = append(out, core.NativeEntry{Kind: "  " + itemLabel(c.name), Size: int(c.size), Note: note})
		}
	}
	if d.ilst != nil {
		out = describeStore(out, d.storePath()+".ilst", d.ilst, d.metaHandler, d.items)
	}
	if d.second != nil {
		out = describeStore(out, "moov.meta.ilst", d.second.ilst, d.second.handler, d.second.items)
	}
	if s := d.trackStore; s != nil {
		out = describeStore(out, "moov.trak.udta.meta.ilst", s.ilst, s.handler, s.items)
	}
	if d.chpl != nil {
		note := fmt.Sprintf("%d chapters (Nero, v%d)", d.chplCount, d.chplVersion)
		if d.chplCount == 0 {
			note = "preserved (unparsed)"
		}
		out = append(out, core.NativeEntry{Kind: "moov.udta.chpl", Size: int(d.chpl.size), Note: note})
	}
	if d.hasQTChapters {
		out = append(out, core.NativeEntry{
			Kind: "moov chapter track", Note: "QuickTime chapter text track",
		})
	}
	return out
}

// describeStore lists one ilst and its items.
func describeStore(out []core.NativeEntry, kind string, ilst *atomRef, handler string, items []item) []core.NativeEntry {
	note := fmt.Sprintf("%d item%s", len(items), pluralS(len(items)))
	if handler != "" {
		note += " (" + handler + " handler)"
	}
	out = append(out, core.NativeEntry{Kind: kind, Size: int(ilst.size), Note: note})
	for _, it := range items {
		rowNote := ""
		if !owned(it) {
			rowNote = "preserved"
		}
		out = append(out, core.NativeEntry{Kind: "  " + itemDisplay(it), Size: len(it.payload) + 8, Note: rowNote})
	}
	return out
}

// pluralS returns the "s" that turns a unit noun plural for every count but one.
func pluralS(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// itemLabel renders an ilst item name for display, showing the 0xA9 prefix atoms
// as "(c)nam" rather than an unprintable byte.
func itemLabel(name [4]byte) string {
	if name[0] == 0xA9 {
		return "(c)" + string(name[1:])
	}
	return string(name[:])
}

// itemDisplay renders an ilst item's identity for the native view. An mdta item's name is a
// binary keys index, so the resolved key name is shown instead of four unprintable bytes.
func itemDisplay(it item) string {
	if it.mdta() {
		return it.key
	}
	return itemLabel(it.name)
}

// duplicateOffsets holds the offset of every udta child that duplicates the chpl or a text atom read.
func (d *doc) duplicateOffsets() map[int64]bool {
	offs := map[int64]bool{}
	for _, dup := range d.chplDups {
		offs[dup.offset] = true
	}
	for _, u := range d.udtaTexts {
		for _, dup := range u.dups {
			offs[dup.ref.offset] = true
		}
	}
	return offs
}

// chapterMdat reports whether the mdat whose payload starts at off is one the chapter track's
// samples fill.
func (d *doc) chapterMdat(off int64) bool {
	_, ok := slices.BinarySearch(d.chapMdats, off)
	return ok
}

// udtaTextNamed returns the decoded udta text atom with this four-character name, or nil.
func (d *doc) udtaTextNamed(name [4]byte) *udtaText {
	for i := range d.udtaTexts {
		if d.udtaTexts[i].name == name {
			return &d.udtaTexts[i]
		}
	}
	return nil
}

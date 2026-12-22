package matroska

import (
	"fmt"
	"slices"

	"github.com/colespringer/waxlabel/internal/core"
	"github.com/colespringer/waxlabel/internal/id3"
)

// simpleTag is one parsed Matroska SimpleTag: its name, its string value (or the length
// of its binary value when it is a TagBinary), the language, and any nested sub-tags.
type simpleTag struct {
	name     string
	value    string
	hasValue bool // a TagString child was present (an empty TagString is distinct from none)
	cut      int  // how many of name and value were read up to a NUL that other bytes follow
	lang     string
	// langBCP47 is the TagLanguageBCP47, which supersedes lang, and nonDefault a TagDefault of 0.
	// Both are kept in raw, not modeled: a SimpleTag written anew holds neither.
	langBCP47  string
	nonDefault bool
	binary     int // >0 when the value was a TagBinary of this many bytes (not decoded)
	sub        []simpleTag
	raw        []byte
}

func cloneSimpleTags(in []simpleTag) []simpleTag {
	if in == nil {
		return nil
	}
	out := make([]simpleTag, len(in))
	for i, s := range in {
		s.sub = cloneSimpleTags(s.sub)
		out[i] = s
	}
	return out
}

// tagGroup is one Matroska Tag element: a Targets scope plus the SimpleTags it applies
// to.
type tagGroup struct {
	scope           core.Scope
	targetTypeValue uint64
	targetType      string
	trackUID        bool
	editionUID      bool
	chapterUID      bool
	attachUID       bool
	trackUIDs       []uint64 // the TagTrackUID values
	// offAudio: every track the Tag names is one the file holds that is not audio.
	offAudio bool
	// streamID: its _STATISTICS_TAGS lists SOURCE_ID, as MakeMKV's does, whose is the number of the
	// disc's stream.
	streamID   bool
	tags       []simpleTag
	targetsRaw []byte
	raw        []byte // whole Tag element bytes, for verbatim preservation
	hasCRC     bool
	// malformed: the Tag overruns the Tags element or holds bytes that are no whole element.
	// raw is nil, and a rewrite of the Tags renders it again from the SimpleTags that were read.
	malformed bool
}

// attachment summarizes one AttachedFile (cover art and any other embedded file).
// raw holds the AttachedFile element's original bytes: a rewrite of the Attachments copies them
// for every attachment but one whose picture the edit removes or changes.
type attachment struct {
	name        string
	mime        string
	description string
	size        int
	image       bool // it reads as a picture: the one at index pic of the parsed pictures
	pic         int
	cut         int // how many of its texts were read up to a NUL that other bytes follow
	raw         []byte
}

// doc is the Matroska native document: the parsed tag groups (the scoped tree), the
// segment title, the attachment summaries, and the audio track properties.
type doc struct {
	docType     string // "matroska" or "webm", from the EBML DocType header
	segTitle    string
	hasSegTitle bool // an Info.Title element was present (distinguishes a "" title from none)
	groups      []tagGroup
	attachments []attachment
	pictures    int         // how many of the attachments read as pictures
	chapters    *chapterDoc // parsed Chapters tree, nil when the file has none
	dupChapters int         // Chapters elements behind the first: not read, dropped by a chapter edit
	// What of each element no parsed structure holds; a rewrite of the element drops it.
	tagsDamage, chapDamage, attachDamage, infoDamage damage
	// Texts read up to a NUL that bytes other than padding follow, outside the SimpleTags.
	cuts struct {
		title    bool
		chapters int
	}
	tracks      []core.AudioTrack
	sawNonAudio bool // a video/subtitle/button track was present; gates the audio-only bitrate
	// trackAudio maps each TrackUID to whether its track is audio. Write-once at parse, so
	// Clone shares it.
	trackAudio map[uint64]bool

	// essence-digest config: the first audio track's CodecID and what its Audio element states,
	// whatever the track reports. Changing the salt would change every stored digest.
	codecID    string
	sampleRate int
	channels   int
	bitDepth   int

	wb *writeBase // byte-level rewrite base; nil if the layout was unparseable

	// ahead is the stray leading ID3v2 tag ahead of the EBML header, which every offset counts from.
	ahead id3.StrayAhead
}

// writeBase is the structural snapshot the writer needs: the Segment header and
// every preserved top-level child, plus the parsed-with-raw-bytes SeekHead, Cues,
// Info, and Attachments. It is immutable after parse, so Clone shares it.
type writeBase struct {
	size int64 // whole-file byte length

	segStart     int64 // the Segment element's first byte (its ID)
	segSizeOff   int64 // offset of the Segment data-size VINT
	segSizeLen   int64 // that VINT's byte width
	segUnknown   bool  // the Segment uses the unknown-size form
	segDataStart int64
	segDataEnd   int64
	// segClamped: the Segment declares segDeclared bytes, more than the file holds. lastShort
	// is how many of the missing ones its last child declares, itself cut by the end of the
	// file; a rewrite that leaves that child out, or renders it whole, stops declaring them.
	segClamped  bool
	segDeclared uint64
	lastShort   int64
	// unreadFrom is where the read of the Segment gave up, at more bytes that are no element
	// than a resync looks through, 0 when it reached the end. What stands behind is unknown,
	// so the file is not rewritten.
	unreadFrom int64

	children     []l1elem // top-level Segment children, in file order
	clusterStart int64    // first Cluster start (header/tail boundary), or segDataEnd

	seek    *seekHead
	cues    *cuesIndex
	info    *infoBlock
	attach  *attachBlock
	tagsCRC bool // the Tags master element led with a CRC-32
	// segVoidFromCRC holds the bytes of a CRC-32 found directly under the Segment,
	// pre-flipped to a Void (byte[0] set to idVoid).
	segVoidFromCRC []byte
}

// l1elem is one top-level Segment child captured for rewriting: its ID and full
// byte range. The id distinguishes which children are re-rendered (Tags/Info/
// Attachments/SeekHead/Cues) from those copied verbatim (Tracks, Cluster, Void...). An id of 0
// is bytes between two elements, or behind the last, that head no element, copied as they are.
type l1elem struct {
	id        uint64
	start     int64
	dataStart int64
	dataEnd   int64
}

func (e l1elem) total() int64 { return e.dataEnd - e.start }

// crcSpot locates a CRC-32 within a captured raw buffer: the 4-byte value's
// offset and the start of the content it covers (everything after itself).
type crcSpot struct {
	valOff       int
	contentStart int
}

// seekHead is a captured SeekHead: its file range, raw bytes, optional CRC, and
// the SeekPosition values (each a segment-relative offset) with their in-raw
// location and width, so the writer can patch a moved target in place.
type seekHead struct {
	start, end int64
	raw        []byte
	crc        *crcSpot
	entries    []seekEntry
	// hasNestedCRC records that at least one Seek child starts with CRC-32. The
	// in-place patch only recomputes the SeekHead CRC, so this forces rebuildSeekHead,
	// which omits per-Seek CRCs on output.
	hasNestedCRC bool
	// cut: the end of the file cuts the element. A patch in place leaves its CRC-32, which
	// covers bytes the file lacks, as it is.
	cut bool
}

type seekEntry struct {
	idRaw  []byte // the SeekID value bytes (the referenced element's ID), for a full re-encode
	valOff int    // SeekPosition data offset within raw
	valLen int    // its byte width
	target uint64 // the stored segment-relative position
}

// cuesIndex is a captured Cues element with its CueClusterPosition values (each a
// segment-relative cluster offset).
type cuesIndex struct {
	start, end int64
	raw        []byte
	crc        *crcSpot
	clusters   []seekEntry // in-place patchPositions fast path (kept byte-identical to the source)
	maxDepth   int         // depth budget for the lazy buildCuePoints walk (write-once at parse)
	limit      int64       // alloc limit for that walk (write-once at parse)
	// hasNestedCRC records that a CuePoint or CueTrackPositions child starts with
	// CRC-32. patchPositions only recomputes the Cues CRC, so this forces encodeCues,
	// which recalculates nested CRCs.
	hasNestedCRC bool
	cut          bool // as seekHead.cut
}

// cuePoint is one CuePoint produced by buildCuePoints for a rebuild. It is transient
// and is not stored on the document.
type cuePoint struct {
	prefix []byte
	tracks []cueTrackPos
	hasCRC bool
}

// cueTrackPos is one CueTrackPositions produced by buildCuePoints.
type cueTrackPos struct {
	pre, post []byte
	target    uint64
	hasPos    bool
	hasCRC    bool
}

// infoBlock is a captured Info element: raw bytes, optional CRC, and the Title
// child's location within raw (titleOff<0 when absent), plus the offset at which
// a new Title is spliced (after the CRC, before the other children). wholeEnd is where its whole
// children end in raw: a render stops there, short of anything that is no whole element.
type infoBlock struct {
	start, end int64
	raw        []byte
	crc        *crcSpot
	titleOff   int
	titleEnd   int
	insertOff  int
	wholeEnd   int
}

// attachBlock is the captured Attachments element framing (file range and whether
// it carried a CRC); the AttachedFile bodies live on doc.attachments.
type attachBlock struct {
	start, end int64
	hasCRC     bool
}

func (d *doc) Format() core.Format { return core.FormatMatroska }

// Clone deep-copies the document so Document accessors stay detached. The
// writeBase is immutable after parse, so it is shared by pointer rather than
// copied.
func (d *doc) Clone() core.NativeDoc {
	c := *d
	c.groups = make([]tagGroup, len(d.groups))
	for i, g := range d.groups {
		g.tags = cloneSimpleTags(g.tags)
		c.groups[i] = g
	}
	c.attachments = slices.Clone(d.attachments)
	c.tracks = slices.Clone(d.tracks)
	c.ahead = d.ahead.Clone()
	return &c
}

// StrayAhead is the stray leading tag ahead of the EBML header ([id3.FrontedDoc]).
func (d *doc) StrayAhead() *id3.StrayAhead { return &d.ahead }

// CopyRefusal is nil: the EBML document, copied as the file holds it, reads alike behind no tag,
// whatever keeps the writer from rewriting it ([id3.FrontedDoc]).
func (d *doc) CopyRefusal() error { return nil }

// Describe summarizes the scoped tag tree, attachments, and tracks for the
// dump/native views, a stray leading tag first.
func (d *doc) Describe() []core.NativeEntry {
	out := d.ahead.Entries()
	dt := d.docType
	if dt == "" {
		dt = "matroska"
	}
	out = append(out, core.NativeEntry{Kind: "EBML", Note: "DocType " + dt})
	if d.hasSegTitle {
		// No Size: the Note shows the title verbatim. A present-but-empty title shows an
		// empty Note, distinct from a file with no Info.Title.
		out = append(out, core.NativeEntry{Kind: "Info.Title", Note: d.segTitle})
	}
	for _, g := range d.groups {
		tt := g.targetType
		if tt == "" {
			tt = fmt.Sprintf("%d", g.level())
		}
		out = append(out, core.NativeEntry{
			Kind: "Tag",
			Size: len(g.tags),
			Unit: "tags",
			Note: fmt.Sprintf("scope=%s target=%s", g.scope, tt),
		})
		for _, st := range g.tags {
			out = append(out, describeSimpleTag(st, "  ")...)
		}
	}
	for _, a := range d.attachments {
		note := a.mime
		if a.image {
			note += " (cover art)"
		}
		out = append(out, core.NativeEntry{Kind: "Attachment " + a.name, Size: a.size, Note: note})
	}
	if cd := d.chapters; cd != nil && cd.defIdx >= 0 {
		ed := cd.editions[cd.defIdx]
		note := "default edition"
		if len(cd.editions) > 1 {
			note += fmt.Sprintf(" (%d editions total)", len(cd.editions))
		}
		out = append(out, core.NativeEntry{Kind: "Chapters", Size: len(ed.startUIDs), Unit: "chapters", Note: note})
	}
	return out
}

func describeSimpleTag(st simpleTag, indent string) []core.NativeEntry {
	val := st.value
	if st.binary > 0 {
		val = fmt.Sprintf("<%d binary bytes>", st.binary)
	}
	out := []core.NativeEntry{{Kind: indent + st.name, Size: len(st.value), Note: val}}
	for _, s := range st.sub {
		out = append(out, describeSimpleTag(s, indent+"  ")...)
	}
	return out
}

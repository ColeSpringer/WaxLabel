package waxlabel

import (
	"fmt"
	"time"

	"github.com/colespringer/waxlabel/internal/core"
	"github.com/colespringer/waxlabel/tag"
	"github.com/colespringer/waxlabel/waxerr"
)

// Document is an immutable, detached view of a parsed file. No file descriptor,
// no Close. Accessors return deep copies (including [Picture] payloads).
// [Document.Inspect] skips payloads for bulk scans. Safe for concurrent reads.
type Document struct {
	media *core.Media

	// Write source: path from ParseFile; src from OpenSource. Not owned FDs.
	path string
	src  core.ReaderAtSized

	// Limits it was parsed under; a write's read-back uses them floored at the defaults, and the
	// Document the write returns carries those. Zero = defaults.
	limits Limits

	// modTime is the file's modification time as stat'ed, for WithPreserveModTime; hasModTime is
	// false for a document with no file behind it.
	modTime    time.Time
	hasModTime bool
}

// zero reports whether d is nil or has no media. Safe on a nil receiver.
func (d *Document) zero() bool { return d == nil || d.media == nil }

// Format returns the detected container/codec.
func (d *Document) Format() Format {
	if d.zero() {
		return FormatUnknown
	}
	return d.media.Format
}

// Tags returns a deep copy of the presence-aware canonical tag set.
func (d *Document) Tags() tag.TagSet {
	if d.zero() {
		return tag.TagSet{}
	}
	return d.media.Tags.Clone()
}

// Get returns the values for a canonical key and whether it is present.
func (d *Document) Get(key tag.Key) ([]string, bool) {
	if d.zero() {
		return nil, false
	}
	return d.media.Tags.Get(key)
}

// Fields returns the typed projection of tags (lossy on presence). Prefer [Tags]
// when presence matters.
func (d *Document) Fields() tag.Tags {
	if d.zero() {
		return tag.Tags{}
	}
	return tag.Project(d.media.Tags)
}

// Properties returns a copy of audio stream properties.
func (d *Document) Properties() Properties {
	if d.zero() {
		return Properties{}
	}
	return d.media.Properties.Clone()
}

// Pictures returns a deep copy of embedded pictures. MIME/dimensions are
// reconciled with bytes on the copy; stored media.Pictures is unchanged. An image type declared
// for bytes of no format the sniffer knows (SVG) stands.
func (d *Document) Pictures() []Picture {
	if d.zero() {
		return nil
	}
	return settledPictures(d.media.Pictures)
}

// Chapters returns a detached copy in file order. Not in TagSet.
// [Document.Inspect] omits them.
func (d *Document) Chapters() []Chapter {
	if d.zero() {
		return nil
	}
	return core.CloneChapters(d.media.Chapters)
}

// SyncedLyrics returns a deep copy of timed lyric sets. Unsynchronized lyrics
// stay in [Tags] as LYRICS.
func (d *Document) SyncedLyrics() []SyncedLyrics {
	if d.zero() {
		return nil
	}
	return core.CloneSyncedLyrics(d.media.SyncedLyrics)
}

// Comment is one COMMENT value with the description and language its format stores for it.
// Language is the format's own code (ISO 639-2 in ID3 and Matroska), empty when unset.
type Comment struct{ Text, Description, Language string }

// Lyrics is one LYRICS value with its description and language, as [Comment].
type Lyrics struct{ Text, Description, Language string }

// Comments returns the COMMENT values with their qualifiers, one per value of
// Get([tag.Comment]) in the same order.
func (d *Document) Comments() []Comment {
	if d.zero() {
		return nil
	}
	return core.TextItemsAs[Comment](d.media.Comments)
}

// Lyrics returns the LYRICS values with their qualifiers, as [Document.Comments].
func (d *Document) Lyrics() []Lyrics {
	if d.zero() {
		return nil
	}
	return core.TextItemsAs[Lyrics](d.media.Lyrics)
}

// LegacyContent is what one legacy container holds beside the values [Document.Families] shows for
// it.
type LegacyContent struct {
	Family       Family
	Pictures     []Picture
	Chapters     []Chapter
	SyncedLyrics []SyncedLyrics
	// Comments and Lyrics are its comment and lyric items, an ID3v2 tag's COMM and USLT frames, in
	// the order it holds them, with the descriptions and languages the family view leaves out.
	Comments []Comment
	Lyrics   []Lyrics
}

// LegacyContent returns the content of each legacy container that holds any, in file order: a
// stray leading ID3v2 tag, and the cover items of an APEv2 tag that is legacy. Deep copies, the
// pictures settled as [Document.Pictures] settles them. An ID3v1 tag holds none. A Lyrics3 block
// is not read; [Document.HasUncarriedLegacyContent] reports it and all else no accessor returns.
func (d *Document) LegacyContent() []LegacyContent {
	if d.zero() || len(d.media.Legacy) == 0 {
		return nil
	}
	out := make([]LegacyContent, len(d.media.Legacy))
	for i, l := range d.media.Legacy {
		out[i] = LegacyContent{
			Family:       l.Family,
			Pictures:     settledPictures(l.Pictures),
			Chapters:     core.CloneChapters(l.Chapters),
			SyncedLyrics: core.CloneSyncedLyrics(l.SyncedLyrics),
			Comments:     core.TextItemsAs[Comment](l.Comments),
			Lyrics:       core.TextItemsAs[Lyrics](l.Lyrics),
		}
	}
	return out
}

// Families returns which family supplied each canonical value and whether it won.
func (d *Document) Families() []FamilyValue {
	if d.zero() {
		return nil
	}
	out := make([]FamilyValue, len(d.media.Families))
	copy(out, d.media.Families)
	for i := range out {
		out[i].Values = append([]string(nil), out[i].Values...)
	}
	return out
}

// LegacyOnlyKeys returns keys present only in a legacy container (e.g. ID3v1,
// APEv2, stray ID3). Safe auto-fix keeps those containers; dump surfaces them.
func (d *Document) LegacyOnlyKeys() []tag.Key {
	if d.zero() {
		return nil
	}
	return core.LegacyOnlyKeys(d.media.Families, d.media.Tags)
}

// HasOpaqueLegacyContent reports legacy content the tags do not show, which a legacy strip loses
// beside [Document.LegacyOnlyKeys] and the safe fix therefore keeps: what [Document.LegacyContent]
// returns but a comment's or lyric's text (pictures, chapters, synced lyrics, a description or a
// language other than the default), and what [Document.HasUncarriedLegacyContent] reports.
func (d *Document) HasOpaqueLegacyContent() bool {
	if d.zero() {
		return false
	}
	return d.media.LegacyOpaqueContent
}

// HasUncarriedLegacyContent reports legacy content no accessor returns, neither [Document.Families]
// nor [Document.LegacyContent]: a Lyrics3 block, an APEv2 item that is neither text a key takes nor
// a cover that decodes, an ID3v2 frame no reader carries whole (a rating, private data, a chapter's
// image), items or bytes a container holds past what is read, a tag chained behind a stray leading
// one, or bytes kept with it. [Document.Native] lists the blocks that hold it, under each the frames
// and items no reader takes. Where it reports none, a caller that carries what those accessors return
// loses nothing to a legacy strip.
func (d *Document) HasUncarriedLegacyContent() bool {
	if d.zero() {
		return false
	}
	return d.media.LegacyUncarried
}

// Warnings returns non-fatal parse conditions.
func (d *Document) Warnings() []Warning {
	if d.zero() {
		return nil
	}
	return core.CloneWarnings(d.media.Warnings)
}

// Native returns a deep copy of the format's native document for inspection.
// Edit via [Editor.Native].
func (d *Document) Native() NativeDoc {
	if d.zero() || d.media.Native == nil {
		return nil
	}
	return d.media.Native.Clone()
}

// Padding reports free bytes in the metadata region: a FLAC's padding blocks, an MP3, AAC,
// WAV or AIFF ID3 tag's padding, an MP4's free space, an Opus comment header's padding. Formats
// without a reporter return 0 ("not reported"). A truncated ID3 frame walk also
// reports 0 (malformed remainder, not free space); a plan may still report
// padding it will write. Uses [core.PaddingReporter] without deep-cloning Native.
func (d *Document) Padding() int64 {
	if d.zero() || d.media.Native == nil {
		return 0
	}
	if p, ok := d.media.Native.(core.PaddingReporter); ok {
		return p.PaddingBytes()
	}
	return 0
}

// Identity returns source identity for save-back change detection.
func (d *Document) Identity() Identity {
	if d.zero() {
		return Identity{}
	}
	return d.media.Identity
}

// Unmeasured reports whether the Document was parsed with [WithUnmeasuredAudio]: it is for reading,
// and the zeros of its length fields say nothing of the file.
func (d *Document) Unmeasured() bool { return !d.zero() && d.media.Unmeasured }

// Capabilities reports what the format can do under the given write options. A Document that is
// [Document.Unmeasured] is read-only: for the reason its codec gives where that cannot write the
// file either, else [waxerr.ErrUnmeasured].
func (d *Document) Capabilities(opts ...WriteOption) Capabilities {
	if d.zero() {
		return Capabilities{Format: FormatUnknown, ReadOnly: true}
	}
	codec, ok := core.ForFormat(d.media.Format)
	if !ok {
		return Capabilities{Format: d.media.Format, ReadOnly: true}
	}
	return capabilitiesOf(codec, d.media, resolveWriteOptions(opts))
}

// capabilitiesOf is what codec can do with the file m was read from, under wo.
func capabilitiesOf(codec core.Codec, m *core.Media, wo core.WriteOptions) Capabilities {
	caps := codec.Capabilities(m, wo)
	err := refuseUnmeasured(m)
	if err == nil {
		return caps
	}
	if !caps.ReadOnly {
		caps.ReadOnly = true
		caps = caps.WithReadOnlyReason(err)
	}
	return caps.WithStripOnlyReason(nil).WithTagsReadOnlyReason(nil) // each says some write is left
}

// refuseUnmeasured is why media parsed with [WithUnmeasuredAudio] is not written, transferred or
// hashed, nil for any other.
func refuseUnmeasured(m *core.Media) error {
	if m == nil || !m.Unmeasured {
		return nil
	}
	return fmt.Errorf("%w: the file was parsed for reading only, without its length; parse it again without WithUnmeasuredAudio",
		waxerr.ErrUnmeasured)
}

// Snapshot is [Document.Inspect] output: fields and properties without picture
// bytes or native document.
type Snapshot struct {
	Format       Format
	Fields       tag.Tags
	Properties   Properties
	PictureCount int
	Warnings     []Warning
}

// Inspect returns a cheap Snapshot for bulk library scans.
func (d *Document) Inspect() Snapshot {
	if d.zero() {
		return Snapshot{Format: FormatUnknown}
	}
	return Snapshot{
		Format:       d.media.Format,
		Fields:       tag.Project(d.media.Tags),
		Properties:   d.media.Properties.Clone(),
		PictureCount: len(d.media.Pictures),
		Warnings:     core.CloneWarnings(d.media.Warnings),
	}
}

// Edit returns an Editor that records mutations without altering the Document.
func (d *Document) Edit() *Editor {
	if d.zero() {
		return &Editor{doc: d}
	}
	return &Editor{
		doc:      d,
		base:     d.media,
		pictures: core.ClonePictures(d.media.Pictures),
	}
}

// settledPictures returns a fully detached copy of ps (including Data), MIME and dimensions
// reconciled with the bytes ([core.SniffStored]). Hot paths use shallow [core.ClonePictures].
func settledPictures(ps []core.Picture) []Picture {
	if ps == nil {
		return nil
	}
	out := make([]Picture, len(ps))
	for i, p := range ps {
		c := p.CloneMeta() // structural fields; Data still shared at this point
		c.Data = append([]byte(nil), p.Data...)
		core.SniffStored(&c)
		out[i] = c
	}
	return out
}

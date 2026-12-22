package core

import (
	"maps"
	"slices"

	"github.com/colespringer/waxlabel/tag"
)

// Family identifies which tag container supplied a value.
type Family uint8

const (
	FamilyUnknown Family = iota
	FamilyVorbis
	FamilyID3v2
	FamilyID3v1
	FamilyAPEv2
	_ // retired: nothing projects Lyrics3; the slot keeps the later values stable
	FamilyMP4
	FamilyRIFF
	FamilyMatroska
	FamilyAIFF
	FamilyASF
)

func (f Family) String() string {
	switch f {
	case FamilyVorbis:
		return "vorbis"
	case FamilyID3v2:
		return "id3v2"
	case FamilyID3v1:
		return "id3v1"
	case FamilyAPEv2:
		return "apev2"
	case FamilyMP4:
		return "mp4"
	case FamilyRIFF:
		return "riff"
	case FamilyMatroska:
		return "matroska"
	case FamilyAIFF:
		return "aiff"
	case FamilyASF:
		return "asf"
	default:
		return "unknown"
	}
}

// Scope is the target a value applies to (track, album, edition, chapter, attachment).
type Scope uint8

const (
	ScopeTrack Scope = iota
	ScopeAlbum
	ScopeEdition
	ScopeChapter
	ScopeAttachment
)

func (s Scope) String() string {
	switch s {
	case ScopeAlbum:
		return "album"
	case ScopeEdition:
		return "edition"
	case ScopeChapter:
		return "chapter"
	case ScopeAttachment:
		return "attachment"
	default:
		return "track"
	}
}

// FamilyValue is one family's values for a key. Selected won projection; unselected = conflict.
type FamilyValue struct {
	Key      tag.Key
	Family   Family
	Scope    Scope
	Values   []string
	Selected bool
	// Legacy: value from a non-authoritative container (ID3v1/APE, FLAC stray ID3).
	Legacy bool
	// Targeted: the values are those of one target, not the file's (a Matroska Tag naming a
	// chapter, an edition, an attachment, or tracks with no audio). They are listed here and are
	// not among the tags, whatever Selected says.
	Targeted bool
}

// NativeEntry summarizes one native metadata block for dump.
type NativeEntry struct {
	Kind string
	// Size is bytes unless Unit is set (then a count: pages, tags, chapters).
	Size int
	// Unit names non-byte Size; empty means bytes.
	Unit string
	Note string
}

// LeadingBytesEntry describes the n bytes a rewrite keeps ahead of the stream, behind any leading tag.
func LeadingBytesEntry(n int64) NativeEntry {
	return NativeEntry{Kind: "leading bytes", Size: int(n), Note: "preserved"}
}

// LeadingID3Entry describes an n-byte stray ID3v2 tag before a stream whose tags live elsewhere;
// unread is how many of its bytes could not be read, and notRead how many of its frames no reader
// carries whole.
func LeadingID3Entry(n int, unread int64, notRead int) NativeEntry {
	return NativeEntry{Kind: "ID3v2", Size: n, Note: "leading, legacy, preserved" + UnparsedNote(unread) + NotReadNote(notRead, "frame")}
}

// NotReadEntry describes, under the legacy block that holds it, a frame or item of n bytes, named
// name, that no reader takes.
func NotReadEntry(name string, n int) NativeEntry {
	return NativeEntry{Kind: "  " + name, Size: n, Note: "not read"}
}

// ChainedID3Entry describes an n-byte ID3v2 tag chained behind a stray leading one, whose legacy view
// reads that one alone.
func ChainedID3Entry(n int64) NativeEntry {
	return NativeEntry{Kind: "ID3v2", Size: int(n), Note: "leading, chained, preserved, not read"}
}

// NativeDoc is a codec's editable native document (clone + describe only).
type NativeDoc interface {
	Format() Format
	Clone() NativeDoc
	Describe() []NativeEntry
}

// PaddingReporter reports padding bytes (optional; ID3 padding is not a separate block).
type PaddingReporter interface {
	PaddingBytes() int64
}

// EssenceRefuser is a native document that may hold part of the file's audio alone (optional):
// RefuseEssence says why a digest of its essence would not stand for the file, or nil.
type EssenceRefuser interface {
	RefuseEssence() error
}

// StripRefuser is a native document whose legacy strip may be refused where its other writes are
// not (optional): RefuseStrip says why, or nil.
type StripRefuser interface {
	RefuseStrip() error
}

// LegacyContent is what one legacy container holds beside the values its family entries show.
type LegacyContent struct {
	Family           Family
	Pictures         []Picture
	Chapters         []Chapter
	SyncedLyrics     []SyncedLyrics
	Comments, Lyrics []TextItem
}

// AppendLegacy appends c to ls when it holds anything.
func AppendLegacy(ls []LegacyContent, c LegacyContent) []LegacyContent {
	if len(c.Pictures)+len(c.Chapters)+len(c.SyncedLyrics)+len(c.Comments)+len(c.Lyrics) == 0 {
		return ls
	}
	return append(ls, c)
}

// Media is the neutral parse result: canonical projection plus native base for rewrites.
type Media struct {
	Format       Format
	Properties   Properties
	Tags         tag.TagSet
	Pictures     []Picture
	Chapters     []Chapter
	SyncedLyrics []SyncedLyrics
	Comments     []TextItem // qualifiers for the COMMENT values, one-to-one ([SyncTextItems])
	Lyrics       []TextItem // qualifiers for the LYRICS values, one-to-one
	Families     []FamilyValue
	Warnings     []Warning
	Native       NativeDoc
	Identity     Identity

	// Substituted is nil where no text was read with a substitution.
	Substituted *SubstitutedText

	// LegacyOpaqueContent: legacy containers hold content the family view does not carry, what Legacy
	// holds beyond a comment's or lyric's text and what LegacyUncarried reports.
	LegacyOpaqueContent bool
	// LegacyUncarried: legacy containers hold content neither the family view nor Legacy carries.
	LegacyUncarried bool
	// Legacy holds the content of each legacy container that holds any, in file order.
	Legacy []LegacyContent

	// Unmeasured: parsed under [ParseOptions.Unmeasured]. The extent of the audio below may then run
	// past its true end, so the media is for reading only.
	Unmeasured bool

	// AudioStart/AudioEnd bound contiguous essence bytes to copy and hash.
	AudioStart int64
	AudioEnd   int64

	// AudioRanges is multi-segment essence when non-empty (Ogg, split mdat). Else use AudioStart/End.
	AudioRanges [][2]int64
}

// SubstitutedText is what a file stores where its model shows U+FFFD in place of bytes that are
// not UTF-8: every value of a key read so, and a chapter's title or the lines of a synced
// lyrics set by its index. A copy of such text holds the U+FFFD, so two files hold it alike
// only where these bytes are the same ([ProjectTransferOnto]).
type SubstitutedText struct {
	Values       map[tag.Key][]string
	Chapters     map[int]string
	SyncedLyrics map[int]string
}

// NewSubstitutedText is the record of what a parse substituted, nil where it is nothing.
func NewSubstitutedText(values map[tag.Key][]string, chapters, syncedLyrics map[int]string) *SubstitutedText {
	if len(values)+len(chapters)+len(syncedLyrics) == 0 {
		return nil
	}
	return &SubstitutedText{Values: values, Chapters: chapters, SyncedLyrics: syncedLyrics}
}

// Clone deep-copies s.
func (s *SubstitutedText) Clone() *SubstitutedText {
	if s == nil {
		return nil
	}
	c := &SubstitutedText{Chapters: maps.Clone(s.Chapters), SyncedLyrics: maps.Clone(s.SyncedLyrics)}
	if s.Values != nil {
		c.Values = make(map[tag.Key][]string, len(s.Values))
		for k, vals := range s.Values {
			c.Values[k] = slices.Clone(vals)
		}
	}
	return c
}

// EssenceRanges returns audio byte ranges to hash (AudioRanges or single extent).
func (m *Media) EssenceRanges() [][2]int64 {
	if len(m.AudioRanges) > 0 {
		return m.AudioRanges
	}
	return [][2]int64{{m.AudioStart, m.AudioEnd}}
}

// Clone deep-copies Media. Picture Data stays shared read-only.
func (m *Media) Clone() *Media {
	if m == nil {
		return nil
	}
	c := &Media{
		Format:       m.Format,
		Properties:   m.Properties.Clone(),
		Tags:         m.Tags.Clone(),
		Pictures:     ClonePictures(m.Pictures),
		Chapters:     CloneChapters(m.Chapters),
		SyncedLyrics: CloneSyncedLyrics(m.SyncedLyrics),
		Comments:     slices.Clone(m.Comments),
		Lyrics:       slices.Clone(m.Lyrics),
		Families:     cloneFamilies(m.Families),
		Warnings:     CloneWarnings(m.Warnings),
		Identity:     m.Identity,
		Substituted:  m.Substituted.Clone(),
		AudioStart:   m.AudioStart,
		AudioEnd:     m.AudioEnd,

		LegacyOpaqueContent: m.LegacyOpaqueContent,
		LegacyUncarried:     m.LegacyUncarried,
		Legacy:              cloneLegacy(m.Legacy),
		Unmeasured:          m.Unmeasured,
	}
	if m.AudioRanges != nil {
		c.AudioRanges = make([][2]int64, len(m.AudioRanges))
		copy(c.AudioRanges, m.AudioRanges)
	}
	if m.Native != nil {
		c.Native = m.Native.Clone()
	}
	return c
}

// cloneLegacy deep-copies ls as [Media.Clone] does, picture data shared.
func cloneLegacy(ls []LegacyContent) []LegacyContent {
	if ls == nil {
		return nil
	}
	out := make([]LegacyContent, len(ls))
	for i, l := range ls {
		out[i] = LegacyContent{
			Family:       l.Family,
			Pictures:     ClonePictures(l.Pictures),
			Chapters:     CloneChapters(l.Chapters),
			SyncedLyrics: CloneSyncedLyrics(l.SyncedLyrics),
			Comments:     slices.Clone(l.Comments),
			Lyrics:       slices.Clone(l.Lyrics),
		}
	}
	return out
}

func cloneFamilies(fs []FamilyValue) []FamilyValue {
	if fs == nil {
		return nil
	}
	out := make([]FamilyValue, len(fs))
	for i, f := range fs {
		f.Values = slices.Clone(f.Values)
		out[i] = f
	}
	return out
}

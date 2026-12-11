package wav

import (
	"fmt"
	"slices"
	"unicode/utf8"

	"github.com/colespringer/waxlabel/internal/core"
	"github.com/colespringer/waxlabel/internal/id3"
)

// chunk records one top-level RIFF chunk by identifier and source byte range. The data
// chunk and every ancillary chunk are kept only as ranges and copied verbatim on
// rewrite, so a large data chunk is never read into memory.
type chunk struct {
	id      [4]byte
	bodyOff int64 // source offset of the body (after the 8-byte chunk header)
	bodyLen int64 // declared body length, excluding any trailing pad byte
	// dupTag marks a duplicate tag container: a LIST/INFO after the first, or an id3 chunk
	// other than the authoritative one (the first that parses and holds frames, else the
	// first that parses). Duplicates survive a no-op but are dropped on rewrite.
	dupTag bool
	// dupContent is what a duplicate LIST/INFO holds, graded at write time against the parsed and
	// written sets so a duplicate whose values the file holds anyway is silent. A duplicate id3
	// chunk keeps its digest in dupID3 instead ([id3.PickTag], unreadable when it does not parse),
	// graded by [id3.DupGrader].
	dupContent core.DuplicateContent
	dupID3     id3.DupDigest
}

// id4 returns the chunk identifier as a string.
func (c chunk) id4() string { return string(c.id[:]) }

// infoItem is one LIST/INFO sub-chunk: its 4CC and the raw value bytes (the ZSTR
// content up to the first NUL, as stored).
type infoItem struct {
	id  [4]byte
	raw []byte
}

func (it infoItem) id4() string { return string(it.id[:]) }

// text decodes the value bytes: UTF-8 when valid (what ffmpeg and modern taggers
// write), else Latin-1 (the historical RIFF code page), so a legacy 0xE9 reads as 'é'.
func (it infoItem) text() string {
	if utf8.Valid(it.raw) {
		return string(it.raw)
	}
	r := make([]rune, len(it.raw))
	for i, c := range it.raw {
		r[i] = rune(c) // Latin-1: each byte is its own code point
	}
	return string(r)
}

// fmtChunk is the decoded "fmt " chunk: the decoder-critical geometry used for
// properties and the essence-digest configuration.
type fmtChunk struct {
	audioFormat   uint16
	channels      uint16
	sampleRate    uint32
	byteRate      uint32
	blockAlign    uint16
	bitsPerSample uint16
}

// doc is the WAV native document: every top-level chunk in order (with source ranges),
// the decoded fmt geometry, the decoded LIST/INFO items and embedded ID3v2 tag, and the
// data-chunk extent.
type doc struct {
	chunks  []chunk // every top-level chunk, in file order
	infoIdx int     // index in chunks of the LIST/INFO chunk, or -1
	id3Idx  int     // index in chunks of the "id3 " chunk, or -1
	dataIdx int     // index in chunks of the "data" chunk, or -1

	info []infoItem // decoded INFO items in order (nil if no INFO chunk)
	id3  *id3.Tag   // decoded embedded ID3v2 tag (nil if no id3 chunk)
	// infoTail is how many bytes at the end of the LIST/INFO chunk could not be read as
	// items; the write path reports their loss.
	infoTail int64

	dataOff int64 // data chunk body offset (audio essence start)
	dataLen int64 // data chunk body length (audio essence length)
	// dataTruncated records that the data chunk's declared size ran past EOF and was
	// not the 0xFFFFFFFF size-unknown sentinel: a truncated file. The walk sets it where
	// it clamps the overrun.
	dataTruncated bool
	// oversizedChunks holds non-audio chunk ids whose declared body ran past EOF and was
	// clamped, so the parser can surface a warning.
	oversizedChunks [][4]byte
	// unknownSizeChunks holds chunk ids that declared the 0xFFFFFFFF size-unknown value,
	// whose extent was therefore taken as the rest of the file.
	unknownSizeChunks [][4]byte

	// trailingOff/trailingLen capture leftover bytes inside the RIFF chunk after
	// the last well-formed chunk (rare: a corrupt region), preserved verbatim and
	// counted in the RIFF size.
	trailingOff int64
	trailingLen int64
	// trailingID3v1 records that the walk stopped on a recognized ID3v1 trailer rather than
	// on corruption, so the preserved region is named for what it is.
	trailingID3v1 bool
	// outerOff/outerLen capture bytes after the RIFF chunk, outside the declared RIFF
	// size (a tacked-on ID3v1, say). Preserved verbatim and kept outside the recomputed
	// RIFF size so a strict reader does not misparse them.
	outerOff int64
	outerLen int64

	fmtCfg fmtChunk
	// factSamples is the "fact" chunk's dwSampleLength (sample frames per channel), the
	// only trustworthy length for a compressed payload whose fmt byte rate is nominal or
	// zero.
	factSamples uint64
	hasFact     bool
	track       core.AudioTrack
	size        int64

	// form is the container's header id: "RIFF", or "RF64"/"BW64" for the 64-bit
	// extension. A rewrite keeps the form it was given. ds64 holds the extension's
	// decoded sizes (nil for plain RIFF).
	form [4]byte
	ds64 *ds64

	// ahead is the stray leading ID3v2 tag ahead of the RIFF form, which every offset above counts
	// from.
	ahead id3.StrayAhead
}

// isRF64 reports whether the container uses the 64-bit RIFF extension, whose sizes
// live in the ds64 chunk rather than the 32-bit chunk headers.
func (d *doc) isRF64() bool { return d.ds64 != nil }

// containerName is the subformat label reported in Properties.Container: "WAV" for a
// plain RIFF container, and the header id itself ("RF64" or "BW64") otherwise.
func (d *doc) containerName() string {
	if id := d.headerID(); id != "RIFF" {
		return id
	}
	return "WAV"
}

func (d *doc) Format() core.Format { return core.FormatWAV }

// PaddingBytes is the padding inside the id3 chunk's tag, which a rewrite keeps while the frames
// fit and no option sizes.
func (d *doc) PaddingBytes() int64 { return id3.FrontTagPadding(d.id3) }

// id3ChunkLen is the body length of the chunk the tag was read from, 0 with no such chunk.
func (d *doc) id3ChunkLen() int64 {
	if d.id3Idx < 0 {
		return 0
	}
	return d.chunks[d.id3Idx].bodyLen
}

// Clone deep-copies the document so Document accessors stay detached.
func (d *doc) Clone() core.NativeDoc {
	c := *d
	c.chunks = slices.Clone(d.chunks)
	// A duplicate id3 chunk's digest is never modified, so the copies share it.
	for i, ch := range c.chunks {
		c.chunks[i].dupContent.Tags = ch.dupContent.Tags.Clone()
	}
	c.info = slices.Clone(d.info)
	c.ds64 = d.ds64.clone()
	c.ahead = d.ahead.Clone()
	if d.id3 != nil {
		c.id3 = d.id3.Clone()
	}
	return &c
}

// StrayAhead is the stray leading tag ahead of the RIFF form ([id3.FrontedDoc]).
func (d *doc) StrayAhead() *id3.StrayAhead { return &d.ahead }

// CopyRefusal is nil: the RIFF form is always written as the file holds it ([id3.FrontedDoc]).
func (d *doc) CopyRefusal() error { return nil }

// Describe summarizes the native chunk structure for the dump/native views, a stray leading tag
// first.
func (d *doc) Describe() []core.NativeEntry {
	out := d.ahead.Entries()
	for i, ch := range d.chunks {
		switch i {
		case d.infoIdx:
			// Name the unreadable tail, which explains an item count short of the chunk size.
			note := fmt.Sprintf("%d items", len(d.info)) + core.UnparsedNote(d.infoTail)
			out = append(out, core.NativeEntry{
				Kind: "LIST/INFO", Size: int(ch.bodyLen), Note: note,
			})
			for _, it := range d.info {
				out = append(out, core.NativeEntry{Kind: "  " + it.id4(), Size: len(it.raw)})
			}
		case d.id3Idx:
			note := "0 frames"
			var frames []id3.Frame
			if d.id3 != nil {
				frames = d.id3.Frames()
				note = fmt.Sprintf("ID3v2.%d, ", d.id3.SrcVersion()) + id3.FramesNote(d.id3)
			}
			out = append(out, core.NativeEntry{Kind: "id3 chunk", Size: int(ch.bodyLen), Note: note})
			// List the frames as MP3 and AAC do, so the technical-description denylist can
			// identify a COMM here as well as one inside an MP3.
			for _, f := range frames {
				out = append(out, core.NativeEntry{Kind: "  " + f.ID, Size: len(f.Body), Note: id3.FrameNote(f)})
			}
		case d.dataIdx:
			out = append(out, core.NativeEntry{Kind: "data", Size: int(ch.bodyLen), Note: d.track.Codec})
		default:
			out = append(out, core.NativeEntry{Kind: ch.id4(), Size: int(ch.bodyLen), Note: "preserved"})
		}
	}
	return out
}

// trailingWhat names the in-container trailing region for the parse warning, or "" when the
// walk could not tell what the bytes are.
func (d *doc) trailingWhat() string {
	if d.trailingID3v1 {
		return core.TrailingID3v1What
	}
	return ""
}

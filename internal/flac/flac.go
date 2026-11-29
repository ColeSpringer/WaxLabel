package flac

import (
	"bytes"
	"encoding/binary"
	"time"

	"github.com/colespringer/waxlabel/internal/core"
	"github.com/colespringer/waxlabel/internal/vorbis"
)

// Codec implements [core.Codec] for FLAC.
type Codec struct{}

// New returns a FLAC codec.
func New() Codec { return Codec{} }

func init() { core.Register(New()) }

func (Codec) Format() core.Format { return core.FormatFLAC }

// SkipsLeadingID3 is true: FLAC tolerates a stray leading ID3v2 tag.
func (Codec) SkipsLeadingID3() bool { return true }
func (Codec) Extensions() []string  { return []string{".flac"} }

// Sniff matches "fLaC" at offset 0. A leading ID3v2 has no "fLaC" there; DetectLeading
// peeks past ID3 to the inner marker. Does not claim ID3 prefixes (shared with MP3).
func (Codec) Sniff(header []byte) bool {
	return len(header) >= 4 && string(header[:4]) == string(flacMagic)
}

// Resync finds the first "fLaC" in window followed by a STREAMINFO block header, the block the
// parser requires first ([core.Resyncer]).
func (Codec) Resync(window []byte) (int, bool) {
	for i := 0; ; i++ {
		j := bytes.Index(window[i:], flacMagic)
		if j < 0 {
			return 0, false
		}
		i += j
		if b := window[i:]; len(b) >= 8 && b[4]&0x7F == blkStreamInfo &&
			int(b[5])<<16|int(b[6])<<8|int(b[7]) >= streamInfoLen {
			return i, true
		}
	}
}

// Capabilities: tags as Vorbis comments, art as PICTURE blocks, both fully writable.
// Chapters use CHAPTERxxx (start+title); CUESHEET is preserved opaque, not projected.
func (Codec) Capabilities(_ *core.Media, opts core.WriteOptions) core.Capabilities {
	fields := core.Capability{
		Read: core.AccessFull, Write: core.AccessFull,
		Representation: "Vorbis comment", Fidelity: "lossless",
		Constraints: []string{vorbis.CommentCountConstraint()},
	}
	pictures := core.Capability{
		Read: core.AccessFull, Write: core.AccessFull,
		Representation: "FLAC PICTURE block", Fidelity: "lossless",
		PictureGeometry: true,
	}
	chapters := core.Capability{
		Read: core.AccessFull, Write: core.AccessFull,
		Representation:  "VorbisComment CHAPTERxxx",
		Fidelity:        "start and title stored",
		MaxItems:        vorbis.MaxChapters, // CHAPTERxxx is a 3-digit namespace
		Constraints:     []string{"CHAPTERxxx stores start and title only; a CUESHEET is preserved opaque but not read"},
		ChapterLoss:     core.ChapterLossStartTitleOnly,
		ChapterTimeUnit: time.Millisecond, // CHAPTERxxx=HH:MM:SS.mmm
		ChapterTimeMax:  vorbis.MaxChapterTime,
	}
	pictures = core.WithPictureSizeLimit(pictures, vorbis.PictureBlockTooLarge)
	// Metadata rewrite every edit: padding both grows and shrinks.
	return core.NewCapabilities(core.FormatFLAC, false, fields, pictures, chapters, core.AccessFull, nil).
		WithSyncedLyrics(vorbis.SyncedLyricsCapability()).
		WithFieldClassifier(vorbis.TransferClassifier).
		WithValueSizeLimit(vorbis.MaxBlockBody, vorbis.BlockStore)
}

// EssenceExtent: versioned name plus STREAMINFO config mixed ahead of audio frames.
// v2 excludes trailing junk found by the frame-tail walk (v1 hashed it as audio);
// AudioDigest requires a new name for that refinement. The walk's window stops at
// 4 MiB and its scan of a zero run at the allocation limit, so exclusion is
// deterministic for a given file and limit.
func (Codec) EssenceExtent(m *core.Media) (string, []byte) {
	t := m.Properties.First()
	var b [16]byte
	binary.BigEndian.PutUint32(b[0:4], uint32(t.SampleRate))
	binary.BigEndian.PutUint32(b[4:8], uint32(t.Channels))
	binary.BigEndian.PutUint32(b[8:12], uint32(t.BitsPerSample))
	b[12] = byte(t.MinBlockSize >> 8)
	b[13] = byte(t.MinBlockSize)
	b[14] = byte(t.MaxBlockSize >> 8)
	b[15] = byte(t.MaxBlockSize)
	return "flac-frames-v2", b[:]
}

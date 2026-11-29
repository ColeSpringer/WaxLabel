package mp3

import (
	"context"
	"encoding/binary"
	"time"

	"github.com/colespringer/waxlabel/internal/core"
	"github.com/colespringer/waxlabel/internal/id3"
)

// Codec implements core.Codec for MP3.
type Codec struct{}

// New returns an MP3 codec.
func New() Codec { return Codec{} }

func init() { core.Register(New()) }

func (Codec) Format() core.Format { return core.FormatMP3 }

// SkipsLeadingID3 is true: leading ID3v2 is the native tag container.
func (Codec) SkipsLeadingID3() bool { return true }

// Extensions includes ".mpga" (same MPEG audio under another name).
func (Codec) Extensions() []string { return []string{".mp3", ".mpga"} }

// Sniff: leading ID3v2 or bare MPEG frame. Parser peeks past ID3 (shared with FLAC).
func (Codec) Sniff(header []byte) bool {
	if len(header) >= 3 && header[0] == 'I' && header[1] == 'D' && header[2] == '3' {
		return true
	}
	if _, ok := decodeHeader(header); ok {
		return true
	}
	return false
}

// Resync finds the first frame in window confirmed by a second agreeing frame at its computed
// length inside window ([core.Resyncer]). Unlike the parser's scan, a lone header confirms nothing.
func (Codec) Resync(window []byte) (int, bool) {
	i, _, ok := firstFrame(window, nextFrameConfirms)
	return i, ok
}

// UnitLen is the length of the frame window opens with ([core.Chainer]); a free-format frame
// states none.
func (Codec) UnitLen(window []byte) (int, bool) {
	info, ok := decodeHeader(window)
	n := frameLength(info)
	return n, ok && n > 0
}

// Fits reports whether a frame of the stream prev opens with, of its version, layer and sample
// rate, could be n bytes long at some bitrate, padded or not ([core.UnitFitter]).
func (Codec) Fits(prev []byte, n int) bool {
	if len(prev) < 4 {
		return false
	}
	h := [4]byte{prev[0], prev[1], prev[2], prev[3]}
	for rate := byte(1); rate < 15; rate++ {
		for pad := range byte(2) {
			h[2] = rate<<4 | prev[2]&0x0C | pad<<1 | prev[2]&0x01
			if info, ok := decodeHeader(h[:]); ok && frameLength(info) == n {
				return true
			}
		}
	}
	return false
}

// SameStream reports whether the frames a and b open with agree on version, layer and sample rate
// ([core.Chainer]).
func (Codec) SameStream(a, b []byte) bool {
	f, okA := decodeHeader(a)
	h, okB := decodeHeader(b)
	return okA && okB && sameStream(f, h)
}

// Parse reads metadata from src into a Media.
func (c Codec) Parse(ctx context.Context, src core.ReaderAtSized, opts core.ParseOptions) (*core.Media, error) {
	return parse(ctx, src, opts)
}

// Capabilities: ID3v2 tags/art (version preserved). Trailing legacy tags surfaced
// only. Media bound so ORIGINALDATE fidelity matches the file's write version.
func (Codec) Capabilities(m *core.Media, opts core.WriteOptions) core.Capabilities {
	fields := core.Capability{
		Read: core.AccessFull, Write: core.AccessFull,
		Representation: "ID3v2 frame", Fidelity: "lossless",
	}
	pictures := core.Capability{
		Read: core.AccessFull, Write: core.AccessFull,
		Representation: "APIC frame", Fidelity: "lossless",
	}
	chapters := core.Capability{
		Read: core.AccessFull, Write: core.AccessFull,
		Representation:  "ID3v2 CHAP/CTOC frames",
		Fidelity:        "start, end, and title stored; per-chapter language and hidden/disabled flags dropped",
		Constraints:     []string{"chapter start/end limited to a 32-bit millisecond field (~49.7 days)"},
		MaxItems:        255, // the CTOC entry count is a single byte
		ChapterLoss:     core.ChapterLossLangFlags,
		ChapterTimeUnit: time.Millisecond, // CHAP counts milliseconds
		ChapterTimeMax:  id3.ChapterTimeMax,
	}
	// MP3's front ID3 tag is the authoritative tag store, so numeric genre and v2.3
	// original-date reductions follow the shared ID3 capability rules.
	version := id3.WriteVersionFor(m, core.FormatMP3)
	perField := id3.PerFieldCapabilities(version, opts.NumericGenre, true)
	// ID3 front-tag padding is only partly controllable (ReuseOrTarget): a fit-in-place
	// edit reuses the region's leftover, capped at the policy's Max.
	// ReadOnly from the same refusal Plan meets on every rewrite.
	var refusal error
	if m != nil {
		if d, ok := m.Native.(*doc); ok && d != nil {
			refusal = id3.CheckRewrite(d.id3, d.moved)
		}
	}
	return core.NewCapabilities(core.FormatMP3, refusal != nil, fields, pictures, chapters, core.AccessPartial, perField).
		WithSyncedLyrics(id3.SyncedLyricsCapability()).
		WithTextQualifiers(core.TextLossNone, id3.DefaultLanguage).
		WithRenderedFields(id3.TransferRendering(version, id3.WriteOptsOf(opts))).
		WithReadOnlyReason(refusal)
}

// ID3Tag returns the parsed front ID3 tag, or nil when the file has none.
func (d *doc) ID3Tag() *id3.Tag { return d.id3 }

// EssenceExtent: versioned name plus first frame header with rate/channels.
func (Codec) EssenceExtent(m *core.Media) (string, []byte) {
	var cfg [12]byte
	if d, ok := m.Native.(*doc); ok {
		copy(cfg[0:4], d.firstHeader[:])
		binary.BigEndian.PutUint32(cfg[4:8], uint32(d.track.SampleRate))
		binary.BigEndian.PutUint32(cfg[8:12], uint32(d.track.Channels))
	}
	return "mp3-frames-v2", cfg[:]
}

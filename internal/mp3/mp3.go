package mp3

import (
	"context"
	"encoding/binary"
	"time"

	"github.com/colespringer/waxlabel/internal/core"
	"github.com/colespringer/waxlabel/internal/id3"
	"github.com/colespringer/waxlabel/internal/tail"
)

// Codec implements core.Codec for MP3.
type Codec struct{}

// New returns an MP3 codec.
func New() Codec { return Codec{} }

func init() { core.Register(New()) }

func (Codec) Format() core.Format { return core.FormatMP3 }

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
// length inside window ([core.Resyncer]): a free-format frame's length is the one the headers of its
// stream in window show, three of them at least ([freeHeads.length]), where it can open a stream
// of that length ([opensWith]). Unlike the parser's scan, a lone header confirms nothing.
func (Codec) Resync(window []byte) (int, bool) {
	var lists freeLists
	i, _, ok := firstFrame(window, 0, func(w []byte, i int, info mpegInfo) bool {
		if info.frameBitrate == 0 {
			if !opensFree(w[i:], info) {
				return false
			}
			if info.freeLen, _, _ = lists.of(info, i).length(w, i, info, false, true); !opensWith(w[i:], info, info.freeLen) {
				return false
			}
		}
		return nextFrameConfirms(w, i, info)
	})
	return i, ok
}

// UnitLen is the length of the frame window opens with ([core.Chainer]); a free-format frame is of
// the length the headers of its stream in window show ([freeLength]), none where they show none.
// A window shorter than the frame's span ([Codec.UnitSpan]) runs to the end of its range
// ([core.UnitSpanner]), where two frames that end it show their length.
func (Codec) UnitLen(window []byte) (int, bool) {
	info, ok := decodeHeader(window)
	if ok && info.frameBitrate == 0 {
		info.freeLen = freeLength(window, len(window) < freeSpan(info))
	}
	n := frameLength(info)
	return n, ok && n > 0
}

// UnitSpan is how many bytes of the frame head opens with [Codec.UnitLen] and [Codec.Fits] read
// ([core.UnitSpanner]): its header, and where it states no bitrate and can open a stream
// ([opensFree]), as many as show the length of its stream's frames ([freeSpan]).
func (Codec) UnitSpan(head []byte) int {
	if h, ok := decodeHeader(head); ok && h.frameBitrate == 0 && h.layer == 3 {
		return freeSpan(h)
	}
	return 4
}

// Fits reports whether a frame of the stream prev opens with, of its version, layer and sample
// rate, could be n bytes long at some bitrate, padded or not; where prev states no bitrate, at the
// length the headers of its stream in prev show, padded or not, read as [Codec.UnitLen] reads it
// ([core.UnitFitter]).
func (Codec) Fits(prev []byte, n int) bool {
	f, ok := decodeHeader(prev)
	switch {
	case !ok:
		return false
	case f.frameBitrate == 0:
		free := freeLength(prev, len(prev) < freeSpan(f))
		return free > 0 && (n == free || n == free+slot(f.layer))
	}
	h := f.header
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

// LongestUnit is the length of the longest frame the stream of the frame window opens with can hold
// ([core.InsideOpener]), padded: of its version, layer and sample rate at the highest bitrate they
// allow, or, where it states none, of its stream's length ([freeLength]). It is 0 for Layer I: no
// station sends it, and its header is what small negative numbers and near-white pixels spell.
func (Codec) LongestUnit(window []byte) int {
	h, ok := decodeHeader(window)
	switch {
	case !ok || h.layer == 1:
		return 0
	case h.frameBitrate == 0:
		h.freeLen = freeLength(window, len(window) < freeSpan(h))
	default:
		h.frameBitrate = bitrateTable[bitrateGroup(h.version)][h.layer-1][14] * 1000
	}
	h.header[2] |= 2
	return frameLength(h)
}

// EndsUnits reports whether rest, the last bytes of the stream window opens with, are its frames to
// their end ([core.InsideOpener]): free-format ones, whose length too few headers follow to show, are
// of the length the stream's first frames show.
func (Codec) EndsUnits(window, rest []byte) bool {
	h, ok := decodeHeader(window)
	if !ok {
		return false
	}
	h.freeLen = freeLength(window, len(window) < freeSpan(h))
	for len(rest) >= 4 {
		f, ok := h.frame(rest)
		n := frameLength(f)
		if !ok || n == 0 {
			return false
		}
		if n >= len(rest) {
			return true
		}
		rest = rest[n:]
	}
	return opensHeader(rest, h)
}

// StreamEnd is where the stream of src from from ends, ahead of the tags behind it
// ([core.InsideOpener]).
func (Codec) StreamEnd(src core.ReaderAtSized, from, limit int64) (int64, error) {
	return tail.Peeled(src, src.Size(), from, limit)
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
			refusal = id3.CheckRewrite(d.id3)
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

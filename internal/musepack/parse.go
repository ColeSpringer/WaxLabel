package musepack

import (
	"cmp"
	"context"
	"fmt"
	"slices"

	"github.com/colespringer/waxlabel/internal/bits"
	"github.com/colespringer/waxlabel/internal/core"
	"github.com/colespringer/waxlabel/internal/id3"
	"github.com/colespringer/waxlabel/internal/tail"
	"github.com/colespringer/waxlabel/waxerr"
)

// headerWindow bounds the leading read for the stream header. SV7 is 24 bytes;
// SV8 SH is small but seek-table/encoder-info may precede it.
const headerWindow = 8192

// parse reads geometry from the stream header, tags from the APE tag that is the store, and
// legacy containers (leading ID3v2, trailing ID3v1) into the family view. An SV8 stream ends with
// its SE packet and plays the frames its audio packets hold up to its header's count
// ([sv8Played]), but where its seek offset points at its seek table: an encoder able to seek back
// to write that offset wrote the true count and every frame of it. An SV7 stream says nowhere where
// its audio ends: its frames are walked up to its tags ([sv7Frames]), the length of one whose header
// counts none, and, less the synthesis delay alone, of one holding fewer than it counts: cut short,
// or counted by mppenc's placeholder. Either cut short warns.
func parse(ctx context.Context, src core.ReaderAtSized, opts core.ParseOptions) (*core.Media, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	size := src.Size()
	limit := opts.Limits.MaxAllocBytes
	d := &doc{}

	// Optional leading ID3v2 (some SV7 encoders); preserved, never authoritative.
	stray, streamAt, warnings, err := id3.ReadFrontStray(src, size, limit, opts.Limits.MaxElements, Codec{}, "Musepack", opts.Leading, tail.Behind())
	if err != nil {
		return nil, err
	}
	d.stray, d.streamAt = stray, streamAt

	head, err := bits.ReadSlice(src, d.streamAt, min(size-d.streamAt, headerWindow), limit)
	if fatal := bits.Fatal(err); fatal != nil {
		return nil, fatal
	}
	if err != nil {
		return nil, fmt.Errorf("%w: Musepack file shorter than its stream header", waxerr.ErrInvalidData)
	}
	h, err := parseHeader(head)
	if err != nil {
		return nil, err
	}
	d.header = h

	// The tags start past the stream header. An SV8 stream's packet walk places its end and its
	// chapters and counts its samples: the walk over the file, which is asked first, not over a layout
	// a rewrite leaves. One where the stream would read as holding no audio, as the file's does not,
	// would not read back.
	total, trim, cut := h.totalSamples, h.trim, false
	var end tail.AudioEnd
	packets, walked := walk{end: -1, chapters: -1, capAt: -1, last: -1}, false
	if h.streamVersion == 8 {
		end = func(src core.ReaderAtSized, boundary int64) (int64, error) {
			w, err := walkPackets(ctx, src, d.streamAt, boundary, limit, opts.Limits.MaxElements)
			if err != nil {
				return 0, err
			}
			n := h.totalSamples
			if !w.whole && !w.capped {
				if n, err = sv8Played(ctx, src, h, w, limit); err != nil {
					return 0, err
				}
			}
			switch {
			case !walked:
				packets, total, walked = w, n, true
			case n == 0 && !w.cut && (total > 0 || packets.cut):
				return 0, fmt.Errorf("%w: the Musepack stream would hold no audio frames", waxerr.ErrInvalidData)
			}
			return w.end, nil
		}
	}
	if d.trailer, err = tail.ScanTrailer(src, size, d.streamAt, d.streamAt+h.headerLen, limit, opts.Limits.MaxElements, end); err != nil {
		return nil, err
	}
	warnings = append(warnings, d.trailer.Warnings("after the Musepack stream")...)

	// Chapter packets sit inside the stream, before the trailer; a cap the walk meets past it, in a
	// tag found there, leaves none unread.
	if d.chapterStore() {
		if packets.capAt >= 0 && packets.capAt < d.trailer.Start {
			warnings = core.Warn(warnings, core.WarnElementCap,
				"the stream has more packets than the element limit allows; no chapters are read")
		}
		if at := packets.chapters; at >= 0 && at <= d.trailer.Start {
			var chapterWarnings []core.Warning
			d.chapters, d.ctEnd, chapterWarnings, err = readChapters(src, at, d.trailer.Start, h.sampleRate, limit, opts.Limits.MaxElements)
			if err != nil {
				return nil, err
			}
			d.ctStart = at
			warnings = append(warnings, chapterWarnings...)
		}
	}

	media := &core.Media{Format: core.FormatMusepack, Native: d, Chapters: d.chapters}
	projected, audioLen, read := d.trailer.Project(media, stray, d.streamAt, opts.Limits.MaxElements)
	d.strayRead = read
	warnings = append(warnings, projected...)

	switch {
	case h.streamVersion != 7:
	case opts.Unmeasured:
		// Where the header counts nothing, a first frame shows there is audio.
		if total == 0 || h.placeholder {
			frames, err := sv7Frames(ctx, src, d.streamAt, d.trailer.Start, 1, limit)
			if err != nil {
				return nil, err
			}
			total = uint64(frames) * frameSamples
		}
	default:
		counted := total / frameSamples
		frames, err := sv7Frames(ctx, src, d.streamAt, d.trailer.Start, int64(counted), limit)
		if err != nil {
			return nil, err
		}
		if held := uint64(frames) * frameSamples; counted == 0 || held < total {
			total = held
			// The reference decoder stops short of the last frame the header's trim is for.
			if counted > 0 {
				trim = synthDelay
			}
			if cut = counted > 0 && !h.placeholder; cut {
				warnings = core.Warn(warnings, core.WarnTruncatedAudio, fmt.Sprintf(
					"the Musepack SV7 header counts %d frames, but the stream holds %d; file may be truncated", counted, frames))
			}
		}
	}
	if packets.cut {
		cut = true
		msg := "the Musepack SV8 stream ends without its stream-end packet; file may be truncated"
		if total < h.totalSamples {
			msg = fmt.Sprintf("the Musepack SV8 header counts %d samples, but the stream holds %d; file may be truncated", h.totalSamples, total)
		}
		warnings = core.Warn(warnings, core.WarnTruncatedAudio, msg)
	}
	d.track = buildTrack(h, total-min(total, trim), audioLen)
	media.Properties = core.Properties{Container: "Musepack", Tracks: []core.AudioTrack{d.track}}
	if d.track.TotalSamples == 0 && !cut && d.trailer.Start > d.streamAt {
		msg := "the Musepack header declares no samples; the file may not be audio"
		if h.totalSamples > 0 {
			msg = "the Musepack stream holds no audio frames; the file may not be audio"
		}
		warnings = core.Warn(warnings, core.WarnNoAudioFrames, msg)
	}

	if w, ok := d.stray.Warning(cmp.Or(d.trailer.RewriteRefusal(), d.trailer.StripRefusal())); ok {
		warnings = slices.Insert(warnings, 0, w)
	}
	media.Warnings = warnings
	if err := core.SetIdentity(src, media); err != nil {
		return nil, err
	}
	core.SyncTextItems(media)
	return media, nil
}

// buildTrack from the decoded header, total samples long, the bitrate from the audioLen essence bytes.
func buildTrack(h header, total uint64, audioLen int64) core.AudioTrack {
	// Raw name carries stream version; CanonicalCodec folds to "Musepack" and
	// keeps SV7/SV8 as profile detail (same pattern as MPEG layer spellings).
	t := core.AudioTrack{
		Codec:        fmt.Sprintf("Musepack SV%d", h.streamVersion),
		SampleRate:   h.sampleRate,
		Channels:     h.channels,
		TotalSamples: total,
	}
	t.Duration = core.SamplesToDuration(t.TotalSamples, t.SampleRate)
	t.Bitrate = core.AverageBitrate(audioLen, t.Duration.Seconds())
	return t
}

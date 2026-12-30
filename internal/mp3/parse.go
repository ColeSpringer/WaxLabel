package mp3

import (
	"context"
	"fmt"

	"github.com/colespringer/waxlabel/internal/bits"
	"github.com/colespringer/waxlabel/internal/core"
	"github.com/colespringer/waxlabel/internal/id3"
	"github.com/colespringer/waxlabel/internal/tail"
	"github.com/colespringer/waxlabel/tag"
)

// scanWindow bounds the search past the stream start for the first MPEG frame
// and its VBR header.
const scanWindow = 64 << 10

// parse reads MP3 metadata: front ID3v2 (authoritative), audio geometry from the first frame, and
// the tail after the audio, whose tags are legacy (preserved, surfaced, warned).
func parse(ctx context.Context, src core.ReaderAtSized, opts core.ParseOptions) (*core.Media, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	size := src.Size()
	limit := opts.Limits.MaxAllocBytes
	d := &doc{}

	// Front ID3v2 tags, the one kept and its duplicates, and the stream behind them: where they end
	// when what opens there sniffs as MP3 (a frame header on its own), else at the first frame a
	// second one confirms in the resync window from there, else at the first frame [lenientStart]
	// accepts in the scanWindow bytes from their end, short of the tags at the end of the file; with
	// none, nowhere.
	front, warnings, err := id3.ReadFrontAll(src, size, limit, opts.Limits.MaxElements, opts.Leading)
	if err != nil {
		return nil, err
	}
	d.id3, d.id3Off, d.id3Len, d.dups, d.frontEnd = front.Tag, front.Off, front.Len, front.Dups, front.End
	lenient := false // the start is the one lenientStart found
	at, stream, leading, err := id3.StreamBehindFront(src, front, Codec{}, "MPEG frame", func(from int64) (at int64, ok bool, err error) {
		at, ok, err = lenientStart(src, from, limit, opts.Limits.MaxElements)
		lenient = ok
		return at, ok, err
	})
	if err != nil {
		return nil, err
	}
	d.firstFrameOff = at
	if d.inFrame, err = id3.MovedOnRewrite(src, front, Codec{}); err != nil {
		return nil, err
	}
	if d.bare, err = id3.OpensWithoutFront(src, front, Codec{}, at, opts.Limits); err != nil {
		return nil, err
	}

	// No tag starts inside the first frame, whose length the stream gives where it states no bitrate.
	floor := d.firstFrameOff
	if stream {
		rest := size - d.firstFrameOff
		head, err := bits.ReadSlice(src, d.firstFrameOff, min(rest, 4), limit)
		if err != nil {
			return nil, err
		}
		if h, ok := decodeHeader(head); ok {
			if h.frameBitrate == 0 {
				if head, err = bits.ReadSlice(src, d.firstFrameOff, min(rest, int64(freeSpan(h))), limit); err != nil {
					return nil, err
				}
				h.freeLen = freeLength(head, int64(len(head)) == rest)
			}
			floor += max(int64(frameLength(h)), 4)
		}
	}

	// The first frame found before the tags gives the audio properties and, with the tags peeled,
	// where the audio ends. Asked again without the tags, the end sees the file as a strip leaves it,
	// so it reads its window from the source it is given; what the last asking found stands.
	var info mpegInfo
	var end measure
	found := false
	frameAt := int64(0)                          // where the first frame opens
	first, peeled := measure{end: -1}, int64(-1) // the first measure, over the file, and where its tags begin
	var view core.ReaderAtSized                  // what the last asking measured: the file, or it without its tags
	d.layout, err = tail.ScanLegacy(src, size, d.firstFrameOff, floor, limit, opts.Limits.MaxElements, func(in core.ReaderAtSized, boundary int64) (int64, error) {
		info, end, found, view = mpegInfo{}, measure{}, false, in
		if !stream {
			return -1, nil
		}
		window, err := bits.ReadSlice(in, d.firstFrameOff, min(boundary-d.firstFrameOff, scanWindow), limit)
		if err != nil {
			// The bytes exist; surface the failed read rather than report no audio.
			return 0, err
		}
		i, f, ok := parseMPEG(window, d.firstFrameOff+int64(len(window)) == boundary)
		if !ok {
			return -1, nil
		}
		info, found = f, true
		frameAt = d.firstFrameOff + int64(i)
		end, err = audioEnd(ctx, in, f, frameAt, boundary, opts.Limits)
		if peeled < 0 {
			first, peeled = end, boundary
		}
		return end.end, err
	}, nil) // the measured end lies past the tags between joined streams
	if err != nil {
		return nil, err
	}
	if lenient && !found {
		// The scan above, reading on to the tags it peels, finds no audio at the frame lenientStart
		// took, so that frame starts nothing and no gap sits before it; the tags stay as scanned.
		d.firstFrameOff, leading = d.frontEnd, nil
	}
	warnings = append(warnings, leading...)

	// The ID3v2 projection comes first, as the tail's legacy family entries sit behind its values,
	// flagged as conflicts when they disagree; what they cannot carry is opaque ([tail.Layout.Opaque]),
	// and what no accessor returns uncarried ([tail.Layout.Uncarried]), so the safe fix keeps it and
	// dump surfaces it.
	media := &core.Media{Format: core.FormatMP3, Native: d, Tags: tag.NewTagSet()}
	var proj id3.Projection
	if d.id3 != nil {
		proj = id3.Project(d.id3)
		media.Tags, media.Pictures, media.Chapters = proj.Tags, proj.Pictures, proj.Chapters
		media.Substituted = core.NewSubstitutedText(proj.Substituted, nil, nil)
		media.SyncedLyrics, media.Families = proj.SyncedLyrics, proj.Families
		media.Comments, media.Lyrics = proj.Comments, proj.Lyrics
	}
	ws, audioBytes := d.layout.Project(media, d.firstFrameOff, "after the MPEG stream")
	warnings = append(warnings, ws...)
	if found {
		d.firstHeader = info.header
		// A header's byte count past the tags by a frame or more is a truncation, and so is a byte
		// count or a frame that claims audio past a tag found before them, where the audio ends, unless
		// the stream goes on after the tag. Where frames follow the tag, the measure over the file
		// itself, the tag's bytes inside the stream, says how far a byte count runs past the file.
		// Without a byte count that covers a frame, a frame count shows one only where the bytes of
		// the audio, the header's frame among them, give the frames it counts an average bitrate
		// below 8 kbps (incl. 0).
		var counted streams
		counted.add(info.stated(audioBytes), info, info.sampleRate)
		tagged := d.layout.Start < peeled
		on := tagged && end.end > d.layout.Start
		past, n := end.past, end.past
		switch {
		case on && end.last >= d.layout.Start:
			past, n = first.past, first.past
		case tagged && end.end < 0:
			n = end.counted - d.layout.Start
		}
		fewer := info.byteCount() == 0 && info.vbrFrames > 0 && counted.average(info.sampleRate) < 8000
		// The streams of the file are measured each alone and added up. A frame count the first
		// header states stands for the whole file where the header is vouched for
		// ([mpegInfo.vouched]) and nothing shows the stream going on past its byte count or the file
		// holding fewer frames. Where it goes on, the streams are measured as far as their headers lead
		// ([hopStreams]): each by what its header states, once that is vouched for and its byte count
		// ends where the next file opens. The frames of a stream that is not borne out so, of one cut
		// short, and of the first one where no header counts them, are counted, reading them, a header
		// among them opening a stream of its own ([walkMPEGFrames]). [core.Properties.Duration] states
		// what this does not see.
		var sum streams
		from := int64(-1) // where the frames are counted from, as view places it
		tags := end.tags  // the ID3 tags between the streams: those the measure met, or all, once every joint is passed
		gap := end.gap    // and the bytes of no frame the streams go on past
		untold := false   // whether the last stream's header counts past the audio takes a hop to it to tell
		switch {
		case info.vbrFrames > 0 && info.vouched && !end.joined && past <= 0 && !fewer:
			// The header's own frame is no audio: counted in, its bytes would raise the bitrate.
			sum.add(info.stated(max(audioBytes-int64(frameLength(info)), 0)), info, info.sampleRate)
		case opts.Unmeasured:
			// Only the frames, or the headers of the streams joined behind the first, measure these and
			// count the tags between them.
			tags, untold = 0, info.vbrFrames > 0 && end.joined
		case info.vbrFrames > 0 && end.joined:
			var short int64
			if sum, from, short, err = hopStreams(ctx, view, info, frameAt, d.firstFrameOff+audioBytes, opts.Limits); err != nil {
				return nil, err
			}
			if past <= 0 {
				past, n = short, short
			}
			tags = sum.tags
		default:
			from = frameAt
		}
		if from >= 0 {
			// The essence is view's bytes from the stream's start, so from is that far into it.
			walked, err := walkMPEGFrames(ctx, src, info, rangesFrom(d.layout.Essence(frameAt), from-frameAt), opts.Limits)
			if err != nil {
				return nil, err
			}
			sum = sum.plus(walked)
			tags, gap = sum.tags, sum.gap
		}
		if gap > 0 {
			warnings = core.Warn(warnings, core.WarnTrailingBytes, fmt.Sprintf(
				"%d byte(s) between the MPEG frames belong to no frame, a tag or a torn frame perhaps, and the frames go on past them, so they stay in the audio essence; preserved verbatim",
				gap))
		}
		warnings = id3.WarnJoinedTags(warnings, tags, "MPEG")
		if sum.kinds > 0 {
			warnings = core.Warn(warnings, core.WarnChainedStream,
				"MPEG streams of another version, layer or sample rate are joined to the first; the length and bitrate are those of all of them, the other properties the first one's")
		}
		d.track = buildTrack(info, sum)
		// Where no count runs past the audio, a last frame that does, cut by a tag or by the end of
		// the file, is the truncation, and so are the bytes of a header of the stream the audio ends
		// with; a stream with no header cut at a frame shows none.
		switch {
		case past > 0:
			warnings = core.WarnTruncated(warnings, fmt.Sprintf("the VBR header, by %d byte(s),", n))
		case untold:
		case !on && first.claim > d.layout.Start:
			warnings = core.WarnTruncated(warnings, fmt.Sprintf("the last MPEG frame, by %d byte(s),", first.claim-d.layout.Start))
		case fewer:
			warnings = core.Warn(warnings, core.WarnTruncatedAudio,
				"fewer audio frames than the Xing/Info header declares; file may be truncated")
		case end.frag > 0:
			warnings = core.Warn(warnings, core.WarnTruncatedAudio, fmt.Sprintf(
				"the audio ends %d byte(s) into the header of the last MPEG frame; file may be truncated", end.frag))
		}
	} else if audioBytes > 0 {
		// Non-empty essence with no MPEG frame: not audio. Shared no-audio warning;
		// set/plan/verify refuse (distinct from empty-range no-audio).

		warnings = core.Warn(warnings, core.WarnNoAudioFrames,
			"no MPEG audio frames found; file may not be audio")
	}
	if d.track.Codec == "" {
		d.track.Codec = "MPEG audio"
	}

	if d.id3 != nil {
		core.OpenPastDurationEnds(media.Chapters, d.track.Duration)
		if proj.NumericGenre {
			warnings = core.Warn(warnings, core.WarnNumericGenre,
				"a numeric genre reference was resolved to a name")
		}
		warnings = append(warnings, proj.Warnings...)
		warnings = append(warnings, id3.EncoderNoise(d.id3)...)
	}

	media.Properties = core.Properties{Container: "MP3", Tracks: []core.AudioTrack{d.track}}
	media.Warnings = warnings
	if err := core.SetIdentity(src, media); err != nil {
		return nil, err
	}
	core.SyncTextItems(media)
	return media, nil
}

// lenientStart finds the first frame the parser's own scan accepts, one whose next frame agrees, a
// free-format one, or one whose next frame would lie past the scanned bytes: at most scanWindow of
// them from from, none at or past where the tags at the end of the file begin, as a tail scan
// floored at from finds them with no audio end. So no frame is looked for inside those tags.
func lenientStart(src core.ReaderAtSized, from, limit int64, maxElements int) (int64, bool, error) {
	tags, err := tail.TagsStart(src, src.Size(), from, limit, maxElements)
	if err != nil {
		return 0, false, err
	}
	window, err := bits.ReadSlice(src, from, min(tags-from, scanWindow), limit)
	if err != nil {
		return 0, false, err
	}
	i, _, ok := firstFrame(window, 0, confirmNextFrame)
	return from + int64(i), ok, nil
}

// maxHops bounds the streams [hopStreams] measures by their headers. A hop reads a few kilobytes,
// more than a very short stream holds, so past that many the frames are counted instead.
const maxHops = 1 << 10

// hopStreams measures the streams of a joined file from header to header, a few reads each, from
// the one f's frame opens at off to end, where the audio ends in src. A stream is what its header
// states, frames, delay and padding, when the header is vouched for ([mpegInfo.vouched]) and the byte
// count stated with them ends at end or where another file opens: at the ID3 tags one joined there
// opens with ([joint]), a frame of the stream that a second one confirms behind them or end, or at a
// header frame. A plain frame at its end opens none: it may be the stream's own, short of whose end
// the count stops, or lie in a file joined behind a cut stream. A tag's size alone bears out nothing,
// so a wrong one that leaves no such frame stops the hop like a missing header or count does, or one
// not vouched for. A stream of another kind ([opensOther]) opens a file too, and ends the hop there.
//
// It returns the streams measured, with the ID3 tags between them and ahead of the first stream that
// is not, and where that stream opens, -1 when the headers measure them all: it and what follows it
// are left to measure. Where that stream is left for a byte count whose reach ([mpegInfo.reach]) runs
// past end by at least its shortest frame, as a cut leaves the last stream of a file, it returns how
// far, else 0.
func hopStreams(ctx context.Context, src core.ReaderAtSized, f mpegInfo, off, end int64, limits bits.Limits) (streams, int64, int64, error) {
	var sum streams
	h := f
	for range maxHops {
		if err := ctx.Err(); err != nil {
			return streams{}, 0, 0, err
		}
		n := h.byteCount()
		if h.vbrFrames == 0 || n == 0 || off+n > end || !h.vouched {
			if past := off + h.reach() - end; h.vbrFrames > 0 && n > 0 && past >= int64(minFrameLen(h)) {
				return sum, off, past, nil
			}
			break
		}
		// Where the count ends: at end, or where the next stream must open.
		at, tags, frame := off+n, 0, []byte(nil)
		if at < end {
			p, s, err := joint(src, f, at, end, limits)
			if err == nil && p.On {
				frame, err = s.opened(p.At)
			}
			if err != nil {
				return streams{}, 0, 0, err
			}
			// A tag or a header frame opens another file; a plain frame may be the stream's own, or one
			// of a file joined behind a cut stream, which the count then ends in.
			if p.At < end && (!p.On || p.Tags == 0 && !s.header) {
				break
			}
			at, tags = p.At, p.Tags
		}
		sum.add(h.stated(n-int64(frameLength(h))), f, f.sampleRate)
		if at == end {
			return sum, -1, 0, nil
		}
		off, sum.tags = at, sum.tags+tags
		h = readHead(f, frame, at+int64(len(frame)) == end) // none of a stream of another kind
	}
	return sum, off, 0, nil
}

// rangesFrom returns ranges without their first n bytes.
func rangesFrom(ranges [][2]int64, n int64) [][2]int64 {
	for i, r := range ranges {
		size := r[1] - r[0]
		if n < size {
			return append([][2]int64{{r[0] + n, r[1]}}, ranges[i+1:]...)
		}
		n -= size
	}
	return nil
}

// buildTrack assembles the audio properties: the length of the samples sum leaves of its streams, and
// the bitrate they share ([streams]), else their bytes over their length as encoded
// ([streams.average]). With none counted it reports the first frame's bitrate ([mpegInfo.bitrate])
// and no length.
func buildTrack(info mpegInfo, sum streams) core.AudioTrack {
	t := core.AudioTrack{Codec: info.codec, SampleRate: info.sampleRate, Channels: info.channels}
	switch {
	case sum.encoded > 0:
		t.TotalSamples = sum.samples
		t.Duration = core.SamplesToDuration(t.TotalSamples, info.sampleRate)
		if t.Bitrate = sum.rate; t.Bitrate == 0 {
			t.Bitrate = sum.average(info.sampleRate)
		}
	case frameLength(info) > 0:
		t.Bitrate = info.bitrate()
	}
	return t
}

// average is the bitrate of t's frames by their bytes over their length as encoded, delay and padding
// included, which t counts at sampleRate.
func (t streams) average(sampleRate int) int {
	return core.AverageBitrate(t.bytes, core.SamplesToDuration(t.encoded, sampleRate).Seconds())
}

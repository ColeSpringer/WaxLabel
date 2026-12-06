package mp3

import (
	"context"
	"fmt"
	"math"
	mathbits "math/bits"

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
	// Where the first frame opens, and whether the frames after it or those before the tags vary in
	// bitrate, and whether one of them is padded.
	frameAt, mixed, padded := int64(0), false, false
	first, peeled := measure{end: -1}, int64(-1) // the first measure, over the file, and where its tags begin
	var view core.ReaderAtSized                  // what the last asking measured: the file, or it without its tags
	var bound int64                              // where the tags peeled from view begin
	d.layout, err = tail.ScanLegacy(src, size, d.firstFrameOff, floor, limit, opts.Limits.MaxElements, func(in core.ReaderAtSized, boundary int64) (int64, error) {
		info, end, found, mixed, padded, view, bound = mpegInfo{}, measure{}, false, false, false, in, boundary
		if !stream {
			return -1, nil
		}
		window, err := bits.ReadSlice(in, d.firstFrameOff, min(boundary-d.firstFrameOff, scanWindow), limit)
		if err != nil {
			// The bytes exist; surface the failed read rather than report no audio.
			return 0, err
		}
		ends := d.firstFrameOff+int64(len(window)) == boundary
		i, f, ok := parseMPEG(window, ends)
		if !ok {
			return -1, nil
		}
		info, found = f, true
		frameAt = d.firstFrameOff + int64(i)
		mixed, padded = mixedAndPadded(window[i:], f, ends)
		end, err = audioEnd(ctx, in, f, frameAt, boundary, opts.Limits)
		mixed, padded = mixed || end.mixed, padded || end.padded
		if peeled < 0 {
			first, peeled = end, boundary
		}
		return end.end, err
	})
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
	// flagged as conflicts when they disagree; what the tail cannot carry (a binary APE item, a
	// Lyrics3 block) is opaque, so the safe fix keeps it and dump surfaces it.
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
		if end.gap > 0 {
			warnings = core.Warn(warnings, core.WarnTrailingBytes, fmt.Sprintf(
				"%d byte(s) between the MPEG frames belong to no frame, a tag perhaps, and the frames go on past them, so they stay in the audio essence; preserved verbatim",
				end.gap))
		}
		d.firstHeader = info.header
		// The streams of the file are measured each alone and added up. A frame count the first
		// header states stands for the whole file where nothing shows its byte count ending at
		// another stream. Where it ends at one, the streams are measured as far as their headers
		// lead ([hopStreams]): each by what its header states, once its byte count can hold the
		// frames stated with it and a frame of the next stream is found where it ends. A stream
		// that is not borne out so, the first one too, is measured by what is there: a headerless
		// one as a file of it alone is, by its bytes or its frames ([headerless]), and any other
		// by its frames. Frames are counted, which reads them, where no count stands and the
		// bytes would not give them ([countsFrames]). [core.Properties.Duration] states what this
		// does not see.
		var sum streams
		var wholeBytes int64
		from := int64(-1) // where the frames are counted from, as view places it
		tags := end.tags  // the ID3 tags between the streams: those the measure met, or all, once every joint is passed
		switch {
		case info.vbrFrames > 0 && !end.joined:
			// The header's own frame is no audio: counted in, its bytes would raise the bitrate.
			sum.add(info.stated(max(audioBytes-int64(frameLength(info)), 0)), info.samplesPerFrame)
		case info.vbrFrames > 0:
			var rest mpegInfo
			if sum, rest, from, err = hopStreams(ctx, view, info, frameAt, d.firstFrameOff+audioBytes, opts.Limits); err != nil {
				return nil, err
			}
			if from >= 0 && !rest.vbrHeader {
				s, ok, err := headerless(ctx, view, rest, from, bound, opts.Limits)
				if err != nil {
					return nil, err
				}
				if ok {
					sum.add(s, info.samplesPerFrame)
					from = -1
				}
			}
			tags = sum.tags
		case countsFrames(info, mixed, padded, end):
			from = frameAt
		case end.whole >= 0:
			wholeBytes = end.whole - frameAt
		}
		if from >= 0 {
			// The essence is view's bytes from the stream's start, so from is that far into it.
			walked, err := walkMPEGFrames(ctx, src, info, rangesFrom(d.layout.Essence(frameAt), from-frameAt), opts.Limits)
			if err != nil {
				return nil, err
			}
			sum = sum.plus(walked)
			tags = sum.tags
		}
		warnings = id3.WarnJoinedTags(warnings, tags, "MPEG")
		d.track = buildTrack(info, sum, wholeBytes, padded)
		// A header's byte count past the tags by a frame or more is a truncation, and so is a byte
		// count or a frame that claims audio past a tag found before them, where the audio ends, unless
		// the stream goes on after the tag. Where frames follow the tag, the measure over the file
		// itself, the tag's bytes inside the stream, says how far a byte count runs past the file.
		// Without a byte count that covers a frame, a frame count shows one only where the bytes of
		// the audio, the header's frame among them, give the frames it counts an average bitrate
		// below 8 kbps (incl. 0); CBR without a header or such a tag: undetectable here.
		counted := streams{frames: uint64(info.vbrFrames), bytes: audioBytes}
		tagged := d.layout.Start < peeled
		on := tagged && end.end > d.layout.Start
		past, n := end.past, end.past
		switch {
		case on && end.last >= d.layout.Start:
			past, n = first.past, first.past
		case tagged && end.end < 0:
			n = end.counted - d.layout.Start
		}
		switch {
		case past > 0:
			warnings = core.WarnTruncated(warnings, fmt.Sprintf("the VBR header, by %d byte(s),", n))
		case tagged && !on && first.claim > d.layout.Start:
			warnings = core.WarnTruncated(warnings, fmt.Sprintf("the last MPEG frame, by %d byte(s),", first.claim-d.layout.Start))
		case info.byteCount() == 0 && info.vbrFrames > 0 && counted.average(info) < 8000:
			warnings = core.Warn(warnings, core.WarnTruncatedAudio,
				"fewer audio frames than the Xing/Info header declares; file may be truncated")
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
// states, frames, delay and padding, when the byte count stated with them can hold those frames
// ([mpegInfo.countHolds]) and ends at end or where a frame of the stream that a second one confirms
// opens the next, right there or past the ID3 tags a file joined there opens with ([joint]), which
// may also run to end. A tag's size alone bears out nothing, so a wrong one that leaves no such
// frame stops the hop like a missing header or count does, or a count too small for its frames. It
// returns the streams measured, with the ID3 tags between them and ahead of the first stream that is
// not, and that stream's first frame and where it opens, -1 when the headers measure them all: it
// and what follows it are left to measure.
func hopStreams(ctx context.Context, src core.ReaderAtSized, f mpegInfo, off, end int64, limits bits.Limits) (streams, mpegInfo, int64, error) {
	var sum streams
	h := f
	for range maxHops {
		if err := ctx.Err(); err != nil {
			return streams{}, mpegInfo{}, 0, err
		}
		n := h.byteCount()
		if h.vbrFrames == 0 || n == 0 || off+n > end || !h.countHolds() {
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
				return streams{}, mpegInfo{}, 0, err
			}
			if p.At < end && !p.On {
				break
			}
			at, tags = p.At, p.Tags
		}
		sum.add(h.stated(n-int64(frameLength(h))), f.samplesPerFrame)
		if at == end {
			return sum, mpegInfo{}, -1, nil
		}
		off, sum.tags = at, sum.tags+tags
		h = readHead(f, frame, at+int64(len(frame)) == end)
	}
	return sum, h, off, nil
}

// countsFrames reports whether the frames of a stream no header counts must be counted, as its
// bytes would not give them: f, its first frame, holds a header that states no count, its frames
// are of mixed bitrates, at its head or before the tags, or free-format ones that pad there, whose
// bitrate nothing states, or m, its end, shows tags or other bytes between its last frames, or no
// frame there to end them.
func countsFrames(f mpegInfo, mixed, padded bool, m measure) bool {
	return f.vbrHeader || mixed || padded && f.frameBitrate == 0 && f.freeLen > 0 ||
		m.tags > 0 || m.gap > 0 || m.whole < 0 && frameLength(f) > 0
}

// headerless measures the stream with no header that h's frame opens at off in src as a file of it
// alone is measured, boundary being where the tags peeled from src begin: by the [cbrFrames] in
// its bytes up to where its last whole frame ends. ok is false where its frames must be counted
// instead ([countsFrames]). It reads the stream's first scanWindow bytes and what [audioEnd] reads.
func headerless(ctx context.Context, src core.ReaderAtSized, h mpegInfo, off, boundary int64, limits bits.Limits) (s stream, ok bool, err error) {
	if frameLength(h) == 0 {
		return stream{}, false, nil // no frame length to count its bytes by
	}
	window, err := bits.ReadSlice(src, off, min(boundary-off, scanWindow), limits.MaxAllocBytes)
	if err != nil {
		return stream{}, false, err
	}
	m, err := audioEnd(ctx, src, h, off, boundary, limits)
	if err != nil {
		return stream{}, false, err
	}
	mixed, padded := mixedAndPadded(window, h, off+int64(len(window)) == boundary)
	padded = padded || m.padded
	if countsFrames(h, mixed || m.mixed, padded, m) {
		return stream{}, false, nil
	}
	bytes := m.whole - off
	return stream{frames: cbrFrames(h, bytes, padded), bytes: bytes, rate: h.bitrate()}, true, nil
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

// buildTrack assembles the audio properties. The length is that of the frames sum counts less the
// delay and padding it takes off them; where it counts none, of the [cbrFrames] in wholeBytes, the
// bytes from the first frame to where the last whole one ends. The bitrate is the one the streams
// counted share ([streams]), or with none counted the first frame's ([mpegInfo.bitrate]); else the
// counted frames' bytes over their length as encoded ([streams.average]). More frames than a sample
// count holds give no length, and neither does a first frame of no length with none counted.
func buildTrack(info mpegInfo, sum streams, wholeBytes int64, padded bool) core.AudioTrack {
	t := core.AudioTrack{Codec: info.codec, SampleRate: info.sampleRate, Channels: info.channels}
	switch over, encoded := mathbits.Mul64(sum.frames, uint64(info.samplesPerFrame)); {
	case over == 0 && encoded > 0 && info.sampleRate > 0:
		t.TotalSamples = encoded - sum.trim
		t.Duration = core.SamplesToDuration(t.TotalSamples, info.sampleRate)
		if t.Bitrate = sum.rate; t.Bitrate == 0 {
			t.Bitrate = sum.average(info)
		}
	case frameLength(info) > 0:
		t.Bitrate = info.bitrate()
		if n := cbrFrames(info, wholeBytes, padded); n <= math.MaxUint64/uint64(info.samplesPerFrame) {
			t.TotalSamples = n * uint64(info.samplesPerFrame)
			t.Duration = core.SamplesToDuration(t.TotalSamples, info.sampleRate)
		}
	}
	return t
}

// average is the bitrate of t's frames, which are of info's stream, by their bytes over their
// length as encoded, delay and padding included; 0 for more frames than a sample count holds.
func (t streams) average(info mpegInfo) int {
	over, encoded := mathbits.Mul64(t.frames, uint64(info.samplesPerFrame))
	if over != 0 {
		return 0
	}
	return core.AverageBitrate(t.bytes, core.SamplesToDuration(encoded, info.sampleRate).Seconds())
}

// frameBytes is the length a stream of info's bitrate is counted by, den bytes over num a frame: the
// nominal length the bitrate gives, which padding keeps a stream's total within a slot of, or, where
// padded is false, the unpadded length, every frame's length in a stream that never pads. A
// free-format stream states no bitrate to give a nominal length, so its unpadded length counts it.
func frameBytes(info mpegInfo, padded bool) (num, den uint64) {
	if padded && info.frameBitrate > 0 {
		return 8 * uint64(info.sampleRate), uint64(info.samplesPerFrame) * uint64(info.frameBitrate)
	}
	info.header[2] &^= 2
	return 1, uint64(frameLength(info))
}

// cbrFrames is how many frames of info's stream bytes hold at its constant bitrate, to the nearest,
// each of the length [frameBytes] gives.
func cbrFrames(info mpegInfo, bytes int64, padded bool) uint64 {
	num, den := frameBytes(info, padded)
	hi, lo := mathbits.Mul64(uint64(bytes), num)
	n, rem := mathbits.Div64(hi, lo, den) // hi < num <= den, so the quotient fits
	if 2*rem >= den {
		n++
	}
	return n
}

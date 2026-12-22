package aac

import (
	"context"
	"errors"
	"fmt"

	"github.com/colespringer/waxlabel/internal/bits"
	"github.com/colespringer/waxlabel/internal/core"
	"github.com/colespringer/waxlabel/internal/id3"
	"github.com/colespringer/waxlabel/internal/mpeg4audio"
	"github.com/colespringer/waxlabel/internal/tail"
	"github.com/colespringer/waxlabel/tag"
)

// parse reads raw-AAC (ADTS) into a Media: optional front ID3v2, geometry from the first ADTS
// header, and the tail after the frames, whose tags are legacy. The essence runs from the first
// frame to where the frames end.
func parse(ctx context.Context, src core.ReaderAtSized, opts core.ParseOptions) (*core.Media, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	size := src.Size()
	limit := opts.Limits.MaxAllocBytes
	d := &doc{}

	// Front ID3v2 tags, the one kept and its duplicates, and the stream behind them: past a gap,
	// which detection looks past too.
	front, warnings, err := id3.ReadFrontAll(src, size, limit, opts.Limits.MaxElements, opts.Leading)
	if err != nil {
		return nil, err
	}
	d.id3, d.id3Off, d.id3Len, d.dups, d.frontEnd = front.Tag, front.Off, front.Len, front.Dups, front.End
	at, _, ws, err := id3.StreamBehindFront(src, front, Codec{}, "ADTS frame", nil)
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
	warnings = append(warnings, ws...)

	// First-frame header. Short/malformed leaves track zero (detection already
	// required a valid header for a real .aac). Read only when a full header fits.
	// No tag starts inside the first frame.
	floor := d.firstFrameOff
	headed := false
	if size-d.firstFrameOff >= int64(adtsHeaderSize) {
		head, err := bits.ReadSlice(src, d.firstFrameOff, int64(adtsHeaderSize), limit)
		if err != nil {
			// Bytes should exist; surface I/O rather than mislabel as no-audio below.
			return nil, err
		}
		if d.header, headed = decodeADTS(head); headed {
			floor += int64(d.header.frameLength)
		}
	}

	// The frames, walked up to the tags peeled from the end of the file, end the audio; a last frame
	// those tags or the end of the file cut short stays audio, so the audio then ends where they begin,
	// as it does where they cut the header of the frame after the last whole one.
	// Asked again without the tags, the walk goes on from the last frame the walk over the file
	// counted, which a tag found inside it cuts there: the bytes before that frame are the same with or
	// without them. Each such asking starts from that walk, whatever another one read. Joins past ID3
	// tags count toward MaxElements over both walks.
	walk := adtsWalk{stop: d.firstFrameOff, last: -1}
	var overFile adtsWalk                 // the walk over the file, where every later asking starts
	claim, peeled := int64(-1), int64(-1) // what the first walk's frames claim, and where its tags begin
	var audioEnd tail.AudioEnd = func(in core.ReaderAtSized, boundary int64) (int64, error) {
		if !headed {
			return -1, nil
		}
		if peeled >= 0 {
			walk = overFile
			walk.rewind() // its last frame may run into a tag the view leaves out
		}
		err := walk.walk(ctx, in, boundary, limit, opts.Limits.MaxElements, d.header)
		if peeled < 0 {
			overFile = walk
			claim, peeled = walk.stop, boundary
			if walk.cut {
				claim = walk.over
			}
		}
		if walk.cut || walk.frag > 0 {
			return boundary, err
		}
		return walk.stop, err
	}
	if opts.Unmeasured {
		audioEnd = nil // the audio is taken to run to the tags
	}
	if d.layout, err = tail.ScanLegacy(src, size, d.firstFrameOff, floor, limit, opts.Limits.MaxElements, audioEnd); err != nil {
		return nil, err
	}

	// The ID3v2 projection comes first, as the tail's legacy family entries sit behind its values;
	// what the tail cannot carry is opaque.
	media := &core.Media{Format: core.FormatAAC, Native: d, Tags: tag.NewTagSet()}
	var proj id3.Projection
	if d.id3 != nil {
		proj = id3.Project(d.id3)
		media.Tags, media.Pictures, media.Chapters = proj.Tags, proj.Pictures, proj.Chapters
		media.Substituted = core.NewSubstitutedText(proj.Substituted, nil, nil)
		media.SyncedLyrics, media.Families = proj.SyncedLyrics, proj.Families
		media.Comments, media.Lyrics = proj.Comments, proj.Lyrics
	}
	essence, told := d.layout.SetEssence(media, d.firstFrameOff), d.layout
	if opts.Unmeasured {
		told = told.Without(tail.KindJunk) // only where the frames end tells junk from audio
	}
	warnings = append(warnings, told.ProjectLegacy(media, "after the ADTS stream")...)
	warnings = id3.WarnJoinedTags(warnings, walk.tags, "ADTS")
	// Audio that ends before the first walk's claim ends at the end of the file, a tag at the end, or a
	// tag found inside a frame, which cut it unless the walk without the tag goes on after it.
	if claim > d.layout.Start && (walk.cut || walk.stop <= d.layout.Start) {
		warnings = core.WarnTruncated(warnings, fmt.Sprintf("the last ADTS frame, by %d byte(s),", claim-d.layout.Start))
	} else if walk.frag > 0 {
		warnings = core.Warn(warnings, core.WarnTruncatedAudio, fmt.Sprintf(
			"the audio ends %d byte(s) into the header of the last ADTS frame; file may be truncated", walk.frag))
	}
	if headed {
		sbr, ps, err := detectSBR(ctx, src, d.firstFrameOff, d.layout.Start, d.header, limit)
		if err != nil {
			return nil, err
		}
		d.track = buildTrack(d.header, walk.samples, walk.bytes, sbr, ps)
	}
	// Non-empty essence that opens with no whole frame: not ADTS audio. Shared no-audio
	// code (see internal/mp3/parse.go); dump/lint flag, set/plan/verify refuse.
	if (!headed || floor > d.layout.Start) && essence > 0 {
		warnings = core.Warn(warnings, core.WarnNoAudioFrames,
			"no ADTS audio frames found; file may not be audio")
	}
	if d.track.Codec == "" {
		d.track.Codec = "AAC"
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

	media.Properties = core.Properties{Container: "AAC (ADTS)", Tracks: []core.AudioTrack{d.track}}
	media.Warnings = warnings
	if err := core.SetIdentity(src, media); err != nil {
		return nil, err
	}
	core.SyncTextItems(media)
	return media, nil
}

// samplesPerAACFrame is PCM samples per AAC-LC raw data block. HE-AAC doubles
// play rate; [buildTrack] doubles the count when [detectSBR] finds SBR. An ADTS
// frame holds rawBlocks+1 such blocks.
const samplesPerAACFrame = 1024

// adtsScanChunk bounds each frame-walk read. Max ADTS frame is 8191 bytes; 64 KiB
// always holds one whole frame plus the next header. Buffer reused across reads.
const adtsScanChunk = 64 << 10

// buildTrack builds audio properties from the first frame's static config plus
// sample count and byte span from [adtsWalk]. Duration and average
// bitrate use that walked extent (accurate for VBR). Short streams yield zeros.
func buildTrack(h adtsHeader, totalSamples uint64, audioBytes int64, sbr, ps bool) core.AudioTrack {
	t := core.AudioTrack{
		Codec:      mpeg4audio.ObjectTypeName(h.objectType),
		SampleRate: h.sampleRate,
		Channels:   h.channels,
	}
	if sbr {
		t.SampleRate = 2 * h.sampleRate
		t.Codec = "HE-AAC"
		if ps {
			t.Codec = "HE-AAC v2"
			t.Channels = 2
		}
	}
	if h.sampleRate <= 0 || totalSamples == 0 {
		return t
	}
	// Frames count core samples; played stream has 2x at 2x rate (duration unchanged).
	if sbr {
		totalSamples *= 2
	}
	t.TotalSamples = totalSamples
	t.Duration = core.SamplesToDuration(totalSamples, t.SampleRate)
	t.Bitrate = core.AverageBitrate(audioBytes, t.Duration.Seconds())
	return t
}

// adtsWalk is a walk of ADTS frames, kept so that a second walk goes on from the first's last frame.
type adtsWalk struct {
	samples uint64 // of the whole frames counted
	bytes   int64  // their bytes
	stop    int64  // where the walk stopped
	cut     bool   // the last walk stopped at a frame that runs past its end, as a cut stream's last does
	over    int64  // where that frame declares it ends
	frag    int64  // the bytes the last walk ended with, too few for a header, that open one of the stream
	joins   int    // times the stream went on past ID3 tags
	tags    int    // the tags it went on past, which stay in the stream

	last                  int64 // where the last frame counted starts, -1 for none
	lastSamples, lastSize int64 // what it added
}

// rewind takes back the last frame the walk counted, so that the next walk reads it again.
func (w *adtsWalk) rewind() {
	if w.last >= 0 {
		w.stop, w.samples, w.bytes, w.last = w.last, w.samples-uint64(w.lastSamples), w.bytes-w.lastSize, -1
	}
}

// walk goes on from w.stop through the ADTS frames before end of the stream whose first header is
// first. Each frame contributes samplesPerAACFrame*(rawBlocks+1). Reads headers only (advance by
// frame_length), a window at a time. A bad header stops the walk unless the stream goes on past ID3
// tags there ([joinedAt]), which stay in the stream: at most maxJoins times, the tags and the
// headers after them read from the window when it holds them. Trailing non-ADTS is excluded. Honors
// ctx per window and refuses a window over limit; reads as [bits.FillWithin] does, so a window past
// the end of the file ends the walk and a read that fails inside it is an error. Bytes before end too
// few for a header that open one of first's stream are the frame a cut left ([adtsWalk.fragment]).
func (w *adtsWalk) walk(ctx context.Context, src core.ReaderAtSized, end, limit int64, maxJoins int, first adtsHeader) error {
	w.cut, w.frag = false, 0
	if end-w.stop < int64(adtsHeaderSize) {
		return w.fragment(src, end, limit, first)
	}
	bufSize := min(end-w.stop, adtsScanChunk)
	if err := bits.CheckAlloc(bufSize, limit); err != nil {
		return err
	}
	buf := make([]byte, bufSize)
	limits := bits.Limits{MaxAllocBytes: limit, MaxElements: maxJoins}
windows:
	for w.stop+int64(adtsHeaderSize) <= end {
		if e := ctx.Err(); e != nil {
			return e
		}
		off := w.stop
		n := min(end-off, int64(len(buf)))
		ok, err := bits.FillWithin(src, buf[:n], off)
		if err != nil || !ok {
			return err
		}
		window := buf[:n]
		p := 0
		for p+adtsHeaderSize <= len(window) {
			h, ok := decodeADTS(window[p:])
			if !ok {
				if maxJoins > 0 && w.joins >= maxJoins {
					w.stop = off + int64(p)
					return nil
				}
				in := &windowAt{b: window, off: off, src: src}
				at, tags, err := joinedAt(in, off+int64(p), end, first, limits)
				if in.missed {
					if p > 0 {
						break // refill at the bad header, so that the window holds what follows it
					}
					// Tags longer than a window: they are read from the file.
					in.fill, in.missed = true, false
					at, tags, err = joinedAt(in, off+int64(p), end, first, limits)
				}
				if err != nil {
					return err
				}
				if at < 0 {
					w.stop = off + int64(p) // stop at last good frame
					return nil
				}
				w.joins, w.tags = w.joins+1, w.tags+tags
				if at-off >= int64(len(window)) {
					w.stop = at
					continue windows
				}
				p = int(at - off)
				continue
			}
			if off+int64(p)+int64(h.frameLength) > end {
				w.stop, w.cut, w.over = off+int64(p), true, off+int64(p)+int64(h.frameLength) // truncated tail
				return nil
			}
			w.last, w.lastSamples, w.lastSize = off+int64(p), int64(samplesPerAACFrame*(h.rawBlocks+1)), int64(h.frameLength)
			w.samples += uint64(w.lastSamples)
			w.bytes += w.lastSize
			p += h.frameLength
		}
		if p == 0 {
			break
		}
		w.stop = off + int64(p)
	}
	return w.fragment(src, end, limit, first)
}

// fragment sets frag to the bytes from where the walk stopped to end where they are too few for a
// header and open one of first's stream ([adtsHeader.opensHeader]).
func (w *adtsWalk) fragment(src core.ReaderAtSized, end, limit int64, first adtsHeader) error {
	n := end - w.stop
	if n <= 0 || n >= int64(adtsHeaderSize) {
		return nil
	}
	b, err := bits.ReadWithin(src, w.stop, n, limit)
	if err == nil && first.opensHeader(b) {
		w.frag = n
	}
	return err
}

// windowAt reads b, a window of the file src at off, and with fill set reads past it from src.
// Without fill, a read b cannot serve fails with errMissed and marks missed, so the caller can
// refill the window or read the file instead.
type windowAt struct {
	b      []byte
	off    int64
	src    core.ReaderAtSized
	fill   bool
	missed bool
}

// errMissed is a read past the window, which the window does not make.
var errMissed = errors.New("read past the ADTS window")

// Size is the file's, so a read past its end is absent and never made.
func (r *windowAt) Size() int64 { return r.src.Size() }

func (r *windowAt) ReadAt(p []byte, off int64) (int, error) {
	if i := off - r.off; i >= 0 && i <= int64(len(r.b)) && int64(len(p)) <= int64(len(r.b))-i {
		return copy(p, r.b[i:]), nil
	}
	if !r.fill {
		r.missed = true
		return 0, errMissed
	}
	return r.src.ReadAt(p, off)
}

// joinedAt is where first's stream goes on past the ID3 tags at off, as a stream joined there opens
// with them ([id3.PassJoint]), and how many tags it passes. It is -1 when no tag sits at off or the
// stream does not go on past them.
func joinedAt(src core.ReaderAtSized, off, end int64, first adtsHeader, limits bits.Limits) (int64, int, error) {
	p, err := id3.PassJoint(src, off, end, limits, adtsJoint{src: src, first: first, end: end, limit: limits.MaxAllocBytes})
	if err != nil || !p.On || p.Tags == 0 {
		return -1, 0, err
	}
	return p.At, p.Tags, nil
}

// adtsJoint is first's stream short of end in src, past the ID3 tags between joined streams, as
// [id3.PassJoint] asks of it: a frame of first's config opens where a second one follows it, and
// none opens a stream of its own.
type adtsJoint struct {
	src        core.ReaderAtSized
	first      adtsHeader
	end, limit int64
}

func (s adtsJoint) Opens(at int64) (frame, header bool, err error) {
	h, ok, err := headerAt(s.src, at, s.end, s.limit)
	if err != nil || !ok || !sameConfig(s.first, h) {
		return false, false, err
	}
	n, ok, err := headerAt(s.src, at+int64(h.frameLength), s.end, s.limit)
	return ok && sameConfig(s.first, n), false, err
}

// Runs follows the frames of first's config from at by their headers, the bytes up to to read
// adtsScanChunk of them at a time, and reports whether one ends at to.
func (s adtsJoint) Runs(at, to int64) (bool, error) {
	for at < to {
		b, err := bits.ReadWithin(s.src, at, min(to-at, adtsScanChunk), s.limit)
		if err != nil || b == nil {
			return false, err
		}
		p := 0
		for p+adtsHeaderSize <= len(b) {
			h, ok := decodeADTS(b[p:])
			if !ok || !sameConfig(s.first, h) {
				return false, nil
			}
			p += h.frameLength
		}
		if p == 0 {
			return false, nil
		}
		at += int64(p)
	}
	return at == to, nil
}

// headerAt decodes the ADTS header at off, before end, read as [bits.ReadWithin] reads: one past the
// end of the file holds no header, and a failed read or one over limit is an error.
func headerAt(src core.ReaderAtSized, off, end, limit int64) (adtsHeader, bool, error) {
	if end-off < int64(adtsHeaderSize) {
		return adtsHeader{}, false, nil
	}
	b, err := bits.ReadWithin(src, off, int64(adtsHeaderSize), limit)
	if err != nil || b == nil {
		return adtsHeader{}, false, err
	}
	h, ok := decodeADTS(b)
	return h, ok, nil
}

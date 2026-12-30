package aac

import (
	"bytes"
	"context"
	"fmt"

	"github.com/colespringer/waxlabel/internal/ape"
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
	// without them, but where it went on past a hole, which may hold such a tag, and is made anew. Each
	// such asking starts from that walk, whatever another one read. Joins past ID3 tags count toward
	// MaxElements over both walks. Behind an APE tag that stopped it, a walk goes on in the window it
	// read last, only to see where the next one stands.
	anew := adtsWalk{stop: d.firstFrameOff, read: d.header, last: -1}
	walk := anew
	var overFile adtsWalk                 // the walk over the file, where every later asking starts
	var ahead adtsWalk                    // the last asking's, going on past the APE tags it meets
	claim, peeled := int64(-1), int64(-1) // what the first walk's frames claim, and where its tags begin
	var until int64                       // where what the last asking walked ends
	var goesOn tail.GoesOn = func(in core.ReaderAtSized, from, boundary int64) (int64, error) {
		ahead.stop = from
		err := ahead.walk(ctx, in, boundary, limit, opts.Limits.MaxElements, d.header)
		return ahead.stop, err
	}
	var audioEnd tail.AudioEnd = func(in core.ReaderAtSized, boundary int64) (int64, error) {
		if !headed {
			return -1, nil
		}
		if peeled >= 0 {
			if walk = overFile; walk.gap > 0 {
				walk = anew
			}
			walk.rewind() // its last frame may run into a tag the view leaves out
		}
		err := walk.walk(ctx, in, boundary, limit, opts.Limits.MaxElements, d.header)
		ahead, walk.win, until = walk, nil, boundary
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
	if d.layout, err = tail.ScanLegacy(src, size, d.firstFrameOff, floor, limit, opts.Limits.MaxElements, audioEnd, goesOn); err != nil {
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
	if walk.gap > 0 {
		warnings = core.Warn(warnings, core.WarnTrailingBytes, fmt.Sprintf(
			"%d byte(s) between the ADTS frames belong to no frame, a tag or a torn frame perhaps, and the frames go on past them, so they stay in the audio essence; preserved verbatim",
			walk.gap))
	}
	warnings = id3.WarnJoinedTags(warnings, walk.tags, "ADTS")
	if walk.kinds > 0 {
		warnings = core.Warn(warnings, core.WarnChainedStream,
			"ADTS streams of another profile, sample rate or channel count are joined to the first; the length and bitrate are those of all of them, the other properties the first one's")
	}
	// Audio that ends before the first walk's claim ends at the end of the file, a tag at the end, or a
	// tag found inside a frame, which cut it unless the walk without the tag goes on after it. So does
	// audio whose last frame runs past the end of the last walk, behind tags the first one ended at.
	lacks := int64(0)
	if claim > d.layout.Start && (walk.cut || walk.stop <= d.layout.Start) {
		lacks = claim - d.layout.Start
	} else if walk.cut {
		lacks = walk.over - until
	}
	if lacks > 0 {
		warnings = core.WarnTruncated(warnings, fmt.Sprintf("the last ADTS frame, by %d byte(s),", lacks))
	} else if walk.frag > 0 {
		warnings = core.Warn(warnings, core.WarnTruncatedAudio, fmt.Sprintf(
			"the audio ends %d byte(s) into the header of the last ADTS frame; file may be truncated", walk.frag))
	}
	if headed {
		sbr, ps, err := detectSBR(ctx, src, d.firstFrameOff, d.layout.Start, d.header, limit)
		if err != nil {
			return nil, err
		}
		d.track = buildTrack(d.header, walk.total(d.header), walk.bytes, sbr, ps)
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
	samples uint64     // of the whole frames counted ahead of the run, at the first one's rate
	run     uint64     // of the last frames of one rate in a row, at that rate
	rate    int        // that rate
	bytes   int64      // the bytes of the whole frames counted
	stop    int64      // where the walk stands, and stopped
	cut     bool       // the last walk stopped at a frame that runs past its end, as a cut stream's last does
	over    int64      // where that frame declares it ends
	frag    int64      // the bytes the last walk ended with, too few for a header, that open one of the stream
	joins   int        // times the stream went on past ID3 tags
	tags    int        // the tags it went on past, which stay in the stream
	gap     int64      // the bytes of no frame counted that it went on past, which stay in the stream
	kinds   int        // how often a frame of another configuration than the one before it came
	asked   int64      // the bytes asked for tags it did not go on past, the window's among them ([adtsWalk.joint])
	read    adtsHeader // of the frame counted last, the stream's first ahead of any
	win     *windowAt  // what a walk that goes on in the same source reads on from, nil for a source of its own

	last                  int64 // where the last frame counted starts, -1 for none
	lastSamples, lastSize int64 // what it added
}

// total is the samples of the whole frames counted, at first's rate: each run of frames of another one
// rounded up, as the streams of a chained Ogg file are counted.
func (w *adtsWalk) total(first adtsHeader) uint64 {
	return w.samples + core.SamplesAtRate(w.run, w.rate, first.sampleRate)
}

// rewind takes back the last frame the walk counted, so that the next walk reads it again.
func (w *adtsWalk) rewind() {
	if w.last >= 0 {
		w.stop, w.run, w.bytes, w.last = w.last, w.run-uint64(w.lastSamples), w.bytes-w.lastSize, -1
	}
}

// walk goes on from w.stop through the ADTS frames before end of the stream whose first header is
// first, whatever their configuration: a station's intro may be of another. Each frame contributes
// samplesPerAACFrame*(rawBlocks+1). Reads headers only (advance by frame_length), a window at a time.
// At a bad header the stream may go on past ID3 tags there ([adtsWalk.joint]), which stay in it: at
// most maxJoins times. Else it goes on where two of its frames next stand one behind the other
// ([adtsWalk.resync]), as a stream that lost bytes does. The frame whose length led to the bad header
// is then the torn one, which a player does not play, so it is not counted, unless a tag opens there;
// the price is a whole frame ahead of a damaged header. Where no frames go on, and where an APE tag
// opens, which the tail reads, to ask what goes on behind it and for the end again without it, the walk
// stops, so that what follows the audio is no part of it. Honors ctx per window and refuses a window over limit; reads as
// [bits.FillWithin] does, so a window past the end of the file ends the walk and a read that fails
// inside it is an error. Bytes before end too few for a header that open one like the last frame's are
// the frame a cut left ([adtsWalk.fragment]).
func (w *adtsWalk) walk(ctx context.Context, src core.ReaderAtSized, end, limit int64, maxJoins int, first adtsHeader) error {
	w.cut, w.frag = false, 0
	if end-w.stop < int64(adtsHeaderSize) {
		return w.fragment(src, end, limit)
	}
	if w.win == nil {
		bufSize := min(end-w.stop, adtsScanChunk)
		if err := bits.CheckAlloc(bufSize, limit); err != nil {
			return err
		}
		w.win = &windowAt{src: src, end: end, buf: make([]byte, bufSize)}
	}
	win := w.win
	limits := bits.Limits{MaxAllocBytes: limit, MaxElements: maxJoins}
	for w.stop+int64(adtsHeaderSize) <= end {
		b, err := win.from(ctx, w.stop, adtsHeaderSize)
		if err != nil || b == nil {
			return err
		}
		if h, ok := decodeADTS(b); ok {
			next := w.stop + int64(h.frameLength)
			if next > end {
				w.cut, w.over = true, next // truncated tail
				return nil
			}
			if h.sampleRate != w.rate {
				w.samples, w.run, w.rate = w.total(first), 0, h.sampleRate
			}
			if !sameConfig(w.read, h) {
				w.kinds++
			}
			w.last, w.lastSamples, w.lastSize = w.stop, int64(samplesPerAACFrame*(h.rawBlocks+1)), int64(h.frameLength)
			w.run += uint64(w.lastSamples)
			w.bytes += w.lastSize
			w.stop, w.read = next, h
			continue
		}
		if maxJoins > 0 && w.joins >= maxJoins {
			return nil
		}
		p, tagged, err := w.joint(ctx, limits)
		if err != nil {
			return err
		}
		if p.On {
			w.joins, w.tags, w.stop = w.joins+1, w.tags+p.Tags, p.At
			continue
		}
		if b, err = win.from(ctx, w.stop, len(ape.Preamble)); err != nil || bytes.HasPrefix(b, []byte(ape.Preamble)) {
			return err
		}
		next, err := w.resync(ctx, p.From, tagged)
		if err != nil || next < 0 {
			return err
		}
		if !tagged {
			w.rewind()
		}
		w.gap, w.stop = w.gap+next-w.stop, next
	}
	return w.fragment(src, end, limit)
}

// longestADTS is the longest frame the 13-bit length field states.
const longestADTS = 1<<13 - 1

// resync returns where the stream goes on from at: at the first header that another of its
// configuration follows at the length it states, as one opens a file ([Codec.Resync]). Behind a tag,
// which opens a file too, that is the last frame's configuration, as frames of another are another
// file's. -1 where none does before the walk's end.
func (w *adtsWalk) resync(ctx context.Context, at int64, tagged bool) (int64, error) {
	for at+2*int64(adtsHeaderSize) <= w.win.end {
		// Enough to show a frame and the header behind it, so the window is read anew at most once
		// in what it holds past that.
		b, err := w.win.from(ctx, at, longestADTS+adtsHeaderSize)
		if err != nil || b == nil {
			return -1, err
		}
		if b[0] != 0xFF {
			i := bytes.IndexByte(b, 0xFF)
			if i < 0 {
				i = len(b)
			}
			at += int64(i)
			continue
		}
		if g, ok := decodeADTS(b); ok && g.frameLength < len(b) && (!tagged || sameConfig(w.read, g)) {
			if n, ok := decodeADTS(b[g.frameLength:]); ok && sameConfig(g, n) {
				return at, nil
			}
		}
		at++
	}
	return -1, nil
}

// tagShare bounds what [adtsWalk.joint] asks of the window and the file for tags the stream does not go
// on past: tagShare bytes for each byte of a window and of the frames counted. A file crafted of such
// tags is read, and they are stepped through, a few times over at most, and one whose chapters' tags all
// misstate their size has each looked at.
const tagShare = 2

// joint passes the ID3 tags at the bad header the walk stands at, as a stream joined there opens with
// them ([id3.PassJoint]), and reports whether one opens there. Past the share a tag is one nothing
// bears out.
func (w *adtsWalk) joint(ctx context.Context, limits bits.Limits) (p id3.JointPass, tagged bool, err error) {
	win := w.win
	p = id3.JointPass{At: w.stop, From: w.stop}
	b, err := win.from(ctx, w.stop, 128)
	if err != nil || !id3.OpensJoint(b) {
		return p, false, err
	}
	_, tagged = id3.JoinedTagSize(b)
	if w.asked > tagShare*(adtsScanChunk+w.bytes) {
		return p, tagged, nil
	}
	asked := win.asked
	p, err = id3.PassJoint(win, w.stop, win.end, limits, adtsJoint{src: win, first: w.read, end: win.end, limit: limits.MaxAllocBytes})
	if !p.On {
		w.asked += win.asked - asked
	}
	return p, tagged || p.Tags > 0, err
}

// fragment sets frag to the bytes from where the walk stopped to end where they are too few for a
// header and open one like the last frame's ([adtsHeader.opensHeader]).
func (w *adtsWalk) fragment(src core.ReaderAtSized, end, limit int64) error {
	n := end - w.stop
	if n <= 0 || n >= int64(adtsHeaderSize) {
		return nil
	}
	b, err := bits.ReadWithin(src, w.stop, n, limit)
	if err == nil && w.read.opensHeader(b) {
		w.frag = n
	}
	return err
}

// windowAt is a window of src sliding up to end: b, read at off into buf. As a source of its own it
// serves the reads b holds, and the rest from src.
type windowAt struct {
	src   core.ReaderAtSized
	end   int64
	buf   []byte
	b     []byte
	off   int64
	asked int64 // the bytes asked of ReadAt
}

// load reads the window anew at at, and returns it; nil where the source ends short of it.
func (r *windowAt) load(ctx context.Context, at int64) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.off, r.b = at, r.buf[:min(int64(len(r.buf)), r.end-at)]
	if ok, err := bits.FillWithin(r.src, r.b, at); err != nil || !ok {
		r.b = nil
		return nil, err
	}
	return r.b, nil
}

// from returns the bytes the window holds from at, n of them or as many as end leaves, the window
// read anew there where it holds fewer; nil where the source ends short of them.
func (r *windowAt) from(ctx context.Context, at int64, n int) ([]byte, error) {
	if i := at - r.off; i >= 0 && i <= int64(len(r.b)) && int64(len(r.b))-i >= min(int64(n), r.end-at) {
		return r.b[i:], nil
	}
	return r.load(ctx, at)
}

// Size is the file's, so a read past its end is absent and never made.
func (r *windowAt) Size() int64 { return r.src.Size() }

func (r *windowAt) ReadAt(p []byte, off int64) (int, error) {
	r.asked += int64(len(p))
	if i := off - r.off; i >= 0 && i <= int64(len(r.b)) && int64(len(p)) <= int64(len(r.b))-i {
		return copy(p, r.b[i:]), nil
	}
	return r.src.ReadAt(p, off)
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

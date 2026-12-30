package mp3

import (
	"context"

	"github.com/colespringer/waxlabel/internal/bits"
	"github.com/colespringer/waxlabel/internal/core"
	"github.com/colespringer/waxlabel/internal/id3"
)

// resyncWindow bounds the search for the frame chain that ends the audio, the bytes right before
// the tags at the end of the file.
const resyncWindow = 64 << 10

// maxFrameLen is the longest MPEG audio frame: Layer II of MPEG-2 or 2.5 at 160 kbps and 8 kHz,
// padded.
const maxFrameLen = 2881

// countSpan bounds the bytes before where a VBR header's byte count ends f's stream that show whether
// a frame ends there: a frame a second one confirms, that second one, and the frame they run into,
// each as long as a frame of the stream gets.
func countSpan(f mpegInfo) int64 {
	return 3 * int64(max(maxFrameLen, f.freeLen+slot(f.layer)))
}

// audioEnd says where the stream whose first frame f opens at off ends, given boundary, where the
// tags peeled from the end of the file begin, or -1 when it cannot tell. The byte count of f's VBR
// header, or its reach ([mpegInfo.reach]) where it runs past boundary, places the end when the
// bytes it counts end at boundary, or end by it on the end of a frame with no frame of the stream
// right after them or after the tags a file joined there opens with ([joint]). Tags there that end
// on neither such a frame nor boundary, a size that lands elsewhere or runs past boundary, are not
// believed: the count then places the end only where the chain below holds no frame past it, and
// the stream goes on where it does. So it does past a count that ends inside a frame, as that of a
// stream cut short does in one of a file joined behind it, where the chain holds a frame that starts
// at the count or past it. Otherwise the frames in the resyncWindow bytes before boundary
// do: a chain of them that runs to boundary ends the audio there, and one that stops on a whole
// frame ends it where it stops, the bytes it is picked up past counted; when fewer bytes than a
// header follow that frame, they are the frame the cut left, and the audio runs to boundary, where
// the count runs past boundary or they open a header of f's stream ([opensHeader]). A count past
// the chain's end by less than the shortest frame of the stream counts no frame the file lacks, so
// it cuts nothing. A last frame cut by boundary, no chain, or a window past the end of the file
// leaves the end unknown, the safe direction for an end hook. The ID3 tags between joined streams
// are counted where the count ends and wherever the chain goes on past them. Only that window, the
// countSpan bytes before the counted ones, and the tags after them with the frames where those end
// are read, as [bits.ReadWithin] reads: a read over limits is refused, and one that fails inside
// the file is an error.
func audioEnd(ctx context.Context, src core.ReaderAtSized, f mpegInfo, off, boundary int64, limits bits.Limits) (measure, error) {
	if err := ctx.Err(); err != nil {
		return measure{}, err
	}
	var m measure
	limit := limits.MaxAllocBytes
	lo := max(off, boundary-resyncWindow)
	joinAt, joinTags := int64(-1), 0 // where the count ends at the tags a joined file opens with
	unlanded := false                // the count ends a frame at tags that end on no frame, nor on boundary
	inside := false                  // the count ends inside a frame, or past the frames
	if n := f.byteCount(); n > 0 {
		if off+n > boundary {
			n = f.reach()
		}
		end := off + n
		m.counted = end
		switch {
		case end > boundary:
			m.past = end - boundary
		case end == boundary:
			return measure{end: end}, nil
		default:
			p, _, err := joint(src, f, end, boundary, limits)
			if err != nil {
				return measure{}, err
			}
			if p.On {
				m.joined, joinAt, joinTags = true, end, p.Tags
				break
			}
			ends, err := endsFrame(src, f, off, end, limit)
			if err != nil {
				return measure{}, err
			}
			if unlanded = ends && p.At < boundary && (p.Tags > 0 || p.Stopped); ends && !unlanded {
				return measure{end: end}, nil
			}
			inside = !ends
			// The count ends inside a frame, past the frames or at such tags, so the frames decide.
		}
	}
	w, err := bits.ReadWithin(src, lo, boundary-lo, limit)
	if err != nil || w == nil {
		m.end, m.tags = -1, joinTags
		return m, err
	}
	c := chainEnd(w, f, limits.MaxElements)
	if unlanded {
		if c.first == len(w) || lo+int64(c.last) < m.counted {
			return measure{end: m.counted}, nil
		}
		m.joined = true
	}
	if inside && c.first < len(w) && (lo+int64(c.last) >= m.counted || c.gap > 0 || !sameStream(f, c.kind)) {
		m.joined = true // the stream was cut, and a file joined behind it
	}
	if m.past > 0 && c.end >= 0 && m.counted-(lo+int64(c.end)) < int64(minFrameLen(f)) {
		m.past = 0 // the count claims less than a frame past the chain: none is missing
	}
	m.gap, m.tags = int64(c.gap), c.tags
	if joinAt >= 0 && joinAt < lo+int64(c.first) {
		m.tags += joinTags // the window's chain starts past them, so it does not count them
	}
	switch {
	case c.end < 0:
		m.end = -1
	case m.past > 0 && boundary-(lo+int64(c.end)) < 4:
		// The bytes after the last whole frame, too few for a header, are the cut frame's.
		m.end = boundary
	case opensHeader(w[c.end:], c.kind):
		m.end, m.frag = boundary, int64(len(w)-c.end)
	default:
		m.end = lo + int64(c.end)
	}
	m.claim, m.last = m.end, lo+int64(c.last)
	if c.over > 0 {
		m.claim = lo + int64(c.over)
	}
	if m.past > 0 && m.end >= 0 {
		m.past += boundary - m.end // the header counts audio bytes, so the cut is measured from the audio
	}
	return m, nil
}

// measure is where an MPEG stream ends, as [audioEnd] finds it: -1 when it cannot tell.
type measure struct {
	end int64
	// past is how far the VBR header's reach runs past the audio end, or past boundary when the
	// end is unknown, as a truncation leaves it; it is set only when the count runs past boundary and,
	// when the chain ends on a whole frame, by at least the stream's shortest frame past it.
	past    int64
	counted int64 // where the VBR header's byte count, or its reach past boundary, ends the stream; 0 for none
	// joined: the stream goes on where the count ends, behind the tags a file joined there opens
	// with, or, as the window's frames show, past tags there that end on no frame or past a frame the
	// count ends inside, so the header does not count all of it.
	joined bool
	gap    int64 // bytes between frames the chain was picked up past, which stay in the stream
	tags   int   // ID3 tags between joined streams, which stay in the stream
	// claim is where the window's frames claim the stream ends: end, or where a last frame that runs
	// past boundary declares it ends; not positive when the byte count decides or no chain does.
	claim int64
	last  int64 // where the last frame of the window's last chain starts
	frag  int64 // the bytes of a header of the stream the audio ends with, where no count runs past
}

// opensHeader reports whether b, too few bytes for a header, opens one of f's stream: the sync,
// version, layer and protection of f's, then a bitrate index the stream allows and f's rate index.
func opensHeader(b []byte, f mpegInfo) bool {
	switch {
	case len(b) == 0 || len(b) >= 4 || b[0] != 0xFF:
		return false
	case len(b) == 1:
		return true
	case b[1] != f.header[1]:
		return false
	case len(b) == 2:
		return true
	}
	rate := b[2] >> 4
	return (rate == 0) == (f.frameBitrate == 0) && rate != 15 && (b[2]^f.header[2])&0x0C == 0
}

// chain is what [chainEnd] finds in a window.
type chain struct {
	// end is where the last chain ends: the window's length when it runs to the end, where it stops
	// on a whole frame otherwise, and -1 when its last frame runs past the end or no chain starts.
	end   int
	over  int      // where a last frame that runs past the end declares it ends, 0 for none
	last  int      // where the last chain's last frame starts
	gap   int      // the bytes between a break and the frame the chain is picked up at
	tags  int      // the ID3 tags the chain goes on past
	first int      // where the first chain starts, the window's length when none does
	kind  mpegInfo // the last frame, of the stream the last chain follows
}

// endsFrame reports whether a frame of f's stream ends at end, where its VBR header's byte count ends
// the stream: the frames in the countSpan bytes before it, walked from f's own frame at off when they
// reach back to it, run to exactly end, picked up past a gap or a tag at the next frame a second one
// confirms ([freeHeads.borne]) or that ends at end. Where f's frame states no bitrate and no length
// is found for it, its frames cannot be followed, so its count stands.
func endsFrame(src core.ReaderAtSized, f mpegInfo, off, end, limit int64) (bool, error) {
	if frameLength(f) == 0 {
		return true, nil
	}
	from := max(off, end-countSpan(f))
	w, err := bits.ReadWithin(src, from, end-from, limit)
	if err != nil || w == nil {
		return false, err
	}
	var heads freeHeads
	resync := func(i int) (int, bool) {
		j, _, ok := firstFrame(w, i, func(w []byte, k int, _ mpegInfo) bool {
			h, ok := heads.sized(&f, w, k, true)
			return ok && frameLength(h) > 0 && (k+frameLength(h) == len(w) || heads.borne(w, k, h, true))
		})
		return j, ok
	}
	i, ok := 0, true
	if from > off {
		i, ok = resync(0)
	}
	for last := f; ok && i < len(w); {
		if h, frame := heads.sized(&last, w, i, true); frame && frameLength(h) > 0 {
			i, last = i+frameLength(h), h
			continue
		}
		i, ok = resync(i + 1)
	}
	return ok && i == len(w), nil
}

// minFrameLen is the shortest frame f's stream can hold: its version, layer and rate at the lowest
// bitrate its channel mode allows, unpadded. MPEG-1 Layer II allows 32 to 56 kbps in mono only. The
// frames of a free-format stream share one length.
func minFrameLen(f mpegInfo) int {
	if f.frameBitrate == 0 && f.freeLen > 0 {
		return f.freeLen
	}
	index := 1
	if f.version == 1 && f.layer == 2 && f.channels == 2 {
		index = 4
	}
	f.frameBitrate = bitrateTable[bitrateGroup(f.version)][f.layer-1][index] * 1000
	f.header[2] &^= 2
	return frameLength(f)
}

// chainEnd follows the frames of w, which runs to the end of its range, that agree with f, from the
// first one a second frame confirms ([freeHeads.borne]) or that ends w, goes on past the ID3 tags a
// file joined there opens with where the stream goes on past them ([joint]), no more of their frames
// stepped over than maxElements, and picks the chain up again at the next such frame wherever else it
// breaks, the last frame before handing on the length of its free-format frames: past where the
// frames of the tags there end, not inside them. Wherever a frame of the stream may stand one of
// another kind may open ([opensOther]), whose frames the chain then follows.
func chainEnd(w []byte, f mpegInfo, maxElements int) chain {
	src := core.BytesSource(w)
	// In memory, no read of w fails, nor is one over the limit of its length.
	limits := bits.Limits{MaxAllocBytes: int64(len(w)), MaxElements: maxElements}
	c := chain{end: -1, first: len(w)}
	var heads freeHeads
	last := f
	for pos := 0; ; {
		var h mpegInfo
		i, _, ok := firstFrame(w, pos, func(w []byte, i int, _ mpegInfo) (ok bool) {
			if h, ok = heads.sized(&last, w, i, true); ok {
				return i+frameLength(h) == len(w) || heads.borne(w, i, h, true)
			}
			h, ok = opensOther(w[i:], last)
			return ok
		})
		if !ok {
			return c
		}
		if pos == 0 {
			c.first = i
		}
		if c.end >= 0 {
			c.gap += i - c.end
		}
		q, past := i, 0 // where the chain ends, and where the search for the next goes on
		for {
			c.last, c.kind = q, h
			q += frameLength(h)
			if q > len(w) {
				c.end, c.over = -1, q
				return c
			}
			if q == len(w) {
				c.end = q
				return c
			}
			next, ok := nextFrame(&heads, h, w, q)
			if !ok {
				past = q
				if !id3.OpensJoint(w[q:]) {
					break
				}
				p, _, _ := joint(src, h, int64(q), int64(len(w)), limits)
				if !p.On {
					past = int(p.From)
					break
				}
				q, c.tags = int(p.At), c.tags+p.Tags
				next, _ = nextFrame(&heads, h, w, q)
			}
			h = next
		}
		c.end, pos, last = q, past, h
	}
}

// nextFrame is the frame at w[i:] behind h's: one of its stream whose length is told, or the first of a
// stream of another kind ([opensOther]). w runs to the end of its range.
func nextFrame(heads *freeHeads, h mpegInfo, w []byte, i int) (mpegInfo, bool) {
	if g, ok := heads.sized(&h, w, i, true); ok {
		return g, frameLength(g) > 0
	}
	return opensOther(w[i:], h)
}

// opensFrame returns the stream b opens a frame of that the bytes behind it bear out, told by a
// frame of it: f's, a second frame as a rule ([freeHeads.borne]), or one of another kind
// ([opensOther]). ends is as [freeHeads.sized] takes it.
func opensFrame(b []byte, f mpegInfo, ends bool) (mpegInfo, bool) {
	var heads freeHeads
	if h, ok := heads.sized(&f, b, 0, ends); ok {
		return f, heads.borne(b, 0, h, ends)
	}
	return opensOther(b, f)
}

// opening reads what opens at at, short of end, as far as shows a frame there ([opensFrame]):
// maxFrameLen+4 bytes, and once more where they open with a frame they do not bear out: [borneSpan]
// of them for one of f's stream, as the frames behind a damaged header or a free-format frame's
// length lie further, and otherSpan for one of another kind. Reads are as [bits.ReadWithin] makes
// them.
func opening(src core.ReaderAtSized, f mpegInfo, at, end, limit int64) ([]byte, error) {
	b, err := bits.ReadWithin(src, at, min(end-at, maxFrameLen+4), limit)
	if err != nil || b == nil {
		return nil, err
	}
	ends := at+int64(len(b)) == end
	if _, ok := opensFrame(b, f, ends); ok {
		return b, nil
	}
	span := 0
	var heads freeHeads
	if h, ok := heads.sized(&f, b, 0, ends); ok {
		span = borneSpan(h)
	} else if g, ok := decodeHeader(b); ok && g.frameBitrate > 0 {
		span = otherSpan
	}
	if n := min(end-at, int64(span)); n > int64(len(b)) {
		if more, err := bits.ReadWithin(src, at, n, limit); err != nil || more != nil {
			return more, err
		}
	}
	return b, nil
}

// joint passes the ID3 tags that open at off, short of end, between joined streams of f's, as
// [id3.PassJoint] passes them, and returns what it finds, with the stream it asked.
func joint(src core.ReaderAtSized, f mpegInfo, off, end int64, limits bits.Limits) (id3.JointPass, *joined, error) {
	s := &joined{src: src, f: f, end: end, limit: limits.MaxAllocBytes}
	p, err := id3.PassJoint(src, off, end, limits, s)
	return p, s, err
}

// opened returns the bytes from at as [opening] reads them, those opened last where they lie there.
func (s *joined) opened(at int64) ([]byte, error) {
	if s.asked && s.at == at {
		return s.b, nil
	}
	return opening(s.src, s.f, at, s.end, s.limit)
}

// joined is f's stream short of end in src, past the ID3 tags between joined streams, as
// [id3.PassJoint] asks of it. What it was asked last is kept: at, the bytes opened there, b, and
// what they open with.
type joined struct {
	src           core.ReaderAtSized
	f             mpegInfo
	end, limit    int64
	asked         bool
	at            int64
	b             []byte
	frame, header bool
}

// Opens reads what opens at at as [opening] reads it: a frame of the stream that the bytes behind it
// bear out, or the first of one of another kind ([opensFrame]), a header frame where it holds a VBR
// header.
func (s *joined) Opens(at int64) (frame, header bool, err error) {
	if s.asked && at == s.at {
		return s.frame, s.header, nil
	}
	b, err := opening(s.src, s.f, at, s.end, s.limit)
	if err != nil {
		return false, false, err
	}
	ends := at+int64(len(b)) == s.end
	f, frame := opensFrame(b, s.f, ends)
	s.asked, s.at, s.b, s.frame, s.header = true, at, b, frame, frame && readHead(f, b, ends).vbrHeader
	return s.frame, s.header, nil
}

// Runs follows the frames of the stream from at, the bytes up to to read walkBuffer of them at a
// time, and reports whether one ends at to.
func (s *joined) Runs(at, to int64) (bool, error) {
	last := s.f
	var heads freeHeads
	for at < to {
		w, err := bits.ReadWithin(s.src, at, min(to-at, walkBuffer), s.limit)
		if err != nil || w == nil {
			return false, err
		}
		heads.reset()
		i, ends := 0, at+int64(len(w)) == to
		for i+4 <= len(w) {
			h, ok := heads.sized(&last, w, i, ends)
			if n := frameLength(h); ok && n > 0 {
				i, last = i+n, h
				continue
			}
			return false, nil
		}
		if i == 0 {
			return false, nil
		}
		at += int64(i)
	}
	return at == to, nil
}

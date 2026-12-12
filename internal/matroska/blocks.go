package matroska

import (
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/colespringer/waxlabel/internal/bits"
	"github.com/colespringer/waxlabel/internal/core"
	"github.com/colespringer/waxlabel/internal/flac"
	"github.com/colespringer/waxlabel/internal/frames"
	"github.com/colespringer/waxlabel/internal/mp3"
	"github.com/colespringer/waxlabel/internal/mpeg4audio"
)

// A track's length comes from its blocks. In a file that holds no video every block is walked, and
// a track whose codec's frames are counted is its frames' samples less its CodecDelay and every
// DiscardPadding. Any other track runs from its first block to the end of its last; where its
// codec's frames each hold one count of samples, the span between the two is rounded to whole
// frames, and an Opus track's to 2.5 ms, every Opus frame's multiple, as millisecond timestamps
// leave it under half of that off. A video track of more than one block makes the file a movie,
// whose clusters are walked on only until each audio track shows its first block, and at most
// movieClusters on: each audio track's last block is found from the last cluster back, and a track
// whose first the walk did not see runs from 0.

const (
	// blockWindow is how much of a cluster a read of its block headers and frame heads takes at once.
	blockWindow = 64 << 10
	// headMax is the most of a frame a count reads: the longest FLAC frame header.
	headMax = 16
	// tailClusters is how many of the last clusters the walk keeps to find the last blocks in.
	tailClusters = 1024
	// movieClusters is how many clusters past the one that made the file a movie the walk looks on
	// for an audio track's first block.
	movieClusters = 16
	// maxTicks bounds timestamps and durations, so their sums and products stay in range.
	maxTicks = 1 << 52
)

// counter gives the samples a frame decodes to, from its first bytes (header removal's first) and
// its size, the stripped bytes counted; ok is false for one it cannot measure.
type counter func(head []byte, size int64) (n uint64, ok bool)

// lastBlock is a track's last block seen: its timestamp and BlockDuration (-1 for none) in
// TimestampScale units, its frames, their samples where measured, and its DiscardPadding in ns.
type lastBlock struct {
	at, duration int64
	frames       int
	samples      uint64
	measured     bool
	padding      int64
	start, end   int64 // the block's data, to measure it again
}

// lengthTrack is what the walk takes of an audio track and finds in its blocks.
type lengthTrack struct {
	rate     int    // the rate its frames count at: an Opus track's 48 kHz, else the track's
	delay    int64  // CodecDelay, ns
	preSkip  uint64 // OpusHead's pre-skip, for an Opus track that states no CodecDelay
	perFrame int64  // DefaultDuration, ns
	strip    []byte // the first bytes header removal took off every frame, at most headMax of them
	stripped int64  // how many it took
	opaque   bool   // frames compressed but by header removal, or encrypted
	head     int    // how many first bytes of a frame its count reads
	sbr      *mpeg4audio.Implicit
	// unit is the samples at rate that each frame of the track's codec holds, for a codec whose
	// frames all hold one count (Opus's 120, which every Opus frame is a multiple of); 0 for none.
	// Where fromFrame is set, the first frame that measures gives it.
	unit      uint64
	fromFrame bool
	// newCounter makes the track's count for a walk, one that starts inside the stream where mid
	// is set; nil where its codec's frames are not counted.
	newCounter func(mid bool) counter
	count      counter // the forward walk's
	tailCount  counter // the walk back's, for the cluster it walks
	done       bool    // the walk back found its last block
	wantPrev   bool    // and looks on back for the block before it, which nothing else times

	samples uint64 // every block's frames' samples
	padding uint64 // every block's DiscardPadding, as samples at rate
	unsure  bool   // a frame did not measure
	seen    bool
	last    lastBlock
	// The block before the last, where the walk saw one, and the track's first block and its
	// second's timestamp, from the forward walk.
	prev, first                  lastBlock
	hasPrev, hasFirst, hasSecond bool
	secondAt                     int64
}

// lengthWalk reads the tracks' lengths from the blocks of the Segment's clusters.
type lengthWalk struct {
	src      core.ReaderAtSized
	limit    int64
	tracks   []lengthTrack // in the order of the doc's tracks
	byNumber map[uint64]int
	videos   map[uint64]int // each video track's blocks seen, by track number
	movie    bool           // a video track of more than one block: the walk seeks only the audio
	movieAt  int            // the cluster, counted from 1, whose block made the file a movie
	read     bool           // the Tracks were read: the forward walk can run
	early    bool           // a cluster came ahead of the Tracks
	missed   bool           // a cluster went unwalked
	clusters int
	ring     [][2]int64
	next     int
	cut      int64  // bytes the outermost element the file's end cuts declares past it
	cutName  string // what that element is
	win      window
	sizes    [256]int64
	headBuf  [headMax]byte
	frameBuf []byte // an AAC frame the SBR probe reads
	ts       int64  // the cluster's Timestamp
}

func newLengthWalk(src core.ReaderAtSized, limit int64) *lengthWalk {
	return &lengthWalk{src: src, limit: limit, byNumber: map[uint64]int{}, videos: map[uint64]int{}}
}

// addVideo takes a video track's number.
func (lw *lengthWalk) addVideo(number uint64) { lw.videos[number] = 0 }

// window serves a cluster's small reads from one buffer filled forward from where a read falls
// outside it, never past the cluster's end; a read longer than the buffer goes to the source.
type window struct {
	src core.ReaderAtSized
	buf []byte
	off int64
	n   int
	end int64
}

func (w *window) Size() int64 { return w.src.Size() }

func (w *window) ReadAt(p []byte, off int64) (int, error) {
	if i := off - w.off; i >= 0 && i+int64(len(p)) <= int64(w.n) {
		return copy(p, w.buf[i:w.n]), nil
	}
	if len(p) > len(w.buf) || off < 0 || off+int64(len(p)) > w.end {
		return w.src.ReadAt(p, off)
	}
	n := min(int64(len(w.buf)), w.end-off)
	if err := bits.ReadFullAt(w.src, w.buf[:n], off); err != nil {
		w.n = 0
		return 0, err
	}
	w.off, w.n = off, int(n)
	return copy(p, w.buf[:n]), nil
}

// addTrack takes an audio track as parseTrackEntry read it: t its properties, codecID, its
// CodecPrivate's first bytes (all of a Vorbis one), the AAC config where one parsed, and the core
// rate its Audio element states.
func (lw *lengthWalk) addTrack(t core.AudioTrack, number uint64, codecID string, private []byte, asc *mpeg4audio.Config,
	coreRate int, delay, perFrame int64, enc encodings) {
	lt := lengthTrack{rate: t.SampleRate, delay: delay, perFrame: perFrame,
		strip: enc.strip, stripped: enc.stripped, opaque: enc.opaque}
	fixed := func(n uint64) {
		lt.unit = n
		lt.newCounter = func(bool) counter {
			return func([]byte, int64) (uint64, bool) { return n, true }
		}
	}
	switch {
	case codecID == "A_OPUS":
		lt.rate, lt.head, lt.unit = 48000, 2, 120
		if len(private) >= 12 && string(private[:8]) == "OpusHead" {
			lt.preSkip = uint64(binary.LittleEndian.Uint16(private[10:12]))
		}
		lt.newCounter = func(bool) counter {
			return func(head []byte, _ int64) (uint64, bool) {
				n, _ := frames.Opus(head) // a packet no decoder takes plays nothing
				return uint64(n), true
			}
		}
	case codecID == "A_VORBIS":
		id, setup, ok := xiphHeaders(private)
		if _, vok := frames.NewVorbis(id, setup); !ok || !vok {
			break
		}
		lt.head = 1
		lt.newCounter = func(mid bool) counter {
			v, _ := frames.NewVorbis(id, setup)
			return func(head []byte, _ int64) (uint64, bool) {
				// A packet adds a quarter of the block before it, which a walk from inside the
				// stream has not seen for its first.
				n, known := v.Next(head), !mid
				mid = false
				return n, known
			}
		}
	case codecID == "A_FLAC":
		lt.head = headMax
		// A STREAMINFO whose least block size is its most states fixed blocking.
		if t.MinBlockSize > 0 && t.MinBlockSize == t.MaxBlockSize {
			lt.unit = uint64(t.MaxBlockSize)
		}
		lt.newCounter = func(bool) counter {
			return func(head []byte, _ int64) (uint64, bool) {
				n, ok := flac.FrameSamples(head, t)
				return uint64(n), ok
			}
		}
	case codecID == "A_MPEG/L1" || codecID == "A_MPEG/L2" || codecID == "A_MPEG/L3":
		lt.head, lt.fromFrame = 4, true
		lt.newCounter = func(bool) counter {
			return func(head []byte, _ int64) (uint64, bool) {
				n, ok := mp3.FrameSamples(head)
				return uint64(n), ok
			}
		}
	case strings.HasPrefix(codecID, "A_AAC") && (asc == nil || countedAAC(asc.ObjectType)):
		// With no config, the CodecID names a profile of 1024-sample frames.
		n, core := uint64(1024), coreRate
		if asc != nil {
			if asc.Frame960 {
				n = 960
			}
			if asc.SampleRate > 0 {
				core = asc.SampleRate
			}
		}
		if core > 0 && t.SampleRate == 2*core { // SBR played at twice the core rate
			n *= 2
		}
		fixed(n)
		lt.sbr = newSBRProbe(asc, enc)
	case strings.HasPrefix(codecID, "A_AAC"):
		// mkvmerge states 1024 samples a frame for AAC-ELD's 480 or 512.
		lt.perFrame = 0
	case strings.HasPrefix(codecID, "A_AC3"):
		fixed(1536)
	case codecID == "A_EAC3":
		lt.head, lt.fromFrame = 6, true
		lt.newCounter = func(bool) counter {
			return func(head []byte, _ int64) (uint64, bool) {
				n, ok := frames.EAC3(head)
				return uint64(n), ok
			}
		}
	case strings.HasPrefix(codecID, "A_DTS"):
		lt.head, lt.fromFrame = 9, true
		lt.newCounter = func(bool) counter {
			return func(head []byte, _ int64) (uint64, bool) {
				n, ok := frames.DTS(head, t.SampleRate)
				return uint64(n), ok
			}
		}
	case strings.HasPrefix(codecID, "A_PCM/"):
		if width := int64(t.Channels) * int64((t.BitsPerSample+7)/8); width > 0 {
			lt.newCounter = func(bool) counter {
				return func(_ []byte, size int64) (uint64, bool) { return uint64(size / width), true }
			}
		}
	}
	if lt.opaque {
		lt.newCounter = nil
	}
	if lt.newCounter != nil {
		lt.count = lt.newCounter(false)
	}
	if _, dup := lw.byNumber[number]; !dup {
		lw.byNumber[number] = len(lw.tracks)
	}
	lw.tracks = append(lw.tracks, lt)
}

// countedAAC reports whether an AAC core object type's frames are the 1024 or 960 samples its
// config states: Main, LC, SSR, LTP and scalable. Low-delay, USAC and the other types code frames
// of other lengths, and are timed by their blocks.
func countedAAC(objectType int) bool {
	switch objectType {
	case 1, 2, 3, 4, 6:
		return true
	}
	return false
}

// newSBRProbe is the probe of an AAC track's frames, nil where its config leaves nothing to them or
// the frames cannot be parsed as they are stored.
func newSBRProbe(asc *mpeg4audio.Config, enc encodings) *mpeg4audio.Implicit {
	if enc.stripped > 0 || enc.opaque {
		return nil
	}
	return mpeg4audio.NewImplicit(asc)
}

// xiphHeaders splits a Vorbis CodecPrivate, its three headers in Xiph lacing, into the
// identification and setup headers.
func xiphHeaders(p []byte) (id, setup []byte, ok bool) {
	if len(p) < 1 || p[0] != 2 {
		return nil, nil, false
	}
	at := 1
	var sizes [2]int
	for i := range sizes {
		for {
			if at >= len(p) {
				return nil, nil, false
			}
			b := p[at]
			at++
			sizes[i] += int(b)
			if b != 255 {
				break
			}
		}
	}
	if sizes[0]+sizes[1] > len(p)-at {
		return nil, nil, false
	}
	return p[at : at+sizes[0]], p[at+sizes[0]+sizes[1]:], true
}

// encodings is how a track's frames are encoded ([parseEncodings]).
type encodings struct {
	strip    []byte
	stripped int64
	opaque   bool
}

// parseEncodings reads a track's ContentEncodings: the bytes header removal strips from the head
// of every frame, or that the frames are compressed otherwise or encrypted, which leaves them
// unreadable. An encoding whose scope leaves the frames out does not touch them. Only a fatal error
// ([bits.Fatal]) fails the parse.
func parseEncodings(src core.ReaderAtSized, encs element, depth *bits.Depth, limit int64) (encodings, error) {
	var out encodings
	err := eachChild(src, encs.dataStart, encs.dataEnd, depth, limit, func(enc element) error {
		if enc.id != idContentEnc {
			return nil
		}
		scope, typ, algo := uint64(1), uint64(0), uint64(0)
		var settings element
		var encrypted, compressed bool
		err := eachChild(src, enc.dataStart, enc.dataEnd, depth, limit, func(el element) error {
			var err error
			switch el.id {
			case idContentEncScope:
				scope, err = readUint(src, el, limit)
			case idContentEncType:
				typ, err = readUint(src, el, limit)
			case idContentEncrypt:
				encrypted = true
			case idContentComp:
				compressed = true
				err = eachChild(src, el.dataStart, el.dataEnd, depth, limit, func(c element) error {
					var err error
					switch c.id {
					case idContentCompAlgo:
						algo, err = readUint(src, c, limit)
					case idContentCompSet:
						settings = c
					}
					return err
				})
			}
			return err
		})
		if err != nil {
			return err
		}
		if scope&1 == 0 {
			return nil
		}
		if typ != 0 || encrypted || !compressed || algo != 3 || out.stripped > 0 {
			out.opaque = true
			return nil
		}
		b, err := readBytesPrefix(src, settings, headMax, limit)
		if err != nil {
			return err
		}
		out.strip, out.stripped = b, settings.dataLen()
		return nil
	})
	return out, bits.Fatal(err)
}

// tracksRead notes a Tracks element read: the clusters behind it can be walked, and a cluster
// ahead of it went unwalked.
func (lw *lengthWalk) tracksRead() {
	lw.early = lw.early || lw.clusters > 0
	lw.missed = lw.missed || lw.early
	lw.read = true
}

// cluster takes a Cluster of the Segment: it walks its blocks where it can, and keeps it among the
// last.
func (lw *lengthWalk) cluster(ctx context.Context, el element) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	lw.clusters++
	if el.clamped {
		lw.cutAt(el)
	}
	if len(lw.ring) < tailClusters {
		lw.ring = append(lw.ring, [2]int64{el.dataStart, el.dataEnd})
	} else {
		lw.ring[lw.next] = [2]int64{el.dataStart, el.dataEnd}
	}
	lw.next = (lw.next + 1) % tailClusters
	if !lw.read || lw.movie && !lw.seeking() {
		lw.missed = true
		return nil
	}
	return lw.walkCluster(el.dataStart, el.dataEnd, false)
}

// seeking reports whether a movie's forward walk takes the cluster: an audio track has shown no
// block yet, and the cluster is at most movieClusters past the one that made the file a movie.
func (lw *lengthWalk) seeking() bool {
	if lw.clusters-lw.movieAt > movieClusters {
		return false
	}
	for i := range lw.tracks {
		if !lw.tracks[i].seen {
			return true
		}
	}
	return false
}

// cutAt notes an element whose declared size runs past the end of the file, the first one only:
// the outermost.
func (lw *lengthWalk) cutAt(el element) {
	if lw.cut == 0 && el.dataEnd == lw.src.Size() && !el.unknown {
		lw.cut = int64(min(el.declared, math.MaxInt64/2)) - (el.dataEnd - el.dataStart)
		lw.cutName = "block"
		if el.id == idCluster {
			lw.cutName = "Cluster"
		}
	}
}

// walkCluster walks the blocks of the cluster whose data is [start, end), each counted to its
// track, the forward walk's counts where tail is not set. It stops at a child that does not parse
// or whose size is unknown.
func (lw *lengthWalk) walkCluster(start, end int64, tail bool) error {
	if lw.win.buf == nil {
		size := int64(blockWindow)
		if lw.limit > 0 {
			size = min(size, lw.limit)
		}
		lw.win = window{src: lw.src, buf: make([]byte, size)}
	}
	lw.win.end, lw.win.n, lw.ts = end, 0, 0
	for off := start; off < end; {
		el, ok, err := readElement(&lw.win, off, end, lw.limit)
		if err != nil || !ok || el.unknown {
			return err
		}
		switch el.id {
		case idTimestamp:
			v, err := readUint(&lw.win, el, lw.limit)
			if err != nil {
				return err
			}
			lw.ts = int64(min(v, maxTicks))
		case idSimpleBlock:
			if el.clamped {
				lw.cutAt(el)
				break
			}
			if err := lw.block(el.dataStart, el.dataEnd, -1, 0, tail); err != nil {
				return err
			}
		case idBlockGroup:
			if err := lw.group(el, tail); err != nil {
				return err
			}
		}
		off = el.dataEnd
	}
	return nil
}

// group takes a BlockGroup: its Block, timed by the group's BlockDuration and trimmed by its
// DiscardPadding. A group the file's end cuts adds nothing, its Block whole or not, as ffmpeg drops
// it.
func (lw *lengthWalk) group(g element, tail bool) error {
	if g.clamped {
		lw.cutAt(g)
		return nil
	}
	var blk element
	var have bool
	dur, pad := int64(-1), int64(0)
	for off := g.dataStart; off < g.dataEnd; {
		el, ok, err := readElement(&lw.win, off, g.dataEnd, lw.limit)
		if err != nil {
			return err
		}
		if !ok || el.unknown {
			break
		}
		switch el.id {
		case idBlock:
			if !have {
				blk, have = el, true
			}
		case idBlockDuration:
			if !el.overruns() {
				v, err := readUint(&lw.win, el, lw.limit)
				if err != nil {
					return err
				}
				dur = int64(min(v, maxTicks))
			}
		case idDiscardPadding:
			v, err := readInt(&lw.win, el, lw.limit)
			if err != nil {
				return err
			}
			pad = v
		}
		off = el.dataEnd
	}
	if !have || blk.overruns() {
		return nil
	}
	return lw.block(blk.dataStart, blk.dataEnd, dur, pad, tail)
}

// block counts the block whose data is [start, end) to its track.
func (lw *lengthWalk) block(start, end, dur, pad int64, tail bool) error {
	number, timecode, n, at, ok, err := lw.blockHead(start, end)
	if err != nil || !ok {
		return err
	}
	i, ok := lw.byNumber[number]
	if !ok {
		// A cover-art picture is a video track of one block; a second makes the file a movie.
		if n, video := lw.videos[number]; video && !tail {
			lw.videos[number] = n + 1
			if n > 0 && !lw.movie {
				lw.movie, lw.missed, lw.movieAt = true, true, lw.clusters
			}
		}
		return nil
	}
	lt := &lw.tracks[i]
	lb := lastBlock{at: lw.ts + int64(timecode), duration: dur, frames: n, padding: max(pad, 0), start: start, end: end}
	count := lt.count
	if tail {
		if lt.done {
			return nil
		}
		count = lt.tailCount
	}
	if err := lw.measure(lt, count, n, at, &lb); err != nil {
		return err
	}
	if !tail && lt.sbr != nil {
		if err := lw.probe(lt.sbr, n, at); err != nil {
			return err
		}
	}
	if tail && lt.wantPrev { // the block before an untimed last one, in a cluster ahead of its own
		lt.prev, lt.hasPrev = lb, true
		return nil
	}
	if !tail {
		lt.samples += lb.samples
		lt.unsure = lt.unsure || !lb.measured
		lt.padding += uint64(nsToSamples(lb.padding, lt.rate))
		switch {
		case !lt.seen:
			lt.first, lt.hasFirst = lb, true
		case !lt.hasSecond:
			lt.secondAt, lt.hasSecond = lb.at, true
		}
	}
	if lt.seen {
		lt.prev, lt.hasPrev = lt.last, true
	}
	lt.seen, lt.last = true, lb
	return nil
}

// measure counts the n frames from at of the block lb, whose sizes lw.sizes holds, with count.
func (lw *lengthWalk) measure(lt *lengthTrack, count counter, n int, at int64, lb *lastBlock) error {
	if count == nil {
		return nil
	}
	lb.measured = true
	var s uint64
	for _, size := range lw.sizes[:n] {
		head, err := lw.frameHead(lt, at, size)
		if err != nil {
			return err
		}
		var ok bool
		s, ok = count(head, size+lt.stripped)
		if ok && lt.fromFrame && lt.unit == 0 {
			lt.unit = s
		}
		lb.samples += s
		lb.measured = lb.measured && ok
		at += size
	}
	// A decoder takes padding off the block's last frame and leaves it where it is more than that
	// frame holds, as ffmpeg's muxer writes it for Vorbis copied from Ogg.
	if lb.measured && uint64(nsToSamples(lb.padding, lt.rate)) > s {
		lb.padding = 0
	}
	return nil
}

// probe shows the n frames from at, whose sizes lw.sizes holds, to an AAC track's SBR probe until
// it has seen its frames. A frame longer than an AAC frame can be, or than the limit, abstains.
func (lw *lengthWalk) probe(p *mpeg4audio.Implicit, n int, at int64) error {
	if lw.frameBuf == nil {
		size := int64(mpeg4audio.MaxFrame)
		if lw.limit > 0 {
			size = min(size, lw.limit)
		}
		lw.frameBuf = make([]byte, size)
	}
	for _, size := range lw.sizes[:n] {
		if p.Done() {
			return nil
		}
		var frame []byte
		if size <= int64(len(lw.frameBuf)) {
			frame = lw.frameBuf[:size]
			if err := bits.ReadFullAt(&lw.win, frame, at); err != nil {
				return err
			}
		}
		p.Frame(frame)
		at += size
	}
	return nil
}

// frameHead returns the first bytes of the frame of size bytes at off that the track's count reads:
// the bytes header removal stripped, then the frame's own.
func (lw *lengthWalk) frameHead(lt *lengthTrack, off, size int64) ([]byte, error) {
	if lt.head == 0 {
		return nil, nil
	}
	h := lw.headBuf[:copy(lw.headBuf[:lt.head], lt.strip)]
	if need := min(int64(lt.head-len(h)), size); need > 0 {
		at := len(h)
		h = lw.headBuf[:at+int(need)]
		if err := bits.ReadFullAt(&lw.win, h[at:], off); err != nil {
			return nil, err
		}
	}
	return h, nil
}

// blockHead reads the head of the block whose data is [start, end): its track number, its timecode,
// and its frames' sizes into lw.sizes, laced as its flags say; at is where its first frame starts.
// ok is false for a head that does not parse, or lacing that does not fit the block.
func (lw *lengthWalk) blockHead(start, end int64) (number uint64, timecode int16, n int, at int64, ok bool, err error) {
	number, vn, _, ok, err := readVINT(&lw.win, start, end, lw.limit, false)
	if !ok {
		return 0, 0, 0, 0, false, err
	}
	p := start + vn
	var b [4]byte
	if end-p < 3 {
		return 0, 0, 0, 0, false, nil
	}
	if err := bits.ReadFullAt(&lw.win, b[:3], p); err != nil {
		return 0, 0, 0, 0, false, err
	}
	timecode, lacing := int16(binary.BigEndian.Uint16(b[:2])), b[2]&0x06
	p += 3
	if lacing == 0 {
		lw.sizes[0] = end - p
		return number, timecode, 1, p, true, nil
	}
	next := func() (byte, bool, error) {
		if p >= end {
			return 0, false, nil
		}
		if err := bits.ReadFullAt(&lw.win, b[3:], p); err != nil {
			return 0, false, err
		}
		p++
		return b[3], true, nil
	}
	c, ok, err := next()
	if !ok {
		return 0, 0, 0, 0, false, err
	}
	n = int(c) + 1
	var sum int64
	switch lacing {
	case 0x02: // Xiph: each size but the last a run of 255s and the byte that ends it
		for i := range n - 1 {
			var size int64
			for {
				v, ok, err := next()
				if !ok {
					return 0, 0, 0, 0, false, err
				}
				if size += int64(v); v != 255 {
					break
				}
			}
			if lw.sizes[i], sum = size, sum+size; sum > end-p {
				return 0, 0, 0, 0, false, nil
			}
		}
	case 0x04: // fixed: n frames of one size
		if (end-p)%int64(n) != 0 {
			return 0, 0, 0, 0, false, nil
		}
		for i := range n {
			lw.sizes[i] = (end - p) / int64(n)
		}
		return number, timecode, n, p, true, nil
	default: // EBML: the first size, then each next one's difference from it
		var size int64
		for i := range n - 1 {
			v, vn, _, ok, err := readVINT(&lw.win, p, end, lw.limit, false)
			if !ok {
				return 0, 0, 0, 0, false, err
			}
			p += vn
			if i == 0 {
				size = int64(min(v, uint64(end-p)+1)) // past the block either way
			} else {
				size += int64(v) - (1<<(7*vn-1) - 1)
			}
			if lw.sizes[i], sum = size, sum+size; size < 0 || size > end-p || sum > end-p {
				return 0, 0, 0, 0, false, nil
			}
		}
	}
	lw.sizes[n-1] = end - p - sum
	return number, timecode, n, p, true, nil
}

// readInt reads an EBML signed integer, 0 for one of another width or one that overruns its parent.
func readInt(src core.ReaderAtSized, el element, limit int64) (int64, error) {
	v, err := readUint(src, el, limit)
	if n := el.dataLen(); n > 0 && n < 8 && v&(1<<(8*n-1)) != 0 {
		v |= ^uint64(0) << (8 * n)
	}
	return int64(v), err
}

// nsToSamples is ns nanoseconds as samples at rate, rounded as a muxer rounds them; 0 for none.
func nsToSamples(ns int64, rate int) int64 {
	if ns <= 0 || rate <= 0 {
		return 0
	}
	return int64(math.Round(float64(ns) * float64(rate) / 1e9))
}

// finish sets each audio track's length: from the walk of every block where it ran, else from its
// first block and its last, found from the last clusters back; where no block times the track, Info
// Duration, but in a file cut short (cut, or an element the walk found cut) what the file holds.
// scale is the TimestampScale.
func (lw *lengthWalk) finish(ctx context.Context, tracks []core.AudioTrack, infoNs int64, scale uint64, cut bool) error {
	exact := !lw.missed
	if !exact {
		if err := lw.walkBack(ctx); err != nil {
			return err
		}
	}
	cut = cut || lw.cut > 0
	for i := range tracks {
		t, lt := &tracks[i], &lw.tracks[i]
		lt.sbr.Apply(t)
		var n uint64
		counted := exact && lt.count != nil && !lt.unsure && lt.seen
		if counted {
			n = lt.samples - min(lt.samples, lt.padding)
		} else {
			n, counted = lt.framed(scale, !lw.early)
		}
		if counted {
			delay := uint64(nsToSamples(lt.delay, lt.rate))
			if lt.delay == 0 {
				delay = lt.preSkip
			}
			n -= min(n, delay)
			if lt.rate != t.SampleRate && t.SampleRate > 0 {
				n = uint64(float64(n) * float64(t.SampleRate) / float64(lt.rate))
			}
			t.TotalSamples, t.Duration = n, core.SamplesToDuration(n, t.SampleRate)
			continue
		}
		ns := infoNs
		end, timed, ok := lt.end(scale, !lw.early)
		switch {
		case ok && (timed || infoNs <= 0):
			ns = int64(max(end, 0))
		case ok && cut: // the spacing from the block before can run a short last one past Info Duration
			ns = min(int64(max(end, 0)), infoNs)
		case cut:
			ns = 0
		}
		if ns > 0 {
			t.Duration = time.Duration(ns)
			t.TotalSamples = uint64(nsToSamples(ns, t.SampleRate))
		}
	}
	return nil
}

// end is where the track's last block ends, in ns, less the track's CodecDelay: its frames'
// samples where they measure, which a decoder plays whole, less its DiscardPadding; else its
// BlockDuration, which leaves the padding out, as ffmpeg writes it; else the track's
// DefaultDuration a frame, less the padding. ok is false where no block was seen. timed is false
// where nothing times that block, which then lasts as the spacing from the block before it gives,
// or not at all. Where the walk began with the file (fromStart) it counts from the track's first
// block, where it saw that, else from 0; and the timing that block claims past the samples it
// decodes comes off: ffmpeg times a first Vorbis packet, which decodes none.
func (lt *lengthTrack) end(scale uint64, fromStart bool) (end float64, timed, ok bool) {
	lb := lt.last
	if !lt.seen {
		return 0, false, false
	}
	var dur float64
	switch timed = true; {
	case lb.measured && lt.rate > 0:
		dur = float64(lb.samples)*1e9/float64(lt.rate) - float64(lb.padding)
	case lb.duration >= 0:
		dur = float64(lb.duration) * float64(scale)
	case lt.perFrame > 0:
		dur = float64(lt.perFrame)*float64(lb.frames) - float64(lb.padding)
	default:
		timed = false
		if p := lt.prev; lt.hasPrev && p.frames > 0 && lb.at > p.at {
			dur = float64(lb.at-p.at) * float64(scale) * float64(lb.frames) / float64(p.frames)
		}
	}
	delay := float64(lt.delay)
	if lt.delay == 0 && lt.rate > 0 {
		delay = float64(lt.preSkip) * 1e9 / float64(lt.rate)
	}
	at := lb.at
	if fromStart && lt.hasFirst {
		at -= lt.first.at
	}
	end = float64(at)*float64(scale) + dur - delay
	if f := lt.first; fromStart && lt.hasSecond && f.measured && lt.rate > 0 {
		end -= max(0, float64(lt.secondAt-f.at)*float64(scale)-float64(f.samples)*1e9/float64(lt.rate))
	}
	if math.IsNaN(end) || end >= 1<<62 {
		return 0, false, false
	}
	return end, timed, true
}

// framed is the samples at rate, before the CodecDelay comes off, of a track whose codec's frames
// each hold unit samples: the span from its first block to its last rounded to whole units, as
// millisecond timestamps leave it at most a millisecond off, under half a unit, then the last
// block's samples less its DiscardPadding. ok is false where the walk, begun with the file
// (fromStart), saw no first block, or the last block does not measure.
func (lt *lengthTrack) framed(scale uint64, fromStart bool) (n uint64, ok bool) {
	f, lb := lt.first, lt.last
	if lt.unit == 0 || !fromStart || !lt.hasFirst || !lt.seen || !lb.measured || lt.rate <= 0 || lb.at < f.at {
		return 0, false
	}
	span := float64(lb.at-f.at) * float64(scale) * float64(lt.rate) / 1e9
	if span >= 1<<62 {
		return 0, false
	}
	n = uint64(math.Round(span/float64(lt.unit)))*lt.unit + lb.samples
	return n - min(n, uint64(nsToSamples(lb.padding, lt.rate))), true
}

// walkBack finds each audio track's last block from the last cluster back, among those kept.
func (lw *lengthWalk) walkBack(ctx context.Context) error {
	left := len(lw.tracks)
	for i := range lw.tracks {
		lw.tracks[i].seen, lw.tracks[i].hasPrev = false, false
	}
	for k := range len(lw.ring) {
		if left == 0 {
			break
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		for i := range lw.tracks {
			if lt := &lw.tracks[i]; !lt.done && lt.newCounter != nil {
				lt.tailCount = lt.newCounter(true)
			}
		}
		n := len(lw.ring)
		c := lw.ring[((lw.next-1-k)%n+n)%n]
		if err := lw.walkCluster(c[0], c[1], true); err != nil {
			return err
		}
		for i := range lw.tracks {
			lt := &lw.tracks[i]
			if !lt.seen || lt.done {
				continue
			}
			if lt.wantPrev && lt.hasPrev && !lt.last.measured && lt.tailCount != nil {
				// The count has now seen the packets ahead of the last block's first: mkvmerge's
				// laced Vorbis, a block alone in the last cluster.
				if err := lw.remeasure(lt); err != nil {
					return err
				}
			}
			if lb := lt.last; lt.hasPrev || lb.measured || lb.duration >= 0 || lt.perFrame > 0 {
				lt.done = true
				left--
			} else {
				lt.wantPrev = true
			}
		}
	}
	return nil
}

// remeasure counts the track's last block again with its walk-back count.
func (lw *lengthWalk) remeasure(lt *lengthTrack) error {
	lb := lt.last
	_, _, n, at, ok, err := lw.blockHead(lb.start, lb.end)
	if err != nil || !ok {
		return err
	}
	lb.samples = 0
	if err := lw.measure(lt, lt.tailCount, n, at, &lb); err != nil {
		return err
	}
	lt.last = lb
	return nil
}

// truncated is the warning for a file whose end cuts an element short, where its Segment's size
// does not already say so.
func (lw *lengthWalk) truncated(ws []core.Warning) []core.Warning {
	if lw.cut <= 0 {
		return ws
	}
	return core.Warn(ws, core.WarnTruncatedAudio, fmt.Sprintf(
		"the last %s declares %d more byte(s) than the file holds; file may be truncated", lw.cutName, lw.cut))
}

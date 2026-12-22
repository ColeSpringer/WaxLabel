package matroska

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/colespringer/waxlabel/internal/bits"
	"github.com/colespringer/waxlabel/internal/core"
	"github.com/colespringer/waxlabel/internal/flac"
	"github.com/colespringer/waxlabel/internal/frames"
	"github.com/colespringer/waxlabel/internal/mp3"
	"github.com/colespringer/waxlabel/internal/mpeg4audio"
)

// A track's length comes from its blocks. Every cluster is walked, those ahead of the Tracks once
// they are read, and every block of an audio track, whatever other tracks share the file. A track
// whose codec's frames are counted is its frames' samples less its CodecDelay and every
// DiscardPadding, a TrueHD one's less what its last access unit ends short by. A packet that opens
// with no frame plays nothing, as the first of a recording copied from its middle, the rest of a
// frame. WMA is counted as an ASF file's is, over the whole stream ([frames.WMA]). A track whose
// frames are not counted, or most of whose packets measure as none, runs from
// its first block to the end of its last; where its codec's frames each hold one count of samples,
// the span between the two is rounded to whole frames, and an Opus track's to 2.5 ms, every Opus
// frame's multiple, as millisecond timestamps leave it under half of that off.

const (
	// blockWindow is how much of a cluster a read of its block headers and frame heads takes at most,
	// and blockProbe how much where it lands further than that past the last ([window]).
	blockWindow = 64 << 10
	blockProbe  = 4 << 10
	// headMax is the most of a frame a count reads: the head of an access unit of MLP.
	headMax = frames.MLPHead
	// maxTicks bounds timestamps and durations, so their sums and products stay in range.
	maxTicks = 1 << 52
)

// counter gives the samples a frame decodes to, from its first bytes (header removal's first) and
// its size, the stripped bytes counted; ok is false for one it cannot measure.
type counter func(head []byte, size int64) (n uint64, ok bool)

// timedBlock is a block of a track: its timestamp and BlockDuration (-1 for none) in TimestampScale
// units, its frames, their samples where measured, and its DiscardPadding in ns.
type timedBlock struct {
	at, duration int64
	frames       int
	samples      uint64
	measured     bool
	padding      int64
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
	count     counter // nil where its codec's frames are not counted
	// mlp counts an MLP or TrueHD track's instead, by the access units they hold, the last of which
	// lies at unitAt, unitLen bytes long. short is what those ahead of it end short by.
	mlp             *frames.MLP
	unitAt, unitLen int64
	short           uint64
	wma             frames.WMA // counts a WMA track's instead, the whole known once its last block is read

	samples uint64 // every block's frames' samples
	padding uint64 // every block's DiscardPadding, as samples at rate
	// How many of its packets measured, and how many opened with no frame its count knows.
	read, unread int
	blocks       int // seen
	// The track's first and last blocks, and the one before the last.
	first, prev, last timedBlock
}

// lengthWalk reads the tracks' lengths from the blocks of the Segment's clusters. Unmeasured, it
// reads of them only the first frames of an AAC track whose config leaves its SBR to them.
type lengthWalk struct {
	src        core.ReaderAtSized
	limit      int64
	unmeasured bool

	tracks   []lengthTrack // in the order of the doc's tracks
	byNumber map[uint64]int
	read     bool   // the Tracks were read: the clusters can be walked
	cut      int64  // bytes the outermost element the file's end cuts declares past it
	cutName  string // what that element is
	win      window
	sizes    [256]int64
	headBuf  [headMax]byte
	small    [4]byte // the bytes of a block's head [lengthWalk.blockHead] is at
	frameBuf []byte  // an AAC frame the SBR probe reads
	unitBuf  []byte  // an access unit of MLP
	wmaBuf   []byte  // a packet of WMA
	ts       int64   // the cluster's Timestamp
}

func newLengthWalk(src core.ReaderAtSized, limit int64, unmeasured bool) *lengthWalk {
	return &lengthWalk{src: src, limit: limit, unmeasured: unmeasured, byNumber: map[uint64]int{}}
}

// window serves a cluster's small reads from one buffer filled forward from where a read falls
// outside it, never past the cluster's end; a read longer than the buffer goes to the source. A fill
// opens at blockProbe bytes and doubles, up to the buffer's length, while each lands within that
// length of the last one's end: audio and small pictures are read as they come, in few reads, and a
// large picture costs the one that finds the block behind it. Measured cold on an SSD, a 2 GB movie
// of pictures of 16 to 48 KiB takes 0.5 s so, and one of 256 KiB pictures 1.7 s; fills of the
// buffer's length throughout took 0.5 and 2.4 s, and fills that grow only from where the last one's
// bytes were all read, 0.9 and 1.7 s.
type window struct {
	src  core.ReaderAtSized
	buf  []byte
	off  int64
	n    int
	end  int64
	fill int // how much the last fill asked for
	head [maxHeadLen]byte
}

func (w *window) Size() int64 { return w.src.Size() }

func (w *window) ReadAt(p []byte, off int64) (int, error) {
	past := off - (w.off + int64(w.n)) // the last fill's end
	if off >= w.off && past+int64(len(p)) <= 0 {
		return copy(p, w.buf[off-w.off:w.n]), nil
	}
	if len(p) > len(w.buf) || off < 0 || off+int64(len(p)) > w.end {
		return w.src.ReadAt(p, off)
	}
	if w.fill = 2 * w.fill; past > int64(len(w.buf)) {
		w.fill = 0
	}
	w.fill = min(max(w.fill, blockProbe, len(p)), len(w.buf))
	n := min(int64(w.fill), w.end-off)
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
		lt.count = func([]byte, int64) (uint64, bool) { return n, true }
	}
	switch {
	case codecID == "A_OPUS":
		lt.rate, lt.head, lt.unit = 48000, 2, 120
		if len(private) >= 12 && string(private[:8]) == "OpusHead" {
			lt.preSkip = uint64(binary.LittleEndian.Uint16(private[10:12]))
		}
		lt.count = func(head []byte, _ int64) (uint64, bool) {
			n, _ := frames.Opus(head) // a packet no decoder takes plays nothing
			return uint64(n), true
		}
	case codecID == "A_VORBIS":
		id, setup, ok := xiphHeaders(private)
		v, vok := frames.NewVorbis(id, setup)
		if !ok || !vok {
			break
		}
		lt.head = 1
		lt.count = func(head []byte, _ int64) (uint64, bool) { return v.Next(head), true }
	case codecID == "A_FLAC":
		lt.head = headMax
		// A STREAMINFO whose least block size is its most states fixed blocking.
		if t.MinBlockSize > 0 && t.MinBlockSize == t.MaxBlockSize {
			lt.unit = uint64(t.MaxBlockSize)
		}
		lt.count = func(head []byte, _ int64) (uint64, bool) {
			n, ok := flac.FrameSamples(head, t)
			return uint64(n), ok
		}
	case codecID == "A_MPEG/L1" || codecID == "A_MPEG/L2" || codecID == "A_MPEG/L3":
		lt.head, lt.fromFrame = 4, true
		lt.count = func(head []byte, _ int64) (uint64, bool) {
			n, ok := mp3.FrameSamples(head)
			return uint64(n), ok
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
		lt.head, lt.unit = 2, 1536
		lt.count = func(head []byte, _ int64) (uint64, bool) { return 1536, frames.AC3(head) }
	case codecID == "A_EAC3":
		lt.head, lt.fromFrame = 6, true
		lt.count = func(head []byte, _ int64) (uint64, bool) {
			n, ok := frames.EAC3(head)
			return uint64(n), ok
		}
	case strings.HasPrefix(codecID, "A_DTS"):
		lt.head, lt.fromFrame = 9, true
		lt.count = func(head []byte, size int64) (uint64, bool) {
			n, ok := frames.DTS(head, size, t.SampleRate)
			return uint64(n), ok
		}
	case strings.HasPrefix(codecID, "A_PCM/"):
		if width := int64(t.Channels) * int64((t.BitsPerSample+7)/8); width > 0 {
			lt.count = func(_ []byte, size int64) (uint64, bool) { return uint64(size / width), true }
		}
	case codecID == "A_TRUEHD" || codecID == "A_MLP":
		if lt.stripped == 0 {
			lt.head, lt.mlp = frames.MLPHead, &frames.MLP{}
		}
	case codecID == "A_ALAC":
		// The config opens with the samples in a frame.
		if len(private) == alacPrivateLen {
			if per := binary.BigEndian.Uint32(private); per > 0 && per <= 1<<20 {
				lt.head = 7
				lt.count = func(head []byte, _ int64) (uint64, bool) {
					n, ok := frames.ALAC(head, int(per))
					return uint64(n), ok
				}
			}
		}
	case codecID == "A_MS/ACM":
		if f, ok := frames.ParseWaveFormat(private); ok && lt.stripped == 0 {
			lt.wma = f.Counter()
		}
	case codecID == "A_WAVPACK4":
		lt.head = 4
		lt.count = func(head []byte, _ int64) (uint64, bool) {
			n, ok := frames.WavPack(head)
			return uint64(n), ok
		}
	}
	if lt.opaque || lw.unmeasured {
		lt.count, lt.mlp, lt.wma = nil, nil, nil
	}
	// The blocks of a number stated twice are the first track's. Those of a second Tracks element's
	// tracks, which no tool writes, went by ahead of it: Info Duration times them.
	if _, dup := lw.byNumber[number]; !dup && !lw.read {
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

// tracksRead notes the Tracks read: the clusters behind them are walked as they come, and those of
// ahead, the runs of clusters that came before them, here, as mkvpropedit moves Tracks that outgrow
// their place behind the clusters.
func (lw *lengthWalk) tracksRead(ctx context.Context, ahead [][2]int64, depth *bits.Depth) error {
	if lw.read {
		return nil
	}
	lw.read = true
	for _, run := range ahead {
		_, err := walkSegment(lw.src, run[0], run[1], depth, lw.limit, false, func(el element) error {
			if !lw.wantsBlocks() {
				return errBlocksRead
			}
			return lw.cluster(ctx, el)
		})
		if errors.Is(err, errBlocksRead) {
			break
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// errBlocksRead ends a walk of the clusters once no block is wanted.
var errBlocksRead = errors.New("matroska: no more blocks wanted")

// wantsBlocks reports whether the blocks ahead can still tell something of a track.
func (lw *lengthWalk) wantsBlocks() bool {
	if !lw.unmeasured {
		return len(lw.tracks) > 0
	}
	for _, i := range lw.byNumber {
		if p := lw.tracks[i].sbr; p != nil && !p.Done() {
			return true
		}
	}
	return false
}

// cluster takes a Cluster of the Segment, walking its blocks once the Tracks are read, while they
// are wanted.
func (lw *lengthWalk) cluster(ctx context.Context, el element) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if el.clamped {
		lw.cutAt(el)
	}
	if !lw.read || !lw.wantsBlocks() {
		return nil
	}
	return lw.walkCluster(el.dataStart, el.dataEnd)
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
// track, while they are wanted. It stops at a child that does not parse or whose size is unknown.
func (lw *lengthWalk) walkCluster(start, end int64) error {
	if lw.win.buf == nil {
		size := int64(blockWindow)
		if lw.limit > 0 {
			size = min(size, lw.limit)
		}
		lw.win = window{src: lw.src, buf: make([]byte, size)}
	}
	lw.win.end, lw.ts = end, 0
	for off := start; off < end && lw.wantsBlocks(); {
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
			if err := lw.block(el.dataStart, el.dataEnd, -1, 0); err != nil {
				return err
			}
		case idBlockGroup:
			if err := lw.group(el); err != nil {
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
func (lw *lengthWalk) group(g element) error {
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
	return lw.block(blk.dataStart, blk.dataEnd, dur, pad)
}

// block counts the block whose data is [start, end) to its track, where that is an audio track.
func (lw *lengthWalk) block(start, end, dur, pad int64) error {
	number, vn, ok, err := readVINT(&lw.win, start, end, lw.limit)
	if err != nil || !ok {
		return err
	}
	i, ok := lw.byNumber[number]
	if !ok {
		return nil
	}
	timecode, n, at, ok, err := lw.blockHead(start+vn, end)
	if err != nil || !ok {
		return err
	}
	lt := &lw.tracks[i]
	b := timedBlock{at: lw.ts + int64(timecode), duration: dur, frames: n, padding: max(pad, 0)}
	if err := lw.measure(lt, n, at, &b); err != nil {
		return err
	}
	if lt.sbr != nil {
		if err := lw.probe(lt.sbr, n, at); err != nil {
			return err
		}
	}
	lt.samples += b.samples
	lt.padding += uint64(nsToSamples(b.padding, lt.rate))
	if lt.blocks++; lt.blocks == 1 {
		lt.first = b
	}
	lt.prev, lt.last = lt.last, b
	return nil
}

// measure counts the n frames from at of the block b, whose sizes lw.sizes holds.
func (lw *lengthWalk) measure(lt *lengthTrack, n int, at int64, b *timedBlock) error {
	if !lt.counts() {
		return nil
	}
	b.measured = true
	var s uint64
	for _, size := range lw.sizes[:n] {
		var ok bool
		var err error
		if s, ok, err = lw.frameSamples(lt, at, size); err != nil {
			return err
		}
		switch {
		case !ok:
			s = 0
			lt.unread++
		case lt.fromFrame && lt.unit == 0:
			lt.unit = s
			fallthrough
		default:
			lt.read++
		}
		b.samples += s
		b.measured = b.measured && ok
		at += size
	}
	// A decoder takes padding off the block's last frame and leaves it where it is more than that
	// frame holds, as ffmpeg's muxer writes it for Vorbis copied from Ogg.
	if b.measured && uint64(nsToSamples(b.padding, lt.rate)) > s {
		b.padding = 0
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

// counts reports whether the track's codec's frames are counted.
func (lt *lengthTrack) counts() bool { return lt.count != nil || lt.mlp != nil || lt.wma != nil }

// frameSamples is the samples the frame of size bytes at off decodes to; ok is false for one the
// track's count cannot measure.
func (lw *lengthWalk) frameSamples(lt *lengthTrack, off, size int64) (n uint64, ok bool, err error) {
	if lt.wma != nil {
		size = min(size, int64(lt.wma.Reads()))
		if lw.limit > 0 && size > lw.limit {
			return 0, false, nil
		}
		lw.wmaBuf = slices.Grow(lw.wmaBuf[:0], int(size))[:size]
		if err := bits.ReadFullAt(&lw.win, lw.wmaBuf, off); err != nil {
			return 0, false, err
		}
		lt.wma.Packet(lw.wmaBuf)
		return 0, true, nil
	}
	if lt.mlp == nil {
		head, err := lw.frameHead(lt, off, size)
		if err != nil {
			return 0, false, err
		}
		n, ok = lt.count(head, size+lt.stripped)
		return n, ok, nil
	}
	for end := off + size; off < end; off += lt.unitLen {
		head, err := lw.frameHead(lt, off, end-off)
		if err != nil {
			return 0, false, err
		}
		if frames.MLPSync(head) { // where another stream may be joined to the one ahead
			short, err := lw.endsShort(lt, false)
			if err != nil {
				return 0, false, err
			}
			lt.short += short
		}
		unit, samples := lt.mlp.Unit(head)
		if unit == 0 || int64(unit) > end-off {
			return 0, false, nil
		}
		lt.unitAt, lt.unitLen = off, int64(unit)
		n += uint64(samples)
	}
	return n, true, nil
}

// endsShort is how many samples short of a whole one the last access unit walked of an MLP or TrueHD
// track ends; last says no more follow ([frames.MLP.Short]). The unit is read apart from the window
// where that does not hold it, which would move it back.
func (lw *lengthWalk) endsShort(lt *lengthTrack, last bool) (uint64, error) {
	if lt.mlp == nil || lt.unitLen == 0 {
		return 0, nil
	}
	if lw.unitBuf == nil {
		lw.unitBuf = make([]byte, frames.MLPUnit)
	}
	r, unit := io.ReaderAt(lw.src), lw.unitBuf[:lt.unitLen]
	if w := &lw.win; lt.unitAt >= w.off && lt.unitAt+lt.unitLen <= w.off+int64(w.n) {
		r = w
	}
	if err := bits.ReadFullAt(r, unit, lt.unitAt); err != nil {
		return 0, err
	}
	return uint64(lt.mlp.Short(unit, last)), nil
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

// blockHead reads the rest of a block's head behind its track number, p to end: its timecode, and its
// frames' sizes into lw.sizes, laced as its flags say; at is where its first frame starts. ok is
// false for a head that does not parse, or lacing that does not fit the block.
func (lw *lengthWalk) blockHead(p, end int64) (timecode int16, n int, at int64, ok bool, err error) {
	b := &lw.small
	if end-p < 3 {
		return 0, 0, 0, false, nil
	}
	if err := bits.ReadFullAt(&lw.win, b[:3], p); err != nil {
		return 0, 0, 0, false, err
	}
	timecode, lacing := int16(binary.BigEndian.Uint16(b[:2])), b[2]&0x06
	p += 3
	if lacing == 0 {
		lw.sizes[0] = end - p
		return timecode, 1, p, true, nil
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
		return 0, 0, 0, false, err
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
					return 0, 0, 0, false, err
				}
				if size += int64(v); v != 255 {
					break
				}
			}
			if lw.sizes[i], sum = size, sum+size; sum > end-p {
				return 0, 0, 0, false, nil
			}
		}
	case 0x04: // fixed: n frames of one size
		if (end-p)%int64(n) != 0 {
			return 0, 0, 0, false, nil
		}
		for i := range n {
			lw.sizes[i] = (end - p) / int64(n)
		}
		return timecode, n, p, true, nil
	default: // EBML: the first size, then each next one's difference from it
		var size int64
		for i := range n - 1 {
			v, vn, ok, err := readVINT(&lw.win, p, end, lw.limit)
			if !ok {
				return 0, 0, 0, false, err
			}
			p += vn
			if i == 0 {
				size = int64(min(v, uint64(end-p)+1)) // past the block either way
			} else {
				size += int64(v) - (1<<(7*vn-1) - 1)
			}
			if lw.sizes[i], sum = size, sum+size; size < 0 || size > end-p || sum > end-p {
				return 0, 0, 0, false, nil
			}
		}
	}
	lw.sizes[n-1] = end - p - sum
	return timecode, n, p, true, nil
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

// finish sets each audio track's length: its frames' samples where they are counted, else from its
// first block to the end of its last; where no block times the track, Info Duration, but in a file
// cut short (cut, or an element the walk found cut), or one the track shares with another, whose
// length that may be, what the file holds of it. scale is the TimestampScale. Unmeasured, it sets
// what the frames tell of SBR alone.
func (lw *lengthWalk) finish(tracks []core.AudioTrack, infoNs int64, scale uint64, cut, shared bool) error {
	cut = cut || lw.cut > 0
	for i := range tracks {
		t, lt := &tracks[i], &lw.tracks[i]
		lt.sbr.Apply(t)
		if lw.unmeasured {
			continue
		}
		if lt.wma != nil {
			lt.samples = uint64(lt.wma.Samples())
		}
		n, counted := lt.samples-min(lt.samples, lt.padding), lt.read > 0 && lt.read >= lt.unread
		if counted {
			short, err := lw.endsShort(lt, true)
			if err != nil {
				return err
			}
			n -= min(n, lt.short+short)
		} else {
			n, counted = lt.framed(scale)
		}
		if counted {
			delay := uint64(nsToSamples(lt.delay, lt.rate))
			switch {
			case lt.wma != nil: // the frames its decoder drops, which the count leaves out, are the encoder's delay too
				delay = 0
			case lt.delay == 0:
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
		end, timed, ok := lt.end(scale)
		switch {
		case ok && (timed || infoNs <= 0):
			ns = int64(max(end, 0))
		case ok && (cut || shared && lt.blocks > 1): // the spacing from the block before can run a short last one past Info Duration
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

// end is where the track's last block ends, in ns from where its first begins, less the track's
// CodecDelay: its frames' samples where they measure, which a decoder plays whole, less its
// DiscardPadding; else its BlockDuration, which leaves the padding out, as ffmpeg writes it; else the
// track's DefaultDuration a frame, less the padding. ok is false where no block was seen. timed is
// false where nothing times that block, which then lasts as the spacing from the block before it
// gives, or not at all.
func (lt *lengthTrack) end(scale uint64) (end float64, timed, ok bool) {
	b := lt.last
	if lt.blocks == 0 {
		return 0, false, false
	}
	var dur float64
	switch timed = true; {
	case b.measured && lt.rate > 0:
		dur = float64(b.samples)*1e9/float64(lt.rate) - float64(b.padding)
	case b.duration >= 0:
		dur = float64(b.duration) * float64(scale)
	case lt.perFrame > 0:
		dur = float64(lt.perFrame)*float64(b.frames) - float64(b.padding)
	default:
		timed = false
		if p := lt.prev; lt.blocks > 1 && p.frames > 0 && b.at > p.at {
			dur = float64(b.at-p.at) * float64(scale) * float64(b.frames) / float64(p.frames)
		}
	}
	delay := float64(lt.delay)
	if lt.delay == 0 && lt.rate > 0 {
		delay = float64(lt.preSkip) * 1e9 / float64(lt.rate)
	}
	end = float64(b.at-lt.first.at)*float64(scale) + dur - delay
	if math.IsNaN(end) || end >= 1<<62 {
		return 0, false, false
	}
	return end, timed, true
}

// framed is the samples at rate, before the CodecDelay comes off, of a track whose codec's frames
// each hold unit samples: the span from its first block to its last rounded to whole units, as
// millisecond timestamps leave it at most a millisecond off, under half a unit, then the last
// block's samples less its DiscardPadding. ok is false where the last block does not measure.
func (lt *lengthTrack) framed(scale uint64) (n uint64, ok bool) {
	f, b := lt.first, lt.last
	if lt.unit == 0 || lt.blocks == 0 || !b.measured || lt.rate <= 0 || b.at < f.at {
		return 0, false
	}
	span := float64(b.at-f.at) * float64(scale) * float64(lt.rate) / 1e9
	if span >= 1<<62 {
		return 0, false
	}
	n = uint64(math.Round(span/float64(lt.unit)))*lt.unit + b.samples
	return n - min(n, uint64(nsToSamples(b.padding, lt.rate))), true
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

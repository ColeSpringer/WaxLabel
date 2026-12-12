package flac

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/colespringer/waxlabel/internal/bits"
	"github.com/colespringer/waxlabel/internal/core"
)

// Tail walk: one small end window, grow only until a frame header is found.
// Past the cap, leave undiagnosed rather than scanning a multi-GB file. First the
// zeros the tail ends in are measured back from the tags in zeroStep reads, so the
// window opens on the frames before them; that scan stops likewise, at the
// allocation limit, and a longer run stays audio.
const (
	tailWindowStart = 64 << 10
	tailWindowCap   = 4 << 20
	zeroStep        = 64 << 10
	// maxFrameHeader is the longest frame header and how far the window reaches into
	// a zero run, so a header or CRC trailer running into the run reads as it would
	// with all of the run in the window.
	maxFrameHeader = 16
	// minFrameHeader is the shortest: sync and flags, block size and rate, channels and depth, a
	// one-byte coded number and the CRC-8.
	minFrameHeader = 6
)

// errPastEnd is a window past the end of the file, which places no end.
var errPastEnd = errors.New("flac: tail window past the end of the file")

// tailCandidate is a validated frame header in the tail window.
type tailCandidate struct {
	off        int
	start, end uint64
	hdr        frameHeader
}

// tailWalk is what the walk of the frames' tail finds: where the audio ends, -1 when the walk cannot
// tell, the length in samples, and the warnings it makes.
type tailWalk struct {
	end      int64
	samples  uint64
	warnings []core.Warning
}

// audioEnd walks the frames that start at start in src, given boundary, where the tags peeled from
// the end of the file begin. FLAC has no encoded byte length, so the end comes from frames (sync +
// header CRC-8, coded number, frame CRC-16): the end of the last frame, or boundary when the samples
// fall short of STREAMINFO's total, so a cut stream stays audio. It is -1 when the walk cannot tell:
// no byte of frames, a total of 0, frames past it, a tail no window up to the cap places, or a zero
// run at least as long as the scan bound, which it warns.
//
// The length is STREAMINFO's total unless that states none (0, or a piped WAV's placeholder in a
// header its encoder never finished, as placeholder reports) or more than the frames hold: then it
// is what they hold, the last frame's end where its CRC-16 places that end at the end of the audio,
// else its first sample, the frame cut. With no byte of frames it is 0; with too few for a frame
// header, 0 and a cut. Where the walk cannot tell, it is the total, none for a placeholder. A short
// total warns; with none, only a cut last frame does. A read over limit is refused, and one that
// fails inside the file is an error; ctx is checked before each.
func audioEnd(ctx context.Context, src core.ReaderAtSized, start, boundary int64, si core.AudioTrack, placeholder bool, limit int64) (tailWalk, error) {
	if boundary <= start {
		return tailWalk{end: -1}, nil
	}
	claim := si.TotalSamples
	if placeholder {
		claim = 0
	}
	w := tailWalk{end: -1, samples: claim}
	if boundary-start < minFrameHeader {
		if si.TotalSamples > 0 {
			w.end = boundary
		}
		w.samples, w.warnings = 0, walkWarnings(claim, 0, true)
		return w, nil
	}
	bound := max(limit/zeroStep, 1) * zeroStep // whole zeroStep reads within limit
	run, measured, err := zeroRun(ctx, src, start, boundary, bound, limit)
	if err == nil && !measured {
		w.warnings = core.WarnTrailing(nil, run, "at the end of the FLAC stream", fmt.Sprintf(
			"are zeros in a run at least as long as the %d-byte scan bound, the whole 64 KiB reads within the allocation limit, so they stay in the audio essence", bound))
		return w, nil
	}
	var v frameVerdict
	if err == nil {
		v, err = lastFrame(ctx, src, start, boundary-run+min(run, maxFrameHeader), si, claim, limit)
	}
	switch {
	case errors.Is(err, errPastEnd):
		return w, nil
	case err != nil:
		return w, err
	case !v.placed:
		return w, nil
	}
	switch {
	case si.TotalSamples == 0 || v.lastEnd > si.TotalSamples:
	case v.at >= 0:
		w.end = v.at
	default:
		w.end = boundary
	}
	if v.followed {
		return w, nil
	}
	w.samples, w.warnings = v.samples, walkWarnings(claim, v.samples, v.cut)
	return w, nil
}

// walkWarnings is what frames holding samples of a stream claiming claim warn: a total they fall
// short of, or with none, a cut last frame.
func walkWarnings(claim, samples uint64, cut bool) []core.Warning {
	switch {
	case claim > 0 && samples < claim:
		return core.Warn(nil, core.WarnTruncatedAudio, fmt.Sprintf(
			"STREAMINFO declares %d samples, but the frames hold %d; file may be truncated", claim, samples))
	case claim == 0 && cut:
		return core.WarnTruncated(nil, "the last FLAC frame")
	}
	return nil
}

// zeroRun measures the run of zero bytes that ends at boundary, reading back from it in zeroStep
// reads, down to start and no further than bound, a multiple of zeroStep. measured is false when
// those reads find only zeros and bytes are left before them; run then counts the bytes read.
func zeroRun(ctx context.Context, src core.ReaderAtSized, start, boundary, bound, limit int64) (run int64, measured bool, err error) {
	pos := boundary
	for range bound / zeroStep {
		if pos == start {
			break
		}
		n := min(zeroStep, pos-start)
		b, err := window(ctx, src, pos, n, limit)
		if err != nil {
			return 0, false, err
		}
		if k := len(bytes.TrimRight(b, "\x00")); k > 0 {
			return boundary - (pos - n + int64(k)), true, nil
		}
		pos -= n
	}
	return boundary - pos, pos == start, nil
}

// frameVerdict is what the tail walk makes of the last frame: whether one was placed, the samples
// the frames hold, whether the audio ends inside a frame, the last frame's end sample, and where it
// ends in bytes when it completes STREAMINFO's total whole, else -1. followed is a frame header behind
// it that STREAMINFO does not describe (its rate, channels or depth change), so the frames' count is
// unknown.
type frameVerdict struct {
	placed   bool
	samples  uint64
	cut      bool
	lastEnd  uint64
	at       int64
	followed bool
}

// lastFrame walks the frames in [start, end) back from end, in windows growing from tailWindowStart
// to tailWindowCap, and returns the verdict on the last one, unplaced when no window places it. A
// frame past claim, when it is not 0, leaves the stream unplaced.
func lastFrame(ctx context.Context, src core.ReaderAtSized, start, end int64, si core.AudioTrack, claim uint64, limit int64) (frameVerdict, error) {
	// Fixed strategy: frame number maps to samples only with constant block size.
	fixedUnit := 0
	if si.MinBlockSize == si.MaxBlockSize {
		fixedUnit = si.MinBlockSize
	}
	region := end - start
	for w := int64(tailWindowStart); ; w *= 4 {
		w = min(w, region, tailWindowCap)
		win, err := window(ctx, src, end, w, limit)
		if err != nil {
			return frameVerdict{}, err
		}
		st := scanTailWindow(win, si, fixedUnit, claim)
		if v, conclusive := tailVerdict(win, st, w == region, si); conclusive {
			if v.at >= 0 {
				v.at += end - w
			}
			return v, nil
		}
		// Fixed strategy without constant block size cannot be placed.
		if !st.haveFirst && st.fixedUnplaceable {
			return frameVerdict{}, nil
		}
		if w == region || w >= tailWindowCap {
			return frameVerdict{}, nil
		}
	}
}

// window reads the n bytes of src before end, after checking ctx, as [bits.ReadWithin] does; bytes
// past the end of the file are errPastEnd.
func window(ctx context.Context, src core.ReaderAtSized, end, n, limit int64) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	b, err := bits.ReadWithin(src, end-n, n, limit)
	if err == nil && b == nil {
		return nil, errPastEnd
	}
	return b, err
}

// chainDepth is how many candidates back, per strategy, a header may chain into: a header spelled
// by chance in a frame body between two real ones does not break their chain.
const chainDepth = 4

// tailScan is O(1) scan state: the last candidate an earlier one chains into exactly, the first
// candidate (anchor), poison flags, and the ends of the last chainDepth candidates per strategy.
type tailScan struct {
	last      tailCandidate
	have      bool
	first     tailCandidate
	haveFirst bool
	// overrun: header implies samples past the claimed total.
	overrun bool
	// fixedUnplaceable: fixed-strategy header but STREAMINFO block-size bounds differ.
	fixedUnplaceable bool
	ends             [2][chainDepth]uint64
	seen             [2]int
}

// scanTailWindow folds frame headers of this stream in win into a tailScan. A header past claim,
// when it is not 0, is an overrun.
func scanTailWindow(win []byte, si core.AudioTrack, fixedUnit int, claim uint64) tailScan {
	var st tailScan
	for i := 0; i+6 <= len(win); i++ {
		if win[i] != 0xFF || win[i+1]&0xFE != 0xF8 {
			continue
		}
		h, ok := decodeFrameHeader(win[i:], si)
		if !ok {
			continue
		}
		start := h.num
		if !h.variable {
			if fixedUnit == 0 {
				st.fixedUnplaceable = true
				continue
			}
			start = h.num * uint64(fixedUnit)
		}
		end := start + uint64(h.block)
		if claim > 0 && end > claim {
			st.overrun = true
			continue
		}
		c := tailCandidate{off: i, start: start, end: end, hdr: h}
		strat := 0
		if h.variable {
			strat = 1
		}
		if !st.haveFirst {
			st.first, st.haveFirst = c, true
		}
		ends := st.ends[strat][:min(st.seen[strat], chainDepth)]
		if slices.Contains(ends, c.start) {
			st.last, st.have = c, true
		}
		st.ends[strat][st.seen[strat]%chainDepth] = c.end
		st.seen[strat]++
	}
	return st
}

// tailVerdict reads one window scan. conclusive is false when a wider window might change the answer:
// no candidate, or none an earlier one chains into and no whole-region frame-zero anchor. Overrun
// streams are left unplaced. at is relative to win.
func tailVerdict(win []byte, st tailScan, wholeRegion bool, si core.AudioTrack) (v frameVerdict, conclusive bool) {
	v.at = -1
	if !st.haveFirst {
		return v, false
	}
	if st.overrun {
		return v, true
	}
	f, ok := st.last, st.have
	if !ok && wholeRegion && st.first.off == 0 && st.first.start == 0 {
		f, ok = st.first, true
	}
	if !ok {
		return v, false
	}
	v.placed, v.lastEnd = true, f.end

	// End via CRC-16 residue (frame incl. trailer checksums to 0). Zero padding keeps residue 0, so
	// ends form a run. Bound by worst-case frame size.
	raw := f.hdr.block * si.Channels * ((si.BitsPerSample + 7) / 8)
	scanEnd := min(f.off+raw+raw/4+4096, len(win))
	minEnd := f.off + f.hdr.size + 2 // a trailer cannot sit inside the header
	latest, runStart, prev := -1, -1, -1
	headerCut, followed := false, false
	c := uint16(0)
	for p := f.off; p <= scanEnd; p++ {
		if c == 0 && p >= minEnd {
			if p != prev+1 {
				runStart = p
			}
			prev, latest = p, p
			if p < len(win) && win[p] == 0xFF && (p+1 == len(win) || win[p+1]&0xFE == 0xF8) {
				// A frame header after: cut inside it, or whole and one this stream cannot read.
				if len(win)-p < maxFrameHeader {
					headerCut = true
				} else {
					followed = true
				}
			}
		}
		if p < scanEnd {
			c = crc16(c, win[p:p+1])
		}
	}

	if si.TotalSamples > 0 && f.end == si.TotalSamples {
		// The last frame completes the total: bytes after its end are junk, so use the run with the
		// latest hit. Runs of 1-2 trust the end (trailer low zeros extend the run backward; real zero
		// junk is longer); incidental hits in non-zero junk can only shrink.
		if latest < 0 {
			v.samples, v.cut = f.start, true
			return v, true
		}
		v.at = int64(runStart)
		if latest-runStart <= 2 {
			v.at = int64(latest)
		}
		v.samples = f.end
		return v, true
	}
	// Short of a total, or with none, only the true end sits at the end of the audio: a cut frame
	// passes a zero residue about once in 65536 bytes.
	switch {
	case followed:
		v.followed = true
	case latest == len(win):
		v.samples = f.end
	case headerCut:
		v.samples, v.cut = f.end, true
	default:
		v.samples, v.cut = f.start, true
	}
	return v, true
}

// Frame CRC-8 (poly 0x07) and CRC-16 (poly 0x8005), MSB-first, init 0, no final XOR.
// Not in stdlib; tables built here (same idea as bits' Ogg CRC).
const (
	frameCRC8Poly  = 0x07
	frameCRC16Poly = 0x8005
)

var (
	crc8Table  = makeCRC8Table()
	crc16Table = makeCRC16Table()
)

func makeCRC8Table() *[256]uint8 {
	var t [256]uint8
	for n := range 256 {
		c := uint8(n)
		for range 8 {
			if c&0x80 != 0 {
				c = (c << 1) ^ frameCRC8Poly
			} else {
				c <<= 1
			}
		}
		t[n] = c
	}
	return &t
}

func makeCRC16Table() *[256]uint16 {
	var t [256]uint16
	for n := range 256 {
		c := uint16(n) << 8
		for range 8 {
			if c&0x8000 != 0 {
				c = (c << 1) ^ frameCRC16Poly
			} else {
				c <<= 1
			}
		}
		t[n] = c
	}
	return &t
}

// frameHeader: num is frame number (fixed) or first-sample number (variable);
// block is sample count; size is header length including CRC-8.
type frameHeader struct {
	variable bool
	num      uint64
	block    int
	size     int
}

// Sample-rate codes 1-11 → Hz. 0 = STREAMINFO; 12-14 in header; 15 invalid.
var frameRateTable = [12]int{0, 88200, 176400, 192000, 8000, 16000, 22050, 24000, 32000, 44100, 48000, 96000}

// Sample-size codes → bits. 0 = STREAMINFO; 3 reserved.
var frameSampleSizeTable = [8]int{0, 8, 12, -1, 16, 20, 24, 32}

// FrameSamples returns the block size of the frame whose header opens head, validated against
// STREAMINFO as the tail walk validates one. The Ogg mapping measures its packets with it.
func FrameSamples(head []byte, si core.AudioTrack) (int, bool) {
	h, ok := decodeFrameHeader(head, si)
	return h.block, ok
}

// decodeFrameHeader validates sync, reserved fields, coded number, CRC-8, and
// agreement with STREAMINFO rate/channels/depth.
func decodeFrameHeader(b []byte, si core.AudioTrack) (frameHeader, bool) {
	if len(b) < 6 || b[0] != 0xFF || b[1]&0xFE != 0xF8 {
		return frameHeader{}, false
	}
	h := frameHeader{variable: b[1]&1 != 0}

	blockCode := b[2] >> 4
	rateCode := b[2] & 0x0F
	chCode := b[3] >> 4
	sizeCode := (b[3] >> 1) & 0x07
	if blockCode == 0 || rateCode == 15 || chCode >= 11 || b[3]&1 != 0 {
		return frameHeader{}, false
	}
	if depth := frameSampleSizeTable[sizeCode]; depth < 0 || (depth != 0 && depth != si.BitsPerSample) {
		return frameHeader{}, false
	}
	channels := int(chCode) + 1
	if chCode >= 8 { // left/side, right/side, mid/side: always two channels
		channels = 2
	}
	if channels != si.Channels {
		return frameHeader{}, false
	}

	// Frame number ≤31 bits (6 bytes); sample number ≤36 bits (7 bytes).
	maxNum := 6
	if h.variable {
		maxNum = 7
	}
	num, n, ok := decodeCodedNumber(b[4:], maxNum)
	if !ok {
		return frameHeader{}, false
	}
	h.num = num
	pos := 4 + n

	switch {
	case blockCode == 1:
		h.block = 192
	case blockCode <= 5:
		h.block = 576 << (blockCode - 2)
	case blockCode == 6:
		if pos >= len(b) {
			return frameHeader{}, false
		}
		h.block = int(b[pos]) + 1
		pos++
	case blockCode == 7:
		if pos+2 > len(b) {
			return frameHeader{}, false
		}
		h.block = (int(b[pos])<<8 | int(b[pos+1])) + 1
		pos += 2
	default:
		h.block = 256 << (blockCode - 8)
	}

	// Frame samples ≤ STREAMINFO max block size (last frame may be shorter).
	// Skip when bounds absent or below the 16-sample floor.
	if si.MaxBlockSize >= si.MinBlockSize && si.MaxBlockSize >= 16 && h.block > si.MaxBlockSize {
		return frameHeader{}, false
	}

	rate := 0
	switch {
	case rateCode <= 11:
		rate = frameRateTable[rateCode]
	case rateCode == 12:
		if pos >= len(b) {
			return frameHeader{}, false
		}
		rate = int(b[pos]) * 1000
		pos++
	default: // 13 (Hz) or 14 (tens of Hz)
		if pos+2 > len(b) {
			return frameHeader{}, false
		}
		rate = int(b[pos])<<8 | int(b[pos+1])
		if rateCode == 14 {
			rate *= 10
		}
		pos += 2
	}
	if rate != 0 && rate != si.SampleRate {
		return frameHeader{}, false
	}

	if pos >= len(b) || crc8(0, b[:pos]) != b[pos] {
		return frameHeader{}, false
	}
	h.size = pos + 1
	return h, true
}

// decodeCodedNumber: FLAC UTF-8-style number; lead high-bits give length (≤max),
// then 6 payload bits per continuation byte.
func decodeCodedNumber(b []byte, max int) (val uint64, n int, ok bool) {
	if len(b) == 0 {
		return 0, 0, false
	}
	lead := b[0]
	if lead&0x80 == 0 {
		return uint64(lead), 1, true
	}
	n = 2
	for mask := byte(0x20); lead&mask != 0; mask >>= 1 {
		n++
	}
	if lead&0x40 == 0 || n > max || n > len(b) {
		return 0, 0, false // bare continuation or too long
	}
	val = uint64(lead & (0x7F >> n))
	for _, c := range b[1:n] {
		if c&0xC0 != 0x80 {
			return 0, 0, false
		}
		val = val<<6 | uint64(c&0x3F)
	}
	return val, n, true
}

// crc8 continues a frame-header CRC over p.
func crc8(crc uint8, p []byte) uint8 {
	for _, b := range p {
		crc = crc8Table[crc^b]
	}
	return crc
}

// crc16 continues a frame CRC over p.
func crc16(crc uint16, p []byte) uint16 {
	for _, b := range p {
		crc = (crc << 8) ^ crc16Table[byte(crc>>8)^b]
	}
	return crc
}

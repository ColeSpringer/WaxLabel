package wavpack

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"

	"github.com/colespringer/waxlabel/internal/bits"
	"github.com/colespringer/waxlabel/internal/core"
	"github.com/colespringer/waxlabel/waxerr"
)

// Fixed 32-byte block header: "wvpk", size, version, 40-bit sample count and block
// index, block samples, flag word, decoded-data CRC.
const (
	blockMagic     = "wvpk"
	blockHeaderLen = 32
	// Supported stream version range.
	minVersion = 0x402
	maxVersion = 0x410
)

// Flag-word bits this package reports. Other bits are decoder state.
const (
	flagBytesPerSampleMask = 0x3
	flagMono               = 1 << 2
	flagHybrid             = 1 << 3
	flagFloat              = 1 << 7
	flagShiftShift         = 13
	flagShiftMask          = 0x1f
	flagRateIndexShift     = 23
	flagRateIndexMask      = 0xf
	flagInitialBlock       = 1 << 11
	flagFinalBlock         = 1 << 12
	flagDSD                = 1 << 31
	// totalSamplesUnknown: all-ones low uint32 when length was unknown at encode.
	// Check that field alone; the high byte is 0, so the assembled 40-bit value
	// is not the sentinel and would report ~27h of audio.
	totalSamplesUnknown = 1<<32 - 1
	// rateIndexUnknown: rate comes from an ID_SAMPLE_RATE sub-block.
	rateIndexUnknown = 15
)

// standardRates is the 4-bit rate-index table.
var standardRates = [15]int{
	6000, 8000, 9600, 11025, 12000, 16000, 22050, 24000,
	32000, 44100, 48000, 64000, 88200, 96000, 192000,
}

// Sub-block id bits and the two ids this parser reads. Low 6 bits = function;
// ID_LARGE / ID_ODD_SIZE adjust declared size.
const (
	subIDMask     = 0x3f
	subIDOddSize  = 0x40
	subIDLarge    = 0x80
	subIDSampleRt = 0x27 // ID_SAMPLE_RATE: 24-bit non-standard rate
	subIDDSD      = 0x0e // ID_DSD_BLOCK
)

// blockHeader is one decoded WavPack block header.
type blockHeader struct {
	blockSize uint32
	version   uint16
	// totalSamples is the 40-bit count; totalSamples32 is the low uint32 (unknown sentinel).
	totalSamples   uint64
	totalSamples32 uint32
	blockIndex     uint64
	blockSamples   uint32
	flags          uint32
}

// parseBlockHeader decodes the 32-byte header. avail is remaining bytes from this
// offset; a declared size past avail is refused (totalLen is the trailing-tag floor).
// Pass 0 to skip that check.
func parseBlockHeader(b []byte, avail int64) (blockHeader, error) {
	if len(b) < blockHeaderLen {
		return blockHeader{}, fmt.Errorf("%w: WavPack block header is %d bytes, need %d", waxerr.ErrInvalidData, len(b), blockHeaderLen)
	}
	if string(b[0:4]) != blockMagic {
		return blockHeader{}, fmt.Errorf("%w: missing wvpk block marker", waxerr.ErrInvalidData)
	}
	h := fields(b)
	if !h.supported() {
		return h, fmt.Errorf("%w: WavPack stream version %#x is outside the supported range %#x-%#x",
			waxerr.ErrUnsupportedFormat, h.version, minVersion, maxVersion)
	}
	// blockSize is bytes after the first 8; must cover the rest of the header.
	if h.blockSize < blockHeaderLen-8 {
		return h, fmt.Errorf("%w: WavPack block declares %d bytes, too small for its header", waxerr.ErrInvalidData, h.blockSize)
	}
	if avail > 0 && h.totalLen() > avail {
		return h, fmt.Errorf("%w: WavPack block declares %d bytes but only %d remain in the file",
			waxerr.ErrInvalidData, h.totalLen(), avail)
	}
	return h, nil
}

// fields decodes the fields of the header b opens with, of blockHeaderLen bytes at least, past its
// marker.
func fields(b []byte) blockHeader {
	h := blockHeader{
		blockSize: binary.LittleEndian.Uint32(b[4:8]),
		version:   binary.LittleEndian.Uint16(b[8:10]),
		// 40-bit counts: a high byte and a low uint32. The encoder stores the total plus
		// total/0xFFFFFFFF, which keeps the low word off the all-ones escape, so the high byte is
		// subtracted back out.
		totalSamples32: binary.LittleEndian.Uint32(b[12:16]),
		blockIndex:     uint64(b[10])<<32 | uint64(binary.LittleEndian.Uint32(b[16:20])),
		blockSamples:   binary.LittleEndian.Uint32(b[20:24]),
		flags:          binary.LittleEndian.Uint32(b[24:28]),
	}
	h.totalSamples = uint64(h.totalSamples32) + uint64(b[11])<<32 - uint64(b[11])
	return h
}

func (h blockHeader) supported() bool { return h.version >= minVersion && h.version <= maxVersion }

// damagedHeader decodes the header b opens with past its marker and size, either of which may be
// damaged. ok is false where b is too short for a header or of a version this reader does not
// support.
func damagedHeader(b []byte) (blockHeader, bool) {
	if len(b) < blockHeaderLen {
		return blockHeader{}, false
	}
	h := fields(b)
	return h, h.supported()
}

// totalLen is on-disk length: 8 bytes before the size field plus the declared size.
func (h blockHeader) totalLen() int64 { return 8 + int64(h.blockSize) }

// streamFlags are the flag-word bits every block of a stream shares. The rest (a group's initial
// and final blocks, mono, the decorrelation, shift and magnitude) change from block to block.
const streamFlags = flagBytesPerSampleMask | flagHybrid | flagFloat | flagRateIndexMask<<flagRateIndexShift | flagDSD

// leadsInto reports whether the block h heads, ahead of next's, is of next's stream and leads into
// it: of next's version and [streamFlags], holding samples of next's sample group, h not that
// group's final block nor next its initial one, or of the group that ends where next's begins
// ([blockHeader.continuedBy]).
func (h blockHeader) leadsInto(next blockHeader) bool {
	if h.blockIndex == next.blockIndex {
		return h.version == next.version && h.flags&streamFlags == next.flags&streamFlags && h.blockSamples > 0 &&
			h.flags&flagFinalBlock == 0 && next.flags&flagInitialBlock == 0
	}
	return h.continuedBy(next)
}

// continuedBy reports whether next's block, of h's version and [streamFlags], opens the sample
// group that begins where the samples of h's end.
func (h blockHeader) continuedBy(next blockHeader) bool {
	return h.version == next.version && h.flags&streamFlags == next.flags&streamFlags && h.blockSamples > 0 &&
		h.blockIndex+uint64(h.blockSamples) == next.blockIndex
}

// inSequence reports whether next's block, of h's version and [streamFlags], holds samples of the
// stream past end, where its samples so far end, and short of total where that is not 0.
func (h blockHeader) inSequence(next blockHeader, end, total uint64) bool {
	return h.version == next.version && h.flags&streamFlags == next.flags&streamFlags && next.blockSamples > 0 &&
		next.blockIndex > end && (total == 0 || next.blockIndex < total)
}

// damagedBlock reads the block at off whose header, b, opens with no whole block header. Read past
// its marker and size, it is a block of the stream where it leads into the block behind it
// ([blockHeader.leadsInto]), whose marker or size may be damaged too: the one its stated size lands
// on, else the first within [core.MaxStatedUnit] of off, short of end ([nextBlock]), which its size
// is then set to reach. As the stream's first block, with no prev, it reaches past whole blocks it
// does not lead into: the stream was found by the one it leads into ([core.UnitStater]), and one
// ahead of that, which a damaged size can leave in its body, is none of the stream's. Behind prev,
// the block ahead of it, such a block ends the stream instead, and where prev leads into it, it may
// run to end: where its stated size lands there, or where no marker lies between. ok is false
// otherwise: the block cannot be told from bytes no block holds. Reads are as [bits.ReadWithin]
// makes them, in windows of at most limit bytes.
func damagedBlock(src core.ReaderAtSized, off, end int64, b []byte, prev *blockHeader, limit int64) (blockHeader, bool, error) {
	h, ok := damagedHeader(b)
	if !ok {
		return h, false, nil
	}
	if stated := off + h.totalLen(); h.blockSize >= blockHeaderLen-8 {
		if stated == end && prev != nil && prev.leadsInto(h) {
			return h, true, nil
		}
		if stated+blockHeaderLen <= end {
			nb, err := bits.ReadWithin(src, stated, blockHeaderLen, limit)
			if err != nil {
				return h, false, err
			}
			if next, ok := damagedHeader(nb); ok && h.leadsInto(next) {
				return h, true, nil
			}
		}
	}
	at, ok, none, err := nextBlock(src, h.version, func(b []byte) bool { return h.leadsInto(fields(b)) },
		off+blockHeaderLen, min(end, off+core.MaxStatedUnit+blockHeaderLen), limit, prev == nil)
	switch {
	case err != nil:
		return h, false, err
	case !ok && none && prev != nil && end-off <= core.MaxStatedUnit && prev.leadsInto(h):
		at, ok = end, true
	}
	if ok {
		h.blockSize = uint32(at - off - 8)
	}
	return h, ok, nil
}

// nextBlock returns where the first block that follows, as follows says of its header's bytes,
// opens in [from, to-blockHeaderLen]. Only a marker, or the given version 8 bytes in, is asked
// about, so such a block opens with one or the other, its marker or size damaged or not. A marker
// of a block that does not follow ends the search unless past, which passes over it. ok is false
// where none is found, and none reports that no marker lies there at all. The bytes are read in
// windows of at most limit bytes that grow from a few headers, so a block close behind costs few.
func nextBlock(src core.ReaderAtSized, version uint16, follows func(header []byte) bool, from, to, limit int64, past bool) (int64, bool, bool, error) {
	none := true
	var buf []byte
	for lo, n := from, int64(4*blockHeaderLen); to-lo >= blockHeaderLen; n = min(2*n, core.ResyncWindow) {
		m := min(n, limit, to-lo)
		if m < blockHeaderLen {
			break
		}
		if int64(cap(buf)) < m {
			buf = make([]byte, m)
		}
		w := buf[:m]
		if ok, err := bits.FillWithin(src, w, lo); !ok {
			return 0, false, false, err
		}
		// A block that follows is of the version, so only a marker or that version 8 bytes in is
		// asked about; the next of each is found by [bytes.Index] and kept until passed.
		var ver [2]byte
		binary.LittleEndian.PutUint16(ver[:], version)
		last := len(w) - blockHeaderLen
		nextMarker, nextVersion := -1, -1
		for i := 0; i <= last; i++ {
			if nextMarker < i {
				nextMarker = indexFrom(w[:last+4], []byte(blockMagic), i)
			}
			if nextVersion < i {
				nextVersion = indexFrom(w[:last+10], ver[:], i+8) - 8
			}
			if i = min(nextMarker, nextVersion); i < 0 || i > last {
				break
			}
			if follows(w[i : i+blockHeaderLen]) {
				return lo + int64(i), true, false, nil
			}
			if i == nextMarker {
				if none = false; !past {
					return 0, false, false, nil
				}
			}
		}
		lo += m - blockHeaderLen + 1
	}
	return 0, false, none, nil
}

// indexFrom is the index in b of the first sep at or past from, len(b)+1 for none: past every index
// a caller asks about.
func indexFrom(b, sep []byte, from int) int {
	if i := bytes.Index(b[from:], sep); i >= 0 {
		return from + i
	}
	return len(b) + 1
}

// statesTotal reports whether the block states the stream's total samples: the encoder writes the
// all-ones escape when it never learned the length, and ffmpeg leaves 0 when it writes to a pipe.
func (h blockHeader) statesTotal() bool {
	return h.totalSamples32 != totalSamplesUnknown && h.totalSamples != 0
}

// statedTotal is the total a stream whose first block is h's states: h's where it is at index 0 and
// states one, else 0.
func (h blockHeader) statedTotal() uint64 {
	if h.blockIndex == 0 && h.statesTotal() {
		return h.totalSamples
	}
	return 0
}

// chain is what a walk of the block headers finds.
type chain struct {
	end     int64  // where the stream ends, -1 when unknown
	samples uint64 // the samples its blocks hold, when end is known
	audio   bool   // a block holds samples
	// cut is a stream whose blocks end short of the total its first block states, inside a block or
	// its header or between two blocks, or, stating none, inside a block or its header; samples holds
	// its whole sample groups, end or none, past what a block cut inside its body lacks, and header
	// the bytes of a header cut, which lie after the stream.
	cut    bool
	past   int64
	header int64
	// damaged is the blocks whose marker or size is damaged past the first, the first where its size
	// runs past the block it leads into, and bytes that stand for blocks damaged past their header
	// fields; gaps, bytes between blocks in sequence too few to hold one; firstLen is the first
	// block's length where the walk sized it to reach the block behind it, else 0.
	damaged  damage
	gaps     gaps
	firstLen int64
}

// gaps is what a stream holds of bytes between two blocks in sequence too few to hold a block,
// fewer than a header's: how many in all, and how many samples the index passes over at them.
type gaps struct {
	bytes   int64
	samples uint64
}

// warning says that the bytes stay in the essence, with the samples the index passes over there.
func (g gaps) warning() string {
	w := fmt.Sprintf("%d byte(s) between the WavPack blocks belong to no block, too few to hold one, and the blocks go on past them, so they stay in the audio essence", g.bytes)
	if g.samples > 0 {
		w += fmt.Sprintf(", though the index passes over %d samples there, as where a block was dropped", g.samples)
	}
	return w + "; preserved verbatim"
}

// damage is what a stream holds of blocks whose marker or size is damaged: how many, of how many
// bytes in all, and the first, len bytes at at, holding samples.
type damage struct {
	n            int
	bytes        int64
	at, len      int64
	firstSamples uint64
}

// add counts the damaged block of n bytes at at that holds samples.
func (d *damage) add(at, n int64, samples uint64) {
	if d.n == 0 {
		d.at, d.len, d.firstSamples = at, n, samples
	}
	d.n++
	d.bytes += n
}

// then is d followed by the damaged blocks of later.
func (d damage) then(later damage) damage {
	if d.n == 0 {
		return later
	}
	d.n, d.bytes = d.n+later.n, d.bytes+later.bytes
	return d
}

// warning says that the damaged blocks stay in the essence and their samples count, though a
// decoder may play none of them.
func (d damage) warning() string {
	if d.n == 1 {
		return fmt.Sprintf("the WavPack block of %d bytes at offset %d, holding %d samples, opens with a damaged marker or size; "+
			"it stays in the audio essence and its samples are counted, though a decoder skips it, stops at it or refuses the file; preserved verbatim",
			d.len, d.at, d.firstSamples)
	}
	return fmt.Sprintf("%d WavPack blocks of %d bytes in all open with a damaged marker or size, the first at offset %d holding %d samples; "+
		"they stay in the audio essence and their samples are counted, though a decoder skips such a block, stops at it or refuses the file; preserved verbatim",
		d.n, d.bytes, d.at, d.firstSamples)
}

// tailWindow bounds the bytes before the tags searched for the final block of a stream whose first
// block states its total.
const tailWindow = 64 << 10

// blockChainEnd finds where the stream of blocks whose first block, first as read, is at start
// ends: after the final block of the sample group that reaches the total a first block at index 0
// states, before a block whose index restarts or goes backward, or before a position that opens no
// block, unless a block whose marker or size is damaged opens there that the stream goes on past
// ([damagedBlock]), the size the block ahead states runs on into the block it leads into, or falls
// short of it, which then follows it, or the next whole block within [core.MaxStatedUnit] is in
// sequence, the bytes up to it a block damaged past its header fields ([walkBlocks]). A stream that
// starts past index 0 is a cut, whose stated total places no end: ffmpeg's -ss back-patches the
// cut's own count, a byte carve keeps the original's. The blocks of one multichannel sample group
// share its index. A block running past boundary, where the tags begin, short of which no block it
// leads into opens, a header past the end of the file, or more than maxBlocks headers leave the end
// unknown. Blocks that end short of a stated total, a block running past boundary so, or the file or
// the tags beginning between two blocks, or inside a header, are a stream cut short ([chain.cut]),
// and so, with no total stated, are a block running past boundary and a header cut. With a total
// every block states, the blocks in the tailWindow bytes before boundary settle the end when they
// reach it ([finalBlock]). They are checked only against one another, so a break, or a stream of
// that total joined on, at or before the first of their headers goes unseen, and such a stream ends
// at boundary; the blocks ahead of them are walked all the same to name the damaged ones, reading
// their headers, and windows past a damaged block. Otherwise the headers are walked from start
// ([walkBlocks]). Reads are as [bits.ReadWithin] makes them: a failed read or one over limit is an
// error.
func blockChainEnd(ctx context.Context, src core.ReaderAtSized, start int64, first blockHeader, boundary, limit int64, maxBlocks int) (chain, error) {
	if err := ctx.Err(); err != nil {
		return chain{}, err
	}
	if c, ok, err := finalBlock(src, start, first, boundary, limit, tailWindow, false); err != nil || ok {
		if err != nil {
			return c, err
		}
		// The settle reads no block ahead of the window: their headers are walked to name any damaged.
		w, err := walkBlocks(ctx, src, start, first, boundary, limit, maxBlocks)
		c.damaged, c.firstLen, c.gaps = w.damaged, w.firstLen, w.gaps
		return c, err
	}
	return walkBlocks(ctx, src, start, first, boundary, limit, maxBlocks)
}

// settledEnd is [blockChainEnd] with the blocks ahead of an end [finalBlock] settles left unread, and
// so any damaged one unnamed. The settle then saves a read a block, so it takes in as much of the
// tail as a block of first's samples fills unpacked, and blocks that state no total, as all but the
// first of ffmpeg's do.
func settledEnd(ctx context.Context, src core.ReaderAtSized, start int64, first blockHeader, boundary, limit int64, maxBlocks int) (chain, error) {
	block := int64(first.blockSamples)*int64(first.channels())*int64(first.flags&flagBytesPerSampleMask+1) + blockHeaderLen
	window := min(max(tailWindow, block), core.MaxStatedUnit)
	if c, ok, err := finalBlock(src, start, first, boundary, limit, window, true); err != nil || ok {
		return c, err
	}
	return walkBlocks(ctx, src, start, first, boundary, limit, maxBlocks)
}

// finalBlock settles the end of a stream whose first block, first at start, is at index 0, holds
// samples and states the total, from the window bytes before boundary alone. The first block
// header among them decides: from there the blocks, each of the first one's version and stating its
// total, or with unstated none, must run back to back to boundary, the first of them holding
// samples, follow one another as a walk requires, open no stream past start at index 0, and end with
// the group that first reaches the total, which starts before it. Then the stream ends at boundary,
// as a walk ends it when the blocks before that header lead into it. Anything else, or a window that
// would read over limit, leaves it to the walk; ok is false then.
func finalBlock(src core.ReaderAtSized, start int64, first blockHeader, boundary, limit, window int64, unstated bool) (chain, bool, error) {
	if first.blockIndex != 0 || first.blockSamples == 0 || !first.statesTotal() {
		return chain{}, false, nil
	}
	lo := max(start, boundary-window)
	if boundary-lo > limit {
		return chain{}, false, nil
	}
	w, err := bits.ReadWithin(src, lo, boundary-lo, limit)
	if err != nil || w == nil {
		return chain{}, false, err
	}
	for i := 0; i < len(w); i++ {
		j := bytes.Index(w[i:], []byte(blockMagic))
		if j < 0 {
			break
		}
		i += j
		if _, err := parseBlockHeader(w[i:min(i+blockHeaderLen, len(w))], 0); err != nil {
			continue // no block header opens here
		}
		hs := backToBack(w[i:], first, unstated)
		if hs == nil {
			return chain{}, false, nil
		}
		if hs[0].blockSamples == 0 {
			return chain{}, false, nil // metadata blocks lead, behind which a joined stream would hide
		}
		g := groups{total: first.totalSamples}
		off := lo + int64(i)
		for _, h := range hs {
			before := g.reached
			if !g.next(h) || !before && g.reached && g.index >= g.total ||
				h.blockSamples > 0 && h.blockIndex == 0 && h.flags&flagInitialBlock != 0 && off > start {
				return chain{}, false, nil
			}
			off += h.totalLen()
		}
		if !g.reached {
			return chain{}, false, nil
		}
		return chain{end: boundary, samples: g.index + uint64(g.samples), audio: true}, true, nil
	}
	return chain{}, false, nil
}

// backToBack decodes the headers of the blocks w holds back to back from its start, each of first's
// version and stating its total, or with unstated none, and returns them when the last ends at w's
// end, else nil.
func backToBack(w []byte, first blockHeader, unstated bool) []blockHeader {
	var hs []blockHeader
	for i := 0; i < len(w); {
		if len(w)-i < blockHeaderLen {
			return nil
		}
		h, err := parseBlockHeader(w[i:i+blockHeaderLen], int64(len(w)-i))
		if err != nil || h.version != first.version {
			return nil
		}
		if h.statesTotal() && h.totalSamples != first.totalSamples || !h.statesTotal() && !unstated {
			return nil
		}
		hs = append(hs, h)
		i += int(h.totalLen())
	}
	return hs
}

// walkBlocks walks the block headers from first, the first block as read, at start, one read each
// and windows past a damaged block, and ends the stream as [blockChainEnd] says. Where the stated
// end of a whole block opens no block, lies within a header's length of boundary or past it, the
// walk looks for the block it leads into ([blockHeader.leadsInto]) ahead of that end, and where
// none lies there, behind it, within [core.MaxStatedUnit] of the block ([nextBlock]): its size ran
// on into that one, or fell short of it, and it ends where that one begins, the bytes up to there
// its own, and counts as damaged. Bytes no block holds between two blocks in sequence read so too.
// Where the length is the walk's, or the walk falls short of a total the first block states, a
// block whose stated end is boundary may have taken in the blocks behind it: the first it leads
// into, opening inside it, is looked for too. Where no block opens, nor do these searches find one,
// the bytes there are a block damaged past its header fields if the next whole block within
// [core.MaxStatedUnit] of them is in sequence ([blockHeader.inSequence]): the walk goes on there,
// and they count as one damaged block holding the samples that block's index passes over. Fewer
// bytes than a header's between two blocks in sequence hold no block: they count as bytes between
// blocks ([gaps]), not as damage.
func walkBlocks(ctx context.Context, src core.ReaderAtSized, start int64, first blockHeader, boundary, limit int64, maxBlocks int) (chain, error) {
	var g groups
	var damaged damage
	var between gaps
	var firstLen int64
	unknown := func() (chain, error) {
		return chain{end: -1, audio: g.seen, damaged: damaged, firstLen: firstLen, gaps: between}, nil
	}
	// cutShort is the stream cut short at end, holding the whole sample groups of g.
	cutShort := func(g groups, end int64) chain {
		return chain{end: end, samples: g.whole() - min(g.whole(), g.first), audio: g.seen, cut: true,
			damaged: damaged, firstLen: firstLen, gaps: between}
	}
	// resized sizes the whole block h at at to reach the first block in [from, to) that it leads into.
	resized := func(at int64, h blockHeader, from, to int64) (blockHeader, bool, error) {
		next, ok, _, err := nextBlock(src, h.version, func(b []byte) bool { return h.leadsInto(fields(b)) }, from, to, limit, false)
		if ok {
			h.blockSize = uint32(next - at - 8)
			if at == start {
				firstLen = h.totalLen()
			}
		}
		return h, ok, err
	}
	// Where the length is the walk's, or a stated total is not reached, a block whose size runs on to
	// boundary may have taken in blocks behind it.
	byWalk := first.statedTotal() == 0
	off, h := start, first
	prevOff, prevDamaged := start, false
	var last blockHeader // the last block walked that holds samples
	for n := 0; off < boundary; n++ {
		if err := ctx.Err(); err != nil {
			return chain{}, err
		}
		if maxBlocks > 0 && n >= maxBlocks {
			return unknown()
		}
		isDamaged := false
		if n > 0 {
			prev, found := h, false
			if boundary-off >= blockHeaderLen {
				b, err := bits.ReadWithin(src, off, blockHeaderLen, limit)
				if err != nil {
					return chain{}, err
				}
				if b == nil {
					return unknown()
				}
				if h, err = parseBlockHeader(b, 0); err != nil {
					if h, found, err = damagedBlock(src, off, boundary, b, &prev, limit); err != nil {
						return chain{}, err
					}
					isDamaged = found
				} else {
					found = true
				}
			}
			if !found && !prevDamaged {
				// The block ahead may have stated a size running on into the one it leads into, or
				// one short of it, within the unit bound.
				var err error
				if prev, found, err = resized(prevOff, prev, prevOff+blockHeaderLen, min(off+blockHeaderLen-1, boundary)); err == nil && !found {
					prev, found, err = resized(prevOff, prev, off+1, min(boundary, prevOff+core.MaxStatedUnit+blockHeaderLen))
				}
				if err != nil {
					return chain{}, err
				}
				if found {
					if gap := prevOff + prev.totalLen() - off; gap > 0 && gap < blockHeaderLen {
						between.bytes += gap
					} else {
						damaged.add(prevOff, prev.totalLen(), uint64(prev.blockSamples))
					}
					off, h, prevDamaged = prevOff+prev.totalLen(), prev, true
					continue
				}
			}
			if !found {
				// Bytes that open no block, a block damaged past its header fields, give no size or
				// index to go on by: the stream goes on at the next whole block where that is in
				// sequence, and the bytes ahead of it, a marker opening no header among them, are a
				// damaged block holding the samples its index passes over, or, too few for a block,
				// bytes between blocks. None follows ahead of a sample group or past the one that
				// reaches the total.
				if !g.seen || g.reached {
					break
				}
				end := g.index + uint64(g.samples)
				var next blockHeader // the last header asked about: where one is found, that one
				at, ok, _, err := nextBlock(src, last.version, func(b []byte) bool {
					var err error
					next, err = parseBlockHeader(b, 0)
					return err == nil
				}, off+1, min(boundary, off+core.MaxStatedUnit+blockHeaderLen), limit, true)
				if err != nil {
					return chain{}, err
				}
				if !ok || !last.inSequence(next, end, g.total) {
					break
				}
				if at-off < blockHeaderLen {
					between.bytes, between.samples = between.bytes+at-off, between.samples+next.blockIndex-end
				} else {
					damaged.add(off, at-off, next.blockIndex-end)
				}
				g.inGroup = false // the damaged bytes end the group
				off = at
				continue
			}
		}
		if n == 0 {
			g.total = h.statedTotal()
		}
		before := g
		if !g.next(h) {
			break
		}
		if h.blockSamples > 0 {
			last = h
		}
		if h.totalLen() > boundary-off {
			var ok bool
			var err error
			if h, ok, err = resized(off, h, off+blockHeaderLen, boundary); err != nil || !ok {
				if err != nil {
					return chain{}, err
				}
				// Short of a stated total, or with none stated, the block is cut: where the cut lies,
				// whether a tag follows it, is unknown.
				if before.total > 0 && !before.reached || before.total == 0 && before.seen {
					c := cutShort(before, -1)
					c.past = off + h.totalLen() - boundary
					return c, nil
				}
				return unknown()
			}
			isDamaged = true
		} else if !isDamaged && h.totalLen() == boundary-off && (byWalk || g.total > 0 && !g.reached) {
			var ok bool
			var err error
			if h, ok, err = resized(off, h, off+blockHeaderLen, boundary); err != nil {
				return chain{}, err
			}
			isDamaged = ok
		}
		if isDamaged {
			damaged.add(off, h.totalLen(), uint64(h.blockSamples))
		}
		prevOff, prevDamaged = off, isDamaged
		off += h.totalLen()
	}
	if g.total > 0 && !g.reached && off == boundary {
		return cutShort(g, off), nil
	}
	if g.total > 0 && !g.reached || g.total == 0 && g.seen {
		// Fewer bytes than a header's, opening as one does, are the header of the block the cut
		// lost, whether a tag or the end of the file follows them; they lie after the stream.
		if off < boundary && boundary-off < blockHeaderLen {
			b, err := bits.ReadWithin(src, off, boundary-off, limit)
			if err != nil {
				return chain{}, err
			}
			if b != nil && bytes.HasPrefix([]byte(blockMagic), b[:min(len(b), len(blockMagic))]) {
				c := cutShort(g, off)
				c.header = boundary - off
				return c, nil
			}
		}
	}
	c := chain{end: off, audio: g.seen, damaged: damaged, firstLen: firstLen, gaps: between}
	if g.seen {
		c.samples = g.index + uint64(g.samples) - g.first
	}
	return c, nil
}

// groups follows the sample groups of a stream's blocks in file order.
type groups struct {
	total   uint64 // stated by a first block at index 0
	first   uint64 // the first sample group's index
	index   uint64 // the last group's
	samples uint32 // the last group's
	seen    bool   // a sample group began
	inGroup bool   // its final block is still to come
	reached bool   // a group reached total
}

// next takes the next block's header and reports whether the block belongs to the stream. A block of
// no samples holds the stream's metadata (an MD5 sum, a RIFF trailer) and belongs at any index, so one
// that is junk after a tag is taken for stream once a rewrite moves it up behind the audio. One with
// samples continues its group, or opens the next past the last one before a group reaches the total.
func (g *groups) next(h blockHeader) bool {
	if h.blockSamples == 0 {
		return true
	}
	if g.inGroup && h.flags&flagInitialBlock == 0 {
		if h.blockIndex != g.index {
			return false
		}
	} else if g.seen && (g.reached || h.blockIndex <= g.index) {
		return false
	}
	if !g.seen {
		g.first = h.blockIndex
	}
	g.seen, g.index, g.samples, g.inGroup = true, h.blockIndex, h.blockSamples, h.flags&flagFinalBlock == 0
	g.reached = g.reached || !g.inGroup && g.total > 0 && g.index+uint64(g.samples) >= g.total
	return true
}

// whole is where the stream's whole sample groups end, by index: past the last group where its final
// block came, else where the group still open begins.
func (g groups) whole() uint64 {
	if g.inGroup {
		return g.index
	}
	return g.index + uint64(g.samples)
}

// channels is 1 (mono) or 2. File channel count is the sum over the sample group.
func (h blockHeader) channels() int {
	if h.flags&flagMono != 0 {
		return 1
	}
	return 2
}

// bitsPerSample is storage width minus post-decode left shift (what players report).
// Not the magnitude field (that tracks peak sample value / loudness).
func (h blockHeader) bitsPerSample() int {
	bits := int(h.flags&flagBytesPerSampleMask+1) * 8
	if shift := int((h.flags >> flagShiftShift) & flagShiftMask); shift < bits {
		bits -= shift
	}
	return bits
}

// rateIndex is the 4-bit table index, or rateIndexUnknown.
func (h blockHeader) rateIndex() int { return int((h.flags >> flagRateIndexShift) & flagRateIndexMask) }

// sampleRate resolves the standard table, or 0 when ID_SAMPLE_RATE is required.
func (h blockHeader) sampleRate() int {
	if i := h.rateIndex(); i != rateIndexUnknown {
		return standardRates[i]
	}
	return 0
}

func (h blockHeader) hybrid() bool { return h.flags&flagHybrid != 0 }
func (h blockHeader) dsd() bool    { return h.flags&flagDSD != 0 }
func (h blockHeader) float() bool  { return h.flags&flagFloat != 0 }

// maxSubBlockScan bounds the body read for sample rate (sub-blocks sit at the front).
const maxSubBlockScan = 64 << 10

// subBlockRate finds a non-standard rate in metadata sub-blocks after the header.
// DSD carries a multiplier; when ID_SAMPLE_RATE is absent, rate is left unset.
func subBlockRate(body []byte) (rate int, isDSD bool) {
	for pos := 0; pos+2 <= len(body); {
		id := body[pos]
		var size int
		if id&subIDLarge != 0 {
			if pos+4 > len(body) {
				return rate, isDSD
			}
			size = (int(body[pos+1]) | int(body[pos+2])<<8 | int(body[pos+3])<<16) * 2
			pos += 4
		} else {
			size = int(body[pos+1]) * 2
			pos += 2
		}
		if id&subIDOddSize != 0 {
			size--
		}
		if size < 0 || size > len(body)-pos {
			return rate, isDSD
		}
		data := body[pos : pos+size]
		switch id & subIDMask {
		case subIDSampleRt:
			if len(data) >= 3 {
				rate = int(data[0]) | int(data[1])<<8 | int(data[2])<<16
			}
		case subIDDSD:
			isDSD = true
		}
		pos += size + (size & 1) // word-aligned
	}
	return rate, isDSD
}

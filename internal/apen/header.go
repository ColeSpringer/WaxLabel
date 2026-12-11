package apen

import (
	"encoding/binary"
	"fmt"
	"io"

	"github.com/colespringer/waxlabel/internal/bits"
	"github.com/colespringer/waxlabel/waxerr"
)

// After "MAC " and a version word: from 3.98 (3980) an APE_DESCRIPTOR then
// APE_HEADER; older files use a fixed legacy header and derive frame size from
// version/compression. Both layouts are read.
const (
	fileMagic = "MAC "
	// descriptorVersion is the first version with an APE_DESCRIPTOR.
	descriptorVersion = 3980
	// minVersion is the oldest documented layout; below it is a different container.
	minVersion = 3800

	descriptorLen = 52
	headerLen     = 24
	legacyLen     = 32
)

// Legacy-layout format flags. From 3.98 bit depth is an explicit field. Behind the header lie a peak
// level and a count of the seek table's entries where their flags say so, the WAV header unless the
// decoder creates one, then the seek table.
const (
	flag8Bit         = 1 << 0
	flagPeakLevel    = 1 << 2
	flag24Bit        = 1 << 3
	flagSeekElements = 1 << 4
	flagCreatesWAV   = 1 << 5
)

// Legacy frame sizes (not stored on disk). At 3.8, extra-high compression uses the
// larger size.
const (
	blocksPerFrameV3950 = 73728 * 4
	blocksPerFrameV3900 = 73728
	blocksPerFrameOld   = 9216
	compressionExtraHi  = 4000
)

// header is the decoded audio description in one shape for either on-disk layout.
type header struct {
	version          uint16
	compressionLevel uint16
	formatFlags      uint16
	blocksPerFrame   uint32
	finalFrameBlocks uint32
	totalFrames      uint32
	bitsPerSample    uint16
	channels         uint16
	sampleRate       uint32
}

// totalSamples: full frames plus the final partial frame.
func (h header) totalSamples() uint64 {
	if h.totalFrames == 0 {
		return 0
	}
	return uint64(h.totalFrames-1)*uint64(h.blocksPerFrame) + uint64(h.finalFrameBlocks)
}

// parseVersion checks the marker and reads the version, refusing a layout older than the
// documented one.
func parseVersion(b []byte) (uint16, error) {
	if len(b) < 6 {
		return 0, fmt.Errorf("%w: Monkey's Audio file shorter than its marker and version", waxerr.ErrInvalidData)
	}
	if string(b[0:4]) != fileMagic {
		return 0, fmt.Errorf("%w: missing MAC marker", waxerr.ErrInvalidData)
	}
	v := binary.LittleEndian.Uint16(b[4:6])
	if v < minVersion {
		return 0, fmt.Errorf("%w: Monkey's Audio version %d.%02d predates the documented header layout",
			waxerr.ErrUnsupportedFormat, v/1000, v%1000/10)
	}
	return v, nil
}

// documentedHeaderLen is the header length of the version's layout, before any declared extension:
// the least a trailing tag must follow the marker by.
func documentedHeaderLen(version uint16) int64 {
	if version >= descriptorVersion {
		return descriptorLen + headerLen
	}
	return legacyLen
}

// descriptorBytes is APE_DESCRIPTOR.nDescriptorBytes, which locates the APE_HEADER from the marker,
// at least the documented descriptor length.
func descriptorBytes(head []byte) int64 {
	return max(int64(binary.LittleEndian.Uint32(head[8:12])), descriptorLen)
}

// descriptorEnd is where a 3.98+ stream that starts at streamAt ends: past the byte counts its
// descriptor declares for itself, the header, the seek table, the WAV header data, the frames and
// the WAV terminating data. A legacy stream declares none, so its end is unknown (-1), as is one
// whose descriptor is cut short or whose counts end before the header it locates does.
func descriptorEnd(head []byte, version uint16, streamAt int64) int64 {
	const fields = 36 // through nTerminatingDataBytes
	if version < descriptorVersion || len(head) < fields {
		return -1
	}
	count := func(at int) int64 { return int64(binary.LittleEndian.Uint32(head[at : at+4])) }
	if count(28) >= 1<<30 { // frame bytes of 2^62 or more: no file holds them
		return -1
	}
	header := streamAt + descriptorBytes(head)
	end := header + count(12) + count(16) + count(20) + (count(28)<<32 | count(24)) + count(32)
	if end < header+headerLen {
		return -1
	}
	return end
}

// readHeader decodes the version's header from head, the leading bytes of the stream at streamAt,
// reading src for a declared header past them. A declared header must end by tagStart, where the
// trailing tags begin; the peel floor keeps the tags past the fixed-size parts.
func readHeader(src io.ReaderAt, head []byte, version uint16, streamAt, tagStart, size, limit int64) (header, error) {
	h := header{version: version}
	if version < descriptorVersion {
		return parseLegacyHeader(head, h)
	}
	if len(head) < descriptorLen {
		return h, fmt.Errorf("%w: APE_DESCRIPTOR is %d bytes, need %d", waxerr.ErrInvalidData, len(head), descriptorLen)
	}
	rel := descriptorBytes(head)
	at := streamAt + rel
	switch end := at + headerLen; {
	case end > size:
		return h, fmt.Errorf("%w: the Monkey's Audio header declared at %d runs past the end of the file", waxerr.ErrInvalidData, at)
	case end > tagStart:
		return h, fmt.Errorf("%w: the Monkey's Audio header declared at %d runs into the trailing tag at %d", waxerr.ErrInvalidData, at, tagStart)
	case rel+headerLen <= int64(len(head)):
		return parseDescriptorHeader(head[rel:rel+headerLen], h), nil
	}
	hd, err := bits.ReadSlice(src, at, headerLen, limit)
	if err != nil {
		return h, err
	}
	return parseDescriptorHeader(hd, h), nil
}

// parseDescriptorHeader decodes the 3.98+ APE_HEADER in hd.
func parseDescriptorHeader(hd []byte, h header) header {
	h.compressionLevel = binary.LittleEndian.Uint16(hd[0:2])
	h.formatFlags = binary.LittleEndian.Uint16(hd[2:4])
	h.blocksPerFrame = binary.LittleEndian.Uint32(hd[4:8])
	h.finalFrameBlocks = binary.LittleEndian.Uint32(hd[8:12])
	h.totalFrames = binary.LittleEndian.Uint32(hd[12:16])
	h.bitsPerSample = binary.LittleEndian.Uint16(hd[16:18])
	h.channels = binary.LittleEndian.Uint16(hd[18:20])
	h.sampleRate = binary.LittleEndian.Uint32(hd[20:24])
	return h
}

// legacyLastFrame returns where the last frame of the pre-3.98 stream b opens with starts, from the
// stream's start, as its seek table places it. ok is false where b holds no entry for it, or the
// stream states no frames.
func legacyLastFrame(b []byte) (int64, bool) {
	at, entries, ok := seekTable(b, 0)
	if !ok {
		return 0, false
	}
	frames := int64(binary.LittleEndian.Uint32(b[24:28]))
	at += 4 * (frames - 1)
	if frames == 0 || frames > entries || at+4 > int64(len(b)) {
		return 0, false
	}
	return int64(binary.LittleEndian.Uint32(b[at:])), true
}

// seekTable places the seek table of the stream head opens with, from the stream's start, and counts
// its entries, each where a frame starts, from the stream's start. From 3.98 it follows the
// descriptor and the header, its byte count the descriptor's; before then the header, a peak level
// and a count of the entries where the flags say so, and the WAV header unless the decoder creates
// one, the entries one a frame unless counted. ok is false where head is too short to place it.
func seekTable(head []byte, version uint16) (at, entries int64, ok bool) {
	if version >= descriptorVersion {
		if len(head) < 20 {
			return 0, 0, false
		}
		return descriptorBytes(head) + int64(binary.LittleEndian.Uint32(head[12:16])), int64(binary.LittleEndian.Uint32(head[16:20])) / 4, true
	}
	if len(head) < legacyLen {
		return 0, 0, false
	}
	flags := binary.LittleEndian.Uint16(head[8:10])
	entries, at = int64(binary.LittleEndian.Uint32(head[24:28])), legacyLen
	if flags&flagPeakLevel != 0 {
		at += 4
	}
	if flags&flagSeekElements != 0 {
		if at+4 > int64(len(head)) {
			return 0, 0, false
		}
		entries, at = int64(binary.LittleEndian.Uint32(head[at:])), at+4
	}
	if flags&flagCreatesWAV == 0 {
		at += int64(binary.LittleEndian.Uint32(head[16:20]))
	}
	return at, entries, true
}

// heldFrames counts the frames of h's stream, at streamAt, that src holds whole where the stream
// runs past end, where its tags begin: from 3.98 where the end its descriptor states does, before
// then where a seek table with an entry for each frame places the last at end or past it, or is
// itself cut there. A frame is whole where the seek entry of the one behind it lies at or before
// end, the last where the end of the frames the descriptor states does; a legacy last frame is
// never whole in a stream so cut. cut is false where the stream does not run past end or every
// frame is whole. The entries are read from src up to end, within limit.
func heldFrames(src io.ReaderAt, head []byte, h header, streamAt, end, limit int64) (frames uint32, cut bool, err error) {
	framesEnd := int64(-1)
	if h.version >= descriptorVersion {
		stated := descriptorEnd(head, h.version, streamAt)
		if stated < 0 || stated <= end {
			return 0, false, nil
		}
		framesEnd = stated - int64(binary.LittleEndian.Uint32(head[32:36]))
	}
	at, entries, ok := seekTable(head, h.version)
	if !ok || h.totalFrames == 0 || framesEnd < 0 && entries < int64(h.totalFrames) {
		return 0, false, nil
	}
	n := min(entries, int64(h.totalFrames), max(0, (end-streamAt-at)/4))
	var table []byte
	if n > 0 {
		if table, err = bits.ReadSlice(src, streamAt+at, 4*n, limit); err != nil {
			return 0, false, err
		}
	}
	entry := func(i int64) int64 { return streamAt + int64(binary.LittleEndian.Uint32(table[4*i:])) }
	if framesEnd < 0 && n == int64(h.totalFrames) && entry(n-1) < end {
		return 0, false, nil
	}
	for frames < h.totalFrames-1 && int64(frames)+1 < n && entry(int64(frames)+1) <= end {
		frames++
	}
	if frames == h.totalFrames-1 && framesEnd >= 0 && framesEnd <= end {
		return h.totalFrames, false, nil
	}
	return frames, true, nil
}

// parseLegacyHeader: pre-3.98 32-byte geometry; frame size is derived.
func parseLegacyHeader(b []byte, h header) (header, error) {
	if len(b) < legacyLen {
		return h, fmt.Errorf("%w: legacy Monkey's Audio header is %d bytes, need %d", waxerr.ErrInvalidData, len(b), legacyLen)
	}
	h.compressionLevel = binary.LittleEndian.Uint16(b[6:8])
	h.formatFlags = binary.LittleEndian.Uint16(b[8:10])
	h.channels = binary.LittleEndian.Uint16(b[10:12])
	h.sampleRate = binary.LittleEndian.Uint32(b[12:16])
	h.totalFrames = binary.LittleEndian.Uint32(b[24:28])
	h.finalFrameBlocks = binary.LittleEndian.Uint32(b[28:32])
	h.blocksPerFrame = legacyBlocksPerFrame(h.version, h.compressionLevel)
	switch {
	case h.formatFlags&flag8Bit != 0:
		h.bitsPerSample = 8
	case h.formatFlags&flag24Bit != 0:
		h.bitsPerSample = 24
	default:
		h.bitsPerSample = 16
	}
	return h, nil
}

// legacyBlocksPerFrame: grew at 3.90 and 3.95; at 3.8 extra-high already used the
// larger size (>=, not ==: equality would mis-size insane-level files by 8x).
func legacyBlocksPerFrame(version, compressionLevel uint16) uint32 {
	switch {
	case version >= 3950:
		return blocksPerFrameV3950
	case version >= 3900 || compressionLevel >= compressionExtraHi:
		return blocksPerFrameV3900
	default:
		return blocksPerFrameOld
	}
}

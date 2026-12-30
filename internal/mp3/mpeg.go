package mp3

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	mathbits "math/bits"
	"slices"

	"github.com/colespringer/waxlabel/internal/ape"
	"github.com/colespringer/waxlabel/internal/bits"
	"github.com/colespringer/waxlabel/internal/core"
	"github.com/colespringer/waxlabel/internal/id3"
)

// mpegInfo is the decoded technical detail of the MPEG audio stream, derived
// from the first audio frame header and any VBR header inside it.
type mpegInfo struct {
	header [4]byte
	// The flags and the delays sit behind the header to keep the struct within seven 16-byte words
	// on a 64-bit machine: with an eighth, every header decoded costs half as much again to hand on.
	vbrHeader  bool // the frame holds a Xing/Info/VBRI header, so no audio
	infoHeader bool // that header is an Info one, which an encoder writes for a stream of one bitrate
	extension  bool // the VBR header carries the extension LAME and libav write ([readEncoderDelays])
	// vouched: the VBR header's counts stand for its stream. A Xing or Info header's do where that
	// extension's music length is the header's byte count, or the header states none; a VBRI
	// header's always do.
	vouched bool
	// encDelay and encPadding are the samples the encoder added before and after the audio, as
	// that extension states them, else 0.
	encDelay, encPadding uint16
	version              int // 1, 2, or 25 (MPEG 2.5)
	layer                int // 1, 2, or 3
	sampleRate           int
	channels             int
	frameBitrate         int // the frame's bitrate (bps); 0 for "free"
	freeLen              int // the unpadded length its stream's free-format frames share; 0 where none is found
	samplesPerFrame      int
	nextBitrate          int    // the bitrate of the frame behind this one, where [readHead] saw it, else 0
	vbrFrames            uint32 // frame count from a Xing/Info/VBRI header, else 0
	vbrBytes             uint32 // stream bytes from a Xing/Info/VBRI header, this frame included, else 0
	musicBytes           uint32 // the stream bytes that extension states, its music length, else 0
	codec                string
}

// MPEG version field (bits 4-3 of the second header byte).
const (
	mpegV25 = 0
	mpegV2  = 2
	mpegV1  = 3
)

// bitrateTable[versionGroup][layerIndex][bitrateIndex] gives kbps. versionGroup
// 0 is MPEG1, 1 is MPEG2/2.5; layerIndex is 0..2 for layers 1..3. Index 0 (free)
// and 15 (bad) are zero.
var bitrateTable = [2][3][16]int{
	{ // MPEG1
		{0, 32, 64, 96, 128, 160, 192, 224, 256, 288, 320, 352, 384, 416, 448, 0},
		{0, 32, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320, 384, 0},
		{0, 32, 40, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320, 0},
	},
	{ // MPEG2 / 2.5
		{0, 32, 48, 56, 64, 80, 96, 112, 128, 144, 160, 176, 192, 224, 256, 0},
		{0, 8, 16, 24, 32, 40, 48, 56, 64, 80, 96, 112, 128, 144, 160, 0},
		{0, 8, 16, 24, 32, 40, 48, 56, 64, 80, 96, 112, 128, 144, 160, 0},
	},
}

// bitrateGroup is the version group of [bitrateTable] that MPEG version 1, 2 or 25 is in.
func bitrateGroup(version int) int {
	if version == 1 {
		return 0
	}
	return 1
}

// sampleRateTable[versionGroup][index] gives Hz. versionGroup 0=MPEG1, 1=MPEG2,
// 2=MPEG2.5.
var sampleRateTable = [3][4]int{
	{44100, 48000, 32000, 0},
	{22050, 24000, 16000, 0},
	{11025, 12000, 8000, 0},
}

// parseMPEG finds the first valid MPEG frame in window, returning its offset and properties,
// including the VBR frame and byte counts when Xing/Info/VBRI is present. Requires a second
// agreeing frame at the computed length (padding false-sync guard). ends says window runs to the
// end of its range, where a stream's last frame may end.
func parseMPEG(window []byte, ends bool) (int, mpegInfo, bool) {
	i, info, ok := firstFrame(window, 0, confirmNextFrame)
	if ok {
		info = readHead(info, window[i:], ends)
	}
	return i, info, ok
}

// readHead reads the frame of f's stream that opens b and what it tells of the stream it opens: its
// own length where it states no bitrate, which a header's frame need not share with the frames it
// fronts, the VBR header inside it, and the bitrate of the frame behind it. ends is as
// [freeHeads.sized] takes it.
func readHead(f mpegInfo, b []byte, ends bool) mpegInfo {
	var heads freeHeads
	info, _ := heads.sized(&f, b, 0, ends)
	// The header lies inside its frame; a free-format frame of no length found may be any.
	frame := b
	if n := frameLength(info); n > 0 && n < len(b) {
		frame = b[:n]
		if next, ok := heads.sized(&info, b, n, ends); ok {
			info.nextBitrate = next.bitrate()
			if info.frameBitrate > 0 {
				info.freeLen = next.freeLen // a frame that states its bitrate hands on its frames' length
			}
		}
	}
	readVBR(frame, &info)
	return info
}

// firstFrame returns the offset and header of the first frame in window, at from or past it, that
// confirm accepts; a rejected header is likely a false sync, so the scan goes on. It skips to each
// 0xFF, and decodes a header only where one is valid.
func firstFrame(window []byte, from int, confirm func(window []byte, i int, info mpegInfo) bool) (int, mpegInfo, bool) {
	for i := from; i+4 <= len(window); i++ {
		if window[i] != 0xFF {
			j := bytes.IndexByte(window[i:len(window)-3], 0xFF)
			if j < 0 {
				break
			}
			i += j
		}
		if !headerValid(window[i:]) {
			continue
		}
		if info, ok := decodeHeader(window[i:]); ok && confirm(window, i, info) {
			return i, info, true
		}
	}
	return 0, mpegInfo{}, false
}

// confirmNextFrame: second frame at computed length agrees on version/layer/rate, or the frames
// behind a damaged second header bear the first out ([bridged]). Free-format, whose length is not
// looked for here, or near window end: accept alone.
func confirmNextFrame(window []byte, i int, info mpegInfo) bool {
	agrees, checked := nextFrameAgrees(window, i, info)
	return agrees || !checked || bridged(window, i, info)
}

// nextFrameConfirms: second frame at computed length, inside window, agrees on version/layer/rate.
// Nothing confirms a frame alone.
func nextFrameConfirms(window []byte, i int, info mpegInfo) bool {
	agrees, _ := nextFrameAgrees(window, i, info)
	return agrees
}

// nextFrameAgrees reports whether the header one computed frame length past i agrees on version,
// layer and sample rate; checked is false when there is none to compare: an unknown length, a
// free-format frame's that is not found, or a next frame past the window.
func nextFrameAgrees(window []byte, i int, info mpegInfo) (agrees, checked bool) {
	flen := frameLength(info)
	if flen <= 0 || i+flen+4 > len(window) {
		return false, false
	}
	_, ok := info.frame(window[i+flen:])
	return ok, true
}

// sameStream reports whether frame h agrees with frame f on version, layer and sample rate.
func sameStream(f, h mpegInfo) bool {
	return h.version == f.version && h.layer == f.layer && h.sampleRate == f.sampleRate
}

// otherSpan is how many bytes from a frame [opensOther] looks at: two of the longest and a header.
const otherSpan = 2*maxFrameLen + 4

// opensOther returns the frame b opens with where it opens a stream of another kind than f's, of
// another version, layer or sample rate, as a file joined there may be: where the frame states its
// bitrate and two more of its own kind follow, each at the length the one before it states. Three in a
// row, where a second one bears out a frame of the stream itself ([freeHeads.borne]), as six bits
// more of a header are free. A stream of free-format frames is not looked for.
func opensOther(b []byte, f mpegInfo) (mpegInfo, bool) {
	g, ok := decodeHeader(b)
	if !ok || g.frameBitrate == 0 || sameStream(f, g) {
		return mpegInfo{}, false
	}
	h, p := g, 0
	for range 2 {
		p += frameLength(h)
		if h, ok = g.frame(b[min(p, len(b)):]); !ok || h.frameBitrate == 0 {
			return mpegInfo{}, false
		}
	}
	return g, true
}

// frame decodes the header b opens with as a frame of f's stream, one of its version, layer and
// sample rate, and hands it the length f carries for the stream's free-format frames.
func (f *mpegInfo) frame(b []byte) (mpegInfo, bool) { return decode(f, b) }

// bitrate is the bitrate of f's frame: the one its header states, or the one the length of its
// stream's free-format frames gives, rounded down; 0 where that is not found.
func (f mpegInfo) bitrate() int {
	if f.frameBitrate > 0 || f.samplesPerFrame == 0 {
		return f.frameBitrate
	}
	return 8 * f.freeLen * f.sampleRate / f.samplesPerFrame
}

// maxFreeFrameLen is the longest free-format frame looked for: Layer III at 640 kbps and 8 kHz,
// which LAME 3.100 encodes.
const maxFreeFrameLen = 5760

// maxFreeLen is the longest free-format frame looked for in h's stream, unpadded: the one 640 kbps
// gives its version, layer and sample rate.
func maxFreeLen(h mpegInfo) int {
	h.frameBitrate, h.header[2] = 640000, h.header[2]&^2
	return min(frameLength(h), maxFreeFrameLen)
}

// freeSpan is how many bytes from a free-format header of h's stream show the length of its frame:
// a sixth header, as one of the five between may be damaged, the longest frame looked for and a
// padding slot between each two.
func freeSpan(h mpegInfo) int { return 5*(maxFreeLen(h)+slot(h.layer)) + 4 }

// borneSpan is how many bytes from the frame h [freeHeads.borne] looks at: [freeSpan] where it states
// no bitrate, else the frame, a damaged one of its bitrate behind it and the two that bear it out.
func borneSpan(h mpegInfo) int {
	if h.frameBitrate == 0 {
		return freeSpan(h)
	}
	h.header[2] &^= 2
	return 3*(frameLength(h)+slot(h.layer)) + 4
}

// slot is how many bytes the padding bit adds to a frame of layer.
func slot(layer int) int {
	if layer == 1 {
		return 4
	}
	return 1
}

// freeHeads lists where a buffer shows the free-format headers of one stream, as far as a frame's
// length was looked for among them. A buffer is listed once however many of its frames ask, so one
// dense with such headers costs a pass over it and a constant for each header tried. The zero value
// lists nothing yet; it serves one buffer until [freeHeads.reset].
type freeHeads struct {
	key [4]byte // a header of the stream listed
	at  []int   // where its free-format headers open, ascending
	to  int     // how far the buffer is listed
}

// reset empties l for another buffer.
func (l *freeHeads) reset() { l.at, l.to = l.at[:0], 0 }

// freeLists list one buffer's free-format headers as [freeHeads] does, a list for each stream that
// a header's version, layer and sample rate make, so that a scan meeting the headers of many streams
// lists the buffer once for each, from where it first meets one of that stream.
type freeLists [64]freeHeads

// of is the list of h's stream, whose header opens at i; a new one lists the buffer from there.
func (l *freeLists) of(h mpegInfo, i int) *freeHeads {
	heads := &l[h.header[1]>>1&0x0F<<2|h.header[2]>>2&3]
	if heads.key[0] == 0 {
		*heads = freeHeads{key: h.header, to: i}
	}
	return heads
}

// holds reports whether h opens with a free-format header of the stream l lists.
func (l *freeHeads) holds(h []byte) bool {
	return headerValid(h) && h[2]&0xF0 == 0 && sameStreamBits(h, l.key[:])
}

// more lists b on to its next free-format header of the stream that opens at last or before it, and
// reports whether it holds one.
func (l *freeHeads) more(b []byte, last int) bool {
	for end := min(last+1, len(b)-3); l.to < end; {
		j := bytes.IndexByte(b[l.to:end], 0xFF)
		if j < 0 {
			l.to = end
			break
		}
		l.to += j + 1
		if l.holds(b[l.to-1:]) {
			l.at = append(l.at, l.to-1)
			return true
		}
	}
	return false
}

// next is where the header listed behind the j-th opens, the list taken on as far as upTo; -1 where
// none opens that far.
func (l *freeHeads) next(b []byte, j, upTo int) int {
	if j+1 == len(l.at) && !l.more(b, upTo) {
		return -1
	}
	return l.at[j+1]
}

// length finds the unpadded length the free-format frame h, which opens at b[i:], shares with the
// frames of its stream, where the header it is taken from opens, and whether more headers than three
// bear it out (sure). The length is the distance to the next free-format header of the stream, less h's
// padding, where a third follows the second at that length and the second's padding, as minimp3
// confirms one, or where the second frame ends b and ends says b runs to the end of its range.
// Lengths up to [maxFreeLen] are tried, the shortest first; 0 is none found. Three headers no
// fourth follows may be two frames' and one a body spells at the middle of the first: the frames are
// of twice the length where at that length the third header's frame ends the range, or a header
// follows it and another or the range's end that one.
//
// One damaged header costs the frames around it nothing where the headers behind it bear the length
// out: where no fourth header follows, a fifth and a sixth one frame on; where no third does, a
// fourth and a fifth. And with bridge, the header found may stand two frames from h, the one between
// them damaged, where three more follow it a frame apart: that reading comes first, as headers
// twice as far apart follow there too. The frame behind a damaged header may hold a padding slot.
// A damaged second or third header is read past only where the frame the header found opens holds
// no header of the stream, as the frames there would then be shorter. The range's end stands for
// the last header a reading asks for, and in the bridge for the fifth too where twice the length is
// past the longest tried, as no two frames of that length then hold the same bytes. A header a body
// spells bears out no length so.
func (l *freeHeads) length(b []byte, i int, h mpegInfo, ends, bridge bool) (n, at int, sure bool) {
	if !l.holds(h.header[:]) {
		*l = freeHeads{key: h.header, at: l.at[:0]}
	}
	step, limit := slot(h.layer), maxFreeLen(h)
	from := i + step*int(h.header[2]>>1&1) // where a frame of no length would end
	first, last := from+4, from+limit      // a frame holds its header, and is no longer than that
	if bridge {
		last += limit + step
	}
	for j, _ := slices.BinarySearch(l.at, first); ; j++ {
		if j == len(l.at) && !l.more(b, last) {
			return 0, 0, false
		}
		at := l.at[j]
		if at < first {
			continue // listed on the way to first
		}
		if at > last {
			return 0, 0, false
		}
		d := at - from
		behind := l.next(b, j, at+2*(limit+step))
		for _, lost := range [2]int{0, step} { // the slot a damaged frame between the two may hold
			if n := (d - lost) / 2; bridge && (d-lost)%2 == 0 && n >= 4 && n <= limit && behind == ended(b, at, n, step) &&
				(l.follows(b, behind, n, 2, step, ends) || 2*n > limit && ends && ended(b, behind, n, step) == len(b)) {
				return n, at, true
			}
		}
		if d > limit {
			continue
		}
		third := ended(b, at, d, step)
		switch {
		case third+4 <= len(b) && l.holds(b[third:]):
			if l.follows(b, third, d, 1, step, ends) {
				return d, at, true
			}
			for _, lost := range [2]int{0, step} { // no fourth: a fifth one frame on, and a sixth
				if fifth := ended(b, third, d, step) + d + lost; fifth+4 <= len(b) && l.holds(b[fifth:]) && l.follows(b, fifth, d, 1, step, ends) {
					return d, at, true
				}
			}
			if twice := third - from; twice <= limit && (ends && ended(b, third, twice, step) == len(b) || l.follows(b, third, twice, 2, step, ends)) {
				return twice, third, true
			}
			return d, at, false
		case ends && third == len(b):
			return d, at, false
		case behind == third+d, behind == third+d+step: // no third, and a fourth one frame on
			if l.follows(b, behind, d, 1, step, ends) {
				return d, at, true
			}
		}
	}
}

// ended is where the frame of unpadded length n that the header at b[p:] opens ends, its padding
// slot of step bytes counted.
func ended(b []byte, p, n, step int) int { return p + n + step*int(b[p+2]>>1&1) }

// follows reports whether k frames of l's stream, each of unpadded length n, follow the one the
// header at b[p:] opens, the last of them ending the range where ends says b runs to its end.
func (l *freeHeads) follows(b []byte, p, n, k, step int, ends bool) bool {
	for ; k > 0; k-- {
		if p = ended(b, p, n, step); k == 1 && ends && p == len(b) {
			return true
		}
		if p+4 > len(b) || !l.holds(b[p:]) {
			return false
		}
	}
	return true
}

// freeLength is the length [freeHeads.length] finds for the free-format frame b opens with, no other
// frame of b asked, where that frame can open a stream of it ([opensWith]); 0 where b opens with
// none.
func freeLength(b []byte, ends bool) int {
	h, ok := decodeHeader(b)
	if !ok || h.frameBitrate > 0 || !opensFree(b, h) {
		return 0
	}
	var heads freeHeads
	if n, _, _ := heads.length(b, 0, h, ends, true); opensWith(b, h, n) {
		return n
	}
	return 0
}

// sized is [mpegInfo.frame] for the header at b[i:], with a length for a frame that states no
// bitrate ([frameLength]): the one found for it ([freeHeads.length]) where f hands on none. A length
// is found only where the frame can open a stream of it ([opensWith]). A shorter
// one found is a shorter stream's opening there where more headers than three bear it out (sure), or
// where the one handed on leads to no frame and does not end the range: three headers alone may be
// two frames' and one a body spells. A longer one found is a stream of longer frames opening there,
// unless the stream goes on at the length handed on, right behind the frame or behind the header the
// longer one is taken from: the bytes between are then no frame, and the frame keeps the stream's
// length. With none found it keeps it too, as the last frame of a stream has no other. Where the
// length handed on leads to a frame or ends the range, the header behind this one is sound, so none
// is looked for two frames on (bridge).
func (l *freeHeads) sized(f *mpegInfo, b []byte, i int, ends bool) (mpegInfo, bool) {
	h, ok := f.frame(b[i:])
	if !ok || h.frameBitrate > 0 {
		return h, ok
	}
	on := false // a frame of the stream stands where the length handed on ends this one, or the range ends there
	if n := frameLength(h); n > 0 && i+n <= len(b) {
		_, on = f.frame(b[i+n:])
		on = on || ends && i+n == len(b)
	}
	found, at, sure := 0, 0, false
	if opensFree(b[i:], h) {
		if found, at, sure = l.length(b, i, h, ends, !on); !opensWith(b[i:], h, found) {
			found = 0
		}
	}
	switch {
	case found == 0 || h.freeLen == 0:
	case found < h.freeLen:
		if on && !sure {
			return h, true
		}
	case found > h.freeLen:
		back := at + h.freeLen + slot(h.layer)*int(b[at+2]>>1&1)
		if _, goes := f.frame(b[min(back, len(b)):]); on || goes {
			return h, true
		}
	}
	if found > 0 {
		h.freeLen = found
	}
	return h, true
}

// borne reports whether the bytes behind the frame h, which [freeHeads.sized] read at b[i:], bear
// it out: a frame of its stream stands where it ends; or the header there is damaged and the frames
// behind it bear h out, as [bridged] has it of a frame that states its bitrate, and where h states
// none its length is the one found for it there.
func (l *freeHeads) borne(b []byte, i int, h mpegInfo, ends bool) bool {
	switch {
	case nextFrameConfirms(b, i, h):
		return true
	case h.frameBitrate > 0:
		return bridged(b, i, h)
	case h.freeLen == 0:
		return false
	}
	found, _, _ := l.length(b, i, h, ends, true)
	return found == h.freeLen
}

// bridged reports whether the frame h at b[i:], which states its bitrate, is borne out past a
// damaged header behind it: where a frame of its bitrate there would end, padded or not, one of its
// stream and bitrate opens that a second confirms.
func bridged(b []byte, i int, h mpegInfo) bool {
	n := frameLength(h)
	h.header[2] &^= 2
	for _, lost := range [2]int{0, slot(h.layer)} {
		if p := i + n + frameLength(h) + lost; p+4 <= len(b) {
			if g, ok := h.frame(b[p:]); ok && g.frameBitrate == h.frameBitrate && nextFrameConfirms(b, p, g) {
				return true
			}
		}
	}
	return false
}

// byteCount is the stream's byte count from f's VBR header, or 0 when it has none or one that does
// not cover f's own frame.
func (f mpegInfo) byteCount() int64 {
	if n := int64(f.vbrBytes); n > 0 && n >= int64(frameLength(f)) {
		return n
	}
	return 0
}

// reach is the bytes f's VBR header counts for its stream, as far as they show a cut: its byte count,
// or the extension's music length where that is smaller and covers f's frame. LAME 3.97 and earlier
// counted the whole file, the tags they wrote included, as the byte count, and the stream's bytes as
// the music length.
func (f mpegInfo) reach() int64 {
	n, m := f.byteCount(), int64(f.musicBytes)
	if m >= int64(frameLength(f)) && m < n {
		return m
	}
	return n
}

// protected reports whether f's header clears the protection bit: a CRC follows it.
func (f mpegInfo) protected() bool { return f.header[1]&1 == 0 }

// sideEnd is where the side information of f's Layer III frame ends: behind its header and, where
// it is protected, its CRC.
func sideEnd(f mpegInfo) int {
	n := 4 + sideInfoSize(f.version, f.channels)
	if f.protected() {
		n += 2
	}
	return n
}

// opensFree reports whether the free-format frame f that b opens with may open a stream, which is
// asked wherever one does ([Codec.Resync], [freeLength], [freeHeads.sized]): of Layer III, as LAME
// writes free-format frames, its side information in b and within the standard's limits
// ([sideInfo]), and where its header says a CRC follows, the CRC checking. Free-format headers of
// Layer I and II are what UTF-16 strings and pixels spell (a byte-order mark ahead of an empty
// string or a newline, a replacement character or a fullwidth yen sign ahead of Latin text, cyan),
// and their frames hold nothing that tells them from those.
func opensFree(b []byte, f mpegInfo) bool {
	end := sideEnd(f)
	switch {
	case f.layer != 3 || len(b) < end:
		return false
	case f.protected() && crc16(crc16(0xFFFF, b[2:4]), b[6:end]) != binary.BigEndian.Uint16(b[4:6]):
		return false
	}
	_, _, ok := sideInfo(b, f)
	return ok
}

// sideInfo reads the side information of the Layer III frame f, which b opens with and holds
// ([sideEnd]): main_data_begin, the bits its granules' part2_3_length add up to, and whether each
// granule keeps the limits the standard sets, big_values at most 288 and a block type other than 0
// where its window switches.
func sideInfo(b []byte, f mpegInfo) (begin, bits int, ok bool) {
	at := 8 * (sideEnd(f) - sideInfoSize(f.version, f.channels))
	read := func(n int) int {
		v := 0
		for range n {
			v = v<<1 | int(b[at/8]>>(7-at%8)&1)
			at++
		}
		return v
	}
	// MPEG-1 holds two granules, main_data_begin of 9 bits, private bits and scfsi; MPEG-2 and 2.5
	// one granule, main_data_begin of 8 bits, private bits and a scalefac_compress of 9 bits.
	granules, compress, tail := 1, 9, 2
	if f.version == 1 {
		granules, compress, tail = 2, 4, 3
		begin = read(9)
		at += 5 - 2*(f.channels-1) + 4*f.channels
	} else {
		begin = read(8)
		at += f.channels
	}
	ok = true
	for range granules * f.channels {
		bits += read(12)
		ok = ok && read(9) <= 288
		at += 8 + compress
		if read(1) == 1 {
			ok = ok && read(2) != 0
			at += 1 + 10 + 9 // mixed_block_flag, two table_select, three subblock_gain
		} else {
			at += 15 + 7 // three table_select, region0_count and region1_count
		}
		at += tail
	}
	return begin, bits, ok
}

// opensWith reports whether the free-format frame h that b opens with can open a stream whose
// frames are n bytes long unpadded: it and the two frames behind it that show that length, as far
// as b holds their headers and side information, are each [opensFree], hold their side information
// and state no more main data than the frame holds behind that and main_data_begin reaches back.
// A header behind it that is no frame of the stream, a damaged one the length was found past, ends
// the frames asked.
func opensWith(b []byte, h mpegInfo, n int) bool {
	if n <= 0 {
		return false
	}
	h.freeLen = n
	for p, k := 0, 0; k < 3; k++ {
		f, ok := h.frame(b[min(p, len(b)):])
		if k > 0 && (!ok || f.frameBitrate != 0 || len(b)-p < sideEnd(f)) {
			break
		}
		if frameLength(f) < sideEnd(f) || !opensFree(b[p:], f) {
			return false
		}
		if begin, bits, _ := sideInfo(b[p:], f); bits > 8*(begin+frameLength(f)-sideEnd(f)) {
			return false
		}
		p += frameLength(f)
	}
	return true
}

// crc16 is crc taken on over b as an MPEG audio frame's CRC is: polynomial 0x8005, each byte's most
// significant bit first. A frame's CRC starts from 0xFFFF.
func crc16(crc uint16, b []byte) uint16 {
	for _, x := range b {
		crc ^= uint16(x) << 8
		for range 8 {
			if crc&0x8000 != 0 {
				crc = crc<<1 ^ 0x8005
			} else {
				crc <<= 1
			}
		}
	}
	return crc
}

// frameLength returns the size in bytes of the frame described by info, or 0 for an invalid frame
// or a free-format one the length of whose stream is not found. The padding bit is in the third
// header byte.
func frameLength(info mpegInfo) int {
	if info.sampleRate == 0 {
		return 0
	}
	n := info.freeLen
	if info.frameBitrate > 0 {
		n = info.samplesPerFrame / 8 * info.frameBitrate / info.sampleRate
		if info.layer == 1 {
			n = 12 * info.frameBitrate / info.sampleRate * 4
		}
	}
	if n == 0 {
		return 0
	}
	return n + int(info.header[2]>>1&1)*slot(info.layer)
}

// headerValid reports whether b opens with the sync of an MPEG audio frame header and holds none
// of its reserved or invalid values: version 01, layer 00, bitrate index 15, sample-rate index 3.
func headerValid(b []byte) bool {
	return len(b) >= 4 && b[0] == 0xFF && b[1]&0xE0 == 0xE0 && b[1]&0x18 != 0x08 && b[1]&0x06 != 0 &&
		b[2]&0xF0 != 0xF0 && b[2]&0x0C != 0x0C
}

// sameStreamBits reports whether the valid headers a and b open with agree on version, layer and
// sample rate, as [sameStream] has it of the frames they decode to.
func sameStreamBits(a, b []byte) bool { return (a[1]^b[1])&0x1E == 0 && (a[2]^b[2])&0x0C == 0 }

// decodeHeader decodes a 4-byte MPEG audio frame header, validating the sync,
// version, layer, bitrate, and sample-rate fields ([headerValid]) so random bytes are not
// mistaken for a frame.
func decodeHeader(b []byte) (mpegInfo, bool) { return decode(nil, b) }

// decode decodes the header b opens with as [decodeHeader] does, and where f is given, as a frame
// of f's stream ([mpegInfo.frame]). The two are one function so that either hands a decoded header
// on once.
func decode(f *mpegInfo, b []byte) (mpegInfo, bool) {
	if !headerValid(b) || f != nil && !sameStreamBits(b, f.header[:]) {
		return mpegInfo{}, false
	}
	verBits := (b[1] >> 3) & 3
	layerBits := (b[1] >> 1) & 3
	bitrateIdx := (b[2] >> 4) & 0xF
	srIdx := (b[2] >> 2) & 3

	var info mpegInfo
	info.header = [4]byte{b[0], b[1], b[2], b[3]}
	info.layer = int(4 - layerBits) // bits 3,2,1 -> layers 1,2,3
	verGroup, srGroup := 0, 0
	switch verBits {
	case mpegV1:
		info.version, verGroup, srGroup = 1, 0, 0
	case mpegV2:
		info.version, verGroup, srGroup = 2, 1, 1
	case mpegV25:
		info.version, verGroup, srGroup = 25, 1, 2
	}
	info.frameBitrate = bitrateTable[verGroup][info.layer-1][bitrateIdx] * 1000
	info.sampleRate = sampleRateTable[srGroup][srIdx]
	if (b[3]>>6)&3 == 3 {
		info.channels = 1
	} else {
		info.channels = 2
	}
	info.samplesPerFrame = samplesPerFrame(info.version, info.layer)
	info.codec = codecName(info.version, info.layer)
	if f != nil {
		info.freeLen = f.freeLen
	}
	return info, true
}

// FrameSamples returns the samples the MPEG audio frame that head opens with decodes to, by its
// version and layer; ok is false where head opens with no valid header ([decodeHeader]).
func FrameSamples(head []byte) (int, bool) {
	h, ok := decodeHeader(head)
	return h.samplesPerFrame, ok
}

// samplesPerFrame returns the PCM samples a single frame decodes to.
func samplesPerFrame(version, layer int) int {
	switch layer {
	case 1:
		return 384
	case 2:
		return 1152
	default: // layer 3
		if version == 1 {
			return 1152
		}
		return 576 // MPEG2 / 2.5
	}
}

func codecName(version, layer int) string {
	names := &mpeg1Names
	switch version {
	case 2:
		names = &mpeg2Names
	case 25:
		names = &mpeg25Names
	}
	return names[layer-1]
}

// The codec names by layer, held whole so that decoding a header allocates nothing.
var (
	mpeg1Names  = [3]string{"MPEG-1 Layer 1", "MPEG-1 Layer 2", "MPEG-1 Layer 3"}
	mpeg2Names  = [3]string{"MPEG-2 Layer 1", "MPEG-2 Layer 2", "MPEG-2 Layer 3"}
	mpeg25Names = [3]string{"MPEG-2.5 Layer 1", "MPEG-2.5 Layer 2", "MPEG-2.5 Layer 3"}
)

// vbrSpan is how many bytes of a frame [readVBR] reads at most: the header, a CRC, the stereo side
// information of MPEG-1, the Xing tag, flags and counts, the seek table, the quality, and the
// encoder's extension through its music length.
const vbrSpan = 4 + 2 + 32 + 8 + 8 + 100 + 4 + musicLengthOff + 4

// readVBR looks for a Xing/Info or VBRI header inside a stream's first frame and records
// the total frame count, which gives an accurate duration for variable-bitrate
// streams, and the stream's byte count. frame points at the start of the frame's header. Only a
// Layer III frame holds one: where it would lie, a Layer I or II frame holds audio.
func readVBR(frame []byte, info *mpegInfo) {
	if info.layer != 3 {
		return
	}
	// Xing/Info sits after the header and side information, plus a 2-byte MPEG CRC when
	// the protection bit is clear. Probe the CRC-less offset first, then the CRC-present
	// one; the protection bit is sometimes wrong. With a CRC present, the CRC-less
	// offset covers the last two side-info bytes and the first two of "Xing", which
	// cannot spell "Xing"/"Info", so there is no false early match.
	side := sideInfoSize(info.version, info.channels)
	for _, off := range [2]int{4 + side, 4 + 2 + side} {
		if off+12 > len(frame) {
			continue
		}
		if tag := string(frame[off : off+4]); tag == "Xing" || tag == "Info" {
			info.vbrHeader, info.infoHeader = true, tag == "Info"
			flags := binary.BigEndian.Uint32(frame[off+4 : off+8])
			field := off + 8
			if flags&0x1 != 0 { // frame count present
				info.vbrFrames = binary.BigEndian.Uint32(frame[field : field+4])
				field += 4
			}
			if flags&0x2 != 0 { // byte count present
				if field+4 > len(frame) {
					return
				}
				info.vbrBytes = binary.BigEndian.Uint32(frame[field : field+4])
				field += 4
			}
			if flags&0x4 != 0 {
				field += 100 // seek table
			}
			if flags&0x8 != 0 {
				field += 4 // quality
			}
			if field < len(frame) {
				readEncoderDelays(frame[field:], info)
			}
			return
		}
	}
	// VBRI sits at a fixed offset of 32 bytes after the header.
	if off := 4 + 32; off+18 <= len(frame) && string(frame[off:off+4]) == "VBRI" {
		info.vbrHeader, info.vouched = true, true
		info.vbrBytes = binary.BigEndian.Uint32(frame[off+10 : off+14])
		info.vbrFrames = binary.BigEndian.Uint32(frame[off+14 : off+18])
	}
}

// encoderDelaysOff is where the delays sit in the extension an encoder writes behind the Xing
// fields: past its 9-byte name, the revision and lowpass bytes, 8 of ReplayGain, the encoding
// flags and the bitrate. musicLengthOff is where the music length sits, past the delays, the
// misc and MP3Gain bytes and the preset: the bytes of the stream the encoder wrote, the header's
// frame among them, as the header's byte count counts them.
const (
	encoderDelaysOff = 21
	musicLengthOff   = 28
)

// readEncoderDelays reads the encoder delay and padding, 12 bits each, from that extension, and
// whether its music length vouches for info's counts. Only LAME and libav names are believed, the
// ones ffmpeg and mpg123 trim by. A tool that rewrites the counts and keeps another stream's
// extension leaves a music length unlike the byte count.
func readEncoderDelays(ext []byte, info *mpegInfo) {
	if len(ext) < encoderDelaysOff+3 {
		return
	}
	switch string(ext[:4]) {
	case "LAME", "Lavf", "Lavc":
		v := int(ext[encoderDelaysOff])<<16 | int(ext[encoderDelaysOff+1])<<8 | int(ext[encoderDelaysOff+2])
		info.encDelay, info.encPadding, info.extension = uint16(v>>12), uint16(v&0xFFF), true
		if len(ext) >= musicLengthOff+4 {
			info.musicBytes = binary.BigEndian.Uint32(ext[musicLengthOff:])
		}
		info.vouched = info.vbrBytes == 0 || info.musicBytes == info.vbrBytes
	}
}

// decoderDelay is the samples an MP3 decoder's synthesis puts ahead of the audio. ffmpeg and mpg123
// skip them with the encoder's delay at the head, and at the tail only the padding past them.
const decoderDelay = 529

// walkBuffer is how much of the stream [walkMPEGFrames] reads at a time.
const walkBuffer = 64 << 10

// probeShare bounds what [walkMPEGFrames] reads outside its buffer to see where tags land, and apart
// from that what they hold: for each, walkBuffer bytes and one in probeShare of the bytes it has
// walked. However many tags declare sizes nothing bears out, it reads little more than the bytes it
// walks; reading what a tag holds never spends what looking where it lands may read; and as the
// shares grow with the walk, tags whose sizes hold are stepped over however many a long file has.
const probeShare = 4

// stepShare bounds what [walkMPEGFrames] steps through of the frames of tags, those its buffer holds
// among them, which cost it no read: stepShare bytes for each byte it has walked and may hold. A tag is
// stepped through a few times at most, so only tags made to share their frames come near it.
const stepShare = 4

// stream is one MPEG stream measured alone: the audio frames it holds, its VBR header's frame not
// one of them, their bytes, and what that header states: the frames it counts, 0 for none, and
// whether it carries the encoder's extension, with the samples of delay and padding that states.
// rate is the bitrate its frames share ([mpegInfo.bitrate]): the one a walk found in every frame, or
// that of the frame behind an Info header, which fronts a stream of one bitrate; 0 where they share
// none or nothing says.
type stream struct {
	frames         uint64
	bytes          int64
	counted        uint64
	extension      bool
	delay, padding int
	rate           int
}

// opening is the stream f's VBR header opens, before any of its frames.
func (f mpegInfo) opening() stream {
	return stream{counted: uint64(f.vbrFrames), extension: f.extension, delay: int(f.encDelay), padding: int(f.encPadding)}
}

// streams is the streams of a file added up: their frames, the bytes those hold, the samples they
// are encoded as and those left of them once each stream is trimmed ([streams.add]), both counted at
// the rate of the file's first stream. rate is the bitrate the streams that hold frames share, else
// 0. tags counts the ID3 tags between the streams, kinds how often one of another version, layer or
// sample rate than the one before it opened, and gap the bytes of neither that frames go on past.
type streams struct {
	frames           uint64
	bytes            int64
	encoded, samples uint64
	rate             int
	tags, kinds      int
	gap              int64
}

// add counts s, a stream of f's kind, its samples at sampleRate, rounded up. Where its header carries
// the encoder's extension, what ffmpeg and mpg123 skip comes off: the delay and decoderDelay at the
// head, and the padding past decoderDelay at the tail, of which a stream holding fewer frames than
// its header counts keeps what its frames still hold. The trim comes off only where it leaves some of
// its samples: figures that would leave nothing are not believed. More frames than a sample count
// holds give no samples.
func (t *streams) add(s stream, f mpegInfo, sampleRate int) {
	u := streams{frames: s.frames, bytes: s.bytes, rate: s.rate}
	if over, encoded := mathbits.Mul64(s.frames, uint64(f.samplesPerFrame)); over == 0 {
		var trim uint64
		if s.extension {
			tail := s.padding - decoderDelay
			if s.frames < s.counted {
				tail -= int(s.counted-s.frames) * f.samplesPerFrame
			}
			if trim = uint64(s.delay + decoderDelay + max(tail, 0)); trim >= encoded {
				trim = 0
			}
		}
		u.encoded = core.SamplesAtRate(encoded, f.sampleRate, sampleRate)
		u.samples = core.SamplesAtRate(encoded-trim, f.sampleRate, sampleRate)
	}
	*t = t.plus(u)
}

// plus is t and u together. They share a bitrate only where both state the same one, or one of them
// holds no frame.
func (t streams) plus(u streams) streams {
	rate := 0
	switch {
	case t.frames == 0:
		rate = u.rate
	case u.frames == 0 || u.rate == t.rate:
		rate = t.rate
	}
	return streams{t.frames + u.frames, t.bytes + u.bytes, t.encoded + u.encoded, t.samples + u.samples, rate, t.tags + u.tags, t.kinds + u.kinds, t.gap + u.gap}
}

// stated is the stream f's VBR header states, the frames it counts, whose frames hold bytes.
func (f mpegInfo) stated(bytes int64) stream {
	s := f.opening()
	s.frames, s.bytes = s.counted, bytes
	if f.infoHeader {
		s.rate = f.nextBitrate
	}
	return s
}

// opensPlain reports whether the frame h that b opens with, which holds no VBR header, may be the first
// of a file: one of Layer III that refers to no main data ahead of it, its own within its bytes, as an
// encoder's first frame does, and few behind that. A rip cut from a stream opens with any.
func opensPlain(b []byte, h mpegInfo) bool {
	if h.layer != 3 || h.frameBitrate == 0 {
		return false
	}
	end := sideEnd(h)
	at := end - sideInfoSize(h.version, h.channels)
	if len(b) < end || b[at] != 0 || h.version == 1 && b[at+1]&0x80 != 0 {
		return false
	}
	_, bits, ok := sideInfo(b, h)
	return ok && bits <= 8*(frameLength(h)-end)
}

// openers are the bytes that tell the magics [nextOpening] looks for.
var openers = [...]byte{'I', 'T', 'X'}

// nextOpening returns where b next holds a magic by tells, one of [openers], that a file opens with or
// the one before it ends with, its length for nowhere: an ID3v2 tag's, a VBR header's, or an ID3v1
// tag's, which an APE tag's preamble holds.
func nextOpening(b []byte, by byte) int {
	for i := 0; ; i++ {
		n := bytes.IndexByte(b[i:], by)
		if n < 0 {
			return len(b)
		}
		i += n
		switch rest := b[i:]; {
		case len(rest) >= 3 && (string(rest[:3]) == "ID3" || string(rest[:3]) == "TAG"),
			len(rest) >= 4 && (string(rest[:4]) == "Info" || string(rest[:4]) == "Xing"):
			return i
		case i >= 3 && string(b[i-3:i+1]) == "VBRI":
			return i - 3
		}
	}
}

// holdsPlain reports whether a frame that may be the first of a file ([opensPlain]) opens in the first
// n bytes of b.
func holdsPlain(b []byte, n int) bool {
	for i := 0; i < n; i++ {
		k := bytes.IndexByte(b[i:n], 0xFF)
		if k < 0 {
			return false
		}
		i += k
		if h, ok := decodeHeader(b[i:]); ok && opensPlain(b[i:], h) {
			return true
		}
	}
	return false
}

// walkMPEGFrames counts the whole frames in ranges, which open with a frame of f's stream or of
// another kind, stream by stream: a frame that holds a VBR header is no audio, and opens a stream with
// what it states ([mpegInfo.opening]), and any other frame behind a tag, an APE tag too, opens one that
// states nothing, as does one that may be a file's first ([opensPlain]) behind bytes that are no frame.
// Where no frame of the stream stands and no tag is passed, a stream of another version, layer or
// sample rate may open ([opensOther]), and the walk goes on in it; every stream's samples are counted
// at the rate of f's.
//
// A frame that states no bitrate is of the length the frame before it hands on, or the one found for
// it ([freeHeads.sized]). Past bytes that are no frame of the stream the walk goes on at the next
// frame a second one confirms ([freeHeads.borne]) or that ends its range, as [chainEnd] does, so a
// stream counts the same however it was joined, and the bytes gone past are counted, those of the tags
// counted apart. Where a file opens inside the frame read last, at a tag the stream goes on behind, at a
// header frame, at a frame of another kind or at one of the stream that may be a file's first, or the
// APE tag of the file before stands there, that frame is what a cut left of that file: it is not
// counted, as one the end of a range cuts is not, its stream ends, and the walk goes on where the tag or
// the file opens. It looks for one wherever anything but a frame of audio of the stream stands at the
// end of the frame, and wherever the frame shows what one may open with ([nextOpening], [holdsPlain]),
// as the length of a cut frame may run just to a frame of the next file's audio. Any other frame that
// bytes of no frame follow counts, as players play it.
//
// An ID3 tag that opens outside a frame, where the tags of a file joined there do or anywhere in
// bytes that are no frame, is stepped over by [id3.PassJoint]'s rule: where its frames end short of
// its size when a header frame opens there, or frames of the stream that run on to where the size
// lands, else by the size it declares when that lands on the end of the range, on another tag or on
// such a frame. Frames that open where the tag's frames end are counted on from there, and the walk
// goes back to where the size lands if none of them ends there. A size nothing bears out hides no
// frame: the search goes on from where the tag's frames end, or through its bytes where they cannot
// be read. The tags stepped over that a frame follows are counted. A tag of more frames than
// limits.MaxElements is not read ([id3.PassJoint]).
//
// It reads the bytes it walks walkBuffer at a time into one buffer, and nothing past the end of src.
// Outside the buffer, looking where a tag lands and reading what tags hold each stop once they have
// read their share ([probeShare]), the one apart from the other, and so does stepping through what
// tags hold, in the buffer too ([stepShare]). Where reading a tag's frames stops so, the tag is as
// long as it declares where its size lands on such a thing; where it does not, or looking there
// stopped too, its bytes are searched. Where a cut frame lies among the frames counted on from a tag's,
// those behind it are followed to where the tag's size lands ahead of going back into it, through no
// more bytes than the range holds.
func walkMPEGFrames(ctx context.Context, src core.ReaderAtSized, f mpegInfo, ranges [][2]int64, limits bits.Limits) (streams, error) {
	limit := limits.MaxAllocBytes
	var longest int64
	for _, r := range ranges {
		longest = max(longest, r[1]-r[0])
	}
	if err := bits.CheckAlloc(min(longest, walkBuffer), limit); err != nil {
		return streams{}, err
	}
	buf := make([]byte, min(longest, walkBuffer))
	var (
		sum         streams
		cur         stream // the stream the frames being counted belong to
		held        []byte // the bytes of buf read, which lie at bufOff
		bufOff, end int64
		// ahead is where held shows each of marks, the one last found. The next of a kind is looked
		// for from there, never from where the walk stands, so each kind is one pass over the bytes
		// held however often the walk stops among them. tags.frees lists its free-format headers alike.
		ahead [len(marks)]int64
		// walked is the bytes of the ranges walked through, and from where the one being walked opens.
		walked, from int64
	)
	sampleRate := f.sampleRate // the first stream's, at which every stream's samples are counted
	// before is how the walk stood ahead of the frame it read last, from at to end, -1 for none.
	var before struct {
		at, end int64
		rate    int // the bitrate it states
		sum     streams
		cur     stream
	}
	// shown is where held next shows each of openers ([nextOpening]), or ends, from a frame read before
	// on: as ahead has it, each is one pass over the bytes held.
	var shown [len(openers)]int64
	tags := &tagReader{ctx: ctx, src: src, limits: limits}
	tags.limits.MaxAllocBytes = min(limits.MaxAllocBytes, tagWindow)
	// peek returns the bytes from pos, need of them at least or all there are before end, reading
	// from pos when buf holds fewer; none where the source ends before end.
	peek := func(pos int64, need int) ([]byte, error) {
		n := min(end-pos, int64(need))
		if n < 4 {
			return nil, nil // no header fits
		}
		if pos < bufOff || pos+n > bufOff+int64(len(held)) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			at := pos
			if pos == before.end {
				at = before.at // with the frame read last, which the walk may look into
			}
			held, bufOff, ahead, shown = buf[:min(end-at, int64(len(buf)))], at, [len(marks)]int64{}, [len(openers)]int64{}
			tags.frees.reset()
			if ok, err := bits.FillWithin(src, held, at); err != nil || !ok {
				held, end = nil, pos
				return nil, err
			}
		}
		return held[pos-bufOff:], nil
	}
	// frameAt reads the header at pos as a frame of the stream, to which from hands the length of
	// its free-format frames, with the VBR header the frame holds; its length is 0 when it is none,
	// or when it states no bitrate and none is found for it.
	frameAt := func(pos int64, from *mpegInfo) (mpegInfo, int64, error) {
		b, err := peek(pos, vbrSpan)
		h, ok := from.frame(b)
		if err != nil || !ok {
			return mpegInfo{}, 0, err
		}
		if h.frameBitrate == 0 {
			// One more read where buf holds too few bytes to show a free-format frame's length.
			if b, err = peek(pos, freeSpan(h)); err != nil || b == nil {
				return mpegInfo{}, 0, err
			}
			h, _ = tags.frees.sized(from, held, int(pos-bufOff), bufOff+int64(len(held)) == end)
		}
		n := frameLength(h)
		readVBR(b[:min(n, len(b))], &h)
		return h, int64(n), nil
	}
	// borne reports whether the frames of the stream behind a damaged header bear out h, the frame at
	// pos, though none stands where it ends ([freeHeads.borne]).
	borne := func(pos int64, h mpegInfo) (bool, error) {
		b, err := peek(pos, borneSpan(h))
		if err != nil || b == nil {
			return false, err
		}
		return tags.frees.borne(held, int(pos-bufOff), h, bufOff+int64(len(held)) == end), nil
	}
	// otherAt is the frame at pos where it opens a stream of another kind ([opensOther]), with the VBR
	// header it holds.
	otherAt := func(pos int64) (mpegInfo, bool, error) {
		b, err := peek(pos, 4)
		if g, ok := decodeHeader(b); err != nil || !ok || g.frameBitrate == 0 || sameStream(f, g) {
			return mpegInfo{}, false, err
		}
		if b, err = peek(pos, otherSpan); err != nil {
			return mpegInfo{}, false, err
		}
		g, ok := opensOther(b, f)
		if ok {
			readVBR(b[:frameLength(g)], &g)
		}
		return g, ok, nil
	}
	// back is where the walk goes back to and how it stood there, the tags behind it stepped over by
	// their sizes, where it counts frames on from where a tag's frames end: should none of them end
	// where its size lands. to is 0 for none.
	var back struct {
		to          int64
		sum         streams
		cur         stream
		free, steps int

		stood, tagged, untold int64
	}
	// tagsAt is tags for those at pos, where the walk stands or may.
	tagsAt := func(pos int64) *tagReader {
		tags.f, tags.pos, tags.held, tags.bufOff, tags.end, tags.from, tags.walked = f, pos, held, bufOff, end, from, walked
		return tags
	}
	// holdsOpening reports whether the frame read last, behind which one of audio stands at the bitrate
	// rate, shows an opening past its first byte: a magic, or a frame that may be the first of a file
	// whose frames are of another length, as only among those does the length of a cut one end at one.
	holdsOpening := func(rate int) bool {
		from := max(before.at+1, bufOff)
		for i, by := range openers {
			if shown[i] <= before.at {
				shown[i] = from + int64(nextOpening(held[from-bufOff:], by))
			}
			if shown[i] < before.end {
				return true
			}
		}
		return rate != before.rate && holdsPlain(held[from-bufOff:], int(before.end-from))
	}
	// opensInside is where a file opens inside the frame read last, or the tags of the one before it: at
	// an ID3 tag the stream goes on behind, or one of another kind opens, at a header frame of either,
	// at an APE tag, or at a frame of the stream that may be a file's first ([opensPlain]) or any of
	// another kind; 0 for nowhere. A cut may leave no more than the first bytes of the frame's header,
	// which what follows them completes.
	//
	// Where a frame of audio stands at the end, as nearly every frame ends, bytes of the frame may spell
	// a magic. An APE tag shows a file there by its footer, right behind which another tag or a frame
	// stands, and a block with an ID3v1 tag's magic alone by what is behind it still inside the frame,
	// or at its end by a frame that may be a file's first.
	opensInside := func(audio bool) (int64, error) {
		for at := before.at + 1; at < before.end; at++ {
			b, err := peek(at, vbrSpan)
			if err != nil || b == nil {
				return 0, err
			}
			if b[0] != 0xFF {
				if bytes.HasPrefix(b, []byte(ape.Preamble)) {
					if !audio {
						return at, nil
					}
					if lands, err := tagsAt(at).lands(at + ape.RecordLen); err != nil || lands {
						return at, err
					}
				}
				_, tag := id3.JoinedTagSize(b)
				if to := at + 128; !tag && id3.BareV1(b) {
					if tag = !audio || to < before.end; to == before.end && !tag {
						g, _ := decodeHeader(b[128:])
						tag = opensPlain(b[128:], g)
					}
				}
				if tag {
					if _, _, _, stepped, err := tagsAt(at).pass(); err != nil || stepped && tags.on {
						return at, err
					}
				}
				continue
			}
			h, ok := decodeHeader(b)
			if !ok {
				continue
			}
			readVBR(b[:min(len(b), vbrSpan)], &h)
			same, plain := sameStream(f, h), !h.vbrHeader
			switch {
			case plain && same && !opensPlain(b, h):
				continue // told ahead of its length, which costs more where it states no bitrate
			case !same:
				if _, ok, err := otherAt(at); err != nil || ok {
					return at, err
				}
				continue
			}
			h, n, err := frameAt(at, &f)
			if err != nil {
				return 0, err
			}
			if n == 0 || h.vbrHeader == plain {
				continue
			}
			if at+n == end {
				return at, nil
			}
			if sure, err := borne(at, h); err != nil || sure {
				return at, err
			}
		}
		return 0, nil
	}
	// runs reports whether the frames of the stream run on from pos to to; false once it was asked of
	// more bytes than the range holds, ran.
	var ran int64
	runs := func(pos, to int64) (bool, error) {
		if ran += to - pos; ran > end-from {
			return false, nil
		}
		for h := f; pos < to; {
			g, n, err := frameAt(pos, &h)
			if err != nil || n == 0 {
				return false, err
			}
			pos, h = pos+n, g
		}
		return pos == to, nil
	}
	var pos int64
	confirmed := true // the frame at pos is the stream's: its first, or one a frame or a tag led to
	passed := 0       // the tags stepped over since the last frame
	// stood is where the last frame ends, or its range opens, tagged how many bytes behind it lie in the
	// tags passed, and untold how many in no frame or tag at the end of the ranges before.
	var stood, tagged, untold int64
	goBack := func() {
		sum, cur, f.freeLen, passed = back.sum, back.cur, back.free, back.steps
		pos, stood, tagged, untold, confirmed, back.to = back.to, back.stood, back.tagged, back.untold, true, 0
	}
	for _, r := range ranges {
		held, end, from, tags.probe.n, tags.kept.n, before.end, ran = nil, min(r[1], src.Size()), r[0], 0, 0, -1, 0
		stood, tagged = r[0], 0
		for pos = r[0]; pos+4 <= end; {
			if pos == back.to {
				back.to = 0 // the frames counted on from where a tag's frames end met its size
			}
			h, n, err := frameAt(pos, &f)
			if err != nil {
				return streams{}, err
			}
			if back.to > 0 && (n == 0 || pos+n > back.to) {
				goBack()
				continue
			}
			if n > 0 && !confirmed && pos+n != end {
				// A header found in bytes that are no frame counts only when a frame follows it, or
				// the frames behind a damaged one bear it out. The buffer keeps it meanwhile.
				before.at, before.end = pos, pos+n
				_, next, err := frameAt(pos+n, &h)
				if err != nil {
					return streams{}, err
				}
				if next == 0 {
					if sure, err := borne(pos, h); err != nil {
						return streams{}, err
					} else if !sure {
						n, before.end = 0, -1
					}
				}
			}
			if audio := n > 0 && !h.vbrHeader; pos == before.end && (!audio || holdsOpening(h.frameBitrate)) {
				inside, err := opensInside(audio)
				if err != nil {
					return streams{}, err
				}
				if inside > 0 && back.to > 0 {
					// The frames counted on from where a tag's frames end are borne out by their lengths, that
					// of the cut one among them, so ahead of going back into it.
					if on, err := runs(pos, back.to); err != nil {
						return streams{}, err
					} else if !on {
						goBack()
						continue
					}
					back.to = 0
				}
				if inside > 0 { // the cut file ends there, whose header counts no frame of the next one
					sum, cur, pos, before.end, stood = before.sum, stream{}, inside, -1, before.at
					sum.add(before.cur, f, sampleRate)
					continue
				}
			}
			if n == 0 {
				at, to, k, stepped, err := tagsAt(pos).pass()
				switch {
				case err != nil:
					return streams{}, err
				case to > 0:
					back.to, back.sum, back.cur, back.free, back.steps = to, sum, cur, f.freeLen, passed+k
					back.stood, back.tagged, back.untold = stood, tagged+to-pos, untold
					fallthrough
				case stepped:
					pos, confirmed, passed, tagged = at, true, passed+k, tagged+at-pos
					continue
				case at > pos:
					pos, confirmed, passed, tagged = at, false, 0, 0
					continue
				}
				g, other, err := otherAt(pos)
				if err != nil {
					return streams{}, err
				}
				if other {
					sum.add(cur, f, sampleRate)
					sum.kinds++
					cur, f, h, n = stream{}, g, g, int64(frameLength(g))
				}
			}
			if n > 0 && pos+n <= end {
				sum.gap, untold = sum.gap+untold+pos-stood-tagged, 0
				stood, tagged = pos+n, 0
				before.at, before.end, before.rate, before.sum, before.cur = pos, pos+n, h.frameBitrate, sum, cur
			}
			switch {
			case n == 0:
				if at := pos - bufOff; at >= 0 && at < int64(len(held)) && bytes.HasPrefix(held[at:], []byte(ape.Preamble)) {
					sum.add(cur, f, sampleRate) // the tag ends its file, whose header counts no frame behind it
					cur = stream{}
				}
				// Go on at the next byte that can open a frame or a tag, where the buffer shows one.
				pos, confirmed, passed, tagged = pos+1, false, 0, 0
				if at := pos - bufOff; at >= 0 && at < int64(len(held)) {
					for i, mark := range marks {
						for ahead[i] < pos {
							from := max(ahead[i]+1, bufOff)
							ahead[i] = from + int64(markIn(held[from-bufOff:], mark))
						}
					}
					pos = slices.Min(ahead[:])
				}
			case pos+n > end:
				pos = end // the frame the range cuts
			case h.vbrHeader:
				sum.add(cur, f, sampleRate)
				cur = h.opening()
				sum.tags, passed = sum.tags+passed, 0
				pos, confirmed, f.freeLen = pos+n, true, h.freeLen
			default:
				if passed > 0 || !confirmed && cur.frames > 0 && opensPlain(held[pos-bufOff:], h) {
					// Behind a tag another file opens, as at a first frame behind bytes that are none, whose
					// frames the header ahead does not count.
					sum.add(cur, f, sampleRate)
					cur = stream{}
				}
				if rate := h.bitrate(); cur.frames == 0 {
					cur.rate = rate
				} else if cur.rate != rate {
					cur.rate = 0
				}
				cur.frames, cur.bytes = cur.frames+1, cur.bytes+n
				sum.tags, passed = sum.tags+passed, 0
				pos, confirmed, f.freeLen = pos+n, true, h.freeLen
			}
		}
		if back.to > 0 && pos != back.to {
			goBack()
		}
		untold += end - stood - tagged
		walked, confirmed, back.to = walked+r[1]-r[0], false, 0
	}
	sum.add(cur, f, sampleRate)
	return sum, nil
}

// tagWindow bounds the windows [walkMPEGFrames] steps an ID3 tag's frames through ([id3.ContentEnd]).
// Where they lie past its buffer, each window costs a read of that many bytes at most, a frame and
// the header behind it at least, and a window takes the walk a sniff's bytes short of its length on,
// or past a frame longer than that.
const tagWindow = 4 << 10

// tagReader passes the ID3 tags a walk of a stream meets ([walkMPEGFrames]) by [id3.PassJoint]'s
// rule, as the stream and the source it asks of. It reads their bytes from the walk's buffer where it
// holds them, else into probe, a frame and the header behind it at least, once the share for such
// reads allows ([probeShare]); the frames of a tag in windows of tagWindow bytes at most. Where a
// tag's size lands is looked at into kept, from a share of its own, so that what reading any tag's
// frames spends leaves that look, and the rule's own look there reads nothing again. Frames
// that run on from where a tag's frames end are taken on trust: the walk counts them, and goes back
// to where the tag's size lands, run, where none of them ends there.
type tagReader struct {
	ctx    context.Context
	src    core.ReaderAtSized
	limits bits.Limits
	// What the walk stands on where it meets the tags at pos: its stream's frame f, the bytes of its
	// buffer, held at bufOff, which frees lists, and its range, which opens at from and ends at end,
	// the bytes of the ranges before it walked.
	f                         mpegInfo
	pos                       int64
	held                      []byte
	bufOff, end, from, walked int64
	frees                     freeHeads
	probe, kept               readBack
	keeping                   bool  // reads go into kept, and are charged to looked
	looked, read              int64 // how many bytes reads into kept and into probe asked for
	stepped                   int64 // how many the frames of tags were stepped through in
	run                       int64
	on                        bool // the stream goes on behind the tags stepped over last
}

// readBack is n bytes of a source read at at outside a walk's buffer, of b, which heads lists as
// [tagReader.frees] lists the buffer.
type readBack struct {
	b     []byte
	at, n int64
	heads freeHeads
}

// landing returns the n bytes at at, of the tags at pos or where they land or their frames end, as
// bytes of w from i with the list that serves w: those held, those kept or probe holds, or ones read
// into probe, or into kept while keeping, a frame and the header behind it at least, once the share
// for those reads allows; no w where it is spent or the source ends first.
func (r *tagReader) landing(at, n int64) (w []byte, i int, l *freeHeads, err error) {
	if at >= r.bufOff && at+n <= r.bufOff+int64(len(r.held)) {
		return r.held, int(at - r.bufOff), &r.frees, nil
	}
	for _, c := range [...]*readBack{&r.kept, &r.probe} {
		if at >= c.at && at+n <= c.at+c.n {
			return c.b[:c.n], int(at - c.at), &c.heads, nil
		}
	}
	c, spent := &r.probe, &r.read
	if r.keeping {
		c, spent = &r.kept, &r.looked
	}
	if n = max(n, min(r.end-at, maxFrameLen+4)); *spent+n > walkBuffer+(r.walked+r.pos-r.from)/probeShare {
		return nil, 0, nil, nil
	}
	*spent += n
	if err := r.ctx.Err(); err != nil {
		return nil, 0, nil, err
	}
	if int64(len(c.b)) < n {
		c.b = make([]byte, max(n, maxFrameLen+4))
	}
	c.heads.reset()
	c.n = 0
	if ok, err := bits.FillWithin(r.src, c.b[:n], at); err != nil || !ok {
		return nil, 0, nil, err
	}
	c.at, c.n = at, n
	return c.b[:n], 0, &c.heads, nil
}

// frameOn reads the frame of the stream at at, where a tag lands or its frames end, from the bytes
// landing gives: h, with the VBR header it holds, and its length n, 0 for none; borne, whether a
// frame follows it, it ends the range, or the frames behind a damaged header bear it out. read is
// false where the share is spent.
func (r *tagReader) frameOn(at int64) (h mpegInfo, n int64, borne, read bool, err error) {
	span := int64(maxFrameLen + 4)
	w, i, l, err := r.landing(at, min(r.end-at, span))
	if err != nil || w == nil {
		return mpegInfo{}, 0, false, false, err
	}
	if h, ok := r.f.frame(w[i:]); !ok {
		return r.otherOn(at, w[i:])
	} else if h.frameBitrate == 0 {
		// One more read where they do not show a free-format frame's length.
		span = max(span, int64(freeSpan(h)))
		if w, i, l, err = r.landing(at, min(r.end-at, span)); err != nil || w == nil {
			return mpegInfo{}, 0, false, false, err
		}
	}
	ends := at-int64(i)+int64(len(w)) == r.end
	h, _ = l.sized(&r.f, w, i, ends)
	if n = int64(frameLength(h)); n == 0 || at+n > r.end {
		return mpegInfo{}, 0, false, true, nil
	}
	frame := w[i:min(i+int(n), len(w))]
	borne = true
	if next, ok := l.sized(&h, w, i+len(frame), ends); at+n != r.end && (!ok || frameLength(next) == 0) {
		if need := int64(borneSpan(h)); need > span {
			// One more read where they do not show the frames behind a damaged header.
			span = need
			if w, i, l, err = r.landing(at, min(r.end-at, span)); err != nil || w == nil {
				return mpegInfo{}, 0, false, false, err
			}
			ends, frame = at-int64(i)+int64(len(w)) == r.end, w[i:min(i+int(n), len(w))]
		}
		borne = l.borne(w, i, h, ends)
	}
	readVBR(frame, &h)
	return h, n, borne, true, nil
}

// otherOn is [tagReader.frameOn] where at, which b opens, opens no frame of the stream: the first
// frame of one of another kind ([opensOther]), which the two behind it bear out.
func (r *tagReader) otherOn(at int64, b []byte) (h mpegInfo, n int64, borne, read bool, err error) {
	if g, ok := decodeHeader(b); !ok || g.frameBitrate == 0 {
		return mpegInfo{}, 0, false, true, nil
	}
	w, i, _, err := r.landing(at, min(r.end-at, otherSpan))
	if err != nil || w == nil {
		return mpegInfo{}, 0, false, false, err
	}
	g, ok := opensOther(w[i:], r.f)
	if !ok {
		return mpegInfo{}, 0, false, true, nil
	}
	n = int64(frameLength(g))
	readVBR(w[i:i+int(n)], &g)
	return g, n, true, true, nil
}

// lands reports whether to, where the size of the tag at pos ends it, is the end of the range or
// opens another tag or a frame of the stream that the bytes behind it bear out, read into kept; false
// where the share is spent.
func (r *tagReader) lands(to int64) (bool, error) {
	if to >= r.end {
		return to == r.end, nil
	}
	r.keeping, r.kept.n = true, 0
	defer func() { r.keeping = false }()
	w, i, _, err := r.landing(to, min(r.end-to, maxFrameLen+4))
	if err != nil || w == nil {
		return false, err
	}
	if _, tag := id3.JoinedTagSize(w[i:]); tag {
		return true, nil
	}
	_, n, borne, _, err := r.frameOn(to)
	return n > 0 && borne, err
}

// pass returns where the walk goes on past the ID3 tags that open at pos ([id3.PassJoint]): at, past
// them (stepped), and how many it steps over, with back where the frames it counts on from there
// must meet the size of the tag whose frames end there, or it goes back there; or, where nothing
// bears a size out, at where the search for the stream goes on, not stepped; pos where no tag opens
// there, as where nothing stands behind a block with an ID3v1 tag's magic alone ([id3.BareV1]).
// Where the share is spent first, the tag at pos is as long as it declares where its size, looked at
// before its frames are read ([tagReader.lands]), lands on the end of the range, another tag or a
// frame of the stream.
func (r *tagReader) pass() (at, back int64, tags int, stepped bool, err error) {
	head := r.held[r.pos-r.bufOff:]
	size, tag := id3.JoinedTagSize(head)
	if !tag {
		if !id3.BareV1(head) {
			return r.pos, 0, 0, false, nil
		}
		size = 128
	}
	to := r.pos + size
	lands, err := r.lands(to)
	if err != nil || !tag && !lands {
		return r.pos, 0, 0, false, err
	}
	r.run = 0
	p, err := id3.PassJoint(r, r.pos, r.end, r.limits, r)
	r.on = p.On
	switch {
	case errors.Is(err, errSpent):
		if lands {
			return to, 0, 1, true, nil
		}
		return r.pos, 0, 0, false, nil
	case err != nil:
		return r.pos, 0, 0, false, err
	case p.On || p.At == r.end || p.Stopped && p.Tags > 0:
		return p.At, r.run, p.Tags, true, nil
	}
	return p.From, 0, 0, false, nil
}

// Size is the source's, so that a read past its end is no read.
func (r *tagReader) Size() int64 { return r.src.Size() }

// ReadAt reads p at off through landing, or fails with errSpent where a share is spent, landing's or
// that of the bytes stepped through ([stepShare]).
func (r *tagReader) ReadAt(p []byte, off int64) (int, error) {
	if r.stepped += int64(len(p)); r.stepped > stepShare*(walkBuffer+r.walked+r.pos-r.from) {
		return 0, errSpent
	}
	w, i, _, err := r.landing(off, int64(len(p)))
	if err == nil && w == nil {
		err = errSpent
	}
	if err != nil {
		return 0, err
	}
	return copy(p, w[i:]), nil
}

// Opens reports a frame that frameOn bears out, and whether it holds a VBR header.
func (r *tagReader) Opens(at int64) (frame, header bool, err error) {
	h, n, borne, read, err := r.frameOn(at)
	if err == nil && !read {
		err = errSpent
	}
	return n > 0 && borne, n > 0 && borne && h.vbrHeader, err
}

// Runs takes the frames from at to to on trust, for the walk to count them.
func (r *tagReader) Runs(_, to int64) (bool, error) {
	r.run = to
	return true, nil
}

// errSpent is a read past a share that reading what tags hold has ([probeShare], [stepShare]).
var errSpent = errors.New("read past the share of the bytes walked")

// marks are what a frame, an ID3v2 tag, an ID3v1 tag and an APE tag open with.
var marks = [...][]byte{{0xFF}, []byte("ID3"), []byte("TAG"), []byte(ape.Preamble)}

// markIn is how many bytes of b lie before mark, or before as much of mark as b ends with, the rest
// of which may follow b.
func markIn(b, mark []byte) int {
	if i := bytes.Index(b, mark); i >= 0 {
		return i
	}
	for n := len(mark) - 1; n > 0; n-- {
		if bytes.HasSuffix(b, mark[:n]) {
			return len(b) - n
		}
	}
	return len(b)
}

// sideInfoSize returns the MPEG layer-3 side-information size that precedes a
// Xing/Info header.
func sideInfoSize(version, channels int) int {
	if version == 1 {
		if channels == 1 {
			return 17
		}
		return 32
	}
	if channels == 1 {
		return 9
	}
	return 17
}

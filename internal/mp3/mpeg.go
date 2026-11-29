package mp3

import (
	"bytes"
	"context"
	"encoding/binary"
	"slices"

	"github.com/colespringer/waxlabel/internal/bits"
	"github.com/colespringer/waxlabel/internal/core"
	"github.com/colespringer/waxlabel/internal/id3"
)

// mpegInfo is the decoded technical detail of the MPEG audio stream, derived
// from the first audio frame header and any VBR header inside it.
type mpegInfo struct {
	header          [4]byte
	version         int // 1, 2, or 25 (MPEG 2.5)
	layer           int // 1, 2, or 3
	sampleRate      int
	channels        int
	frameBitrate    int // the first frame's bitrate (bps); 0 for "free"
	samplesPerFrame int
	vbrHeader       bool   // the frame holds a Xing/Info/VBRI header, so no audio
	infoHeader      bool   // that header is an Info one, which an encoder writes for a stream of one bitrate
	nextFree        bool   // the frame behind this one states no bitrate, where [readHead] saw it
	pads            bool   // a frame among the stream's first, as far as [readHead] looks, sets the padding bit
	nextBitrate     int    // the bitrate of the frame behind this one, where [readHead] saw it, else 0
	vbrFrames       uint32 // frame count from a Xing/Info/VBRI header, else 0
	vbrBytes        uint32 // stream bytes from a Xing/Info/VBRI header, this frame included, else 0
	// encDelay and encPadding are the samples the encoder added before and after the audio, as
	// the extension LAME and libav write behind a Xing/Info header states them, else 0.
	encDelay, encPadding int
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

// sampleRateTable[versionGroup][index] gives Hz. versionGroup 0=MPEG1, 1=MPEG2,
// 2=MPEG2.5.
var sampleRateTable = [3][4]int{
	{44100, 48000, 32000, 0},
	{22050, 24000, 16000, 0},
	{11025, 12000, 8000, 0},
}

// parseMPEG finds the first valid MPEG frame in window, returning its offset and properties,
// including the VBR frame and byte counts when Xing/Info/VBRI is present. Requires a second
// agreeing frame at the computed length (padding false-sync guard).
func parseMPEG(window []byte) (int, mpegInfo, bool) {
	i, info, ok := firstFrame(window, confirmNextFrame)
	if ok {
		readHead(window[i:], &info)
	}
	return i, info, ok
}

// readHead reads what the frame that opens b, whose header is info's, tells of the stream it opens:
// the VBR header inside it, the bitrate of the frame behind it, and whether a frame pads among those
// in the bytes a hop reads where a stream opens, so that a stream reads the same first or joined.
func readHead(b []byte, info *mpegInfo) {
	// The header lies inside its frame; a free-format frame's length is unknown.
	frame := b
	if n := frameLength(*info); n > 0 && n < len(b) {
		frame = b[:n]
		if next, ok := decodeHeader(b[n:]); ok && sameStream(*info, next) {
			info.nextBitrate, info.nextFree = next.frameBitrate, next.frameBitrate == 0
		}
	}
	readVBR(frame, info)
	_, info.pads = mixedAndPadded(b[:min(len(b), maxFrameLen+4)], *info)
}

// firstFrame returns the offset and header of the first frame in window that confirm accepts; a
// rejected header is likely a false sync, so the scan goes on. It skips to each 0xFF, and decodes
// a header only where one is valid.
func firstFrame(window []byte, confirm func(window []byte, i int, info mpegInfo) bool) (int, mpegInfo, bool) {
	for i := 0; i+4 <= len(window); i++ {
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

// confirmNextFrame: second frame at computed length agrees on version/layer/rate.
// Free-format or near window end: accept alone.
func confirmNextFrame(window []byte, i int, info mpegInfo) bool {
	agrees, checked := nextFrameAgrees(window, i, info)
	return agrees || !checked
}

// nextFrameConfirms: second frame at computed length, inside window, agrees on version/layer/rate.
// Nothing confirms a frame alone.
func nextFrameConfirms(window []byte, i int, info mpegInfo) bool {
	agrees, _ := nextFrameAgrees(window, i, info)
	return agrees
}

// nextFrameAgrees reports whether the header one computed frame length past i agrees on version,
// layer and sample rate; checked is false when there is none to compare: a free-format or unknown
// length, or a next frame past the window.
func nextFrameAgrees(window []byte, i int, info mpegInfo) (agrees, checked bool) {
	flen := frameLength(info)
	if flen <= 0 || i+flen+4 > len(window) {
		return false, false
	}
	n, ok := decodeHeader(window[i+flen:])
	return ok && sameStream(info, n), true
}

// sameStream reports whether frame h agrees with frame f on version, layer and sample rate.
func sameStream(f, h mpegInfo) bool {
	return h.version == f.version && h.layer == f.layer && h.sampleRate == f.sampleRate
}

// byteCount is the stream's byte count from f's VBR header, or 0 when it has none or one that does
// not cover f's own frame.
func (f mpegInfo) byteCount() int64 {
	if n := int64(f.vbrBytes); n > 0 && n >= int64(frameLength(f)) {
		return n
	}
	return 0
}

// countHolds reports whether the byte count of f's VBR header can hold the frames stated with it,
// all but one of them. Behind an Info header they are of the bitrate of the frame behind the
// header's, whatever bitrate that header's own frame is of, and of the length an estimate counts
// frames of one bitrate by ([frameBytes]): the one they average where the stream's first frames
// pad, else the unpadded one. Behind any other header they are of the shortest length the stream can
// hold. A count that cannot ends inside its own stream, not at another. Where the header's frame or
// the one behind it states no bitrate, nothing gives the frames a length, the walk that would count
// them included, so the count stands.
func (f mpegInfo) countHolds() bool {
	n, frames := f.byteCount(), int64(f.vbrFrames)-1
	switch {
	case f.frameBitrate == 0 || f.nextFree:
		return true
	case f.infoHeader && f.nextBitrate > 0:
		f.frameBitrate = f.nextBitrate
		num, den := frameBytes(f, f.pads)
		return n*int64(num) >= frames*int64(den)
	}
	return n >= frames*int64(minFrameLen(f))
}

// padded reports whether f's frame sets the padding bit, which adds a slot to its length.
func (f mpegInfo) padded() bool { return f.header[2]&2 != 0 }

// frameLength returns the size in bytes of the frame described by info, or 0 for
// a free-format/invalid frame whose length cannot be derived. The padding bit is
// in the third header byte.
func frameLength(info mpegInfo) int {
	if info.frameBitrate == 0 || info.sampleRate == 0 {
		return 0
	}
	padding := int((info.header[2] >> 1) & 1)
	if info.layer == 1 {
		return (12*info.frameBitrate/info.sampleRate + padding) * 4
	}
	return (info.samplesPerFrame/8)*info.frameBitrate/info.sampleRate + padding
}

// headerValid reports whether b opens with the sync of an MPEG audio frame header and holds none
// of its reserved or invalid values: version 01, layer 00, bitrate index 15, sample-rate index 3.
func headerValid(b []byte) bool {
	return len(b) >= 4 && b[0] == 0xFF && b[1]&0xE0 == 0xE0 && b[1]&0x18 != 0x08 && b[1]&0x06 != 0 &&
		b[2]&0xF0 != 0xF0 && b[2]&0x0C != 0x0C
}

// decodeHeader decodes a 4-byte MPEG audio frame header, validating the sync,
// version, layer, bitrate, and sample-rate fields ([headerValid]) so random bytes are not
// mistaken for a frame.
func decodeHeader(b []byte) (mpegInfo, bool) {
	if !headerValid(b) {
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
	return info, true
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
// encoder's extension through its delays.
const vbrSpan = 4 + 2 + 32 + 8 + 8 + 100 + 4 + encoderDelaysOff + 3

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
		info.vbrHeader = true
		info.vbrBytes = binary.BigEndian.Uint32(frame[off+10 : off+14])
		info.vbrFrames = binary.BigEndian.Uint32(frame[off+14 : off+18])
	}
}

// encoderDelaysOff is where the delays sit in the extension an encoder writes behind the Xing
// fields: past its 9-byte name, the revision and lowpass bytes, 8 of ReplayGain, the encoding
// flags and the bitrate.
const encoderDelaysOff = 21

// readEncoderDelays reads the encoder delay and padding, 12 bits each, from that extension. Only
// LAME and libav names are believed, the ones ffmpeg trims by.
func readEncoderDelays(ext []byte, info *mpegInfo) {
	if len(ext) < encoderDelaysOff+3 {
		return
	}
	switch string(ext[:4]) {
	case "LAME", "Lavf", "Lavc":
		v := int(ext[encoderDelaysOff])<<16 | int(ext[encoderDelaysOff+1])<<8 | int(ext[encoderDelaysOff+2])
		info.encDelay, info.encPadding = v>>12, v&0xFFF
	}
}

// mixedAndPadded reports what the frames of f's stream that follow one another from the start of
// window, where f's frame opens, hold: more than one bitrate, a variable-bitrate stream, and a frame
// that sets the padding bit.
func mixedAndPadded(window []byte, f mpegInfo) (mixed, padded bool) {
	for i := 0; i+4 <= len(window); {
		h, ok := decodeHeader(window[i:])
		if !ok || !sameStream(f, h) || frameLength(h) == 0 {
			break
		}
		mixed, padded = mixed || h.frameBitrate != f.frameBitrate, padded || h.padded()
		i += frameLength(h)
	}
	return mixed, padded
}

// walkBuffer is how much of the stream [walkMPEGFrames] reads at a time.
const walkBuffer = 64 << 10

// probeShare bounds what [walkMPEGFrames] reads to see where tags land outside its buffer: walkBuffer
// bytes and one in probeShare of the bytes it has walked. However many tags declare sizes nothing
// bears out, it reads little more than the bytes it walks; and as that share grows with the walk,
// tags whose sizes hold are stepped over however many a long file has.
const probeShare = 4

// stream is one MPEG stream measured alone: the audio frames it holds, its VBR header's frame not
// one of them, their bytes, and the samples of delay and padding that header states.
type stream struct {
	frames         uint64
	bytes          int64
	delay, padding int
}

// streams is the streams of a file added up: their frames, the bytes those hold, and trim, the
// samples of delay and padding to take off them. rate is the bitrate every frame holds where a walk
// counted them all and found one, else 0. tags counts the ID3 tags between the streams.
type streams struct {
	frames uint64
	bytes  int64
	trim   uint64
	rate   int
	tags   int
}

// add counts s, whose frames decode to samplesPerFrame samples each. Its delay and padding come off
// only where they leave some of its samples: figures that would leave nothing are not believed.
func (t *streams) add(s stream, samplesPerFrame int) {
	t.frames, t.bytes = t.frames+s.frames, t.bytes+s.bytes
	if trim := uint64(s.delay + s.padding); trim < s.frames*uint64(samplesPerFrame) {
		t.trim += trim
	}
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
	return streams{t.frames + u.frames, t.bytes + u.bytes, t.trim + u.trim, rate, t.tags + u.tags}
}

// stated is the stream f's VBR header states, the frames it counts and its delay and padding, whose
// frames hold bytes.
func (f mpegInfo) stated(bytes int64) stream {
	return stream{frames: uint64(f.vbrFrames), bytes: bytes, delay: f.encDelay, padding: f.encPadding}
}

// walkMPEGFrames counts the whole frames of f's stream in ranges, the first of which opens with a
// frame of it, stream by stream: a frame that holds a VBR header is no audio, and opens a stream
// with the delay and padding it states. Past bytes that are no frame of the stream it goes on at the
// next frame a second one confirms or that ends its range, as [chainEnd] does, so a stream counts
// the same however it was joined. An ID3 tag that opens outside a frame, where the tags of a file
// joined there do or anywhere in bytes that are no frame, is stepped over by the size it declares
// only when that lands on the end of the range, on another tag or on such a frame; a size nothing
// bears out hides no frame, its bytes searched like any other, and so does one that lands outside
// the buffer once looking there has read its share ([probeShare]). One that lands on a frame
// holding no VBR header ends short of its size where [skipJoint] ends it. The tags stepped over
// that a frame follows are counted. It reads the bytes it walks walkBuffer at a time into one
// buffer, and nothing past the end of src.
func walkMPEGFrames(ctx context.Context, src core.ReaderAtSized, f mpegInfo, ranges [][2]int64, limit int64) (streams, error) {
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
		// held however often the walk stops among them.
		ahead [len(marks)]int64
	)
	// peek returns the bytes from pos, vbrSpan of them at least or all there are before end, reading
	// from pos when buf holds fewer; none where the source ends before end.
	peek := func(pos int64) ([]byte, error) {
		need := min(end-pos, vbrSpan)
		if need < 4 {
			return nil, nil // no header fits
		}
		if pos < bufOff || pos+need > bufOff+int64(len(held)) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			held, bufOff, ahead = buf[:min(end-pos, int64(len(buf)))], pos, [len(marks)]int64{}
			if ok, err := bits.FillWithin(src, held, pos); err != nil || !ok {
				held, end = nil, pos
				return nil, err
			}
		}
		return held[pos-bufOff:], nil
	}
	// frameAt reads the header at pos as a frame of the stream, with the VBR header the frame holds;
	// its length is 0 when it is none.
	frameAt := func(pos int64) (mpegInfo, int64, error) {
		b, err := peek(pos)
		h, ok := decodeHeader(b)
		if err != nil || !ok || !sameStream(f, h) {
			return mpegInfo{}, 0, err
		}
		n := frameLength(h)
		readVBR(b[:min(n, len(b))], &h)
		return h, int64(n), nil
	}
	var probe []byte       // read where a tag lands outside buf, which stays where the walk is
	var probed int64       // how many bytes those reads asked for
	var walked, from int64 // the bytes of the ranges walked through, and where the one being walked opens
	// shortOf is where the tag at pos, which declares it ends at to, ends short of that ([shortTag]),
	// looked for in the bytes held, or read for where they end first, as probe's reads are and
	// counted with them; short is false where it does not, or that share is spent.
	shortOf := func(pos, to int64) (at int64, short bool, err error) {
		head, n := held[pos-bufOff:], min(end-pos, to-pos+maxFrameLen+4)
		if n <= int64(len(head)) {
			at, frame, err := shortTag(core.BytesSource(head[:n]), f, head, 0, to-pos, n, limit)
			return pos + at, frame != nil, err
		}
		if probed+n > walkBuffer+(walked+pos-from)/probeShare {
			return 0, false, nil
		}
		probed += n
		if err := ctx.Err(); err != nil {
			return 0, false, err
		}
		at, frame, err := shortTag(src, f, head, pos, to, end, limit)
		return at, frame != nil, err
	}
	// pastTag returns where the ID3 tag that opens at pos ends, or pos when none opens there or
	// nothing bears out the size it declares.
	pastTag := func(pos int64) (int64, error) {
		b, err := peek(pos)
		size, ok := id3.JoinedTagSize(b)
		to := pos + size
		if err != nil || !ok || to > end {
			return pos, err
		}
		if to == end {
			return to, nil
		}
		// What the tag lands on: a tag's header, or a frame and the header after it.
		n := min(end-to, maxFrameLen+4)
		if to+n <= bufOff+int64(len(held)) {
			b = held[to-bufOff:]
		} else {
			if probed+n > walkBuffer+(walked+pos-from)/probeShare {
				return pos, nil
			}
			probed += n
			if err := ctx.Err(); err != nil {
				return pos, err
			}
			if probe == nil {
				probe = make([]byte, min(len(buf), maxFrameLen+4))
			}
			b = probe[:n]
			if ok, err := bits.FillWithin(src, b, to); err != nil || !ok {
				return pos, err
			}
		}
		if _, ok := id3.JoinedTagSize(b); ok {
			return to, nil
		}
		h, ok := decodeHeader(b)
		if n := int64(frameLength(h)); ok && sameStream(f, h) && n > 0 && to+n <= end {
			if next, ok := decodeHeader(b[min(n, int64(len(b))):]); to+n == end || ok && sameStream(f, next) && frameLength(next) > 0 {
				if readVBR(b[:min(n, int64(len(b)))], &h); !h.vbrHeader {
					at, short, err := shortOf(pos, to)
					if err != nil {
						return pos, err
					}
					if short {
						return at, nil
					}
				}
				return to, nil
			}
		}
		return pos, nil
	}
	confirmed := true // the frame at pos is the stream's: its first, or one a frame or a tag led to
	rate := -1        // the bitrate of every frame counted: none yet, or 0 once two differ
	passed := 0       // the tags stepped over since the last frame
	for _, r := range ranges {
		held, end, from = nil, min(r[1], src.Size()), r[0]
		for pos := r[0]; pos+4 <= end; {
			h, n, err := frameAt(pos)
			if err != nil {
				return streams{}, err
			}
			if n > 0 && !confirmed && pos+n != end {
				// A header found in bytes that are no frame counts only when a frame follows it.
				_, next, err := frameAt(pos + n)
				if err != nil {
					return streams{}, err
				}
				if next == 0 {
					n = 0
				}
			}
			if n == 0 {
				to, err := pastTag(pos)
				if err != nil {
					return streams{}, err
				}
				if to > pos {
					pos, confirmed, passed = to, true, passed+1
					continue
				}
			}
			switch {
			case n == 0:
				// Go on at the next byte that can open a frame or a tag, where the buffer shows one.
				pos, confirmed, passed = pos+1, false, 0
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
				sum.add(cur, f.samplesPerFrame)
				cur = stream{delay: h.encDelay, padding: h.encPadding}
				sum.tags, passed = sum.tags+passed, 0
				pos, confirmed = pos+n, true
			default:
				if rate < 0 {
					rate = h.frameBitrate
				} else if rate != h.frameBitrate {
					rate = 0
				}
				cur.frames, cur.bytes = cur.frames+1, cur.bytes+n
				sum.tags, passed = sum.tags+passed, 0
				pos, confirmed = pos+n, true
			}
		}
		walked, confirmed = walked+r[1]-r[0], false
	}
	sum.add(cur, f.samplesPerFrame)
	sum.rate = max(rate, 0)
	return sum, nil
}

// marks are what a frame, an ID3v2 tag and an ID3v1 tag open with.
var marks = [...][]byte{{0xFF}, []byte("ID3"), []byte("TAG")}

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

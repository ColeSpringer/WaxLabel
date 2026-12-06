package musepack

import (
	"context"
	"encoding/binary"
	"fmt"
	"slices"

	"github.com/colespringer/waxlabel/internal/bits"
	"github.com/colespringer/waxlabel/internal/core"

	"github.com/colespringer/waxlabel/waxerr"
)

// Two stream formats: SV7 ("MP+" + version, fixed header) and SV8 ("MPCK", keyed
// packets; "SH" carries the description). Both are read.
const (
	sv7Magic = "MP+"
	sv8Magic = "MPCK"

	// sv7HeaderLen: magic, version, frame count, 16-byte config.
	sv7HeaderLen = 24
	// sv7FrameSamples: fixed decoded frame size. Format stores frame count only;
	// final-frame length is unknown, so whole-frame product is what decoders report.
	sv7FrameSamples = 1152
	sv7Version      = 0x07
	sv7VersionAlt   = 0x17
	// sv7FrameBit is where an SV7 stream's first frame starts, in bits from the end of its 24-byte
	// header: the encoder's version, the header's last byte, opens the word behind them.
	sv7FrameBit = 8
	// sv7Window is how much of an SV7 stream a walk of its frames reads at a time.
	sv7Window = 64 << 10
)

// sampleRates is the four-entry table both versions index into.
var sampleRates = [4]int{44100, 48000, 37800, 32000}

// header is the decoded stream description in one shape for either version.
type header struct {
	streamVersion int
	sampleRate    int
	channels      int
	totalSamples  uint64
	// headerLen: description region from stream start (floor for a trailing tag).
	headerLen int64
}

// parseHeader decodes whichever Musepack header b begins with.
func parseHeader(b []byte) (header, error) {
	switch {
	case len(b) >= 4 && string(b[0:4]) == sv8Magic:
		return parseSV8(b)
	case len(b) >= 4 && string(b[0:3]) == sv7Magic:
		return parseSV7(b)
	}
	return header{}, fmt.Errorf("%w: missing the MPCK or MP+ stream marker", waxerr.ErrInvalidData)
}

// parseSV7: "MP+", version, frame count, config (rate index in byte 10 low 2 bits).
// Always two channels.
func parseSV7(b []byte) (header, error) {
	if len(b) < sv7HeaderLen {
		return header{}, fmt.Errorf("%w: SV7 header is %d bytes, need %d", waxerr.ErrInvalidData, len(b), sv7HeaderLen)
	}
	version := int(b[3])
	if version != sv7Version && version != sv7VersionAlt {
		return header{}, fmt.Errorf("%w: Musepack SV7 stream version %#02x", waxerr.ErrUnsupportedFormat, version)
	}
	frames := binary.LittleEndian.Uint32(b[4:8])
	return header{
		streamVersion: 7,
		sampleRate:    sampleRates[b[10]&3],
		channels:      2,
		totalSamples:  uint64(frames) * sv7FrameSamples,
		headerLen:     sv7HeaderLen,
	}, nil
}

// sv7Whole reports whether b, bytes from an SV7 marker on, hold as many frames as its header counts:
// each opens with its length in bits, 20 bits wide, the frames packed into 32-bit little-endian words
// read from their high bit, the first sv7FrameBit bits into them. Where the header counts none, they
// are whole where they chain whole up to the last word of b, the next marker behind it; a length of 0
// is no frame's.
func sv7Whole(b []byte) bool {
	if len(b) < sv7HeaderLen {
		return false
	}
	frames := binary.LittleEndian.Uint32(b[4:8])
	words := b[sv7HeaderLen : sv7HeaderLen+(len(b)-sv7HeaderLen)/4*4]
	bits := int64(len(words)) * 8
	// length is the length field of the frame at pos, which pos+20 <= bits holds.
	length := func(pos int64) int64 {
		w := pos / 32 * 4
		v := uint64(binary.LittleEndian.Uint32(words[w:])) << 32
		if w+8 <= int64(len(words)) {
			v |= uint64(binary.LittleEndian.Uint32(words[w+4:]))
		}
		return int64(v >> (44 - pos%32) & 0xFFFFF)
	}
	pos := int64(sv7FrameBit)
	if frames == 0 {
		for pos+20 <= bits {
			n := length(pos)
			if n == 0 {
				break
			}
			pos += 20 + n
		}
		return pos > sv7FrameBit && pos <= bits && bits-pos < 32
	}
	for range frames {
		if pos+20 > bits {
			return false
		}
		pos += 20 + length(pos)
	}
	return pos <= bits
}

// sv7Frames counts the frames of the SV7 stream at streamAt in src that chain whole up to end, as a
// reader walks them where the header counts none: from sv7FrameBit bits behind the header, each opens
// with its length in bits, 20 bits wide, a length of 0 being no frame's, and one that runs past end is
// cut. The stream is read sv7Window bytes at a time, each within limit, ctx checked before each.
func sv7Frames(ctx context.Context, src core.ReaderAtSized, streamAt, end, limit int64) (int64, error) {
	base := streamAt + sv7HeaderLen
	if end <= base {
		return 0, nil
	}
	if err := bits.CheckAlloc(min(sv7Window, end-base), limit); err != nil {
		return 0, err
	}
	total := (end - base) / 4 * 32
	var buf []byte
	bufAt := int64(-1)
	// word is the w-th 32-bit word of the stream behind its header; ok is false where the source ends
	// short of it.
	word := func(w int64) (v uint64, ok bool, err error) {
		if off := w * 4; bufAt < 0 || off < bufAt || off+4 > bufAt+int64(len(buf)) {
			if err := ctx.Err(); err != nil {
				return 0, false, err
			}
			buf = slices.Grow(buf[:0], sv7Window)[:min(sv7Window, total/8-off)]
			if ok, err := bits.FillWithin(src, buf, base+off); !ok {
				return 0, false, err
			}
			bufAt = off
		}
		return uint64(binary.LittleEndian.Uint32(buf[w*4-bufAt:])), true, nil
	}
	frames, pos := int64(0), int64(sv7FrameBit)
	for pos+20 <= total {
		hi, ok, err := word(pos / 32)
		if err != nil || !ok {
			return frames, err
		}
		v := hi << 32
		if pos%32 > 12 {
			lo, ok, err := word(pos/32 + 1)
			if err != nil || !ok {
				return frames, err
			}
			v |= lo
		}
		n := int64(v >> (44 - pos%32) & 0xFFFFF)
		if n == 0 || pos+20+n > total {
			break
		}
		frames, pos = frames+1, pos+20+n
	}
	return frames, nil
}

// parseSV8 walks for the first "SH" after the magic. Later packets are not decoded
// here (tags are trailing APEv2; audio is copied verbatim). Key must be two A-Z
// letters (reference decoder rule).
func parseSV8(b []byte) (header, error) {
	pos := len(sv8Magic)
	for pos < len(b) {
		p, ok := parsePacket(b[pos:], int64(len(b)-pos))
		if !ok {
			break
		}
		if p.key == "SH" {
			h, err := parseSV8StreamHeader(b[pos+p.hdrLen : pos+int(p.size)])
			if err != nil {
				return header{}, err
			}
			h.headerLen = int64(pos) + p.size
			return h, nil
		}
		pos += int(p.size)
	}
	return header{}, fmt.Errorf("%w: Musepack SV8 stream has no SH stream header", waxerr.ErrInvalidData)
}

// parseSV8StreamHeader: CRC, version (must be 8), varlen sample/silence counts,
// then bit-packed rate/bands/channels/block size.
func parseSV8StreamHeader(b []byte) (header, error) {
	if len(b) < 5 {
		return header{}, fmt.Errorf("%w: SV8 stream header is %d bytes", waxerr.ErrInvalidData, len(b))
	}
	if b[4] != 8 {
		return header{}, fmt.Errorf("%w: Musepack packet stream declares stream version %d", waxerr.ErrUnsupportedFormat, b[4])
	}
	h := header{streamVersion: 8}
	pos := 5
	samples, n, ok := readSize(b[pos:])
	if !ok {
		return header{}, fmt.Errorf("%w: SV8 stream header has no sample count", waxerr.ErrInvalidData)
	}
	pos += n
	silence, n, ok := readSize(b[pos:])
	if !ok {
		return header{}, fmt.Errorf("%w: SV8 stream header has no beginning-silence count", waxerr.ErrInvalidData)
	}
	pos += n
	if pos+2 > len(b) {
		return header{}, fmt.Errorf("%w: SV8 stream header is truncated before its configuration", waxerr.ErrInvalidData)
	}
	// byte 0: rate index (3 bits), max bands (5). byte 1: channels-1 (4), mid/side (1),
	// block size (3 of 5). Index is 3 bits but only four rates are defined; masking to
	// 2 bits would alias reserved indexes, so out-of-table leaves rate unset.
	if i := int(b[pos] >> 5); i < len(sampleRates) {
		h.sampleRate = sampleRates[i]
	}
	h.channels = int(b[pos+1]>>4) + 1
	if samples > silence {
		h.totalSamples = samples - silence
	}
	return h, nil
}

// readSize: 7 bits/byte, big-endian, high bit set on all but the last.
func readSize(b []byte) (uint64, int, bool) {
	var v uint64
	for i := range b {
		// Nine continuation bytes = 63 bits; refuse a tenth rather than wrap.
		if i >= 9 {
			return 0, 0, false
		}
		v = v<<7 | uint64(b[i]&0x7F)
		if b[i]&0x80 == 0 {
			return v, i + 1, true
		}
	}
	return 0, 0, false
}

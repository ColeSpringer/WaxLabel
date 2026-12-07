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
	// sv7FrameSamples is how many samples an SV7 frame decodes to.
	sv7FrameSamples = 1152
	// sv7SynthDelay is how many samples the reference decoder's synthesis filter delays an SV7
	// stream by, which it takes off one not true-gapless.
	sv7SynthDelay = 481
	sv7Version    = 0x07
	sv7VersionAlt = 0x17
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
	// totalSamples is the length the header states: SV8's samples less its beginning silence, SV7's
	// frames of sv7FrameSamples each, the figure the essence extent hashes.
	totalSamples uint64
	// trim is what the reference decoder takes off an SV7 stream's frames ([sv7Trim]).
	trim uint64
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
		trim:          sv7Trim(binary.LittleEndian.Uint32(b[20:24])),
		headerLen:     sv7HeaderLen,
	}, nil
}

// sv7Trim is what the reference decoder, libmpcdec, takes off an SV7 stream's frames, read from the
// header's fifth word: where its top bit marks the stream true-gapless, what the last frame lacks of a
// whole one, the 11 bits behind that bit counting its samples (a count of 0 is a whole frame, and so
// is one past it, which libmpcdec refuses); else the synthesis delay.
func sv7Trim(word uint32) uint64 {
	if word>>31 == 0 {
		return sv7SynthDelay
	}
	if last := uint64(word >> 20 & 0x7FF); last > 0 && last < sv7FrameSamples {
		return sv7FrameSamples - last
	}
	return 0
}

// sv7Whole reports whether b, bytes from an SV7 marker on, hold as many frames as its header counts:
// each opens with its length in bits, 20 bits wide, the frames packed into 32-bit little-endian words
// read from their high bit, the first sv7FrameBit bits into them. Where the header counts none, they
// are whole where they chain whole up to the end of b, the next marker behind it, but for what an
// encoder writes behind the last ([sv7Trailer]). A length of 0 is no frame's.
func sv7Whole(b []byte) bool {
	if len(b) < sv7HeaderLen {
		return false
	}
	frames := binary.LittleEndian.Uint32(b[4:8])
	words := b[sv7HeaderLen : sv7HeaderLen+(len(b)-sv7HeaderLen)/4*4]
	bits := int64(len(words)) * 8
	field := func(pos, n int64) int64 {
		w := pos / 32 * 4
		return sv7Field(words[w:min(w+8, int64(len(words)))], pos%32, n)
	}
	pos := int64(sv7FrameBit)
	if frames == 0 {
		for pos+20 <= bits {
			n := field(pos, 20)
			if n == 0 || pos+20+n > bits || sv7Trailer(pos, bits, field) {
				break
			}
			pos += 20 + n
		}
		return pos > sv7FrameBit && sv7Trailer(pos, bits, field)
	}
	for range frames {
		if pos+20 > bits {
			return false
		}
		pos += 20 + field(pos, 20)
	}
	return pos <= bits
}

// sv7Trailer reports whether the bits of an SV7 stream from pos up to its end at bits read as what an
// encoder writes behind its last frame: the 11 bits counting that frame's samples, which the reference
// decoder reads there, then, where that count (0 for a whole frame) and the synthesis delay pass a
// frame, the frame it decodes to drain the delay, which no count takes in, then zeros to the end of
// their word. Fewer than 11 bits read as the count. field is the n bits at pos, n up to 32.
func sv7Trailer(pos, bits int64, field func(pos, n int64) int64) bool {
	zeros := func(end int64) bool {
		return end <= bits && bits-end < 32 && (end == bits || field(end, bits-end) == 0)
	}
	count := pos + 11
	if count >= bits || zeros(count) {
		return true
	}
	if count+20 > bits {
		return false
	}
	if last := field(pos, 11); last != 0 && last+sv7SynthDelay <= sv7FrameSamples {
		return false
	}
	n := field(count, 20)
	return n > 0 && zeros(count+20+n)
}

// sv7Field is the n bits, n up to 32, at bit at of b, one or two 32-bit little-endian words read from
// their high bit, which at+n within them holds.
func sv7Field(b []byte, at, n int64) int64 {
	v := uint64(binary.LittleEndian.Uint32(b)) << 32
	if len(b) >= 8 {
		v |= uint64(binary.LittleEndian.Uint32(b[4:]))
	}
	return int64(v >> (64 - at - n) & (1<<n - 1))
}

// sv7Frames counts the frames of the SV7 stream at streamAt in src that chain whole up to end, as a
// reader walks them where the header counts none: from sv7FrameBit bits behind the header, each opens
// with its length in bits, 20 bits wide, a length of 0 being no frame's, and one that runs past end is
// cut; the walk stops at what an encoder writes behind the last ([sv7Trailer]). The stream is read
// sv7Window bytes at a time, each within limit, ctx checked before each, and its last two words, where
// that check reads its end, apart.
func sv7Frames(ctx context.Context, src core.ReaderAtSized, streamAt, end, limit int64) (int64, error) {
	base := streamAt + sv7HeaderLen
	if end <= base {
		return 0, nil
	}
	if err := bits.CheckAlloc(min(sv7Window, end-base), limit); err != nil {
		return 0, err
	}
	size := (end - base) / 4 * 4
	tailAt := max(0, size-8)
	tail := make([]byte, size-tailAt)
	if ok, err := bits.FillWithin(src, tail, base+tailAt); !ok {
		return 0, err
	}
	var (
		buf   []byte
		bufAt = int64(-1)
		// stop is set where a read fails, with err, or the source ends short of the stream, without.
		stop bool
		err  error
	)
	field := func(pos, n int64) int64 {
		from, to := pos/32*4, (pos+n+31)/32*4
		switch {
		case from >= tailAt:
			return sv7Field(tail[from-tailAt:to-tailAt], pos%32, n)
		case bufAt >= 0 && from >= bufAt && to <= bufAt+int64(len(buf)):
		case stop:
			return 0
		default:
			if err = ctx.Err(); err != nil {
				stop = true
				return 0
			}
			buf = slices.Grow(buf[:0], sv7Window)[:min(sv7Window, size-from)]
			var ok bool
			if ok, err = bits.FillWithin(src, buf, base+from); !ok {
				stop = true
				return 0
			}
			bufAt = from
		}
		return sv7Field(buf[from-bufAt:to-bufAt], pos%32, n)
	}
	frames, pos, total := int64(0), int64(sv7FrameBit), size*8
	for pos+20 <= total {
		n := field(pos, 20)
		if n == 0 || pos+20+n > total || sv7Trailer(pos, total, field) || stop {
			break
		}
		frames, pos = frames+1, pos+20+n
	}
	return frames, err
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

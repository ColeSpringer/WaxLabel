// Package frames measures the samples a codec's packets decode to from their first bytes, for the
// containers that carry Opus and Vorbis a packet at a time: Ogg and Matroska.
package frames

import (
	"bytes"
	mathbits "math/bits"
)

// Opus returns the length of an Opus packet in 48 kHz samples, from its TOC byte (RFC 6716 section
// 3.1) and, for a counted run of frames, the byte after it. ok is false for a packet no decoder
// takes: an empty one, a frame count of 0, or more than 120 ms.
func Opus(pkt []byte) (samples int, ok bool) {
	if len(pkt) == 0 {
		return 0, false
	}
	var frame int
	switch config := pkt[0] >> 3; {
	case config < 12: // SILK: 10, 20, 40, 60 ms
		frame = [...]int{480, 960, 1920, 2880}[config&3]
	case config < 16: // hybrid: 10, 20 ms
		frame = 480 << (config & 1)
	default: // CELT: 2.5, 5, 10, 20 ms
		frame = 120 << (config & 3)
	}
	frames := 2
	switch pkt[0] & 3 {
	case 0:
		frames = 1
	case 3:
		if len(pkt) < 2 {
			return 0, false
		}
		frames = int(pkt[1] & 0x3F)
	}
	if samples = frame * frames; frames == 0 || samples > 5760 {
		return 0, false
	}
	return samples, true
}

var vorbisSetupID = []byte("\x05vorbis")

// VorbisModeBlockFlags returns each mode's block flag from a Vorbis setup header: whether its
// packets are long blocks. The mode table closes the header, so it is read from the end, as FFmpeg
// and liboggz do, not through the codebooks: the framing bit, then 41-bit modes (flag, zero window
// and transform type, mapping) while well-formed, the longest run its 6-bit count agrees with.
func VorbisModeBlockFlags(setup []byte) ([]bool, bool) {
	if !bytes.HasPrefix(setup, vorbisSetupID) {
		return nil, false
	}
	// Vorbis packs bits low bit first.
	field := func(lo, n int) (v uint64) {
		for i := range n {
			v |= uint64(setup[(lo+i)/8]>>((lo+i)%8)&1) << i
		}
		return v
	}
	end := len(setup)
	for setup[end-1] == 0 { // the signature ends the run of zeros
		end--
	}
	framing := (end-1)*8 + mathbits.Len8(setup[end-1]) - 1
	const modeBits, countBits = 1 + 16 + 16 + 8, 6
	floor := len(vorbisSetupID)*8 + countBits
	count := 0
	for n, lo := 1, framing-modeBits; n <= 64 && lo >= floor; n, lo = n+1, lo-modeBits {
		if field(lo+1, 32) != 0 || field(lo+33, 8) > 63 {
			break
		}
		if int(field(lo-countBits, countBits))+1 == n {
			count = n
		}
	}
	if count == 0 {
		return nil, false
	}
	flags := make([]bool, count)
	for i := range flags {
		flags[i] = field(framing-modeBits*(count-i), 1) == 1
	}
	return flags, true
}

// Vorbis measures the audio packets of one Vorbis stream, in stream order.
type Vorbis struct {
	flags       []bool
	short, long uint64
	modeMask    byte
	prev        uint64
}

// NewVorbis reads the block sizes from the identification header and the modes from the setup
// header; ok is false where either does not give them.
func NewVorbis(id, setup []byte) (*Vorbis, bool) {
	flags, ok := VorbisModeBlockFlags(setup)
	if !ok || len(id) < 29 {
		return nil, false
	}
	// Block sizes: two exponents in one byte of the identification header.
	return &Vorbis{
		flags: flags,
		short: uint64(1) << (id[28] & 0x0F), long: uint64(1) << (id[28] >> 4),
		modeMask: byte(1)<<mathbits.Len(uint(len(flags)-1)) - 1,
	}, true
}

// Next returns the samples the packet that opens with head adds: a quarter of its block and the
// one before it, nothing for the first, a packet that is no audio or one of no mode.
func (v *Vorbis) Next(head []byte) uint64 {
	if len(head) == 0 || head[0]&1 != 0 {
		return 0
	}
	mode := int(head[0] >> 1 & v.modeMask)
	if mode >= len(v.flags) {
		return 0
	}
	block := v.short
	if v.flags[mode] {
		block = v.long
	}
	var n uint64
	if v.prev != 0 {
		n = (v.prev + block) / 4
	}
	v.prev = block
	return n
}

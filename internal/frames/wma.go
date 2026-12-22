package frames

import (
	"encoding/binary"
	mathbits "math/bits"
)

// WMAFormat is the format of a stream of Windows Media Audio: what its WAVEFORMATEX states, Align
// being the bytes of a codec packet, and the codec's own bytes behind it.
type WMAFormat struct {
	Tag            uint16
	Rate, Channels int
	Align          int
	Extra          []byte
}

// waveFormatGUID is what follows the format tag a codec's GUID opens with.
const waveFormatGUID = "\x00\x00\x00\x00\x10\x00\x80\x00\x00\xAA\x00\x38\x9B\x71"

// ParseWaveFormat reads the WAVEFORMATEX w holds; ok is false where it is too short to be one. A
// WAVEFORMATEXTENSIBLE, as ffmpeg's muxers write for more than two channels or a rate over 48 kHz, reads
// as the WMA codec it names, whose own bytes follow its 22. Extra is w's.
func ParseWaveFormat(w []byte) (f WMAFormat, ok bool) {
	if len(w) < 16 {
		return f, false
	}
	le := binary.LittleEndian
	f = WMAFormat{Tag: le.Uint16(w), Channels: int(le.Uint16(w[2:])), Rate: int(le.Uint32(w[4:])), Align: int(le.Uint16(w[12:]))}
	if len(w) >= 18 {
		f.Extra = w[18:min(len(w), 18+int(le.Uint16(w[16:])))]
	}
	if e := f.Extra; f.Tag == 0xFFFE && len(e) >= 22 && string(e[8:22]) == waveFormatGUID {
		if tag := le.Uint16(e[6:]); tag == 0x000A || tag >= 0x0160 && tag <= 0x0163 {
			f.Tag, f.Extra = tag, e[22:]
		}
	}
	return f, true
}

// WMA counts the samples a decoder makes of a stream's packets, each handed to it whole, in order.
// Reads is how many of a packet's first bytes it looks at.
type WMA interface {
	Reads() int
	Packet(b []byte)
	Samples() int64
}

// maxWMAPacket bounds the bytes a packet is read to: an encoder's holds one codec packet, of a block
// align of 64 KiB at most.
const maxWMAPacket = 1 << 20

// Counter returns the counter of a stream of the format f, nil where its frames cannot be told from
// its packets: another codec's, WMA Pro's without the length ahead of each frame, and those of a
// stream whose codec extra or format is none its decoder takes.
func (f WMAFormat) Counter() WMA {
	switch f.Tag {
	case 0x0160, 0x0161:
		// The bit reservoir is the second bit of a word at the third byte for v1, the fifth for v2.
		at := 2 * int(f.Tag-0x015F)
		return &superframes{frame: int64(f.FrameLen()), reservoir: f.word(at)&2 != 0}
	case 0x0162:
		tiles := int(f.flags() >> 3 & 7)
		if f.flags()&0x40 == 0 || f.Align <= 0 || f.Channels <= 0 || f.Channels > maxProChannels || tiles > maxProTiles {
			return nil
		}
		return &proFrames{align: f.Align, width: mathbits.Len(uint(f.Align)) + 3, frame: f.FrameLen(), channels: f.Channels,
			tiles: tiles, gain: f.flags()&0x80 != 0}
	case 0x000A:
		if v := newVoiceFrames(f.Align, f.Rate, f.Extra); v != nil {
			return v
		}
	}
	return nil
}

// word is the little-endian word at at in the codec extra, 0 past its end.
func (f WMAFormat) word(at int) uint16 {
	if len(f.Extra) < at+2 {
		return 0
	}
	return binary.LittleEndian.Uint16(f.Extra[at:])
}

// flags are what WMA Pro and Lossless decode by.
func (f WMAFormat) flags() uint16 { return f.word(14) }

// FrameLen is the samples in each frame WMA v1, v2, Pro or Lossless decodes at its rate, the last two
// by their codec flags; 0 for any other codec.
func (f WMAFormat) FrameLen() int {
	if f.Tag < 0x0160 || f.Tag > 0x0163 {
		return 0
	}
	later := f.Tag > 0x0161
	bits := 11
	switch {
	case f.Rate <= 16000:
		bits = 9
	case f.Rate <= 22050 || f.Tag == 0x0160 && f.Rate <= 32000:
		bits = 10
	case later && f.Rate > 96000:
		bits = 13
	case later && f.Rate > 48000:
		bits = 12
	}
	if later {
		bits += [4]int{0, 1, -1, -2}[f.flags()>>1&3]
	}
	return 1 << bits
}

// superframes counts what ffmpeg's WMA v1 or v2 decoder makes of a stream's superframes, a media
// object each, as every encoder writes them: of one frame, or, with the bit reservoir, of the frames
// that start in it, which the low four bits of its first byte count, the last of them finishing in
// the next superframe, so that the last superframe's never does. The decoder skips the first two
// frames and flushes one more at the end.
type superframes struct {
	frame      int64 // samples in a frame
	reservoir  bool
	n, counted int64
}

func (s *superframes) Reads() int { return 1 }

func (s *superframes) Packet(b []byte) {
	s.n++
	if len(b) > 0 {
		s.counted += int64(b[0] & 0x0F)
	}
}

func (s *superframes) Samples() int64 {
	out := s.n
	if s.reservoir {
		out = max(0, s.counted-1)
	}
	return max(0, out-1) * s.frame
}

// A WMA Pro stream has up to 8 channels, each frame of one cut into up to 2 to the 5th tiles.
const maxProChannels, maxProTiles = 8, 5

// proFrames counts what a WMA Pro decoder makes of a stream's codec packets, align bytes each: the
// frames they hold whole but the first, which it discards, each less what its header takes off it. A
// packet opens with 6 bits of no use here and how many bits finish the frame begun in the one before,
// width bits wide; each frame opens with its length in bits, as wide, and closes with a bit that says
// whether another follows it in the packet. The last may run on into the next packet, from inside its
// length even; that packet's count then stops at what it can state where the frame fills it.
type proFrames struct {
	align, width    int
	frame, channels int  // samples in a frame, and how many channels have them
	tiles           int  // log2 of how many tiles a channel's frame may be cut into
	gain            bool // each frame states a gain
	begun           bool // the first frame has gone by
	played          int64
	last            []byte    // the packet that ends inside a frame
	open            bitReader // that frame's bits in it, none where it ends with one
}

func (p *proFrames) Reads() int { return maxWMAPacket }

func (p *proFrames) Packet(b []byte) {
	for ; len(b) >= p.align; b = b[p.align:] {
		p.packet(b[:p.align])
	}
}

func (p *proFrames) packet(b []byte) {
	r := bitReader{b: b, end: 8 * len(b)}
	r.skip(6)
	rest := r.read(p.width)
	if rest > 0 && p.open.left() > 0 {
		p.open.then = &bitReader{b: b, pos: r.pos, end: min(r.pos+rest, r.end)}
		p.whole(p.open)
	}
	r.skip(rest)
	for p.open = (bitReader{}); r.left() > 0; {
		ahead := r
		n := ahead.read(p.width)
		if ahead.left() < 0 || n > r.left() {
			p.last = append(p.last[:0], b...)
			p.open = bitReader{b: p.last, pos: r.pos, end: r.end}
			return
		}
		if n == 0 {
			return
		}
		p.whole(bitReader{b: b, pos: r.pos, end: r.pos + n})
		r.skip(n - 1)
		if r.read(1) == 0 {
			return
		}
	}
}

// whole takes a frame the packets hold whole, whose bits are r.
func (p *proFrames) whole(r bitReader) {
	if p.begun {
		p.played += int64(p.plays(r))
	}
	p.begun = true
}

func (p *proFrames) Samples() int64 { return p.played }

// plays is how many samples the frame whose bits are r plays: a frame's, less those its header takes
// off its start, as of a stream's first, and off its end, which an encoder padded its last with. They
// are stated behind how the channels are cut into tiles, their transform and the gain. One too short
// to hold that plays whole.
func (p *proFrames) plays(r bitReader) int {
	r.skip(p.width)
	if !p.skipTiles(&r) {
		return p.frame
	}
	if p.channels > 1 && r.read(1) == 1 && r.read(1) == 1 {
		r.skip(4 * p.channels * p.channels)
	}
	if p.gain {
		r.skip(8)
	}
	off := 0
	if r.read(1) == 1 {
		for range 2 {
			if r.read(1) == 1 {
				off += r.read(mathbits.Len(uint(p.frame)))
			}
		}
	}
	if r.left() < 0 {
		return p.frame
	}
	return max(0, p.frame-off)
}

// skipTiles passes over how a frame cuts its channels into tiles, one at a time where the least of a
// channel is cut: which of the channels at that place take it, unless they all do or one alone is
// there, and how long it is, but where the shortest is all that fits. ok is false where the bits cut
// no whole frame.
func (p *proFrames) skipTiles(r *bitReader) (ok bool) {
	shortest := p.frame >> p.tiles
	alike := p.tiles == 0 || r.read(1) == 1
	var cut [maxProChannels]int // how much of each channel
	least, there := 0, p.channels
	for least < p.frame {
		if r.left() <= 0 {
			return false
		}
		last := least == p.frame-shortest
		var takes [maxProChannels]bool
		for c := range p.channels {
			takes[c] = cut[c] == least && (alike || there == 1 || last || r.read(1) == 1)
		}
		n := shortest
		if !last {
			if n = p.frame >> p.tileShift(r); n < shortest {
				return false
			}
		}
		least += n
		for c := range p.channels {
			switch {
			case takes[c]:
				if cut[c] += n; cut[c] > p.frame {
					return false
				}
			case cut[c] < least:
				least, there = cut[c], 1
			case cut[c] == least:
				there++
			}
		}
	}
	return true
}

// tileShift reads the length of a tile, as how often it halves a frame.
func (p *proFrames) tileShift(r *bitReader) int {
	bits := mathbits.Len(uint(p.tiles))
	if p.tiles != 2 && p.tiles != 4 {
		return r.read(bits)
	}
	if r.read(1) == 0 {
		return 0
	}
	return 1 + r.read(bits-1)
}

// voiceFrames counts what a WMA Voice decoder makes of a stream's codec packets, align bytes each.
// A packet opens with a sequence number, 4 bits; whether its superframes state their line spectral
// pairs once each or in each of their three frames; how many superframes it begins, in fields of 6
// bits up to one that is not full; and how many bits finish the superframe begun in the one before,
// spill bits wide. Each superframe begun ahead of the last packet is whole, and plays 480 samples but
// where it is the stream's last and states fewer. The last packet's own are walked as ffmpeg's
// decoder reads them, to see which are.
type voiceFrames struct {
	align, spill int
	lsps, once   int      // the bits of a frame's line spectral pairs, and of a superframe's stated once
	pitch        int      // the bits of a pitch a frame states
	block, delta int      // of the one its first block states, and of each further block's
	types        [25]int8 // the frame type each code stands for, -1 for none
	begun        int64    // the superframes begun ahead of the last packet
	before, last []byte   // the last two packets
}

// voiceSamples is how many samples a superframe plays that states no fewer.
const voiceSamples = 480

// voiceTypes are the frame types of WMA Voice: how many pitches a frame states, one of its own or one
// for each of its blocks, and the bits of what else it holds.
var voiceTypes = [17]struct{ pitches, bits int }{
	{0, 8}, {0, 28}, {1, 54},
	{1, 80}, {1, 104}, {1, 108}, {1, 132}, {1, 168},
	{2, 64}, {2, 80}, {2, 104}, {4, 108}, {4, 132}, {4, 168}, {8, 176}, {8, 208}, {8, 256},
}

// newVoiceFrames is the counter of a stream of codec packets of align bytes at rate, whose codec
// extra states flags at its 19th byte and, from its 23rd, the length group of each frame type's code
// in 3 bits. It is nil where they make no stream ffmpeg's decoder takes.
func newVoiceFrames(align, rate int, extra []byte) *voiceFrames {
	const flagsAt, typesAt = 18, 22
	if align <= 0 || rate > 48000 || len(extra) < typesAt+(3*len(voiceTypes)+7)/8 {
		return nil
	}
	low, high := (rate*256/400+50)/256, (rate*256*37/2000+50)/256 // the pitches a frame can state
	pitches := high - low
	step := pitches >> 3 &^ 15 // the most one block's pitch differs from the last's
	if step <= 0 {
		return nil
	}
	v := &voiceFrames{align: align, spill: 3 + ceilLog2(align), lsps: 24, once: 48}
	v.pitch, v.delta = ceilLog2(pitches), 1+ceilLog2(step)
	v.block = ceilLog2(pitches*44>>6 + high + 2*(pitches*25>>6-2*low))
	if binary.LittleEndian.Uint32(extra[flagsAt:])&0x1000 != 0 {
		v.lsps, v.once = 34, 60 // of 16 pairs rather than 10
	}
	for i := range v.types {
		v.types[i] = -1
	}
	r := bitReader{b: extra[typesAt:], end: 8 * (len(extra) - typesAt)}
	var held [8]int
	for n := range voiceTypes {
		group := r.read(3)
		if held[group] > 3 {
			return nil
		}
		v.types[3*group+held[group]] = int8(n)
		held[group]++
	}
	return v
}

func (v *voiceFrames) Reads() int { return maxWMAPacket }

func (v *voiceFrames) Packet(b []byte) {
	for ; len(b) >= v.align; b = b[v.align:] {
		n, _, _, _ := v.header(v.last)
		v.begun += n
		v.before, v.last = v.last, append(v.before[:0], b[:v.align]...)
	}
}

// header reads the header of packet b: how many superframes it begins, whether each states its line
// spectral pairs once, and the bits of the rest of the superframe before them and of their own.
func (v *voiceFrames) header(b []byte) (n int64, once bool, rest, own bitReader) {
	r := bitReader{b: b, end: 8 * len(b)}
	r.skip(4)
	once = r.read(1) == 1
	for k := 0x3F; k == 0x3F && r.left() > 0; n += int64(k) {
		k = r.read(6)
	}
	spill := r.read(v.spill)
	rest, own = r, r
	rest.end = min(r.pos+spill, r.end)
	own.skip(spill)
	return n, once, rest, own
}

func (v *voiceFrames) Samples() int64 {
	n, once, rest, own := v.header(v.last)
	total := v.begun*voiceSamples - v.unplayed(rest)
	for range n {
		plays, ok := v.superframe(&own, once)
		if !ok {
			break
		}
		total += plays
	}
	return total
}

// unplayed is how many samples short of [voiceSamples] the superframe plays that the packet before
// the last begins and rest, in the last, finishes.
func (v *voiceFrames) unplayed(rest bitReader) int64 {
	n, once, _, own := v.header(v.before)
	for range n - 1 {
		if _, ok := v.superframe(&own, once); !ok {
			return 0
		}
	}
	plays, ok := voicePlays(func() int {
		if own.left() > 0 {
			return own.read(1)
		}
		return rest.read(1)
	})
	if n == 0 || !ok {
		return 0
	}
	return voiceSamples - plays
}

// superframe walks the superframe r opens with, once saying it states its line spectral pairs once,
// and returns how many samples it plays, ok false where r does not hold it whole or it is none
// ffmpeg's decoder reads.
func (v *voiceFrames) superframe(r *bitReader, once bool) (plays int64, ok bool) {
	if plays, ok = voicePlays(func() int { return r.read(1) }); !ok {
		return 0, false
	}
	if once {
		r.skip(v.once)
	}
	for range 3 {
		if !once {
			r.skip(v.lsps)
		}
		// The type's code is 2 bits, or where they are full, the next 2, up to seven times.
		code, k := 0, r.read(2)
		for ; k == 3 && code < 18; k = r.read(2) {
			code += 3
		}
		n := v.types[code+k]
		if n < 0 {
			return 0, false
		}
		f := voiceTypes[n]
		switch f.pitches {
		case 0:
		case 1:
			r.skip(v.pitch)
		default:
			r.skip(v.block + (f.pitches-1)*v.delta)
		}
		r.skip(f.bits)
	}
	if r.read(1) == 1 { // statistics
		r.skip(10 * (r.read(4) + 1))
	}
	return plays, r.left() >= 0
}

// voicePlays reads how many samples a superframe plays from its first bits, one at a time: one that
// says it holds speech, one that says it states them, and then 12 of them. ok is false where it holds
// music or states more than a superframe's.
func voicePlays(bit func() int) (n int64, ok bool) {
	speech := bit() == 1
	if bit() == 0 {
		return voiceSamples, speech
	}
	for range 12 {
		n = n<<1 | int64(bit())
	}
	return n, speech && n <= voiceSamples
}

// ceilLog2 is how many bits count n values.
func ceilLog2(n int) int { return mathbits.Len(uint(max(n, 1) - 1)) }

// bitReader reads the bits of b up to end, most significant first, then those of then, if any, and
// zeros past them, left then going below 0.
type bitReader struct {
	b        []byte
	pos, end int
	then     *bitReader
}

func (r *bitReader) left() int {
	n := r.end - r.pos
	if r.then != nil {
		n += r.then.left()
	}
	return n
}

func (r *bitReader) skip(n int) {
	for r.then != nil && n > r.end-r.pos {
		n -= r.end - r.pos
		*r = *r.then
	}
	r.pos += n
}

func (r *bitReader) read(n int) int {
	v := 0
	for range n {
		if r.pos == r.end && r.then != nil {
			*r = *r.then
		}
		v <<= 1
		if r.pos < r.end {
			v |= int(r.b[r.pos>>3]>>(7-r.pos&7)) & 1
		}
		r.pos++
	}
	return v
}

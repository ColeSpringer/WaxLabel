package musepack

import (
	"context"
	"encoding/binary"
	"math"
	mathbits "math/bits"

	"github.com/colespringer/waxlabel/internal/bits"
	"github.com/colespringer/waxlabel/internal/core"
)

// The frame syntax of an SV8 audio packet, as the reference decoder, libmpcdec r475, defines it,
// read for where each frame ends: the scale factors' and the samples' values, which set no frame's
// length, are not kept.
const (
	// sv8MaxBands is how many subbands a frame codes at most.
	sv8MaxBands = 32
	// sv8Window is how much of an audio packet a count of its frames reads at a time.
	sv8Window = 64 << 10
)

// sv8Code is a canonical prefix code of the frame syntax: counts[l] of its codes are l+1 bits long,
// handed out from the top of the code space down, the shortest first, to syms in order, the symbols
// the reference decoder's tables give them; syms is nil where the parse needs only a code's place.
type sv8Code struct {
	counts []uint8
	syms   []int8
	// Built once from counts, per length l: lo[l], the lowest 16-bit code that long, left-aligned;
	// top[l], the highest, as a number of l bits; first[l], the place of its symbol.
	lo, top [17]uint32
	first   [17]int
}

func newSV8Code(counts []uint8, syms []int8) sv8Code {
	c := sv8Code{counts: counts, syms: syms}
	hi, at := uint32(1)<<16, 0
	for l := 1; l <= len(counts); l++ {
		n := uint32(counts[l-1])
		c.lo[l], c.top[l], c.first[l] = hi-n<<(16-l), hi>>(16-l)-1, at
		hi, at = c.lo[l], at+int(n)
	}
	return c
}

// read decodes the code at r's position: its symbol, or its place where c has no symbols.
func (c *sv8Code) read(r *sv8Bits) int {
	v := r.peek() >> 16
	l := 1
	for l < len(c.counts) && v < c.lo[l] {
		l++
	}
	r.pos += int64(l)
	i := c.first[l] + int(c.top[l]-v>>(16-l))
	if c.syms == nil {
		return i
	}
	return int(c.syms[i])
}

var (
	// sv8Bands codes a frame's band count as a change from the frame before's, modulo 33.
	sv8Bands = newSV8Code([]uint8{1, 1, 1, 0, 2, 2, 1, 3, 2, 3, 4, 11, 2},
		[]int8{0, 32, 1, 31, 2, 30, 3, 4, 29, 6, 5, 28, 7, 27, 26, 8, 25, 24, 23, 9, 22, 21, 20, 18, 17, 16, 15, 14, 12, 11, 10, 19, 13})
	// sv8Res codes a band's resolution, the highest band's whole and each lower one's as a change
	// from the band above, modulo 17: the second code where that band's is above 2.
	sv8Res = [2]sv8Code{
		newSV8Code([]uint8{1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 2},
			[]int8{0, 1, 16, 2, 3, 4, 5, 15, 6, 7, 8, 9, 10, 11, 12, 14, 13}),
		newSV8Code([]uint8{0, 3, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 0, 4},
			[]int8{16, 1, 0, 2, 15, 3, 14, 4, 5, 13, 6, 12, 7, 11, 10, 9, 8}),
	}
	// sv8SCFI codes which of a band's three scale factors repeat the one before, two bits a channel:
	// for one channel, then for both.
	sv8SCFI = [2]sv8Code{
		newSV8Code([]uint8{1, 1, 2}, []int8{2, 3, 1, 0}),
		newSV8Code([]uint8{0, 2, 2, 0, 5, 5, 2}, []int8{15, 10, 14, 11, 13, 9, 7, 6, 5, 12, 8, 3, 2, 0, 4, 1}),
	}
	// sv8DSCF codes a scale factor as a change: from the one before it in the band, 31 escaping to 6
	// raw bits; and a band's first from its last in the frame before, 64 escaping.
	sv8DSCF = [2]sv8Code{
		newSV8Code([]uint8{0, 0, 3, 6, 3, 4, 5, 7, 7, 9, 6, 5, 3, 6},
			[]int8{35, 34, 33, 36, 32, 30, 29, 27, 26, 37, 28, 25, 39, 38, 24, 23, 40, 22, 21, 20, 19, 43, 42, 41, 18, 17, 16, 15, 46, 45, 44, 14, 13, 12, 11, 49, 48, 47, 31, 10, 9, 8, 7, 6, 52, 51, 50, 5, 4, 3, 54, 53, 2, 1, 0, 57, 56, 55, 63, 62, 61, 60, 59, 58}),
		newSV8Code([]uint8{0, 0, 5, 3, 3, 2, 3, 4, 5, 7, 7, 9, 6, 5, 6},
			[]int8{33, 32, 31, 30, 29, 34, 28, 27, 36, 35, 26, 37, 25, 38, 24, 23, 40, 39, 22, 21, 42, 41, 20, 19, 18, 45, 44, 43, 17, 16, 15, 14, 48, 47, 46, 13, 12, 11, 10, 64, 52, 51, 50, 49, 9, 8, 7, 6, 55, 54, 53, 5, 4, 3, 58, 57, 56, 2, 1, 63, 62, 61, 60, 59, 0}),
	}
	// sv8Q1 codes how many of 18 samples at resolution 1 are not zero.
	sv8Q1 = newSV8Code([]uint8{0, 0, 5, 5, 1, 1, 1, 1, 1, 1, 1, 2},
		[]int8{7, 6, 5, 4, 3, 10, 9, 8, 2, 1, 11, 0, 12, 13, 14, 15, 16, 18, 17})
	// sv8Q2 codes three samples at resolution 2, each of -2 to 2, as one base-5 number with each
	// sample 2 over: the second code where the samples before weigh more.
	sv8Q2 = [2]sv8Code{
		newSV8Code([]uint8{0, 0, 1, 6, 0, 17, 9, 24, 24, 9, 27, 4, 4},
			[]int8{62, 87, 67, 63, 61, 57, 37, 93, 92, 88, 86, 83, 82, 81, 68, 66, 58, 56, 42, 41, 38, 36, 32, 31, 112, 91, 72, 64, 60, 52, 43, 33, 12, 117, 113, 111, 107, 97, 89, 85, 77, 73, 71, 69, 65, 59, 55, 53, 51, 47, 39, 35, 27, 17, 13, 11, 7, 118, 116, 108, 106, 98, 96, 94, 90, 84, 80, 78, 76, 48, 46, 44, 40, 34, 30, 28, 26, 18, 16, 8, 6, 122, 110, 102, 74, 70, 54, 50, 22, 2, 123, 121, 119, 115, 114, 109, 105, 103, 101, 99, 95, 79, 75, 49, 45, 29, 25, 23, 21, 19, 15, 14, 10, 9, 5, 3, 1, 124, 104, 20, 0, 120, 100, 24, 4}),
		newSV8Code([]uint8{0, 0, 0, 1, 16, 10, 6, 48, 9, 27, 4, 4},
			[]int8{62, 92, 87, 86, 82, 68, 67, 66, 63, 61, 58, 57, 56, 42, 38, 37, 32, 93, 91, 88, 83, 81, 43, 41, 36, 33, 31, 112, 72, 64, 60, 52, 12, 118, 117, 116, 113, 111, 108, 107, 106, 98, 97, 96, 94, 90, 89, 85, 84, 80, 78, 77, 76, 73, 71, 69, 65, 59, 55, 53, 51, 48, 47, 46, 44, 40, 39, 35, 34, 30, 28, 27, 26, 18, 17, 16, 13, 11, 8, 7, 6, 122, 110, 74, 70, 54, 50, 22, 14, 2, 123, 121, 119, 115, 114, 109, 105, 103, 102, 101, 99, 95, 79, 75, 49, 45, 29, 25, 23, 21, 19, 15, 10, 9, 5, 3, 1, 124, 104, 20, 0, 120, 100, 24, 4}),
	}
	// sv8Q34 codes two samples at resolution 3, then 4.
	sv8Q34 = [2]sv8Code{
		newSV8Code([]uint8{0, 0, 1, 6, 6, 11, 13, 8, 4}, nil),
		newSV8Code([]uint8{0, 0, 0, 1, 12, 23, 14, 19, 8, 4}, nil),
	}
	// sv8Q codes a sample at resolutions 5 to 8: the second code where the samples before weigh more.
	sv8Q = [4][2]sv8Code{
		{
			newSV8Code([]uint8{0, 1, 4, 2, 2, 2, 4}, []int8{0, 2, 1, -1, -2, 3, -3, 4, -4, 5, -5, 7, 6, -6, -7}),
			newSV8Code([]uint8{0, 0, 5, 4, 2, 4}, []int8{2, 1, 0, -1, -2, 4, 3, -3, -4, 5, -5, 7, 6, -6, -7}),
		},
		{
			newSV8Code([]uint8{0, 1, 2, 4, 3, 7, 2, 4, 8},
				[]int8{0, 1, -1, 3, 2, -2, -3, 4, -4, -5, 8, 7, 6, 5, -6, -7, -8, 9, -9, 11, 10, -10, -11, 15, 14, 13, 12, -12, -13, -14, -15}),
			newSV8Code([]uint8{0, 0, 0, 11, 6, 4, 6, 4},
				[]int8{5, 4, 3, 2, 1, 0, -1, -2, -3, -4, -5, 8, 7, 6, -6, -7, -8, 10, 9, -9, -10, 13, 12, 11, -11, -12, -13, 15, 14, -14, -15}),
		},
		{
			newSV8Code([]uint8{0, 1, 2, 2, 4, 6, 10, 10, 12, 16},
				[]int8{0, 1, -1, 2, -2, 4, 3, -3, -4, 7, 6, 5, -5, -6, -7, 13, 11, 10, 9, 8, -8, -9, -10, -11, -12, 17, 16, 15, 14, 12, -13, -14, -15, -16, -17, 28, 27, 21, 20, 19, 18, -18, -19, -20, -21, -27, -28, 31, 30, 29, 26, 25, 24, 23, 22, -22, -23, -24, -25, -26, -29, -30, -31}),
			newSV8Code([]uint8{0, 0, 0, 0, 20, 15, 10, 14, 4},
				[]int8{10, 9, 8, 7, 6, 5, 4, 3, 2, 1, 0, -1, -2, -3, -4, -5, -6, -7, -8, -9, 17, 16, 15, 14, 13, 12, 11, -10, -11, -12, -13, -14, -15, -16, -17, 22, 21, 20, 19, 18, -18, -19, -20, -21, -22, 29, 28, 27, 26, 25, 24, 23, -23, -24, -25, -26, -27, -28, -29, 31, 30, -30, -31}),
		},
		{
			newSV8Code([]uint8{0, 1, 2, 1, 3, 8, 8, 15, 24, 42, 17, 6},
				[]int8{0, 1, -1, -2, 3, 2, -3, 7, 6, 5, 4, -4, -5, -6, -7, 11, 10, 9, 8, -8, -9, -10, -11, 19, 18, 17, 16, 15, 14, 13, 12, -12, -13, -14, -15, -16, -17, -19, 56, 55, 31, 28, 27, 26, 25, 24, 23, 22, 21, 20, -18, -20, -21, -22, -23, -24, -25, -26, -27, -33, -54, -56, 63, 62, 61, 60, 59, 58, 57, 54, 53, 43, 40, 39, 38, 37, 36, 35, 34, 33, 32, 30, 29, -28, -29, -30, -31, -32, -34, -35, -36, -37, -38, -39, -40, -41, -43, -53, -55, -57, -58, -59, -60, -61, 49, 47, 46, 45, 44, 42, 41, -42, -44, -45, -46, -47, -48, -49, -50, -62, -63, 52, 51, 50, 48, -51, -52}),
			newSV8Code([]uint8{0, 0, 0, 0, 0, 26, 55, 38, 8},
				[]int8{13, 11, 10, 9, 8, 7, 6, 5, 4, 3, 2, 1, 0, -1, -2, -3, -4, -5, -6, -7, -8, -9, -10, -11, -12, -13, 39, 38, 37, 36, 35, 34, 33, 32, 31, 30, 29, 28, 27, 26, 25, 24, 23, 22, 21, 20, 19, 18, 17, 16, 15, 14, 12, -14, -15, -16, -17, -18, -19, -20, -21, -22, -23, -24, -25, -26, -27, -28, -29, -30, -31, -32, -33, -34, -35, -36, -37, -38, -39, -40, -41, 59, 58, 57, 56, 55, 54, 53, 52, 51, 50, 49, 48, 47, 46, 45, 44, 43, 42, 41, 40, -42, -43, -44, -45, -46, -47, -48, -49, -50, -51, -52, -53, -54, -55, -56, -57, -58, -59, 63, 62, 61, 60, -60, -61, -62, -63}),
		},
	}
	// sv8Q9 codes a sample's top 8 bits at resolution 9 and up, the rest raw behind it.
	sv8Q9 = newSV8Code([]uint8{0, 0, 0, 0, 0, 2, 38, 134, 71, 9, 2}, nil)
	// sv8Thresholds is, per resolution from 5 to 8, how much the samples before may weigh before
	// a sample takes the second code.
	sv8Thresholds = [4]int{1, 3, 4, 8}
)

// sv8Choice[k][n] is how a choice of k of n things is coded: a truncated binary code of the bits its
// count of choices needs, whose first lost values take one bit fewer.
var sv8Choice = func() (t [sv8MaxBands/2 + 1][sv8MaxBands + 1]struct {
	bits int
	lost uint32
}) {
	var c [sv8MaxBands + 1][sv8MaxBands/2 + 1]uint64
	for n := range c {
		c[n][0] = 1
		for k := 1; k <= min(n, sv8MaxBands/2); k++ {
			c[n][k] = c[n-1][k-1] + c[n-1][k]
		}
	}
	for n := 2; n <= sv8MaxBands; n++ {
		for k := 1; k <= min(n-1, sv8MaxBands/2); k++ {
			l := mathbits.Len64(c[n][k] - 1)
			t[k][n].bits, t[k][n].lost = l, uint32(1<<l-c[n][k])
		}
	}
	// The reference tables give the choices of 16 of 32 no shorter values: every one takes 30 bits.
	t[16][32].lost = 0
	return t
}()

// sv8Bits reads an audio packet's payload a bit at a time, high bit first: the n bytes of it held
// from at in src, read sv8Window bytes at a time, each once, then zero bits, as the reference
// decoder's buffer fills them.
type sv8Bits struct {
	ctx   context.Context
	src   core.ReaderAtSized
	at, n int64
	pos   int64  // the next bit, from the start of the payload
	buf   []byte // payload bytes from bufAt, then 8 zero bytes
	bufAt int64
	err   error // a read that failed, or ctx's
}

func newSV8Bits(ctx context.Context, src core.ReaderAtSized, at, n, limit int64) (*sv8Bits, error) {
	size := min(max(n, 0), sv8Window) + 8
	if err := bits.CheckAlloc(size, limit); err != nil {
		return nil, err
	}
	return &sv8Bits{ctx: ctx, src: src, at: at, n: max(n, 0), buf: make([]byte, 8, size)}, nil
}

// peek returns the 32 bits from pos.
func (r *sv8Bits) peek() uint32 {
	b := r.pos >> 3
	if b >= r.n {
		return 0
	}
	if end := r.bufAt + int64(len(r.buf)) - 8; b+8 > end && end < r.n {
		r.fill(b, end)
	}
	return uint32(binary.BigEndian.Uint64(r.buf[b-r.bufAt:]) << (r.pos & 7) >> 32)
}

// fill moves the window, which holds the payload up to end, to start at byte b, keeping what it holds
// from there and reading what follows up to its size. A failed read, or ctx done, leaves the bytes
// from there unread, zero.
func (r *sv8Bits) fill(b, end int64) {
	kept := 0
	if b < end {
		kept = copy(r.buf[:cap(r.buf)], r.buf[b-r.bufAt:end-r.bufAt])
	}
	next := max(b, end)
	m := int(min(int64(cap(r.buf)-8-kept), r.n-next))
	if r.err == nil {
		r.err = r.ctx.Err()
	}
	ok := false
	if r.err == nil {
		ok, r.err = bits.FillWithin(r.src, r.buf[kept:kept+m], r.at+next)
	}
	if !ok {
		m, r.n = 0, next
	}
	r.buf, r.bufAt = r.buf[:kept+m+8], b
	clear(r.buf[kept+m:])
}

// read returns the next n bits, up to 32.
func (r *sv8Bits) read(n int) uint32 {
	if n == 0 {
		return 0
	}
	v := r.peek() >> (32 - n)
	r.pos += int64(n)
	return v
}

// log reads a number from 0 to max in the bits that many numbers need, a truncated binary code.
func (r *sv8Bits) log(max int) int {
	if max == 0 {
		return 0
	}
	l := mathbits.Len(uint(max))
	lost := 1<<l - (max + 1)
	v := int(r.read(l - 1))
	if v >= lost {
		v = (v<<1 | int(r.read(1))) - lost
	}
	return v
}

// skipChoice steps over a choice of k of n things ([sv8Choice]).
func (r *sv8Bits) skipChoice(k, n int) {
	c := sv8Choice[k][n]
	if r.read(c.bits-1) >= c.lost {
		r.pos++
	}
}

// sv8Frame is what a packet's frame carries to the next: the count of bands it codes, which a frame
// but the key frame codes as a change from it, and, per channel and band, whether the band's first
// scale factor is coded whole, as it is from the key frame on until the band codes one, or as a
// change from its last.
type sv8Frame struct {
	bands int
	whole [2][sv8MaxBands]bool
}

// read steps r over a frame of a stream whose header is h: the packet's key frame, its first, where
// key.
func (f *sv8Frame) read(r *sv8Bits, h *header, key bool) {
	if key {
		f.bands = r.log(h.maxBand + 1)
		for c := range f.whole {
			for b := range f.whole[c] {
				f.whole[c][b] = true
			}
		}
	} else if f.bands += sv8Bands.read(r); f.bands > sv8MaxBands {
		f.bands -= sv8MaxBands + 1
	}
	n := f.bands
	// Per channel and band, its resolution: -1 codes noise and no samples, 0 nothing.
	var res [2][sv8MaxBands]int
	if n > 0 {
		for c := range res {
			res[c][n-1] = sv8Resolution(sv8Res[0].read(r))
		}
		for b := n - 2; b >= 0; b-- {
			for c := range res {
				above := res[c][b+1]
				res[c][b] = sv8Resolution(sv8Res[b2i(above > 2)].read(r) + above)
			}
		}
		if h.ms {
			// Which of the bands coding samples are mid/side.
			coded := 0
			for b := range n {
				coded += b2i(res[0][b] != 0 || res[1][b] != 0)
			}
			if k := r.log(coded); k != 0 && k != coded {
				r.skipChoice(min(k, coded-k), coded)
			}
		}
	}
	var same [2][sv8MaxBands]int
	for b := range n {
		switch {
		case res[0][b] != 0 && res[1][b] != 0:
			v := sv8SCFI[1].read(r)
			same[0][b], same[1][b] = v>>2, v&3
		case res[0][b] != 0:
			same[0][b] = sv8SCFI[0].read(r)
		case res[1][b] != 0:
			same[1][b] = sv8SCFI[0].read(r)
		}
	}
	for b := range n {
		for c := range res {
			if res[c][b] == 0 {
				continue
			}
			if f.whole[c][b] {
				r.pos += 7
				f.whole[c][b] = false
			} else if sv8DSCF[1].read(r) == 64 {
				r.pos += 6
			}
			for m := range 2 {
				if (same[c][b]<<m)&2 == 0 && sv8DSCF[0].read(r) == 31 {
					r.pos += 6
				}
			}
		}
	}
	for b := range n {
		for c := range res {
			r.samples(res[c][b])
		}
	}
}

// sv8Resolution wraps a coded resolution into -1 to 15.
func sv8Resolution(v int) int {
	if v > 15 {
		return v - 17
	}
	return v
}

// samples steps r over a band's 36 samples in a channel at resolution res.
func (r *sv8Bits) samples(res int) {
	switch {
	case res == 1:
		for range 2 {
			k := sv8Q1.read(r)
			if k > 0 && k < 18 {
				r.skipChoice(min(k, 18-k), 18)
			}
			r.pos += int64(k) // their signs
		}
	case res == 2:
		weight := 6
		for range 12 {
			v := sv8Q2[b2i(weight > 3)].read(r)
			weight = weight>>1 + abs(v%5-2) + abs(v/5%5-2) + abs(v/25-2)
		}
	case res == 3 || res == 4:
		for range 18 {
			sv8Q34[res-3].read(r)
		}
	case res >= 5 && res <= 8:
		most := sv8Thresholds[res-5]
		weight := 2 * most
		for range 36 {
			weight = weight>>1 + abs(sv8Q[res-5][b2i(weight > most)].read(r))
		}
	case res >= 9:
		for range 36 {
			sv8Q9.read(r)
			r.pos += int64(res - 9)
		}
	}
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

func abs(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

// sv8Frames counts the frames the reference decoder plays of the audio packet p at at in src, the
// file holding it up to held: from its key frame, each frame coded against the one before, up to the
// 2^blockPwr-th. A frame running past the bits p states, a 2^blockPwr-th leaving more than the 7 of
// the padding to its last byte, or one ending past the byte behind held, which that decoder still
// decodes from, is not played, and ends the count. A packet of fewer frames ends at the frame its
// padding opens, which runs past it: no code fits in up to 7 zero bits. The padding cannot end the
// count by itself: a frame of digital silence is one bit long.
func sv8Frames(ctx context.Context, src core.ReaderAtSized, at int64, p packet, held int64, h header, limit int64) (int64, error) {
	from, payload := at+int64(p.hdrLen), p.size-int64(p.hdrLen)
	r, err := newSV8Bits(ctx, src, from, min(payload, held-from), limit)
	if err != nil {
		return 0, err
	}
	// math.MaxInt64>>3 bytes hold more bits than a packet's frames take.
	stated, past := min(payload, math.MaxInt64>>3)<<3, r.n<<3+7
	var f sv8Frame
	frames, per := int64(0), int64(1)<<h.blockPwr
	for frames < per {
		f.read(r, &h, frames == 0)
		left := stated - r.pos
		if r.err != nil || left < 0 || r.pos > past || frames == per-1 && left > 7 {
			break
		}
		frames++
	}
	return frames, r.err
}

// sv8Played is how many samples the reference decoder plays of the SV8 stream with header h that the
// walk w found: its frames, 2^blockPwr for each audio packet ahead of the last and those of the last
// ([sv8Frames]), less the synthesis delay, up to the header's sample count, less the beginning
// silence.
func sv8Played(ctx context.Context, src core.ReaderAtSized, h header, w walk, limit int64) (uint64, error) {
	frames := int64(0)
	if w.last >= 0 {
		n, err := sv8Frames(ctx, src, w.last, w.lastP, w.held, h, limit)
		if err != nil {
			return 0, err
		}
		frames = (w.audio-1)<<h.blockPwr + n
	}
	played := min(h.samples, uint64(max(frames*frameSamples-synthDelay, 0)))
	return played - min(played, h.silence), nil
}

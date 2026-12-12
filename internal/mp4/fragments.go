package mp4

import (
	"encoding/binary"
	"math"
	mathbits "math/bits"

	"github.com/colespringer/waxlabel/internal/bits"
	"github.com/colespringer/waxlabel/internal/core"
)

// Movie fragments (ISO/IEC 14496-12 8.8): each top-level moof holds a traf for each track it
// carries samples of, whose truns list those samples with their durations and sizes, or leave
// them to the traf's tfhd, or to the track's trex in moov's mvex.

// tfhd flags.
const (
	tfhdBaseDataOffset    = 0x000001
	tfhdDescription       = 0x000002
	tfhdDuration          = 0x000008
	tfhdSize              = 0x000010
	tfhdSampleFlags       = 0x000020
	tfhdDefaultBaseIsMoof = 0x020000
)

// trun flags.
const (
	trunDataOffset = 0x000001
	trunFirstFlags = 0x000004
	trunDuration   = 0x000100
	trunSize       = 0x000200
	trunSamples    = 0x000F00 // the four per-sample fields, duration, size, flags, composition offset
)

// sampleDefaults is the duration and size a track's samples take where a trun gives them none.
type sampleDefaults struct{ duration, size uint32 }

// readFragments returns what the movie fragments hold of track id: the durations and bytes of
// its samples that lie in the file. The walk ends at a moof that does not read, as a cut leaves
// the last. The top-level atom walk's element limit already bounds the moofs.
func readFragments(src core.ReaderAtSized, top []node, moov node, id uint32, limit int64) (soundSamples, error) {
	defaults, err := trackDefaults(src, moov, limit)
	if err != nil {
		return soundSamples{}, err
	}
	var sum soundSamples
	for _, a := range top {
		if a.id() != "moof" {
			continue
		}
		// No internal cap: ffmpeg's audio-only fragmented output is one moof for the whole
		// stream, so only the caller's allocation limit bounds it.
		p, err := readPayloadWhole(src, a, 0, limit)
		if err != nil {
			if fatal := bits.Fatal(err); fatal != nil {
				return soundSamples{}, fatal
			}
			break
		}
		got, read := readMoof(p, a.offset, id, defaults, src.Size())
		if !read {
			break
		}
		sum.add(got)
	}
	return sum, nil
}

// trackDefaults reads the trex boxes of moov's mvex, keyed by track.
func trackDefaults(src core.ReaderAtSized, moov node, limit int64) (map[uint32]sampleDefaults, error) {
	out := map[uint32]sampleDefaults{}
	mvex, found := moov.find("mvex")
	if !found {
		return out, nil
	}
	p, err := readPayloadWhole(src, mvex, maxMetaChunk, limit)
	if err != nil {
		return out, bits.Fatal(err)
	}
	for a, rest, ok := cutAtom(p); ok; a, rest, ok = cutAtom(rest) {
		if string(a[4:8]) != "trex" || len(a) < 32 {
			continue
		}
		id := binary.BigEndian.Uint32(a[12:16])
		if _, dup := out[id]; !dup {
			out[id] = sampleDefaults{binary.BigEndian.Uint32(a[20:24]), binary.BigEndian.Uint32(a[24:28])}
		}
	}
	return out, nil
}

// readMoof reads the payload p of the moof at moofAt for the samples of track id, in a file of
// size bytes. read is false where its boxes do not tile it or a tfhd or trun does not hold what
// its flags declare.
func readMoof(p []byte, moofAt int64, id uint32, defaults map[uint32]sampleDefaults, size int64) (sum soundSamples, read bool) {
	// The first traf's data counts from the moof, each later one's from where the one before
	// it ended, where their tfhds state no base.
	implicit := moofAt
	for rest := p; len(rest) > 0; {
		a, next, ok := cutAtom(rest)
		if !ok {
			return sum, false
		}
		rest = next
		if string(a[4:8]) != "traf" {
			continue
		}
		got, end, read := readTraf(a[8:], moofAt, implicit, id, defaults, size)
		if !read {
			return sum, false
		}
		sum.add(got)
		implicit = end
	}
	return sum, true
}

// readTraf reads a traf's payload p: its tfhd and truns, and what they hold of track id. implicit
// is where its data starts where its tfhd states no base. end is where its data ends.
func readTraf(p []byte, moofAt, implicit int64, id uint32, defaults map[uint32]sampleDefaults, size int64) (sum soundSamples, end int64, read bool) {
	tfhd, rest, ok := cutAtom(p)
	if !ok || string(tfhd[4:8]) != "tfhd" || len(tfhd) < 16 {
		return sum, 0, false
	}
	flags, track := binary.BigEndian.Uint32(tfhd[8:12])&0xFFFFFF, binary.BigEndian.Uint32(tfhd[12:16])
	sum.fromStart = track == id && flags&tfhdBaseDataOffset != 0
	def := defaults[track]
	base, f := implicit, tfhd[16:]
	field := func(n int) ([]byte, bool) {
		if len(f) < n {
			return nil, false
		}
		v := f[:n]
		f = f[n:]
		return v, true
	}
	for _, opt := range []struct {
		flag uint32
		n    int
		set  func([]byte)
	}{
		{tfhdBaseDataOffset, 8, func(b []byte) { base = clampOffset(binary.BigEndian.Uint64(b)) }},
		{tfhdDescription, 4, nil},
		{tfhdDuration, 4, func(b []byte) { def.duration = binary.BigEndian.Uint32(b) }},
		{tfhdSize, 4, func(b []byte) { def.size = binary.BigEndian.Uint32(b) }},
		{tfhdSampleFlags, 4, nil},
	} {
		if flags&opt.flag == 0 {
			continue
		}
		b, ok := field(opt.n)
		if !ok {
			return sum, 0, false
		}
		if opt.set != nil {
			opt.set(b)
		}
	}
	if flags&(tfhdBaseDataOffset|tfhdDefaultBaseIsMoof) == tfhdDefaultBaseIsMoof {
		base = moofAt
	}
	at := base
	for len(rest) > 0 {
		a, next, ok := cutAtom(rest)
		if !ok {
			return sum, 0, false
		}
		rest = next
		if string(a[4:8]) != "trun" {
			continue
		}
		got, runEnd, ok := readTrun(a[8:], base, at, def, size)
		if !ok {
			return sum, 0, false
		}
		if track == id {
			sum.add(got)
		}
		at = runEnd
	}
	return sum, at, true
}

// readTrun reads a trun's payload p: its samples start at base plus its data offset, or with none
// at at, where the run before it ended, and take def where it gives them no duration or size. A
// sample counts where its bytes end inside a file of size bytes. end is where the run's data ends.
func readTrun(p []byte, base, at int64, def sampleDefaults, size int64) (sum soundSamples, end int64, ok bool) {
	if len(p) < 8 {
		return sum, 0, false
	}
	flags, count := binary.BigEndian.Uint32(p[0:4])&0xFFFFFF, int64(binary.BigEndian.Uint32(p[4:8]))
	p = p[8:]
	if flags&trunDataOffset != 0 {
		if len(p) < 4 {
			return sum, 0, false
		}
		at = addOffset(base, int64(int32(binary.BigEndian.Uint32(p))))
		p = p[4:]
	}
	if flags&trunFirstFlags != 0 {
		if len(p) < 4 {
			return sum, 0, false
		}
		p = p[4:]
	}
	width := int64(4 * mathbits.OnesCount32(flags&trunSamples))
	if width == 0 {
		// Every sample takes the defaults: count them at once, as a crafted count of billions
		// fits in the run's eight bytes.
		held := count
		if at < 0 || at > size {
			held = 0
		} else if def.size > 0 {
			held = min(count, (size-at)/int64(def.size))
		}
		sum.ticks = satMul(uint64(held), uint64(def.duration))
		sum.held = int64(satMul(uint64(held), uint64(def.size)))
		for i := range min(held, firstSamples) {
			sum.first = append(sum.first, sample{off: at + i*int64(def.size), size: int64(def.size), ticks: uint64(def.duration)})
		}
		return sum, addOffset(at, int64(satMul(uint64(count), uint64(def.size)))), true
	}
	if count > int64(len(p))/width {
		return sum, 0, false
	}
	for i := range count {
		e := p[i*width:]
		duration, length := def.duration, def.size
		if flags&trunDuration != 0 {
			duration, e = binary.BigEndian.Uint32(e), e[4:]
		}
		if flags&trunSize != 0 {
			length = binary.BigEndian.Uint32(e)
		}
		next := addOffset(at, int64(length))
		if at >= 0 && next <= size {
			sum.ticks = satAdd(sum.ticks, uint64(duration))
			sum.held += int64(length)
			if len(sum.first) < firstSamples {
				sum.first = append(sum.first, sample{off: at, size: int64(length), ticks: uint64(duration)})
			}
		}
		at = next
	}
	return sum, at, true
}

// clampOffset is a 64-bit file offset as an int64, MaxInt64 for one no file reaches.
func clampOffset(v uint64) int64 {
	return int64(min(v, math.MaxInt64))
}

// addOffset is off+n saturated at MaxInt64, for an n of either sign.
func addOffset(off, n int64) int64 {
	if n > 0 && off > math.MaxInt64-n {
		return math.MaxInt64
	}
	return off + n
}

// satAdd is a+b saturated at MaxUint64.
func satAdd(a, b uint64) uint64 {
	if s, carry := mathbits.Add64(a, b, 0); carry == 0 {
		return s
	}
	return math.MaxUint64
}

// satMul is a*b saturated at MaxInt64, so it stays a count of bytes as well as of ticks.
func satMul(a, b uint64) uint64 {
	if hi, lo := mathbits.Mul64(a, b); hi == 0 && lo <= math.MaxInt64 {
		return lo
	}
	return math.MaxInt64
}

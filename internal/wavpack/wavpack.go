package wavpack

import (
	"bytes"
	"context"
	"encoding/binary"

	"github.com/colespringer/waxlabel/internal/core"
	"github.com/colespringer/waxlabel/internal/tail"
)

// Codec implements core.Codec for WavPack.
type Codec struct{}

// New returns a WavPack codec.
func New() Codec { return Codec{} }

func init() { core.Register(New()) }

func (Codec) Format() core.Format  { return core.FormatWavPack }
func (Codec) Extensions() []string { return []string{".wv"} }

// SkipsLeadingID3 is true: some taggers write a front ID3v2, preserved as legacy.
// core.DetectLeading peeks past it for "wvpk".
func (Codec) SkipsLeadingID3() bool { return true }

// Sniff matches "wvpk" at offset 0. Leading-ID3v2 files are recognized via DetectLeading instead.
func (Codec) Sniff(header []byte) bool {
	return len(header) >= 4 && string(header[:4]) == blockMagic
}

// Resync finds the first "wvpk" in window that opens a valid block header ([core.Resyncer]).
func (Codec) Resync(window []byte) (int, bool) {
	for i := 0; ; i++ {
		j := bytes.Index(window[i:], []byte(blockMagic))
		if j < 0 {
			return 0, false
		}
		i += j
		if _, err := parseBlockHeader(window[i:], 0); err == nil {
			return i, true
		}
	}
}

// UnitLen is the length of the block window opens with ([core.Chainer]).
func (Codec) UnitLen(window []byte) (int, bool) {
	h, err := parseBlockHeader(window, 0)
	return int(h.totalLen()), err == nil
}

// SameStream reports whether the blocks a and b open with, a ahead of b, are of one stream
// ([core.Chainer]): b is of a's version and [streamFlags], and its index does not go back, a's sample
// group's where a is not that group's final block nor b an initial one, else a later group's. A block
// of no samples holds the stream's metadata and belongs at any index.
func (Codec) SameStream(a, b []byte) bool {
	f, errA := parseBlockHeader(a, 0)
	h, errB := parseBlockHeader(b, 0)
	switch {
	case errA != nil || errB != nil || h.version != f.version || h.flags&streamFlags != f.flags&streamFlags:
		return false
	case f.blockSamples == 0 || h.blockSamples == 0:
		return true
	case h.blockIndex == f.blockIndex:
		return f.flags&flagFinalBlock == 0 && h.flags&flagInitialBlock == 0
	}
	return h.blockIndex > f.blockIndex
}

// OpensStream reports whether window opens with a block at index 0, which begins a stream
// ([core.StreamEnder]).
func (Codec) OpensStream(window []byte) bool {
	h, err := parseBlockHeader(window, 0)
	return err == nil && h.blockIndex == 0
}

// EndsStream reports whether window opens with the final block of the sample group whose samples
// reach the total first, a stream's first block, states; stated is false where first states none
// ([core.StreamEnder]).
func (Codec) EndsStream(first, window []byte) (ends, stated bool) {
	f, err := parseBlockHeader(first, 0)
	total := f.statedTotal()
	if err != nil || total == 0 {
		return false, false
	}
	h, err := parseBlockHeader(window, 0)
	return err == nil && h.flags&flagFinalBlock != 0 && h.blockIndex+uint64(h.blockSamples) == total, true
}

// DamagedAhead reports whether window opens with a block whose marker or size is damaged that is of
// the stream of the block head opens with, which may be damaged too, gap bytes behind it, and leads
// into that block ([blockHeader.leadsInto]), or with a whole block, head's whole too, whose samples
// end ahead of head's ([blockHeader.inSequence]), short of a total it states at index 0, its stated
// end short of head: the bytes between hold a block damaged past its header fields
// ([core.UnitStater]).
func (Codec) DamagedAhead(window, head []byte, gap int) bool {
	// The versions are compared first: the search asks at every offset.
	if gap < blockHeaderLen || len(window) < blockHeaderLen || len(head) < blockHeaderLen || window[8] != head[8] || window[9] != head[9] {
		return false
	}
	if x, err := parseBlockHeader(window, 0); err == nil {
		h, err := parseBlockHeader(head, 0)
		return err == nil && x.blockSamples > 0 && x.totalLen() < int64(gap) &&
			x.inSequence(h, x.blockIndex+uint64(x.blockSamples), x.statedTotal())
	}
	h, ok := damagedHeader(window)
	return ok && h.leadsInto(fields(head))
}

// StatedLen is the length the block window opens with states past its marker, damaged or not
// ([core.UnitStater]): its version must be one this reader supports and its size cover its header.
func (Codec) StatedLen(window []byte) (int, bool) {
	h, ok := damagedHeader(window)
	if !ok || h.blockSize < blockHeaderLen-8 || h.blockSize > 1<<30 {
		return 0, false
	}
	return int(h.totalLen()), true
}

// Parse reads metadata from src into a Media.
func (Codec) Parse(ctx context.Context, src core.ReaderAtSized, opts core.ParseOptions) (*core.Media, error) {
	return parse(ctx, src, opts)
}

// Capabilities is APEv2's shared definition. Trailing ID3v1 adds no capability.
func (Codec) Capabilities(m *core.Media, opts core.WriteOptions) core.Capabilities {
	return tail.Capabilities(core.FormatWavPack, m, opts)
}

// EssenceExtent returns wavpack-v2 and decoder-critical fields from the first
// block. Hashes decoded fields, not the raw flag word: that word also carries
// per-block state (initial/final markers, decorrelation) that would make identical
// streams hash differently by block layout.
func (Codec) EssenceExtent(m *core.Media) (string, []byte) {
	var b [16]byte
	if d, ok := m.Native.(*doc); ok && d != nil {
		t := d.track
		binary.BigEndian.PutUint32(b[0:4], uint32(t.SampleRate))
		binary.BigEndian.PutUint32(b[4:8], uint32(t.Channels))
		binary.BigEndian.PutUint32(b[8:12], uint32(t.BitsPerSample))
		b[12] = byte(d.header.version >> 8)
		b[13] = byte(d.header.version)
		if d.header.hybrid() {
			b[14] = 1
		}
		if d.header.dsd() {
			b[15] = 1
		}
	}
	return "wavpack-v2", b[:]
}

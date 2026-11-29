package wavpack

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"

	"github.com/colespringer/waxlabel/internal/bits"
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

// SameStream reports whether a and b open with blocks ([core.Chainer]). Every block's header is
// confirmed on its own, so none is cut off from the stream by a damaged successor.
func (c Codec) SameStream(a, b []byte) bool {
	_, okA := c.UnitLen(a)
	_, okB := c.UnitLen(b)
	return okA && okB
}

// damagedBlockAhead says why a strip of what lies ahead of the stream at streamAt, whose first block
// is first, would drop a block of it: a block there whose marker is damaged, found by a stated
// length that lands on streamAt ([Codec.StatedLen]) or, whatever its size, by the rest of its
// header ([blockHeader.ahead]), as when the stream's first block is damaged behind a tag whose last
// frame runs on into it. It is "" when no such block lies within the 1 MiB ahead of streamAt.
func damagedBlockAhead(src core.ReaderAtSized, streamAt int64, first blockHeader, limit int64) (string, error) {
	n := min(streamAt, 1<<20)
	if limit > 0 {
		n = min(n, limit)
	}
	if n < blockHeaderLen {
		return "", nil
	}
	from := streamAt - n
	window, err := bits.ReadSlice(src, from, n, n)
	if err != nil {
		return "", err
	}
	// Both tests read a version this reader supports, whose high byte every supported version
	// shares, so a block is looked for only where that byte lies.
	for k := 9; k < len(window); k++ {
		i := bytes.IndexByte(window[k:], byte(minVersion>>8))
		if i < 0 {
			break
		}
		k += i
		p := k - 9
		if p+blockHeaderLen > len(window) {
			break
		}
		if string(window[p:p+4]) == blockMagic {
			continue
		}
		if size, ok := (Codec{}).StatedLen(window[p:]); ok && from+int64(p+size) == streamAt || first.ahead(window[p:]) {
			return fmt.Sprintf("a WavPack block whose marker is damaged lies %d bytes in, ahead of the stream, inside the bytes a strip of the leading ID3v2 tag would drop", from+int64(p)), nil
		}
	}
	return "", nil
}

// StatedLen is the length the block window opens with states past its marker, damaged or not
// ([core.UnitStater]): its version must be one this reader supports and its size cover its header.
func (Codec) StatedLen(window []byte) (int, bool) {
	if len(window) < blockHeaderLen {
		return 0, false
	}
	size, version := binary.LittleEndian.Uint32(window[4:8]), binary.LittleEndian.Uint16(window[8:10])
	if version < minVersion || version > maxVersion || size < blockHeaderLen-8 || size > 1<<30 {
		return 0, false
	}
	return int(size) + 8, true
}

// Parse reads metadata from src into a Media.
func (Codec) Parse(ctx context.Context, src core.ReaderAtSized, opts core.ParseOptions) (*core.Media, error) {
	return parse(ctx, src, opts)
}

// Capabilities is APEv2's shared definition. Trailing ID3v1 adds no capability.
func (Codec) Capabilities(m *core.Media, _ core.WriteOptions) core.Capabilities {
	return tail.Capabilities(core.FormatWavPack, m)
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

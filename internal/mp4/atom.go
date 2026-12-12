package mp4

import (
	"encoding/binary"
	"fmt"

	"github.com/colespringer/waxlabel/internal/bits"
	"github.com/colespringer/waxlabel/internal/core"
	"github.com/colespringer/waxlabel/waxerr"
)

// An MP4 file is a tree of atoms (boxes). A size of 1 means a 64-bit size follows the
// type (the header is then 16 bytes).

// metaSkip is the version/flags prefix inside a "meta" atom before its children.
const metaSkip = 4

// containerAtoms are the atoms this codec descends into: the path to the iTunes tag
// list (moov.udta.meta.ilst) and to the chunk-offset tables (moov.trak.mdia.minf.stbl).
var containerAtoms = map[[4]byte]bool{
	atomName("moov"): true,
	atomName("trak"): true,
	atomName("mdia"): true,
	atomName("minf"): true,
	atomName("stbl"): true,
	atomName("udta"): true,
	atomName("meta"): true,
	atomName("ilst"): true,
}

// atomName returns the 4-byte atom identifier for a 4-character string.
func atomName(s string) [4]byte {
	var n [4]byte
	copy(n[:], s)
	return n
}

// node is one atom in the parsed tree: its identifier and source byte range, the
// header length (8 or 16), and, for container atoms, its child atoms.
type node struct {
	name      [4]byte
	offset    int64 // atom start in the source
	headerLen int64 // 8, or 16 for a 64-bit size
	size      int64 // total atom length including the header (clamped to the region)
	// truncated records that this atom's declared size overran the region and was clamped: a
	// final atom the end of the file cuts, at the top level or last in a container so cut. The
	// "runs to EOF" sentinel (a declared 0) resolves to the region length before the clamp, so it
	// never reads as truncated.
	truncated bool
	// headerCut marks the bytes of a header the end of the file cuts, last in a cut container: an
	// atom with no name, truncated, its header the bytes there are.
	headerCut bool
	// openEnded records a declared size of 0: the atom runs to the end of the file.
	openEnded bool
	children  []node
}

func (n node) id() string        { return string(n.name[:]) }
func (n node) payloadOff() int64 { return n.offset + n.headerLen }
func (n node) end() int64        { return n.offset + n.size }

// childStart returns where a container atom's children begin: the payload start, plus
// the 4-byte FullBox version/flags prefix when the atom is a "meta" box in its
// ISO/iTunes form. A read of that prefix that fails fatally ([bits.Fatal]) is the error.
func childStart(src core.ReaderAtSized, n node, limit int64) (int64, error) {
	po := n.payloadOff()
	if n.name != atomName("meta") || po+metaSkip > n.end() {
		return po, nil
	}
	b, err := bits.ReadSlice(src, po, metaSkip, limit)
	if fatal := bits.Fatal(err); fatal != nil {
		return 0, fatal
	}
	if err != nil || b[0]|b[1]|b[2]|b[3] != 0 {
		return po, nil // bare QuickTime meta (or cut short): children start immediately
	}
	return po + metaSkip, nil
}

// trailingGap returns the count of unusable bytes between where a container's children
// end and n.end(). The children end at the last child's end, or, when childless, at the
// child-start position (read lazily, since a container with children never needs it).
func trailingGap(src core.ReaderAtSized, n node, limit int64) (int64, error) {
	if k := len(n.children); k > 0 {
		return n.end() - n.children[k-1].end(), nil
	}
	start, err := childStart(src, n, limit)
	return n.end() - start, err
}

// region is what bounds the atoms walkAtoms reads.
type region uint8

const (
	// regionWhole is a whole container's payload: its children tile it.
	regionWhole region = iota
	// regionCut is a container the end of the file cuts: its last child may be cut too.
	regionCut
	// regionTop is the file, or a buffer read as one.
	regionTop
)

// walkAtoms parses the atoms in [start, end) of src into a node tree, recursing into
// container atoms up to the depth guard.
func walkAtoms(src core.ReaderAtSized, start, end int64, depth *bits.Depth, limit int64, reg region) ([]node, error) {
	if err := depth.Enter(); err != nil {
		return nil, err
	}
	defer depth.Leave()

	var out []node
	off := start
	cutHeader := false // a 64-bit header the end of the region cuts
walkLoop:
	for off+8 <= end {
		// The depth guard's element budget bounds atoms across the whole tree, not per
		// container, since the guard is shared through recursion. The write path re-walks
		// with an uncapped guard.
		if err := depth.Count(); err != nil {
			return nil, err
		}
		head, err := bits.ReadSlice(src, off, 8, limit)
		if err != nil {
			return nil, err
		}
		var name [4]byte
		copy(name[:], head[4:8])
		size := int64(binary.BigEndian.Uint32(head[0:4]))
		headerLen := int64(8)
		openEnded := false
		// Bytes whose size field forms no atom end the walk. At the top level they are what
		// something appended behind the last atom, which the caller keeps and reports; in a
		// container the tiling check below refuses them, unless they are a header the end of
		// the file cuts.
		switch {
		case size == 1:
			// A 64-bit atom needs a 16-byte header inside the region: an extended size read
			// from outside it would let the clamp below fall under headerLen.
			if off+16 > end {
				cutHeader = true
				break walkLoop
			}
			ext, err := bits.ReadSlice(src, off+8, 8, limit)
			if err != nil {
				return nil, err
			}
			size = int64(binary.BigEndian.Uint64(ext))
			headerLen = 16
			if size < 16 {
				break walkLoop
			}
		case size == 0:
			// A declared size of 0 means "runs to the end of the enclosing region," which is
			// only meaningful for a top-level final atom (it extends to EOF).
			if reg != regionTop {
				break walkLoop
			}
			size, openEnded = end-off, true
		case size < 8:
			break walkLoop
		}
		// Only a top-level size==0 sentinel became end-off above (a nested one broke out
		// of the walk), so past here only an oversized atom trips the clamp below and
		// reads as truncated.
		truncated := false
		if size > end-off {
			if reg == regionWhole {
				return nil, fmt.Errorf("%w: atom %q declares %d bytes but only %d remain in its container",
					waxerr.ErrInvalidData, name, size, end-off)
			}
			// A final atom the end of the file cuts (a truncated download): clamp so the whole
			// atoms ahead still read. At the top level a rewrite stays consistent because such
			// an atom is last and re-clamps identically on a re-parse of the output.
			truncated = true
			size = end - off
		}
		n := node{name: name, offset: off, headerLen: headerLen, size: size, truncated: truncated, openEnded: openEnded}
		if containerAtoms[name] {
			cs, err := childStart(src, n, limit)
			if err != nil {
				return nil, err
			}
			if cs <= n.end() {
				sub := regionWhole
				if truncated {
					sub = regionCut
				}
				kids, err := walkAtoms(src, cs, n.end(), depth, limit, sub)
				if err != nil {
					return nil, err
				}
				n.children = kids
			}
		}
		out = append(out, n)
		next := off + size
		if next <= off {
			break // no forward progress (corrupt) - stop
		}
		off = next
	}
	if reg == regionCut && off < end && (off+8 > end || cutHeader) {
		return append(out, node{offset: off, headerLen: end - off, size: end - off, truncated: true, headerCut: true}), nil
	}
	// A nested container's children must exactly tile it, except that an all-zero
	// remainder is benign: QuickTime terminates a udta user-data list with a 32-bit zero,
	// and zero padding cannot form a misaligning atom header.
	if reg != regionTop && off < end {
		tail, err := bits.ReadSlice(src, off, end-off, limit)
		if err != nil {
			return nil, err
		}
		for _, b := range tail {
			if b != 0 {
				return nil, fmt.Errorf("%w: %d trailing byte(s) in a container do not form a complete atom",
					waxerr.ErrInvalidData, end-off)
			}
		}
	}
	return out, nil
}

// find returns the first child with the given name.
func (n node) find(name string) (node, bool) {
	want := atomName(name)
	for _, c := range n.children {
		if c.name == want {
			return c, true
		}
	}
	return node{}, false
}

// findAll appends every descendant (recursively) with the given name.
func (n node) findAll(name string, out []node) []node {
	want := atomName(name)
	for _, c := range n.children {
		if c.name == want {
			out = append(out, c)
		}
		out = c.findAll(name, out)
	}
	return out
}

// offsetTable is a parsed chunk-offset table (stco or co64).
type offsetTable struct {
	offset    int64 // atom start in the source
	headerLen int64
	size      int64
	name      [4]byte // source atom (stco, co64, saio), for error messages
	co64      bool    // true: 64-bit entries (co64, or a version 1 saio); false: 32-bit
	// entryPrefix is the byte count between the version/flags word and entry_count: a
	// saio's optional aux_info_type pair when flags&1, and 0 for stco/co64.
	entryPrefix int64
	verFlags    [4]byte  // the FullBox version/flags following the header
	entries     []uint64 // chunk offsets
	// external is set for a track whose samples lie in another file, as its dref says: its offsets
	// name that file's bytes.
	external bool
	// lengths are a sound track's chunk byte lengths, as the sizes of their samples sum, or
	// unknownLength past where the parse stopped reading its sample tables; nil for another table,
	// and for one whose sample table has no stsc or stsz to give its chunks bytes.
	lengths []int64
	// sound marks a sound track's table: with no lengths its chunks hold no bytes, where another
	// table's hold bytes the parse does not size.
	sound bool
}

// unknownLength is the length of a chunk whose sample sizes the parse did not read.
const unknownLength = -1

func (t offsetTable) id() string { return string(t.name[:]) }

// fmtCfg is the decoder-critical sample-entry configuration mixed into the
// essence digest: the codec four-cc plus the audio geometry, so identical media
// bytes under a different codec or layout hash differently.
type fmtCfg struct {
	codec      [4]byte
	channels   uint16
	sampleSize uint16
	sampleRate uint32
}

// atomRef is a lightweight reference to an atom on the tag path (moov, udta,
// meta, ilst) or to the adjacent free atom: enough to copy, resize, or patch its
// size field without re-reading the tree.
type atomRef struct {
	name      [4]byte
	offset    int64
	headerLen int64
	size      int64
}

func (r atomRef) id() string { return string(r.name[:]) }

func (r atomRef) end() int64 { return r.offset + r.size }

func (r atomRef) payloadOff() int64 { return r.offset + r.headerLen }

// sizeField returns the offset from the atom start and byte width of the field that
// encodes the atom's total size. A 16-byte header is the 64-bit largesize form, whose
// real size is the 8-byte field 8 bytes in.
func (r atomRef) sizeField() (off, width int64) {
	if r.headerLen == 16 {
		return 8, 8
	}
	return 0, 4
}

// putBoxSize writes newSize into a big-endian box size field of the given width
// (4 or 8 bytes), as returned by [atomRef.sizeField].
func putBoxSize(field []byte, width, newSize int64) {
	if width == 8 {
		binary.BigEndian.PutUint64(field, uint64(newSize))
		return
	}
	binary.BigEndian.PutUint32(field, uint32(newSize))
}

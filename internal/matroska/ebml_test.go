package matroska

import (
	"testing"

	"github.com/colespringer/waxlabel/internal/core"
)

// countingReads counts the reads made of a source.
type countingReads struct {
	core.ReaderAtSized
	n int
}

func (s *countingReads) ReadAt(p []byte, off int64) (int, error) {
	s.n++
	return s.ReaderAtSized.ReadAt(p, off)
}

// An element's header is read at once, whatever the widths of its ID and size and however little of
// it the region holds.
func TestElementHeaderIsOneRead(t *testing.T) {
	for _, tc := range []struct {
		name      string
		raw       []byte
		ok        bool
		id        uint64
		dataStart int64
		dataEnd   int64
	}{
		{"the widest", []byte{0x1F, 0x43, 0xB6, 0x75, 0x01, 0, 0, 0, 0, 0, 0, 2, 0xAA, 0xBB, 0xCC}, true, idCluster, 12, 14},
		{"the narrowest, ending the region", []byte{0xEC, 0x80}, true, idVoid, 2, 2},
		{"an ID alone", []byte{0x1F, 0x43, 0xB6, 0x75}, false, 0, 0, 0},
		{"a size cut short", []byte{0xEC, 0x40}, false, 0, 0, 0},
		{"no ID", []byte{0x08, 0, 0, 0, 0, 0x81, 0}, false, 0, 0, 0},
	} {
		src := &countingReads{ReaderAtSized: core.BytesSource(tc.raw)}
		el, ok, err := readElement(src, 0, src.Size(), testLimit)
		if ok != tc.ok || err != nil || el.id != tc.id || el.dataStart != tc.dataStart || el.dataEnd != tc.dataEnd {
			t.Errorf("%s: %+v, ok %v, %v; want id %#x, data [%d, %d), ok %v", tc.name, el, ok, err, tc.id, tc.dataStart, tc.dataEnd, tc.ok)
		}
		if src.n != 1 {
			t.Errorf("%s: %d reads, want 1", tc.name, src.n)
		}
	}
}

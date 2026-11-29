package mp4

import (
	"bytes"
	"encoding/binary"
	"slices"
	"testing"

	"github.com/colespringer/waxlabel/internal/bits"
)

// TestAssembleSameOffsetInsertBeforeReplaceDeterministic checks that when a zero-width
// insert and a same-offset replace share an offset (a combined tag+chapter edit where
// an insert falls exactly at a replaced atom's start), assemble orders the insert first
// regardless of input order.
func TestAssembleSameOffsetInsertBeforeReplaceDeterministic(t *testing.T) {
	const size = 100
	insert := edit{off: 10, oldLen: 0, lit: []byte{0xAA}}        // zero-width insert at offset 10
	replace := edit{off: 10, oldLen: 4, lit: []byte{0xBB, 0xCC}} // replace 4 source bytes at offset 10

	forward, err := assemble([]edit{insert, replace}, size)
	if err != nil {
		t.Fatalf("assemble([insert, replace]) errored: %v", err)
	}
	reverse, err := assemble([]edit{replace, insert}, size)
	if err != nil {
		// Without the tie-break this is exactly the failure mode: the replace sorts first, pos
		// advances to 14, and the insert at 10 trips the off < pos overlap guard.
		t.Fatalf("assemble([replace, insert]) errored: %v (input order must not matter)", err)
	}

	if !segmentsEqual(forward, reverse) {
		t.Fatalf("assemble ordering depends on input order:\n [insert,replace] = %v\n [replace,insert] = %v", forward, reverse)
	}

	// The insert's literal must precede the replace's literal in the output.
	insertIdx, replaceIdx := -1, -1
	for i, s := range forward {
		switch {
		case bytes.Equal(s.Literal, insert.lit):
			insertIdx = i
		case bytes.Equal(s.Literal, replace.lit):
			replaceIdx = i
		}
	}
	if insertIdx < 0 || replaceIdx < 0 {
		t.Fatalf("both literals should appear in the output; got %v", forward)
	}
	if insertIdx > replaceIdx {
		t.Errorf("insert literal at %d, replace at %d: the zero-width insert must sort first", insertIdx, replaceIdx)
	}
}

// TestAssembleSameOffsetZeroWidthInsertsStable checks that two zero-width inserts at
// the same offset stay in input order. They share both offset and width, so the oldLen
// tie-break cannot order them.
func TestAssembleSameOffsetZeroWidthInsertsStable(t *testing.T) {
	const size = 100
	a := edit{off: 10, oldLen: 0, lit: []byte{0xA1}}
	b := edit{off: 10, oldLen: 0, lit: []byte{0xB2}}
	segs, err := assemble([]edit{a, b}, size)
	if err != nil {
		t.Fatalf("assemble errored: %v", err)
	}
	ai, bi := -1, -1
	for i, s := range segs {
		switch {
		case bytes.Equal(s.Literal, a.lit):
			ai = i
		case bytes.Equal(s.Literal, b.lit):
			bi = i
		}
	}
	if ai < 0 || bi < 0 || ai > bi {
		t.Errorf("zero-width inserts not emitted in input order: a at %d, b at %d; segs=%v", ai, bi, segs)
	}
}

// segmentsEqual compares two segment lists field-by-field (Literal bytes, Off, Len).
func segmentsEqual(a, b []bits.Segment) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !bytes.Equal(a[i].Literal, b[i].Literal) || a[i].Off != b[i].Off || a[i].Len != b[i].Len {
			return false
		}
	}
	return true
}

// A source offset moves by the summed length change of every edit that ends at or before it, an
// insertion at it included; one inside bytes an edit replaces or removes goes to where they start, and
// one inside a same-length patch keeps its place among them.
func TestShiftsSumTheEditsBeforeAnOffset(t *testing.T) {
	edits := []edit{
		{off: 40, oldLen: 4, lit: make([]byte, 4)}, // a same-length patch
		{off: 10, oldLen: 0, lit: make([]byte, 7)}, // an insert
		{off: 10, oldLen: 6},                       // and a delete at the same offset
		{off: 25, oldLen: 2, lit: make([]byte, 9)}, // a grow
	}
	sh := newShifts(edits)
	for pos, want := range map[int64]int64{0: 0, 10: 7, 11: 6, 25: 1, 26: 0, 40: 8, 41: 8, 1 << 40: 8} {
		if got := sh.at(pos); got != want {
			t.Errorf("offset %d moves by %d, want %d", pos, got, want)
		}
	}
	if got := newShifts(nil).at(5); got != 0 {
		t.Errorf("no edits move offset 5 by %d", got)
	}
}

// Region edits inside a moov whose lengths cancel still move what lies between them, so the tables are
// patched though the moov keeps its size: an offset behind a grow and ahead of an equal shrink moves
// by the grow, and one behind both stays.
func TestCloseMoovPatchesEditsThatCancelOut(t *testing.T) {
	stco := offsetTable{offset: 400, headerLen: 8, name: atomName("stco"), entries: []uint64{200, 360}}
	moov := atomRef{name: atomName("moov"), offset: 28, headerLen: 8, size: 600}
	d := &doc{moov: &moov, topLevel: []atomRef{moov}, size: moov.end(), offTables: []offsetTable{stco}}
	out, delta, _, err := closeMoov(d, []edit{{off: 100, lit: make([]byte, 10)}, {off: 300, oldLen: 10}})
	if err != nil || delta != 0 {
		t.Fatalf("closeMoov: delta %d, %v", delta, err)
	}
	want := binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint32(nil, 210), 360)
	if !slices.ContainsFunc(out, func(e edit) bool { return e.off == entrySpan(stco)[0] && bytes.Equal(e.lit, want) }) {
		t.Errorf("edits %+v, want the stco patched to 210 and 360", out)
	}
}

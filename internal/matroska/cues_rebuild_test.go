package matroska

import (
	"bytes"
	"context"
	"os"
	"runtime"
	"runtime/debug"
	"runtime/metrics"
	"slices"
	"testing"
	"time"

	"github.com/colespringer/waxlabel/internal/bits"
	"github.com/colespringer/waxlabel/internal/core"
)

// Cue child IDs used to build narrow-slot Cues fixtures.
const (
	idCueTime   = 0xB3
	idCueTrack  = 0xF7
	idCueRelPos = 0xF0
)

// cueTrackPosBytes builds one CueTrackPositions with CueTrack before the position and
// CueRelativePosition after it, so rebuild tests verify pre/post children survive in
// order.
func cueTrackPosBytes(track int, pos uint64, width int) []byte {
	body := encElement(idCueTrack, uintData(uint64(track)))
	body = append(body, encElement(idCueClusterPos, uintDataWidth(pos, width))...)
	body = append(body, uintElement(idCueRelPos, 7)...)
	return encElement(idCueTrackPos, body)
}

// cuePointBytes builds one CuePoint: a CueTime (its "prefix") then its tracks.
func cuePointBytes(timeVal uint64, tracks ...[]byte) []byte {
	body := uintElement(idCueTime, timeVal)
	for _, tr := range tracks {
		body = append(body, tr...)
	}
	return encElement(idCuePoint, body)
}

// cuesBytes assembles a Cues element from CuePoints, optionally CRC-guarded.
func cuesBytes(crc bool, points ...[]byte) []byte {
	return masterElement(idCues, bytes.Join(points, nil), crc)
}

func cat(parts ...[]byte) []byte { return bytes.Join(parts, nil) }

func parseCues(t *testing.T, raw []byte) *cuesIndex {
	t.Helper()
	ci := cuesFromRaw(raw, 64, maxElement)
	if ci == nil {
		t.Fatal("cuesFromRaw returned nil")
	}
	return ci
}

// emitCues gives ci's bytes with its clusters moved, as a layout pass of a write does.
func emitCues(ci *cuesIndex, moved map[int64]int64) (out []byte, rebuilt, ok bool) {
	out, _, rebuilt, ok = buildShiftIndexes(&writeBase{cues: ci}, -1, 0)[1].emit(directOffsetMap(moved), 0, 0)
	return out, rebuilt, ok
}

// collectCueUint returns, in document order, the values of every element with id
// want within a Cues byte slice (descending CuePoint/CueTrackPositions).
func collectCueUint(t *testing.T, cues []byte, want uint64) []uint64 {
	t.Helper()
	rs := core.BytesSource(cues)
	var out []uint64
	var walk func(s, e int64)
	walk = func(s, e int64) {
		_ = eachChild(rs, s, e, bits.NewDepth(64), maxElement, func(c element) error {
			if c.id == want {
				v, _ := readUint(rs, c, maxElement)
				out = append(out, v)
			}
			switch c.id {
			case idCues, idCuePoint, idCueTrackPos:
				walk(c.dataStart, c.dataEnd)
			}
			return nil
		})
	}
	walk(0, int64(len(cues)))
	return out
}

// countCueElem counts elements with id want within a Cues byte slice (descending
// CuePoint/CueTrackPositions).
func countCueElem(t *testing.T, cues []byte, want uint64) int {
	t.Helper()
	rs := core.BytesSource(cues)
	n := 0
	var walk func(s, e int64)
	walk = func(s, e int64) {
		_ = eachChild(rs, s, e, bits.NewDepth(64), maxElement, func(c element) error {
			if c.id == want {
				n++
			}
			switch c.id {
			case idCues, idCuePoint, idCueTrackPos:
				walk(c.dataStart, c.dataEnd)
			}
			return nil
		})
	}
	walk(0, int64(len(cues)))
	return n
}

// TestRebuildCuesToleratesVoid covers legal EBML padding at the Cues, CuePoint, and
// CueTrackPositions levels.
func TestRebuildCuesToleratesVoid(t *testing.T) {
	void := encElement(idVoid, make([]byte, 8))
	tp := encElement(idCueTrackPos, cat(
		encElement(idCueTrack, uintData(1)),
		void, // padding between CueTrack and the position
		encElement(idCueClusterPos, uintDataWidth(872, 2)),
		uintElement(idCueRelPos, 7),
	))
	point := encElement(idCuePoint, cat(uintElement(idCueTime, 0), tp, void))
	raw := cuesBytes(true, point, void)

	ci := parseCues(t, raw)
	out, _, ok := rebuildCues(ci, directOffsetMap(map[int64]int64{872: 70000}), 0, 0)
	if !ok {
		t.Fatal("rebuildCues refused a Void-padded Cues")
	}
	if got := collectCueUint(t, out, idCueClusterPos); !slices.Equal(got, []uint64{70000}) {
		t.Errorf("positions = %v, want [70000]", got)
	}
	if n := countCueElem(t, out, idVoid); n != 0 {
		t.Errorf("rebuilt Cues still carries %d Void element(s); padding should be dropped", n)
	}
	// The meaningful pre/post children survive the rebuild.
	if got := collectCueUint(t, out, idCueTrack); !slices.Equal(got, []uint64{1}) {
		t.Errorf("CueTrack = %v, want [1]", got)
	}
	if got := collectCueUint(t, out, idCueRelPos); !slices.Equal(got, []uint64{7}) {
		t.Errorf("CueRelativePosition = %v, want [7]", got)
	}
}

// TestRebuildCuesRefusesWhatItCannotReproduce: beside a cue point that rebuilds, each shape a render
// would drop, move or double is refused, by a layout pass too.
func TestRebuildCuesRefusesWhatItCannotReproduce(t *testing.T) {
	position := encElement(idCueClusterPos, uintDataWidth(872, 2))
	crc := []byte{idCRC32 & 0xFF, 0x84, 0, 0, 0, 0}
	for name, bad := range map[string][]byte{
		"a child of the Cues that is no CuePoint": uintElement(idCueTime, 1),
		"a CRC-32 behind a CuePoint":              crc,
		"a CRC-32 behind a CueTime":               encElement(idCuePoint, cat(uintElement(idCueTime, 1), crc, cueTrackPosBytes(1, 872, 2))),
		"a CuePoint with no CueTrackPositions":    cuePointBytes(1),
		"a child behind a CueTrackPositions":      encElement(idCuePoint, cat(cueTrackPosBytes(1, 872, 2), uintElement(idCueTime, 1))),
		"a CueTrackPositions with no position":    cuePointBytes(1, encElement(idCueTrackPos, uintElement(idCueTrack, 1))),
		"a CueTrackPositions with two":            cuePointBytes(1, encElement(idCueTrackPos, cat(position, position))),
	} {
		ci := parseCues(t, cuesBytes(false, cuePointBytes(0, cueTrackPosBytes(1, 872, 2)), bad))
		moved := map[int64]int64{872: 70000} // past its two bytes, so no patch in place
		if out, _, ok := rebuildCues(ci, directOffsetMap(moved), 0, 0); ok {
			t.Errorf("%s: rebuilt as % x", name, out)
		}
		if _, _, ok := emitCues(ci, moved); ok {
			t.Errorf("%s: written", name)
		}
	}
}

// TestRebuildCuesInPlace: with every cluster where it was, Cues of minimal width come out as they
// were, each child in its place.
func TestRebuildCuesInPlace(t *testing.T) {
	for _, crc := range []bool{true, false} {
		raw := cuesBytes(crc,
			cuePointBytes(0, cueTrackPosBytes(1, 872, 2), cueTrackPosBytes(2, 900, 2)),
			cuePointBytes(1000, cueTrackPosBytes(1, 5000, 2)))
		out, _, ok := rebuildCues(parseCues(t, raw), directOffsetMap(map[int64]int64{872: 872, 900: 900, 5000: 5000}), 0, 0)
		if !ok || !bytes.Equal(out, raw) {
			t.Errorf("crc %v: ok %v, rebuilt\n% x\nwant\n% x", crc, ok, out, raw)
		}
	}
}

// TestRebuildCuesMultiTrack rebuilds a single CuePoint carrying two CueTrackPositions.
func TestRebuildCuesMultiTrack(t *testing.T) {
	raw := cuesBytes(true, cuePointBytes(0,
		cueTrackPosBytes(1, 872, 2),
		cueTrackPosBytes(2, 900, 2)))
	ci := parseCues(t, raw)
	out, _, ok := rebuildCues(ci, directOffsetMap(map[int64]int64{872: 70000, 900: 80000}), 0, 0)
	if !ok {
		t.Fatal("rebuildCues failed")
	}
	if got := collectCueUint(t, out, idCueClusterPos); !slices.Equal(got, []uint64{70000, 80000}) {
		t.Errorf("positions = %v, want [70000 80000]", got)
	}
	if got := collectCueUint(t, out, idCueTrack); !slices.Equal(got, []uint64{1, 2}) {
		t.Errorf("CueTrack (pre) = %v, want [1 2]", got)
	}
	if got := collectCueUint(t, out, idCueRelPos); !slices.Equal(got, []uint64{7, 7}) {
		t.Errorf("CueRelativePosition (post) = %v, want [7 7]", got)
	}
	if points, tracks := countCueElem(t, out, idCuePoint), countCueElem(t, out, idCueTrackPos); points != 1 || tracks != 2 {
		t.Errorf("rebuilt: %d CuePoints and %d CueTrackPositions, want 1 and 2", points, tracks)
	}
}

// TestRebuildCuesMultiCluster rebuilds several CuePoints, asserting every position
// is repointed rather than only the first and each CueTime prefix survives.
func TestRebuildCuesMultiCluster(t *testing.T) {
	raw := cuesBytes(true,
		cuePointBytes(0, cueTrackPosBytes(1, 872, 2)),
		cuePointBytes(1000, cueTrackPosBytes(1, 5000, 2)))
	ci := parseCues(t, raw)
	out, _, ok := rebuildCues(ci, directOffsetMap(map[int64]int64{872: 70000, 5000: 130000}), 0, 0)
	if !ok {
		t.Fatal("rebuildCues failed")
	}
	if got := collectCueUint(t, out, idCueClusterPos); !slices.Equal(got, []uint64{70000, 130000}) {
		t.Errorf("positions = %v, want [70000 130000]", got)
	}
	if got := collectCueUint(t, out, idCueTime); !slices.Equal(got, []uint64{0, 1000}) {
		t.Errorf("CueTime (prefix) = %v, want [0 1000]", got)
	}
}

// TestRebuildCuesDroppedTarget verifies that a CueTrackPositions whose target is absent
// from oldToNew is omitted, and that a CuePoint with no remaining tracks disappears
// while the surviving entries still rebuild.
func TestRebuildCuesDroppedTarget(t *testing.T) {
	raw := cuesBytes(false,
		cuePointBytes(0, cueTrackPosBytes(1, 872, 2), cueTrackPosBytes(2, 900, 2)),
		cuePointBytes(1000, cueTrackPosBytes(1, 5000, 2)))
	ci := parseCues(t, raw)

	// Keep only cluster 872: track 900 (one track of point 1) and all of point 2 drop.
	out, _, ok := rebuildCues(ci, directOffsetMap(map[int64]int64{872: 70000}), 0, 0)
	if !ok {
		t.Fatal("rebuildCues failed (a partial survivor should still succeed)")
	}
	if got := collectCueUint(t, out, idCueClusterPos); !slices.Equal(got, []uint64{70000}) {
		t.Errorf("positions = %v, want [70000] (dropped targets omitted)", got)
	}
	if points, tracks := countCueElem(t, out, idCuePoint), countCueElem(t, out, idCueTrackPos); points != 1 || tracks != 1 {
		t.Errorf("rebuilt: %d CuePoints and %d CueTrackPositions, want the one with one surviving track", points, tracks)
	}
}

// TestRebuildCuesEmptyRefused: when every target is dropped the result would be an
// empty (invalid) Cues, which is refused so the caller surfaces overflowErr.
func TestRebuildCuesEmptyRefused(t *testing.T) {
	ci := parseCues(t, cuesBytes(true, cuePointBytes(0, cueTrackPosBytes(1, 872, 2))))
	if _, _, ok := rebuildCues(ci, directOffsetMap(map[int64]int64{}), 0, 0); ok {
		t.Error("rebuildCues should refuse to emit an empty Cues")
	}
}

// TestRebuildCuesCRCPresence: the rebuilt Cues carries a CRC iff the source did
// (mkvmerge writes one; the WebM fixtures do not).
func TestRebuildCuesCRCPresence(t *testing.T) {
	for _, crc := range []bool{true, false} {
		ci := parseCues(t, cuesBytes(crc, cuePointBytes(0, cueTrackPosBytes(1, 872, 2))))
		out, _, ok := rebuildCues(ci, directOffsetMap(map[int64]int64{872: 70000}), 0, 0)
		if !ok {
			t.Fatalf("rebuild (crc=%v) failed", crc)
		}
		if got := parseCues(t, out).crc != nil; got != crc {
			t.Errorf("crc=%v: rebuilt CRC presence = %v", crc, got)
		}
	}
}

// TestCuesCaptureDepthTruncated verifies that a depth-limited walk refuses a rebuild and a patch
// rather than leave a position it did not reach.
func TestCuesCaptureDepthTruncated(t *testing.T) {
	raw := cuesBytes(true, cuePointBytes(0, cueTrackPosBytes(1, 872, 2)))
	// A budget too small to reach CueClusterPosition (Cues > CuePoint > CueTrackPositions).
	ci := cuesFromRaw(raw, 2, maxElement)
	if ci == nil {
		t.Fatal("cuesFromRaw returned nil")
	}
	if _, _, ok := rebuildCues(ci, directOffsetMap(map[int64]int64{872: 70000}), 0, 0); ok {
		t.Error("rebuildCues should refuse a depth-truncated capture")
	}
	if out, _, ok := emitCues(ci, map[int64]int64{872: 900}); ok {
		t.Errorf("emit wrote Cues whose position the depth bound kept out of reach: % x", out)
	}
}

// TestShiftConvergence drives resolveShiftLayout with a cover large enough to push the
// single cluster past the 2-byte boundary, forcing both Cues and SeekHead rebuilds.
func TestShiftConvergence(t *testing.T) {
	src, err := os.ReadFile("../../testdata/sample.mka")
	if err != nil {
		t.Fatal(err)
	}
	base, err := parse(context.Background(), core.BytesSource(src), core.DefaultParseOptions())
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	edited := base.Clone()
	edited.Pictures = []core.Picture{{Type: core.PicFrontCover, MIME: "image/png", Data: bytes.Repeat([]byte{0xAB}, 200000)}}

	d := edited.Native.(*doc)
	ch := detectChanges(base, edited)
	if !ch.pictures {
		t.Fatal("setup: picture change not detected")
	}
	ed := computeEditDecisions(d.groups, albumGroupIndex(d.groups), base, edited)
	r, err := renderChanged(d, base, edited, ch, ed)
	if err != nil {
		t.Fatalf("renderChanged: %v", err)
	}
	items, seekIdx, cuesIdx := buildShiftItems(d.wb, ch, r)
	if seekIdx < 0 || cuesIdx < 0 {
		t.Fatalf("expected both SeekHead and Cues present (seekIdx=%d cuesIdx=%d)", seekIdx, cuesIdx)
	}

	lay, iters, ok := resolveShiftLayout(d.wb, items, seekIdx, cuesIdx)
	if !ok {
		t.Fatal("resolveShiftLayout did not converge")
	}
	if iters < 2 {
		t.Errorf("iters = %d, expected >=2 (the cover should force a rebuild, not only an in-place patch)", iters)
	}
	if iters > 4 {
		t.Errorf("iters = %d, expected the fixpoint to settle in <=4", iters)
	}
	if lay.size <= int64(len(src)) {
		t.Errorf("layout size %d did not grow past original %d", lay.size, len(src))
	}
}

// synthLargeCues builds a Cues with n CuePoints, each with one CueTrackPositions
// and a 4-byte CueClusterPosition. At this size, per-CuePoint cost dominates.
func synthLargeCues(n int) []byte {
	points := make([][]byte, n)
	for i := range points {
		points[i] = cuePointBytes(uint64(i), cueTrackPosBytes(1, uint64(i)*100+1, 4))
	}
	return cuesBytes(true, points...)
}

// BenchmarkPatchCues measures one layout pass over a large Cues.
func BenchmarkPatchCues(b *testing.B) {
	ci := cuesFromRaw(synthLargeCues(20000), 64, maxElement)
	om := offsetMap{runs: []clusterRun{{start: 0, end: 1 << 30, shift: 100}}}
	b.ReportAllocs()
	for b.Loop() {
		if _, ok := patchCues(ci, om, 0, 0); !ok {
			b.Fatal("patchCues refused")
		}
	}
}

// TestCuesParseAllocBudget keeps the parse from walking the Cues, which costs several allocations a
// CuePoint.
func TestCuesParseAllocBudget(t *testing.T) {
	const n = 4000
	raw := synthLargeCues(n)
	avg := testing.AllocsPerRun(3, func() {
		if cuesFromRaw(raw, 64, maxElement) == nil {
			t.Fatal("cuesFromRaw returned nil")
		}
	})
	if avg > n {
		t.Errorf("parse allocs/run = %.0f for %d CuePoints, want at most one each (are they walked?)", avg, n)
	}
}

// peakHeap is the most heap fn holds at once over what was held before it, as a sampler sees it.
func peakHeap(fn func()) int64 {
	defer debug.SetGCPercent(debug.SetGCPercent(20))
	runtime.GC()
	heap := func() int64 {
		m := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}
		metrics.Read(m)
		return int64(m[0].Value.Uint64())
	}
	base, peak := heap(), int64(0)
	done, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			peak = max(peak, heap()-base)
			select {
			case <-done:
				return
			case <-time.After(time.Millisecond):
			}
		}
	}()
	fn()
	close(done)
	<-stopped
	return peak
}

// A rebuild takes memory by the Cues' bytes, not by how many cue points those hold: of the smallest,
// seven bytes each, a tree took some 40 times their size, 10 GB for Cues at the allocation limit.
func TestRebuildCuesMemoryIsBounded(t *testing.T) {
	point := encElement(idCuePoint, encElement(idCueTrackPos, uintElement(idCueClusterPos, 1)))
	const n = 300_000
	raw := cuesBytes(false, bytes.Repeat(point, n))
	ci := parseCues(t, raw)
	var out []byte
	peak := peakHeap(func() {
		var ok bool
		if out, _, ok = rebuildCues(ci, directOffsetMap(map[int64]int64{1: 70000}), 0, 0); !ok {
			t.Fatal("rebuildCues refused")
		}
	})
	if want := bytes.Repeat(encElement(idCuePoint, encElement(idCueTrackPos, uintElement(idCueClusterPos, 70000))), n); !bytes.HasSuffix(out, want) {
		t.Errorf("the rebuilt Cues are %d bytes, want the %d of every cue point repointed", len(out), len(want))
	}
	if most := 12 * int64(len(raw)); peak > most {
		t.Errorf("%d KiB held to rebuild %d KiB of Cues, want at most %d", peak>>10, len(raw)>>10, most>>10)
	}
}

// validateNestedCRCs checks every CRC-32 leading a Cues, CuePoint, CueTrackPositions,
// SeekHead, or Seek element in raw and returns how many it checked. Nested CRCs are
// valid there, and the in-place patch paths recompute only the master CRC, so a
// nested CRC must force a rebuild.
func validateNestedCRCs(t *testing.T, raw []byte) int {
	t.Helper()
	rs := core.BytesSource(raw)
	checked := 0
	var walk func(start, end int64)
	walk = func(start, end int64) {
		_ = eachChild(rs, start, end, bits.NewDepth(64), maxElement, func(c element) error {
			switch c.id {
			case idCues, idCuePoint, idCueTrackPos, idSeekHead, idSeek:
				if first, ok, _ := readElement(rs, c.dataStart, c.dataEnd, maxElement); ok &&
					first.id == idCRC32 && first.dataEnd-first.dataStart == 4 {
					stored, _ := bits.ReadSlice(rs, first.start, first.dataEnd-first.start, maxElement)
					content, _ := bits.ReadSlice(rs, first.dataEnd, c.dataEnd-first.dataEnd, maxElement)
					// Compare against the production encoder's rendering so the test's notion of
					// a correct CRC element cannot drift from the write path.
					if want := crcElement(content); !bytes.Equal(stored, want) {
						t.Errorf("stale CRC on element %#x: stored % x, want % x", c.id, stored, want)
					}
					checked++
				}
				walk(c.dataStart, c.dataEnd)
			}
			return nil
		})
	}
	walk(0, int64(len(raw)))
	return checked
}

// TestNestedCuesCRCForcesRebuild checks that a leading CRC on CuePoint or CueTrackPositions
// rebuilds the Cues, every CRC recomputed, while a Cues master CRC alone is patched in place.
func TestNestedCuesCRCForcesRebuild(t *testing.T) {
	tpCRC := encElement(idCueTrackPos, withCRC(cat(
		encElement(idCueTrack, uintData(1)),
		encElement(idCueClusterPos, uintDataWidth(872, 2)),
	)))
	for _, tc := range []struct {
		name    string
		point   []byte
		rebuilt bool
		crcs    int
	}{
		{"CuePoint", encElement(idCuePoint, withCRC(cat(uintElement(idCueTime, 0), cueTrackPosBytes(1, 872, 2)))), true, 2},
		{"CueTrackPositions", encElement(idCuePoint, cat(uintElement(idCueTime, 0), tpCRC)), true, 2},
		{"Cues alone", cuePointBytes(0, cueTrackPosBytes(1, 872, 2)), false, 1},
	} {
		out, rebuilt, ok := emitCues(parseCues(t, cuesBytes(true, tc.point)), map[int64]int64{872: 900})
		if !ok || rebuilt != tc.rebuilt {
			t.Errorf("%s: rebuilt=%v ok=%v, want rebuilt=%v", tc.name, rebuilt, ok, tc.rebuilt)
			continue
		}
		if got := collectCueUint(t, out, idCueClusterPos); !slices.Equal(got, []uint64{900}) {
			t.Errorf("%s: positions = %v, want [900]", tc.name, got)
		}
		if n := validateNestedCRCs(t, out); n != tc.crcs {
			t.Errorf("%s: validated %d CRCs, want %d", tc.name, n, tc.crcs)
		}
	}
}

// TestSeekFromRawDetectsNestedCRC checks that a per-Seek leading CRC sets
// hasNestedCRC, while a SeekHead master CRC alone does not.
func TestSeekFromRawDetectsNestedCRC(t *testing.T) {
	seekCRC := encElement(idSeek, withCRC(cat(
		encElement(idSeekID, idBytes(idCues)),
		encElement(idSeekPosition, uintDataWidth(100, 8)),
	)))
	if sh := seekFromRaw(masterElement(idSeekHead, seekCRC, true), 0, bits.NewDepth(64), maxElement); sh == nil || !sh.hasNestedCRC {
		t.Fatalf("a per-Seek leading CRC was not detected as nested: %+v", sh)
	}
	plain := seekFromRaw(masterElement(idSeekHead, cat(seekFor(idCues, 100), seekFor(idTags, 200)), true), 0, bits.NewDepth(64), maxElement)
	if plain == nil || plain.hasNestedCRC {
		t.Error("a master-only SeekHead CRC was wrongly flagged nested")
	}
}

// TestBuildShiftIndexesForcesRebuildOnNestedCRC checks that the parse-time
// hasNestedCRC flag of a SeekHead latches shiftIndex.force, sending emit to rebuild.
func TestBuildShiftIndexesForcesRebuildOnNestedCRC(t *testing.T) {
	shNested := seekFromRaw(masterElement(idSeekHead, encElement(idSeek, withCRC(cat(
		encElement(idSeekID, idBytes(idCues)),
		encElement(idSeekPosition, uintDataWidth(100, 8))))), true), 0, bits.NewDepth(64), maxElement)
	if !buildShiftIndexes(&writeBase{seek: shNested}, 0, -1)[0].force {
		t.Error("a nested-CRC SeekHead should force rebuild")
	}
}

// TestRebuildCuesRecomputesNestedCRCs covers a Cues master CRC with nested CuePoint and
// CueTrackPositions CRCs. A forced rebuild should repoint the cluster and recompute
// every CRC element.
func TestRebuildCuesRecomputesNestedCRCs(t *testing.T) {
	tp := encElement(idCueTrackPos, withCRC(cat(
		encElement(idCueTrack, uintData(1)),
		encElement(idCueClusterPos, uintDataWidth(872, 2)),
		uintElement(idCueRelPos, 7),
	)))
	raw := cuesBytes(true, encElement(idCuePoint, withCRC(cat(uintElement(idCueTime, 0), tp))))
	if n := validateNestedCRCs(t, raw); n != 3 {
		t.Fatalf("source validated %d CRCs, want 3 (Cues, CuePoint, CueTrackPositions)", n)
	}

	out, _, ok := rebuildCues(parseCues(t, raw), directOffsetMap(map[int64]int64{872: 70000}), 0, 0)
	if !ok {
		t.Fatal("rebuildCues refused a nested-CRC Cues")
	}
	if got := collectCueUint(t, out, idCueClusterPos); !slices.Equal(got, []uint64{70000}) {
		t.Errorf("position = %v, want [70000]", got)
	}
	if n := validateNestedCRCs(t, out); n != 3 {
		t.Errorf("rebuilt validated %d CRCs, want 3 (master + both nested, all recomputed)", n)
	}
}

// TestRebuildCuesNestedCRCIdempotent checks that a rebuilt Cues keeps its nested CRCs, so the next
// edit rebuilds again instead of using the in-place path.
func TestRebuildCuesNestedCRCIdempotent(t *testing.T) {
	raw := cuesBytes(true, encElement(idCuePoint, withCRC(cat(uintElement(idCueTime, 0), cueTrackPosBytes(1, 872, 2)))))
	out1, _, ok := rebuildCues(parseCues(t, raw), directOffsetMap(map[int64]int64{872: 70000}), 0, 0)
	if !ok {
		t.Fatal("first rebuild failed")
	}
	out2, rebuilt, ok := emitCues(parseCues(t, out1), map[int64]int64{70000: 70000})
	if !ok || !rebuilt {
		t.Fatalf("second edit: rebuilt=%v ok=%v, want a rebuild", rebuilt, ok)
	}
	if !bytes.Equal(out1, out2) {
		t.Error("rebuild is not idempotent on a nested-CRC Cues")
	}
	if n := validateNestedCRCs(t, out2); n != 2 {
		t.Errorf("re-rebuilt validated %d CRCs, want 2 (Cues master + nested CuePoint)", n)
	}
}

// TestRebuildCuesNestedCRCUnrebuildableRefused checks that a nested CRC on an
// unrebuildable Cues tree forces rebuild, and that emit returns ok=false instead of
// writing an in-place result with stale nested CRCs.
func TestRebuildCuesNestedCRCUnrebuildableRefused(t *testing.T) {
	badPoint := encElement(idCuePoint, withCRC(uintElement(idCueTime, 0))) // no CueTrackPositions
	raw := cuesBytes(true, badPoint, cuePointBytes(1000, cueTrackPosBytes(1, 872, 2)))
	if _, _, ok := emitCues(parseCues(t, raw), map[int64]int64{872: 900}); ok {
		t.Error("an emit of an unrebuildable nested-CRC Cues must refuse (ok=false), not write stale")
	}
}

// TestRebuildSeekHeadDropsPerSeekCRC checks that SeekHead rebuild re-encodes each Seek
// without an optional per-Seek CRC, preserves the entry, and recomputes the master CRC.
func TestRebuildSeekHeadDropsPerSeekCRC(t *testing.T) {
	seekCRC := encElement(idSeek, withCRC(cat(
		encElement(idSeekID, idBytes(idCues)),
		encElement(idSeekPosition, uintDataWidth(200, 8)),
	)))
	sh := seekFromRaw(masterElement(idSeekHead, seekCRC, true), 0, bits.NewDepth(64), maxElement)
	if sh == nil || !sh.hasNestedCRC {
		t.Fatalf("per-Seek CRC not detected: %+v", sh)
	}
	out, _, ok := rebuildSeekHead(sh, directOffsetMap(map[int64]int64{200: 200}), 0, 0)
	if !ok {
		t.Fatal("rebuildSeekHead failed")
	}
	sh2 := seekFromRaw(out, 0, bits.NewDepth(64), maxElement)
	if sh2 == nil {
		t.Fatal("re-parse of rebuilt SeekHead failed")
	}
	if sh2.hasNestedCRC {
		t.Error("the rebuilt SeekHead still carries a per-Seek CRC; it should be dropped")
	}
	if len(sh2.entries) != 1 || sh2.entries[0].target != 200 {
		t.Errorf("rebuilt entry = %+v, want one targeting 200", sh2.entries)
	}
	if n := validateNestedCRCs(t, out); n != 1 {
		t.Errorf("rebuilt validated %d CRCs, want 1 (the SeekHead master CRC, recomputed)", n)
	}
}

// TestPatchSeekAbsorbFallsBackOnNestedCRC checks that the absorb fast path refuses a
// SeekHead with a nested per-Seek CRC, while a plain SeekHead still patches in place.
func TestPatchSeekAbsorbFallsBackOnNestedCRC(t *testing.T) {
	nested := seekFromRaw(masterElement(idSeekHead, encElement(idSeek, withCRC(cat(
		encElement(idSeekID, idBytes(idCues)),
		encElement(idSeekPosition, uintDataWidth(200, 8))))), true), 0, bits.NewDepth(64), maxElement)
	if nested == nil || !nested.hasNestedCRC {
		t.Fatal("per-Seek CRC not detected")
	}
	if _, ok := patchSeekAbsorb(nested, 0, map[int64]int64{}, map[int64]bool{}); ok {
		t.Error("patchSeekAbsorb should fall back (ok=false) when the SeekHead has a nested per-Seek CRC")
	}
	plain := seekFromRaw(masterElement(idSeekHead, seekFor(idCues, 200), true), 0, bits.NewDepth(64), maxElement)
	if plain == nil {
		t.Fatal("plain SeekHead parse failed")
	}
	if _, ok := patchSeekAbsorb(plain, 0, map[int64]int64{}, map[int64]bool{}); !ok {
		t.Error("patchSeekAbsorb should still succeed in place for a plain SeekHead")
	}
}

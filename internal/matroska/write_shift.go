package matroska

import (
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"

	"github.com/colespringer/waxlabel/internal/bits"
	"github.com/colespringer/waxlabel/internal/core"
	"github.com/colespringer/waxlabel/waxerr"
)

// offsetMap resolves an original absolute file offset to its new absolute offset in the
// shifted output.
type offsetMap struct {
	direct map[int64]int64
	runs   []clusterRun
}

// clusterRun is one coalesced cluster run's original [start, end) extent and the byte
// shift applied to it in the output. Runs are appended in file order and never overlap,
// which lets lookup use binary search.
type clusterRun struct {
	start, end int64
	shift      int64
}

// lookup returns the new absolute offset for an original absolute offset, and whether
// it was found.
func (m offsetMap) lookup(abs int64) (int64, bool) {
	if v, ok := m.direct[abs]; ok {
		return v, true
	}
	// The last run whose start is <= abs is the only one that can contain it.
	i := sort.Search(len(m.runs), func(i int) bool { return m.runs[i].start > abs }) - 1
	if i >= 0 && abs < m.runs[i].end {
		return abs + m.runs[i].shift, true
	}
	return 0, false
}

// directOffsetMap wraps an original-to-new map as an offsetMap with no cluster runs.
// Tests use it to drive the index rewrites; computeShiftLayout builds runs.
func directOffsetMap(m map[int64]int64) offsetMap {
	return offsetMap{direct: m}
}

// planShift is the fallback when absorption does not apply (no reserved Void, or the
// edited header does not fit one).
func planShift(d *doc, base, edited *core.Media, ch changes, ed *editDecisions, report core.WriteReport) (*core.WritePlan, error) {
	wb := d.wb
	r, err := renderChanged(d, base, edited, ch, ed)
	if err != nil {
		return nil, err
	}

	items, seekIdx, cuesIdx := buildShiftItems(wb, ch, r)

	lay, _, ok := resolveShiftLayout(wb, items, seekIdx, cuesIdx)
	if !ok {
		return nil, overflowErr()
	}

	report.BytesAfter = lay.size
	report.Operations = shiftOps(ch, len(edited.Pictures), lay.delta)
	result := buildResult(d, edited, r, ch, lay)
	return &core.WritePlan{Segments: lay.segs, NoOp: false, Report: report, Result: result}, nil
}

// shiftIndex wraps one segment-relative index, either SeekHead or Cues.
type shiftIndex struct {
	itemIdx int // its outItem index; <0 if the index is absent
	// patch repoints every position where it stands, at its own width; ok is false where it cannot.
	patch   func(om offsetMap, inSeg, outSeg int64) ([]byte, bool)
	rebuild func(om offsetMap, inSeg, outSeg int64) ([]byte, int64, bool)
	force   bool // monotone latch: once a rebuild was needed, stays set
}

// emit returns the index bytes for the current layout iteration. It patches in place
// while possible; after force is set, or where that fails, it calls rebuild.
func (ix *shiftIndex) emit(om offsetMap, inSeg, outSeg int64) (out []byte, n int64, rebuilt, ok bool) {
	if ix.itemIdx < 0 {
		return nil, 0, false, true
	}
	if !ix.force {
		if patched, ok := ix.patch(om, inSeg, outSeg); ok {
			return patched, int64(len(patched)), false, true
		}
	}
	out, n, ok = ix.rebuild(om, inSeg, outSeg)
	return out, n, true, ok
}

// buildShiftIndexes prepares SeekHead and Cues indexes for the layout fixpoint. The
// closures keep state local to this write attempt and do not mutate the shared
// writeBase.
func buildShiftIndexes(wb *writeBase, seekIdx, cuesIdx int) []*shiftIndex {
	seek := &shiftIndex{itemIdx: seekIdx}
	if seekIdx >= 0 {
		sh := wb.seek
		seek.patch = func(om offsetMap, inSeg, outSeg int64) ([]byte, bool) {
			return patchSeekHead(sh, om, inSeg, outSeg)
		}
		seek.rebuild = func(om offsetMap, inSeg, outSeg int64) ([]byte, int64, bool) {
			return rebuildSeekHead(sh, om, inSeg, outSeg)
		}
		// A nested per-Seek CRC cannot be patched in place, since only the master
		// CRC is recomputed. RebuildSeekHead re-encodes each Seek without one.
		seek.force = sh.hasNestedCRC
	}

	cues := &shiftIndex{itemIdx: cuesIdx}
	if cuesIdx >= 0 {
		ci := wb.cues
		cues.patch = func(om offsetMap, inSeg, outSeg int64) ([]byte, bool) {
			return patchCues(ci, om, inSeg, outSeg)
		}
		cues.rebuild = func(om offsetMap, inSeg, outSeg int64) ([]byte, int64, bool) {
			return rebuildCues(ci, om, inSeg, outSeg)
		}
	}

	return []*shiftIndex{seek, cues}
}

// resolveShiftLayout runs the bounded layout fixpoint that places the shifted children
// and repoints the moved positions.
func resolveShiftLayout(wb *writeBase, items []outItem, seekIdx, cuesIdx int) (lay layout, iters int, ok bool) {
	indexes := buildShiftIndexes(wb, seekIdx, cuesIdx)
	for iters = 1; iters <= 8; iters++ {
		segLead, outSegStart, om, bodyLen := computeShiftLayout(wb, items)

		resized := false
		for _, ix := range indexes {
			b, n, rebuilt, iok := ix.emit(om, wb.segDataStart, outSegStart)
			if !iok {
				return layout{}, iters, false
			}
			ix.force = ix.force || rebuilt
			if installIndex(items, ix.itemIdx, b, n) {
				resized = true
			}
			// A Segment that declares bytes it lacks is sized by whether its last child was
			// rendered anew, so such a rebuild lays out again.
			if ix.itemIdx >= 0 && items[ix.itemIdx].whole != rebuilt {
				before := segShort(wb, items)
				items[ix.itemIdx].whole = rebuilt
				resized = resized || segShort(wb, items) != before
			}
		}
		if resized {
			continue // an index size changed: re-lay-out and recompute every position
		}
		return assembleShift(wb, items, segLead, outSegStart, bodyLen), iters, true
	}
	return layout{}, iters, false
}

// installIndex writes a re-encoded index's bytes into its output item and reports
// whether its size changed (which forces another layout pass).
func installIndex(items []outItem, idx int, b []byte, n int64) (resized bool) {
	if idx < 0 {
		return false
	}
	resized = n != items[idx].n
	items[idx].n, items[idx].lit, items[idx].srcOff = n, b, 0
	return resized
}

// buildShiftItems produces the output item list for every top-level child, with
// the changed children substituted and any newly created Tags/Attachments/Chapters
// placed immediately before the cluster tail. It returns the SeekHead and Cues item indices.
func buildShiftItems(wb *writeBase, ch changes, r *rendered) (items []outItem, seekIdx, cuesIdx int) {
	seekIdx, cuesIdx = -1, -1
	insertAt := -1
	tagsPlaced, attachPlaced, chaptersPlaced := false, false, false
	for _, c := range wb.children {
		if insertAt < 0 && c.start >= wb.clusterStart {
			insertAt = len(items)
		}
		switch {
		case c.id == idSeekHead && wb.seek != nil:
			seekIdx = len(items)
			items = append(items, copyItem(c))
		case c.id == idCues && wb.cues != nil:
			cuesIdx = len(items)
			items = append(items, copyItem(c))
		case c.id == idCRC32 && wb.segVoidFromCRC != nil:
			// Substitute the stale Segment-level CRC with the captured length-identical Void.
			items = append(items, litItem(idVoid, wb.segVoidFromCRC, c.start))
		case c.id == idInfo && ch.info:
			items = append(items, litItem(idInfo, r.info, c.start))
		case c.id == idTags && ch.simple:
			if tagsPlaced || r.tags == nil {
				continue // dropped, or a second Tags master (the first carries every group)
			}
			tagsPlaced = true
			items = append(items, litItem(idTags, r.tags, c.start))
		case c.id == idAttachments && ch.pictures:
			if attachPlaced || r.attach == nil {
				continue // dropped, or a second Attachments master
			}
			attachPlaced = true
			items = append(items, litItem(idAttachments, r.attach, c.start))
		case c.id == idChapters && ch.chapters:
			if chaptersPlaced || r.chapters == nil {
				continue // dropped (cleared), or a second Chapters element
			}
			chaptersPlaced = true
			items = append(items, litItem(idChapters, r.chapters, c.start))
		default:
			items = append(items, copyItem(c))
		}
	}
	if insertAt < 0 {
		insertAt = len(items)
	}
	// Newly created top-level elements get origStart -1; they are appended to the output
	// but not added to an existing SeekHead.
	var created []outItem
	if ch.simple && !tagsPlaced && r.tags != nil {
		created = append(created, litItem(idTags, r.tags, -1))
	}
	if ch.pictures && !attachPlaced && r.attach != nil {
		created = append(created, litItem(idAttachments, r.attach, -1))
	}
	if ch.chapters && !chaptersPlaced && r.chapters != nil {
		created = append(created, litItem(idChapters, r.chapters, -1))
	}
	if len(created) > 0 {
		items = insertItems(items, insertAt, created)
		if seekIdx >= insertAt {
			seekIdx += len(created)
		}
		if cuesIdx >= insertAt {
			cuesIdx += len(created)
		}
	}
	return items, seekIdx, cuesIdx
}

// computeShiftLayout recomputes the Segment lead (the recomputed size VINT), the output
// data start, the old-to-new offset map, and the new Segment body length from the
// current item sizes.
func computeShiftLayout(wb *writeBase, items []outItem) (segLead []bits.Segment, outSegStart int64, om offsetMap, bodyLen int64) {
	for _, it := range items {
		bodyLen += it.n
	}
	segLead, outSegStart = segmentLead(wb, bodyLen+segShort(wb, items))
	om = offsetMap{direct: make(map[int64]int64, len(items))}
	off := outSegStart
	for i := range items {
		items[i].outOff = off
		if items[i].origStart >= 0 {
			om.direct[items[i].origStart] = off
			if items[i].id == idCluster {
				om.runs = append(om.runs, clusterRun{start: items[i].origStart, end: items[i].origStart + items[i].n, shift: off - items[i].origStart})
			}
		}
		off += items[i].n
	}
	return segLead, outSegStart, om, bodyLen
}

// rebuildSeekHead re-encodes the SeekHead from its entries with each SeekPosition
// at minimal width and entries to dropped targets omitted. It needs each entry's
// captured SeekID; ok is false if one is missing.
func rebuildSeekHead(sh *seekHead, om offsetMap, inSegStart, outSegStart int64) ([]byte, int64, bool) {
	var content []byte
	for _, e := range sh.entries {
		newOff, ok := om.lookup(inSegStart + int64(e.target))
		if !ok {
			continue // target dropped; omit the stale entry
		}
		if e.idRaw == nil {
			return nil, 0, false
		}
		seek := encElement(idSeekID, e.idRaw)
		seek = append(seek, uintElement(idSeekPosition, uint64(newOff-outSegStart))...)
		content = append(content, encElement(idSeek, seek)...)
	}
	out := masterElement(idSeekHead, content, sh.crc != nil)
	return out, int64(len(out)), true
}

// errCues ends a walk of the Cues that cannot be rewritten as it goes.
var errCues = errors.New("matroska: the Cues cannot be rewritten so")

// cuesRebuild renders captured Cues again as it walks them ([rebuildCues]).
type cuesRebuild struct {
	*cuesIndex
	rs            core.ReaderAtSized // raw
	depth         *bits.Depth
	om            offsetMap
	inSeg, outSeg int64
}

// rebuildCues renders the Cues again with every CueClusterPosition at minimal width, each cue point
// as the walk meets it, as a tree of them takes many times the bytes it is read from. A CRC-32 that
// leads an element is recomputed. Padding goes, as do a CueTrackPositions whose cluster was dropped
// and a CuePoint left with none; every other child is kept as it is. ok is false for Cues that cannot
// be reproduced so, and where nothing would be left, as empty Cues are invalid.
func rebuildCues(ci *cuesIndex, om offsetMap, inSegStart, outSegStart int64) (out []byte, length int64, ok bool) {
	r := cuesRebuild{cuesIndex: ci, rs: core.BytesSource(ci.raw), depth: bits.NewDepth(ci.maxDepth), om: om, inSeg: inSegStart, outSeg: outSegStart}
	content := make([]byte, 0, len(ci.raw)) // about what it comes to
	err := r.children(ci.root, func(c element) error {
		if c.id != idCuePoint {
			return errCues
		}
		point, err := r.point(c)
		content = append(content, point...)
		return err
	})
	if err != nil || len(content) == 0 {
		return nil, 0, false
	}
	out = masterElement(idCues, content, ci.crc != nil)
	return out, int64(len(out)), true
}

// children hands fn each child of el to render again: not a CRC-32 that leads it, nor padding. A
// child cut short, or a CRC-32 elsewhere, is one no render reproduces.
func (r *cuesRebuild) children(el element, fn func(c element) error) error {
	leads := true
	return eachChild(r.rs, el.dataStart, el.dataEnd, r.depth, r.limit, func(c element) error {
		lead := leads
		leads = false
		switch {
		case c.overruns() || c.id == idCRC32 && !lead:
			return errCues
		case c.id == idCRC32 || c.id == idVoid:
			return nil
		}
		return fn(c)
	})
}

// master renders el again around content.
func (r *cuesRebuild) master(el element, content []byte) []byte {
	crc, _ := firstChildIsCRC(r.rs, el, r.limit) // in memory: no read fails
	return masterElement(el.id, content, crc)
}

// point renders the CuePoint cp again, nil where no cluster it points at is left. Anything behind its
// first CueTrackPositions but another is out of place.
func (r *cuesRebuild) point(cp element) ([]byte, error) {
	var content []byte
	met, kept := false, false
	err := r.children(cp, func(c element) error {
		if c.id != idCueTrackPos {
			if met {
				return errCues
			}
			content = append(content, r.raw[c.start:c.dataEnd]...)
			return nil
		}
		met = true
		track, err := r.track(c)
		content, kept = append(content, track...), kept || track != nil
		return err
	})
	switch {
	case err != nil:
		return nil, err
	case !met:
		return nil, errCues
	case !kept:
		return nil, nil
	}
	return r.master(cp, content), nil
}

// track renders the CueTrackPositions tp again, nil where its cluster was dropped. It holds one
// CueClusterPosition.
func (r *cuesRebuild) track(tp element) ([]byte, error) {
	var content []byte
	met, kept := false, false
	err := r.children(tp, func(c element) error {
		if c.id != idCueClusterPos {
			content = append(content, r.raw[c.start:c.dataEnd]...)
			return nil
		}
		if met || c.dataLen() <= 0 || c.dataLen() > 8 {
			return errCues
		}
		met = true
		target, _ := readUint(r.rs, c, r.limit) // in memory: no read fails
		var at int64
		if at, kept = r.om.lookup(r.inSeg + int64(target)); kept {
			content = append(content, uintElement(idCueClusterPos, uint64(at-r.outSeg))...)
		}
		return nil
	})
	switch {
	case err != nil:
		return nil, err
	case !met:
		return nil, errCues
	case !kept:
		return nil, nil
	}
	return r.master(tp, content), nil
}

func copyItem(c l1elem) outItem {
	return outItem{id: c.id, srcOff: c.start, n: c.total(), origStart: c.start}
}

func insertItems(items []outItem, at int, extra []outItem) []outItem {
	out := make([]outItem, 0, len(items)+len(extra))
	out = append(out, items[:at]...)
	out = append(out, extra...)
	out = append(out, items[at:]...)
	return out
}

// segShort is how many bytes the output Segment declares past the ones it holds: those the
// source's declares past the file, so that a last child the end of the file cuts still ends
// inside it, less that child's share when the output does not end with its bytes as they were.
func segShort(wb *writeBase, items []outItem) int64 {
	short := wb.segDataStart + int64(wb.segDeclared) - wb.segDataEnd
	if n := len(items); n == 0 || items[n-1].whole || items[n-1].origStart != wb.children[len(wb.children)-1].start {
		short -= wb.lastShort
	}
	return short
}

// maxVINTSize is the largest size a VINT states; the value above it means unknown.
const maxVINTSize = 1<<56 - 2

// segmentLead returns the bytes preceding the Segment data in the output (the
// EBML header, Segment ID, and the recomputed size VINT) and the resulting data
// start. An unknown-size Segment keeps its form, so its size is never rewritten. A size no
// VINT states, which a source that declares nearly the largest can grow to, is the largest.
func segmentLead(wb *writeBase, declared int64) ([]bits.Segment, int64) {
	if wb.segUnknown {
		return []bits.Segment{bits.Copy(0, wb.segDataStart)}, wb.segDataStart
	}
	declared = min(declared, maxVINTSize)
	sz, ok := sizeVINTWidthOK(uint64(declared), int(wb.segSizeLen))
	if !ok {
		sz = sizeVINT(uint64(declared))
	}
	lead := []bits.Segment{bits.Copy(0, wb.segSizeOff), bits.Lit(sz)}
	return lead, wb.segSizeOff + int64(len(sz))
}

// patchSeekHead repoints each SeekPosition in a copy of the SeekHead and recomputes its CRC-32. ok
// is false for one [patchPosition] cannot repoint.
func patchSeekHead(sh *seekHead, om offsetMap, inSegStart, outSegStart int64) ([]byte, bool) {
	out := slices.Clone(sh.raw)
	for _, e := range sh.entries {
		if !patchPosition(out, e, om, inSegStart, outSegStart) {
			return nil, false
		}
	}
	if !sh.cut {
		recomputeCRC(out, sh.crc)
	}
	return out, true
}

// patchCues is [patchSeekHead] for the CueClusterPositions, met on a walk of the Cues. ok is false
// too where a CuePoint or CueTrackPositions leads with a CRC-32, which only a rebuild recomputes, or
// the depth limit cuts the walk short of a position.
func patchCues(ci *cuesIndex, om offsetMap, inSegStart, outSegStart int64) ([]byte, bool) {
	rs, out := core.BytesSource(ci.raw), slices.Clone(ci.raw)
	depth := bits.NewDepth(ci.maxDepth)
	var walk func(el element) error
	walk = func(el element) error {
		return eachChild(rs, el.dataStart, el.dataEnd, depth, ci.limit, func(c element) error {
			switch c.id {
			case idCuePoint, idCueTrackPos:
				if crc, _ := firstChildIsCRC(rs, c, ci.limit); crc { // in memory: no read fails
					return errCues
				}
				return walk(c)
			case idCueClusterPos:
				if c.overruns() || c.dataLen() <= 0 || c.dataLen() > 8 {
					return nil
				}
				target, _ := readUint(rs, c, ci.limit) // in memory: no read fails
				e := seekEntry{valOff: int(c.dataStart), valLen: int(c.dataLen()), target: target}
				if !patchPosition(out, e, om, inSegStart, outSegStart) {
					return errCues
				}
			}
			return nil
		})
	}
	if walk(ci.root) != nil {
		return nil, false
	}
	if !ci.cut {
		recomputeCRC(out, ci.crc)
	}
	return out, true
}

// patchPosition writes where the target of e now lies into out, at its original width. ok is false
// if the value overflows its slot or the target was dropped (om does not hold it).
func patchPosition(out []byte, e seekEntry, om offsetMap, inSegStart, outSegStart int64) (ok bool) {
	newOff, ok := om.lookup(inSegStart + int64(e.target))
	if !ok {
		return false
	}
	val := uintDataWidth(uint64(newOff-outSegStart), e.valLen)
	if val == nil {
		return false
	}
	copy(out[e.valOff:e.valOff+e.valLen], val)
	return true
}

// assembleShift builds the shift segment list (the recomputed Segment lead, each
// child literal-or-copy, then any post-Segment trailing) and the result layout.
func assembleShift(wb *writeBase, items []outItem, segLead []bits.Segment, outSegStart, bodyLen int64) layout {
	trailing := wb.size - wb.segDataEnd
	lay := layout{
		segs:     append([]bits.Segment{}, segLead...),
		size:     outSegStart + bodyLen + trailing,
		children: make([]l1elem, 0, len(items)),
	}
	lay.delta = lay.size - wb.size
	for _, it := range items {
		if it.lit != nil {
			lay.segs = append(lay.segs, bits.Lit(it.lit))
		} else {
			lay.segs = append(lay.segs, bits.Copy(it.srcOff, it.n))
		}
		lay.children = append(lay.children, l1elem{id: it.id, start: it.outOff, dataEnd: it.outOff + it.n})
		if it.id == idCluster && lay.clusterStart == 0 {
			lay.clusterStart = it.outOff
		}
	}
	if trailing > 0 {
		lay.segs = append(lay.segs, bits.Copy(wb.segDataEnd, trailing))
	}
	if lay.clusterStart == 0 {
		lay.clusterStart = lay.size
	}
	return lay
}

// overflowErr is returned when an index cannot be rebuilt or the bounded fixpoint does
// not settle.
func overflowErr() error {
	return fmt.Errorf("%w: a Matroska SeekHead/Cues index could not be re-encoded after the edit",
		waxerr.ErrUnsupportedTag)
}

func shiftOps(ch changes, pics int, delta int64) []string {
	var ops []string
	if ch.simple {
		ops = append(ops, "Tags rewrite (clusters shifted)")
	}
	if ch.info {
		ops = append(ops, "Info.Title rewrite")
	}
	if ch.pictures {
		ops = append(ops, "Attachments rewrite", "pictures: "+strconv.Itoa(pics))
	}
	if ch.chapters {
		ops = append(ops, "Chapters rewrite")
	}
	ops = append(ops, fmt.Sprintf("%d-byte tail shift", delta))
	return ops
}

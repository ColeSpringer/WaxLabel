package mp4

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"fmt"
	"math"
	mathbits "math/bits"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/colespringer/waxlabel/internal/bits"
	"github.com/colespringer/waxlabel/internal/core"
	"github.com/colespringer/waxlabel/internal/frames"
	"github.com/colespringer/waxlabel/internal/mapping"
	"github.com/colespringer/waxlabel/internal/mpeg4audio"
	"github.com/colespringer/waxlabel/internal/vorbis"
	"github.com/colespringer/waxlabel/tag"
	"github.com/colespringer/waxlabel/waxerr"
)

// maxMetaChunk bounds structural atom reads (mdat range only recorded). Works with
// MaxAllocBytes (smaller wins).
const maxMetaChunk = 64 << 20

// parse reads MP4 into a Media: ilst tags, sample-table geometry, offset tables and
// mdat ranges for rewrite, top-level atoms as base. Top-level moof is recorded and
// warned (rewrite refused at Plan). mvex without fragments is progressive. Segments
// with no moov are rejected here.
func parse(ctx context.Context, src core.ReaderAtSized, opts core.ParseOptions) (*core.Media, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	size := src.Size()
	// Resolve an unset allocation limit (a zero-value ParseOptions) to the library
	// default; ReadSlice requires a positive limit.
	limit := opts.Limits.MaxAllocBytes
	if limit <= 0 {
		limit = bits.DefaultLimits.MaxAllocBytes
	}

	depth := bits.NewDepth(opts.Limits.MaxDepth).WithElementCap(opts.Limits.MaxElements, "MP4 atoms")
	top, err := walkAtoms(src, 0, size, depth, limit, regionTop)
	if err != nil {
		return nil, err
	}
	if len(top) == 0 {
		return nil, fmt.Errorf("%w: no MP4 atoms", waxerr.ErrInvalidData)
	}

	d := &doc{size: size}
	var moov node
	haveMoov, extraMoov := false, false
	for _, a := range top {
		d.topLevel = append(d.topLevel, refOf(a))
		switch a.id() {
		case "ftyp":
			// The major brand (e.g. "M4B ") signals an audiobook; it is preserved
			// verbatim on write (ftyp is copied) and surfaced in the native view.
			b, err := readPayloadPrefix(src, a, 4, limit)
			if fatal := bits.Fatal(err); fatal != nil {
				return nil, fatal
			}
			if err == nil && len(b) >= 4 {
				d.majorBrand = string(b[:4])
			}
		case "moof":
			// Movie fragments. The file reads fine (the init moov's ilst carries the tags) but
			// is not rewritable: the stco/co64 fixups cannot reach a fragment's trun sample
			// offsets, so a metadata resize would desynchronize the media.
			d.fragmented = true
		case "mdat":
			d.mdats = append(d.mdats, [2]int64{a.payloadOff(), a.size - a.headerLen})
			if a.truncated {
				d.mdatTruncated = true
			}
			d.mdatOpenEnded = d.mdatOpenEnded || a.openEnded
		case "moov":
			// The first decides, as in ffmpeg: a second one is what joining two files leaves.
			if haveMoov {
				extraMoov = true
				continue
			}
			moov, haveMoov = a, true
		}
	}
	if !haveMoov {
		// A fragmented media segment has no movie box, so it keeps the exit-3 classification
		// rather than the invalid-data "no moov box" diagnostic.
		if d.fragmented || hasTopLevel(d, "styp") {
			return nil, fmt.Errorf("%w: fragmented MP4 media segment (no moov box)",
				waxerr.ErrUnsupportedFormat)
		}
		// A truncated final mdat that overruns its declared end swallows whatever follows
		// it (clamped to EOF). A moov after such an mdat is never seen, so report the
		// truncation, the real cause, instead of "no moov box".
		if d.mdatTruncated {
			return nil, fmt.Errorf("%w: MP4 mdat atom declares more bytes than the file holds (truncated; a trailing moov was overrun)", waxerr.ErrInvalidData)
		}
		return nil, fmt.Errorf("%w: MP4 has no moov box", waxerr.ErrInvalidData)
	}
	// A moov the end of the file cuts below its own children reads what is whole ahead of the cut.
	if cut := cutBelow(moov); len(cut) > 0 {
		d.cutInside = cutWhere(cut)
		if cut[0].id() == "mvhd" {
			return nil, cutAheadOfSound(d.cutInside)
		}
		moov = dropCut(moov)
	}
	d.moov = refPtr(moov)
	d.moovUnsized = moov.truncated || moov.openEnded
	// The moov read is resized by whatever grows it and an mdat is sized or refused where one
	// is appended; any other final atom that reaches EOF by its declared size stays last.
	last := top[len(top)-1]
	unsized := (last.truncated || last.openEnded) && last.id() != "mdat" && last.offset != moov.offset
	d.appendAt = last.end()
	if unsized {
		d.appendAt = last.offset
	}
	// A top-level atom whose declared size ran past EOF is clamped so the complete earlier
	// atoms still read. An mdat, a moof and the moov read get their own truncated-audio warnings
	// below.
	cutMoof := unsized && last.truncated && last.id() == "moof"
	if unsized && last.truncated && !cutMoof {
		d.oversizedAtom = last.id()
	}

	// A gap between moov's last child and moov.end() corrupts a create-ilst edit as the
	// meta gap below does: with no udta, buildCreated appends the new tag path at
	// moov.end() (write.go, the default branch), but a re-parse resolves moov's children at
	// their recorded ends, so the path sits past a stray all-zero remainder, misaligned.
	if _, ok := moov.find("udta"); !ok && d.cutInside == "" {
		gap, err := trailingGap(src, moov, limit)
		if err != nil {
			return nil, err
		}
		if gap > 0 {
			// No "(truncated)" qualifier: the gap can come from a truncated download or a muxer's
			// structural pad, and moov.truncated is surfaced separately as a warning when the clamp
			// tiles cleanly. This matches the meta guard's wording.
			return nil, fmt.Errorf("%w: moov atom has %d unusable trailing byte(s)",
				waxerr.ErrInvalidData, gap)
		}
	}

	if err := collectOffsetTables(ctx, src, moov, d, limit); err != nil {
		return nil, err
	}
	// Bytes behind the last whole atom that a table names, where a size field that forms no atom
	// stopped the walk, are media the walk never reached, not a tail.
	stray := size-last.end() >= 8
	if stray && tablesReach(last.end(), func(t offsetTable) bool { return !t.external }, d.offTables, d.auxTables) {
		return nil, strayChunks(last.end())
	}
	d.hasIloc = hasIlocBox(top, moov)
	tracks, err := readTracks(src, moov, limit)
	if err != nil {
		return nil, err
	}
	if d.cutInside != "" && tracks.audio < 0 {
		return nil, cutAheadOfSound(d.cutInside)
	}
	// The chapter track counts as this file whatever its dref says, so its tables answer to the rule
	// above too, once the track is known.
	if stray && tracks.text >= 0 {
		chap := tracks.traks[tracks.text]
		within := func(t offsetTable) bool { return t.external && t.offset >= chap.offset && t.offset < chap.end() }
		if tablesReach(last.end(), within, d.offTables, d.auxTables) {
			return nil, strayChunks(last.end())
		}
	}
	timing, err := parseProperties(src, moov, tracks, d, limit)
	if err != nil {
		return nil, err
	}
	audio, counted, err := readSoundChunks(src, moov, tracks, d, limit)
	if err != nil {
		return nil, err
	}
	if a := tracks.audio; a >= 0 {
		if d.fragmented && audio.timed && tracks.known[a] {
			frags, err := readFragments(src, top, moov, tracks.ids[a], limit)
			if err != nil {
				return nil, err
			}
			counted = counted || frags.held > 0
			audio.add(frags)
		}
		d.offsetsFromStart = audio.fromStart || slices.ContainsFunc(d.offTables, func(t offsetTable) bool {
			return t.sound && !t.external && len(t.entries) > 0
		})
		if err := probeImplicitAAC(src, d, audio.first, limit); err != nil {
			return nil, err
		}
	}

	// Tag path: moov.udta.meta.ilst, or a meta directly under moov. Each level is optional; record
	// what exists so the writer can either rewrite the ilst or create the missing wrappers.
	var chpls []node
	var udtaStore, moovStore *metaStore
	if udta, ok := moov.find("udta"); ok {
		d.udta = refPtr(udta)
		// Capture the udta payload verbatim so a chapter rewrite can splice the new ilst/chpl
		// byte ranges into it while preserving every other user-data atom.
		if udtaLen := udta.size - udta.headerLen; udtaLen >= 0 {
			raw, err := bits.ReadSlice(src, udta.payloadOff(), udtaLen, limit)
			if bits.Fatal(err) != nil {
				return nil, err
			}
			d.udtaRaw = raw
		}
		for _, c := range udta.children {
			d.udtaKids = append(d.udtaKids, refOf(c))
		}
		chpls = nodesNamed(udta.children, "chpl")
		// Classic QuickTime keeps its tags as direct udta children ("\xa9nam", "\xa9swr",
		// ...) with no meta wrapper. The two stores carry distinct source labels, so a
		// disagreement surfaces as a conflicting family.
		if err := decodeUdtaTexts(src, udta, d, limit); err != nil {
			return nil, err
		}
		if meta, ok := udta.find("meta"); ok {
			st, err := readMetaStore(ctx, src, meta, limit)
			if err != nil {
				return nil, err
			}
			// A gap between meta's last child and meta.end() corrupts a create-ilst edit:
			// buildCreated appends the new ilst at meta.end(), but a re-parse resolves the
			// first child at childStart/last-child-end (earlier), so the ilst is misaligned.
			if st.ilst == nil && d.cutInside == "" {
				gap, err := trailingGap(src, meta, limit)
				if err != nil {
					return nil, err
				}
				if gap > 0 {
					return nil, fmt.Errorf("%w: moov.udta.meta has %d unusable trailing byte(s)",
						waxerr.ErrInvalidData, gap)
				}
			}
			udtaStore = &st
		}
	}
	if meta, ok := moov.find("meta"); ok {
		st, err := readMetaStore(ctx, src, meta, limit)
		if err != nil {
			return nil, err
		}
		if st.ilst != nil {
			moovStore = &st
		}
	}
	switch {
	case udtaStore != nil && udtaStore.ilst != nil:
		d.setStore(*udtaStore)
		d.second = moovStore
	case moovStore != nil:
		d.setStore(*moovStore)
		d.metaAtMoov = true
	case udtaStore != nil:
		d.setStore(*udtaStore)
	}
	if a := tracks.audio; a >= 0 {
		if !mdtaStore(d) {
			if d.trackStore, err = readTrackStore(ctx, src, tracks.traks[a], limit); err != nil {
				return nil, err
			}
		}
		var g gapless
		if d.track.Codec != "Opus" {
			g = itunSMPB(d.sourceItems(), d.track.SampleRate)
		}
		skip, err := opusPreSkip(src, timing, audio, d.preSkip, limit)
		if err != nil {
			return nil, err
		}
		l := soundLength(timing, audio, skip, g)
		d.track.Duration, d.track.TotalSamples = l.duration(), l.samples(d.track.SampleRate)
	}

	// Chapters: a Nero chpl list and/or a QuickTime chapter text track project
	// into one deduplicated list; a disagreement between them is warned.
	chapterConflict, err := resolveChapters(src, moov, chpls, tracks, d, limit)
	if err != nil {
		return nil, err
	}
	// Capture the structural refs a chapter write needs to rebuild the QuickTime
	// chapter text track (read-only; tolerant of anything it cannot find).
	if err := collectChapterRefs(src, moov, tracks, d, limit); err != nil {
		return nil, err
	}

	media := &core.Media{Format: core.FormatMP4, Native: d}
	tags, pics, families, numericGenre := project(d)
	media.Tags = tags
	media.Pictures = pics
	media.Chapters = d.chapters
	media.Families = families
	media.Warnings = mediaWarnings(tags, numericGenre)
	media.Warnings = append(media.Warnings, invalidKeyWarnings(d)...)
	media.Warnings = append(media.Warnings, duplicateWarnings(d)...)
	if extraMoov {
		media.Warnings = core.Warn(media.Warnings, core.WarnDuplicateTagBlock,
			"more than one moov atom; the first is read and the rest are kept as they are")
	}
	if tail := size - last.end(); tail > 0 {
		media.Warnings = core.Warn(media.Warnings, core.WarnTrailingBytes,
			fmt.Sprintf("%d byte(s) after the last atom form no atom; preserved verbatim", tail))
	}
	if d.oversizedAtom != "" {
		media.Warnings = core.Warn(media.Warnings, core.WarnOversizedChunk,
			fmt.Sprintf("the %q atom declares more bytes than the file holds and was clamped to EOF; "+
				"bytes appended after the last atom read this way", d.oversizedAtom))
	}
	if chapterConflict {
		media.Warnings = core.Warn(media.Warnings, core.WarnChapterSourceConflict,
			"the Nero chpl list and the QuickTime chapter text track disagree")
	}
	if d.legacyTitles != "" {
		media.Warnings = core.Warn(media.Warnings, core.WarnInvalidText,
			"a chapter title is not valid UTF-8; read as "+d.legacyTitles)
	}
	// An mdat atom declared more bytes than the file holds: a truncated MP4.
	if d.mdatTruncated {
		media.Warnings = core.WarnTruncated(media.Warnings, "an mdat atom")
	}
	if cutMoof {
		media.Warnings = core.WarnTruncated(media.Warnings, "a moof atom")
	}
	// The moov atom itself was clamped to EOF: a truncated download whose remaining bytes
	// still tile cleanly to moov.end(), so the check above accepted it. Warn like the mdat
	// truncation.
	switch {
	case d.cutInside != "":
		media.Warnings = core.Warn(media.Warnings, core.WarnTruncatedAudio,
			fmt.Sprintf("the file ends inside %s; what that atom holds past the end is not read", d.cutInside))
	case moov.truncated:
		media.Warnings = core.WarnTruncated(media.Warnings, "the moov atom")
	}
	// Movie fragments: the initial movie box's tags are read exactly, so the wording avoids
	// "best-effort". What degrades is the essence digest, which cannot reach a fragment's samples.
	if d.fragmented {
		media.Warnings = core.Warn(media.Warnings, core.WarnFragmented,
			"fragmented MP4 (movie fragments): tags from the initial movie box are read, writing is refused")
	}
	media.Properties = core.Properties{Container: "MP4", Tracks: []core.AudioTrack{d.track}}
	setEssence(d, media)
	// Average bitrate from the bytes of the track's samples the file holds and its duration.
	// Without readable sample tables the essence is all there is to count.
	audioBytes := audio.held
	if !counted {
		audioBytes = 0
		for _, r := range media.EssenceRanges() {
			audioBytes += r[1] - r[0]
		}
	}
	media.Properties.Tracks[0].Bitrate = core.AverageBitrate(audioBytes, d.track.Duration.Seconds())
	if err := core.SetIdentity(src, media); err != nil {
		return nil, err
	}
	core.SyncTextItems(media)
	return media, nil
}

// mediaWarnings returns the content-derived warnings for a parsed document: a
// resolved numeric genre and an inherited transcoder stamp (ffmpeg writes
// "Lavf..." into the \xa9too / Encoder atom on acquired files).
func mediaWarnings(tags tag.TagSet, numericGenre bool) []core.Warning {
	var ws []core.Warning
	if numericGenre {
		ws = core.Warn(ws, core.WarnNumericGenre, "a numeric genre reference was resolved to a name")
	}
	if vs, ok := tags.Get(tag.Encoder); ok {
		for _, v := range vs {
			if core.IsTranscoderStamp(v) {
				ws = core.WarnKeyed(ws, core.WarnInheritedEncoder, "inherited encoder stamp: "+core.WarnSnippet(v), tag.Encoder)
			}
		}
	}
	return ws
}

// duplicateWarnings reports the chpl and udta text atoms the file holds more than one of.
func duplicateWarnings(d *doc) []core.Warning {
	var ws []core.Warning
	if len(d.chplDups) > 0 {
		ws = core.Warn(ws, core.WarnDuplicateTagBlock,
			"more than one chpl atom; the first holding chapters, else the first, is authoritative and a chapter edit drops the rest")
	}
	var labels, names []string
	var keys []tag.Key
	for _, u := range d.udtaTexts {
		if len(u.dups) > 0 {
			labels = append(labels, itemLabel(u.name))
			names = append(names, string(u.name[:]))
			keys = append(keys, u.key)
		}
	}
	if len(names) > 0 {
		ws = core.WarnNamed(ws, core.WarnDuplicateTagBlock, fmt.Sprintf(
			"more than one moov.udta text atom named %s; the first holding a value, else the first, is authoritative and an edit of it drops the rest",
			strings.Join(labels, ", ")), names, keys...)
	}
	return ws
}

// cutBelow returns the atoms below n the end of the file cuts, outermost first: n's last child
// when it is cut, then that one's, and so on.
func cutBelow(n node) []node {
	var out []node
	for k := len(n.children); k > 0 && n.children[k-1].truncated; k = len(n.children) {
		n = n.children[k-1]
		out = append(out, n)
	}
	return out
}

// cutAheadOfSound is the error for a moov cut inside a box its sound track needs, or ahead of it.
func cutAheadOfSound(where string) error {
	return fmt.Errorf("%w: the file ends inside %s, before the sound track's boxes are whole",
		waxerr.ErrInvalidData, where)
}

// cutWhere names the innermost of the cut atoms below moov, as a path from moov.
func cutWhere(cut []node) string {
	names := []string{"moov"}
	for _, n := range cut {
		if n.headerCut {
			return "the header of an atom in " + strings.Join(names, ".")
		}
		names = append(names, itemLabel(n.name))
	}
	return strings.Join(names, ".")
}

// dropCut returns n without the atoms below it the end of the file cuts, so none is read for its
// content, except a udta, meta or ilst on the tag path, whose whole children still read, and a trak
// whose media is whole ahead of the cut, as one cut in the udta GStreamer puts a track's tags in is.
func dropCut(n node) node {
	k := len(n.children)
	if k == 0 || !n.children[k-1].truncated {
		return n
	}
	last := n.children[k-1]
	n.children = n.children[: k-1 : k-1]
	keep := false
	switch n.id() + "." + last.id() {
	case "moov.udta", "moov.meta", "trak.udta", "udta.meta", "meta.ilst":
		keep = true
	case "moov.trak":
		mdia, ok := last.find("mdia")
		keep = ok && !mdia.truncated
	}
	if keep {
		n.children = append(n.children, dropCut(last))
	}
	return n
}

// nodesNamed returns the nodes in list carrying the given name.
func nodesNamed(list []node, name string) []node {
	want := atomName(name)
	var out []node
	for _, c := range list {
		if c.name == want {
			out = append(out, c)
		}
	}
	return out
}

// sampleTables returns every sample table in moov with the minf it lies in, resolved along the
// spec path moov > trak > mdia > minf > stbl rather than by a name search.
func sampleTables(moov node) [][2]node {
	var out [][2]node
	for _, trak := range nodesNamed(moov.children, "trak") {
		for _, mdia := range nodesNamed(trak.children, "mdia") {
			for _, minf := range nodesNamed(mdia.children, "minf") {
				for _, stbl := range nodesNamed(minf.children, "stbl") {
					out = append(out, [2]node{minf, stbl})
				}
			}
		}
	}
	return out
}

// collectOffsetTables parses the offset tables in moov into the doc, so the writer can
// shift them on a metadata resize without re-reading the source: stco/co64 chunk offsets
// into d.offTables and saio sample-auxiliary offsets into d.auxTables, each marked external
// where its track's samples lie in another file.
func collectOffsetTables(ctx context.Context, src core.ReaderAtSized, moov node, d *doc, limit int64) error {
	for _, in := range sampleTables(moov) {
		minf, stbl := in[0], in[1]
		external := dataElsewhere(src, minf, stbl, limit)
		for _, a := range stbl.children {
			switch a.id() {
			case "stco", "co64", "saio":
			default:
				continue
			}
			t, err := parseOffsetTable(src, a, limit)
			if err != nil {
				if a.id() == "saio" && bits.Fatal(err) == nil {
					d.auxUnknown = true
					continue
				}
				return err
			}
			t.external = external
			if a.id() == "saio" {
				d.auxTables = append(d.auxTables, t)
				continue
			}
			d.offTables = append(d.offTables, t)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return nil
}

// dataElsewhere reports whether a track's samples lie in another file: every sample description of
// its stsd names an entry of its dref that references one, as refersElsewhere has it. A dref or stsd
// that is missing, cannot be read or does not hold what it declares says this file, as does a
// description naming an entry the dref lacks.
func dataElsewhere(src core.ReaderAtSized, minf, stbl node, limit int64) bool {
	dinf, ok := minf.find("dinf")
	if !ok {
		return false
	}
	self, ok := dataRefs(src, dinf, limit)
	if !ok || !slices.Contains(self, false) {
		return false
	}
	stsd, ok := stbl.find("stsd")
	if !ok {
		return false
	}
	b, err := readPayloadWhole(src, stsd, maxMetaChunk, limit)
	if err != nil || len(b) < 8 {
		return false
	}
	n, entries := binary.BigEndian.Uint32(b[4:8]), b[8:]
	if n == 0 {
		return false
	}
	for range n {
		if len(entries) < 16 {
			return false
		}
		size := int64(binary.BigEndian.Uint32(entries[0:4]))
		ref := int(binary.BigEndian.Uint16(entries[14:16]))
		if size < 16 || size > int64(len(entries)) || ref == 0 || ref > len(self) || self[ref-1] {
			return false
		}
		entries = entries[size:]
	}
	return true
}

// dataRefs reads the dref of a dinf: for each entry, whether it is this file, as every entry but a
// whole reference to another file is. ok is false for a dinf with no dref, or one whose entries are
// not the ones it declares.
func dataRefs(src core.ReaderAtSized, dinf node, limit int64) (self []bool, ok bool) {
	b, err := readPayloadWhole(src, dinf, maxMetaChunk, limit)
	if err != nil {
		return nil, false
	}
	for len(b) >= 8 && string(b[4:8]) != "dref" {
		size := int64(binary.BigEndian.Uint32(b[0:4]))
		if size < 8 || size > int64(len(b)) {
			return nil, false
		}
		b = b[size:]
	}
	if len(b) < 16 {
		return nil, false
	}
	size := int64(binary.BigEndian.Uint32(b[0:4]))
	if size < 16 || size > int64(len(b)) {
		return nil, false
	}
	n, entries := int64(binary.BigEndian.Uint32(b[12:16])), b[16:size]
	if n == 0 || n > int64(len(entries))/12 {
		return nil, false
	}
	for range n {
		if len(entries) < 12 {
			return nil, false
		}
		size := int64(binary.BigEndian.Uint32(entries[0:4]))
		if size < 12 || size > int64(len(entries)) {
			return nil, false
		}
		self = append(self, !refersElsewhere(string(entries[4:8]), entries[11], entries[12:size]))
		entries = entries[size:]
	}
	if len(entries) > 0 {
		return nil, false
	}
	return self, true
}

// refersElsewhere reports whether a dref entry of a kind, flags and data is a whole reference to
// another file: a url or urn without the self-contained flag whose strings, the first not empty, each
// end inside the entry, or an alis without the flag that holds its alias.
func refersElsewhere(kind string, flags byte, data []byte) bool {
	if flags&1 != 0 {
		return false
	}
	switch kind {
	case "url ", "urn ":
		// A url's first string is its location; a urn's is its name, which is the reference, its
		// location being optional.
		return bytes.IndexByte(data, 0) > 0 && data[len(data)-1] == 0
	case "alis":
		return len(data) > 0
	}
	return false
}

// hasIlocBox reports whether a meta box carries an iloc item-location box. Only the three
// placements the spec allows for a meta are checked (top level, moov, and moov.udta), so
// an ilst item named "meta" cannot force a spurious refusal.
func hasIlocBox(top []node, moov node) bool {
	metas := append(nodesNamed(top, "meta"), nodesNamed(moov.children, "meta")...)
	for _, udta := range nodesNamed(moov.children, "udta") {
		metas = append(metas, nodesNamed(udta.children, "meta")...)
	}
	for _, m := range metas {
		if _, ok := m.find("iloc"); ok {
			return true
		}
	}
	return false
}

// hasTopLevel reports whether the file carries a top-level atom with the given name.
func hasTopLevel(d *doc, name string) bool {
	want := atomName(name)
	for _, a := range d.topLevel {
		if a.name == want {
			return true
		}
	}
	return false
}

// boundedCount reports whether `declared` fixed-width entries (each `width` bytes,
// after a `header`-byte table prefix) fit within `avail` bytes.
func boundedCount(declared, header, width, avail int64) bool {
	return header+declared*width <= avail
}

// parseOffsetTable decodes one stco/co64/saio atom: a 4-byte version/flags, a per-box
// optional prefix, a 4-byte entry count, then that many 32- or 64-bit offsets.
func parseOffsetTable(src core.ReaderAtSized, a node, limit int64) (offsetTable, error) {
	body, err := readPayloadWhole(src, a, maxMetaChunk, limit)
	if err != nil {
		return offsetTable{}, err
	}
	if len(body) < 8 {
		return offsetTable{}, fmt.Errorf("%w: %s atom too short", waxerr.ErrInvalidData, a.id())
	}
	t := offsetTable{offset: a.offset, headerLen: a.headerLen, size: a.size, name: a.name}
	copy(t.verFlags[:], body[0:4])
	switch a.id() {
	case "co64":
		t.co64 = true
	case "saio":
		// The FullBox word is version(1 byte) | flags(3 bytes): body[0] carries the
		// version (the entry width), and the aux_info_type_present flag is the low bit of
		// body[3], the last flags byte.
		switch body[0] {
		case 0: // 32-bit offsets
		case 1:
			t.co64 = true
		default:
			// An unrecognized saio version: the entry width is unknown, so guessing 32-bit
			// would write 4-byte entries over 8-byte data. Like any other saio malformation
			// this drops the table and refuses the write; the file still reads.
			return offsetTable{}, fmt.Errorf("%w: saio version %d is not supported", waxerr.ErrUnsupportedFormat, body[0])
		}
		if body[3]&1 != 0 {
			t.entryPrefix = 8 // aux_info_type + aux_info_type_parameter
		}
	}
	// Re-guard for the prefix: a saio carrying the aux pair has a 16-byte minimum body,
	// so the len < 8 check above does not cover reading its entry_count at body[12:16].
	if int64(len(body)) < 8+t.entryPrefix {
		return offsetTable{}, fmt.Errorf("%w: %s atom too short", waxerr.ErrInvalidData, a.id())
	}
	// int64 throughout: count is a 32-bit field, and count*width (up to ~3.4e10 for
	// co64) overflows a 32-bit int. The body bound caps count, so the allocation stays
	// proportional to the bytes read.
	count := int64(binary.BigEndian.Uint32(body[4+t.entryPrefix : 8+t.entryPrefix]))
	width := int64(4)
	if t.co64 {
		width = 8
	}
	if !boundedCount(count, 8+t.entryPrefix, width, int64(len(body))) {
		return offsetTable{}, fmt.Errorf("%w: %s declares %d entries but is %d bytes",
			waxerr.ErrInvalidData, a.id(), count, len(body))
	}
	t.entries = make([]uint64, count)
	for i := range count {
		off := 8 + t.entryPrefix + i*width
		if t.co64 {
			t.entries[i] = binary.BigEndian.Uint64(body[off : off+8])
		} else {
			t.entries[i] = uint64(binary.BigEndian.Uint32(body[off : off+4]))
		}
	}
	return t, nil
}

// readMetaStore reads a meta box's tag store. The handler decides how the ilst items are keyed:
// "mdta" makes them 1-based indices into a sibling "keys" box, anything else the four-character
// iTunes names.
func readMetaStore(ctx context.Context, src core.ReaderAtSized, meta node, limit int64) (metaStore, error) {
	s := metaStore{meta: refPtr(meta)}
	var err error
	if hdlr, ok := meta.find("hdlr"); ok {
		if s.handler, err = handlerType(src, hdlr, limit); err != nil {
			return s, err
		}
	}
	if keys, ok := meta.find("keys"); ok {
		s.keys = refPtr(keys)
		b, err := readPayloadWhole(src, keys, maxMetaChunk, limit)
		if bits.Fatal(err) != nil {
			return s, err
		}
		if err == nil {
			s.keyNames = parseKeys(b)
		}
	}
	if ilst, ok := meta.find("ilst"); ok {
		s.ilst = refPtr(ilst)
		if s.items, err = decodeIlst(ctx, src, ilst, s.handler, s.keyNames, limit); err != nil {
			return s, err
		}
		s.free = adjacentFree(meta, ilst)
	}
	return s, nil
}

// readTrackStore reads the iTunes store in the udta of trak, the sound track, nil where it holds no
// item. One keyed by a keys index, which no tool writes there, is left alone, as is any beside a movie's
// store keyed so, which has no place for its items.
func readTrackStore(ctx context.Context, src core.ReaderAtSized, trak node, limit int64) (*trackStore, error) {
	udta, _ := trak.find("udta")
	meta, ok := udta.find("meta")
	if !ok {
		return nil, nil
	}
	st, err := readMetaStore(ctx, src, meta, limit)
	if err != nil || len(st.items) == 0 || st.handler == mdtaHandler {
		return nil, err
	}
	return &trackStore{metaStore: st, udta: refOf(udta), trak: refOf(trak), alone: len(udta.children) == 1}, nil
}

// decodeIlst reads each ilst child atom's payload, resolving an mdta-handler item's index against
// the keys box. An index the keys table does not cover leaves key empty, so the item is preserved
// verbatim rather than dropped.
func decodeIlst(ctx context.Context, src core.ReaderAtSized, ilst node, handler string, keyNames []string, limit int64) ([]item, error) {
	var items []item
	for _, c := range ilst.children {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		// ilst/covr items are the legitimately large reads (high-res cover art), so they get
		// the configurable MaxAllocBytes ceiling, not the 64 MiB structural cap, and fail
		// past it instead of truncating.
		payload, err := readPayloadWhole(src, c, limit, limit)
		if err != nil {
			return nil, err
		}
		it := item{name: c.name, payload: payload}
		if handler == mdtaHandler {
			it.key = resolveMdtaKey(c.name, keyNames)
		}
		items = append(items, it)
	}
	return items, nil
}

// decodeUdtaTexts decodes the classic QuickTime text atoms sitting directly under udta into
// d.udtaTexts, one per name. Only the mapped four-character names are decoded; every other udta
// child (chpl, meta, and anything foreign) is left to the verbatim d.udtaRaw splice.
func decodeUdtaTexts(src core.ReaderAtSized, udta node, d *doc, limit int64) error {
	var all []udtaText
	for _, c := range udta.children {
		if _, ok := mapping.MP4UdtaTextKey(c.id()); !ok {
			continue
		}
		payload, err := readPayloadWhole(src, c, maxMetaChunk, limit)
		if err != nil {
			if bits.Fatal(err) != nil {
				return err
			}
			continue
		}
		if u, ok := decodeUdtaText(refOf(c), payload); ok {
			all = append(all, u)
		}
	}
	d.udtaTexts = foldUdtaTextDups(all)
	return nil
}

// reusablePadding reports whether an atom id is padding WaxLabel can overwrite in place.
// Both "free" and "skip" are spec padding (native.go marks both as such); iTunes/mutagen
// write "free", but a file may carry "skip", so either is reusable.
func reusablePadding(id string) bool {
	return id == "free" || id == "skip"
}

// adjacentFree returns the free/skip padding atom immediately before or after ilst within
// meta (the only reusable padding this codec considers), or nil. Mirrors iTunes/mutagen,
// which keep padding next to the tag list.
func adjacentFree(meta, ilst node) *atomRef {
	idx := -1
	for i, c := range meta.children {
		if c.offset == ilst.offset {
			idx = i
			break
		}
	}
	if idx < 0 {
		return nil
	}
	if idx > 0 && reusablePadding(meta.children[idx-1].id()) {
		r := refOf(meta.children[idx-1])
		return &r
	}
	if idx+1 < len(meta.children) && reusablePadding(meta.children[idx+1].id()) {
		r := refOf(meta.children[idx+1])
		return &r
	}
	return nil
}

// parseProperties fills the audio track from the first 'soun' trak's first stsd sample entry, and
// returns what times it besides its samples.
func parseProperties(src core.ReaderAtSized, moov node, tracks movieTracks, d *doc, limit int64) (trackTiming, error) {
	var tm trackTiming
	if tracks.audio < 0 {
		return tm, nil
	}
	trak := tracks.traks[tracks.audio]
	mdia, _ := trak.find("mdia")
	if mdhd, ok := mdia.find("mdhd"); ok {
		ts, dur, ok, err := mdhdFields(src, mdhd, limit)
		if err != nil {
			return tm, err
		}
		if ok && ts > 0 {
			tm.mediaScale, tm.mediaDuration = ts, dur
		}
	}
	var err error
	if tm.movieScale, _, err = movieTimingOf(src, moov, limit); err != nil {
		return tm, err
	}
	if tm.edits, err = elstPayload(src, trak, limit); err != nil {
		return tm, err
	}
	if stbl, ok := sampleTableOf(trak); ok {
		if stsd, ok := stbl.find("stsd"); ok {
			if err := parseStsd(src, stsd, d, tm.mediaScale, limit); err != nil {
				return tm, err
			}
			return tm, refineFromFirstSample(src, stbl, d, limit)
		}
	}
	return tm, nil
}

// trackTiming is what times the sound track besides its samples: its media timescale and the
// duration its mdhd states, the movie timescale, and its edit list's payload, nil with none.
type trackTiming struct {
	mediaScale, movieScale uint32
	mediaDuration          uint64
	edits                  []byte
}

// soundSamples is what the sound track's samples the file holds add up to.
type soundSamples struct {
	held  int64  // their bytes
	ticks uint64 // their durations, in media units
	timed bool   // the sample tables were read through, its stts with them
	// fromStart: a fragment places them at a base data offset, counted from the start of the file.
	fromStart bool
	first     []sample // the first firstSamples of them, in order
}

// firstSamples is how many of the sound track's first samples are kept: those an SBR probe
// examines.
const firstSamples = mpeg4audio.ProbeFrames

// sample is one sample the file holds: where its bytes start, how many, and the duration its table
// states, in media units.
type sample struct {
	off, size int64
	ticks     uint64
}

func (s *soundSamples) add(o soundSamples) {
	s.held = int64(min(satAdd(uint64(s.held), uint64(o.held)), math.MaxInt64))
	s.ticks = satAdd(s.ticks, o.ticks)
	s.fromStart = s.fromStart || o.fromStart
	s.first = append(s.first, o.first[:min(len(o.first), firstSamples-len(s.first))]...)
}

// span is a length in units of a timescale.
type span struct {
	units uint64
	scale uint32
}

func (s span) duration() time.Duration { return scaleToDuration(s.units, s.scale) }

// samples is the span at rate, rounded; 0 where either is unknown.
func (s span) samples(rate int) uint64 {
	if rate <= 0 || s.scale == 0 {
		return 0
	}
	return mulDivRound(s.units, uint64(rate), uint64(s.scale))
}

// soundLength is the sound track's length: the durations of its samples the file holds less the
// head trim, the media time of its first edit that plays media or what an Opus track's samples
// still hold of its pre-skip where that is larger, or with no such edit, that pre-skip or the
// gapless trims of an iTunSMPB item. Where the segments of those edits state a length short
// of that by more than one movie tick, as iTunes cuts its padding off, the segments are the length;
// one ffmpeg rounded to the movie's milliseconds is no cut, and a segment of 0, as ffmpeg's
// delay_moov writes, states none. Where the samples or their timescale were not read it is the
// mdhd's duration, capped by the edit list's.
func soundLength(tm trackTiming, s soundSamples, skip uint64, g gapless) span {
	if !s.timed || tm.mediaScale == 0 {
		l := span{tm.mediaDuration, tm.mediaScale}
		if tm.movieScale > 0 && tm.edits != nil {
			if e := (span{elstSegmentDurationSum(tm.edits), tm.movieScale}); e.duration() > 0 && e.duration() < l.duration() {
				return e
			}
		}
		return l
	}
	trim, media, played, stated := headEdit(tm.edits)
	switch {
	case media:
		trim = max(trim, skip)
	case skip > 0:
		trim = skip
	case g.rate > 0 && (g.delay > 0 || g.length > 0):
		return g.trimmed(s.ticks, tm.mediaScale)
	}
	l := span{s.ticks - min(trim, s.ticks), tm.mediaScale}
	if stated && played < math.MaxUint64 && tm.movieScale > 0 && productLess(played+1, uint64(tm.mediaScale), l.units, uint64(tm.movieScale)) {
		return span{played, tm.movieScale}
	}
	return l
}

// opusPreSkip is what an Opus track's samples still hold of the pre-skip its dOps states, in media
// units: the pre-skip less what the first samples' durations leave out of their packets, added up
// in order until one states its whole packet, as GStreamer's mp4mux states its first sample short.
func opusPreSkip(src core.ReaderAtSized, tm trackTiming, s soundSamples, preSkip int, limit int64) (uint64, error) {
	if preSkip <= 0 || !s.timed || tm.mediaScale == 0 {
		return 0, nil
	}
	skip := mulDivRound(uint64(preSkip), uint64(tm.mediaScale), 48000)
	for _, f := range s.first {
		if skip == 0 {
			break
		}
		toc, err := bits.ReadSlice(src, f.off, min(f.size, 2), limit)
		if fatal := bits.Fatal(err); fatal != nil {
			return 0, fatal
		}
		n, ok := frames.Opus(toc)
		if err != nil || !ok {
			break
		}
		holds := mulDivRound(uint64(n), uint64(tm.mediaScale), 48000)
		if f.ticks >= holds {
			break
		}
		skip -= min(skip, holds-f.ticks)
	}
	return skip, nil
}

// probeImplicitAAC shows an AAC track's first samples to the probe of a config that leaves SBR, or
// parametric stereo over a mono core, to its frames, over a core of 24 kHz or less, and takes the
// rate, channels and profile they play. No encoder writes implicit SBR over a faster core.
func probeImplicitAAC(src core.ReaderAtSized, d *doc, first []sample, limit int64) error {
	if d.asc == nil || d.asc.SampleRate > 24000 || len(first) == 0 {
		return nil
	}
	p := mpeg4audio.NewImplicit(d.asc)
	if p == nil {
		return nil
	}
	for _, f := range first {
		var frame []byte
		if f.size <= mpeg4audio.MaxFrame {
			b, err := bits.ReadSlice(src, f.off, f.size, limit)
			if fatal := bits.Fatal(err); fatal != nil {
				return fatal
			}
			if err == nil {
				frame = b
			}
		}
		p.Frame(frame)
	}
	p.Apply(&d.track)
	return nil
}

// gapless is what an iTunSMPB item states, in samples at the rate the track plays: the delay and
// the original length, 0 where a field does not read.
type gapless struct {
	delay, length uint64
	rate          int
}

// itunSMPB reads the first com.apple.iTunes iTunSMPB item: its second hex field is the delay and
// its fourth the original length. Its padding is not read.
func itunSMPB(items []item, rate int) gapless {
	for _, it := range items {
		if it.mdta() || it.id() != "----" {
			continue
		}
		mean, name, at, ok := parseMeanName(it.payload)
		if !ok || mean != itunesMean || name != "iTunSMPB" {
			continue
		}
		g := gapless{rate: rate}
		if atoms, ok := parseDataAtoms(it.payload[at:]); ok {
			f := strings.Fields(string(atoms[0].value))
			hex := func(i int) uint64 {
				if i < len(f) {
					if v, err := strconv.ParseUint(f[i], 16, 64); err == nil {
						return v
					}
				}
				return 0
			}
			g.delay, g.length = hex(1), hex(3)
		}
		return g
	}
	return gapless{}
}

// trimmed is ticks of scale at the played rate less the delay, so a file cut inside the delay plays
// nothing, capped at the original length where one is stated. Counting at the played rate keeps an
// HE-AAC track's odd length whole in a timescale of its core rate.
func (g gapless) trimmed(ticks uint64, scale uint32) span {
	held := mulDivRound(ticks, uint64(g.rate), uint64(scale))
	held -= min(g.delay, held)
	if g.length > 0 {
		held = min(held, g.length)
	}
	return span{held, uint32(g.rate)}
}

// headEdit reads an elst payload: the media time of its first edit that plays media, and the
// summed segments of those edits, in movie units, stated false where one of them is 0.
func headEdit(p []byte) (mediaTime uint64, media bool, played uint64, stated bool) {
	if len(p) < 8 {
		return 0, false, 0, false
	}
	width := 12
	switch p[0] {
	case 0:
	case 1:
		width = 20
	default:
		return 0, false, 0, false
	}
	stated = true
	count := binary.BigEndian.Uint32(p[4:8])
	for i, e := uint32(0), p[8:]; i < count && len(e) >= width; i, e = i+1, e[width:] {
		seg, at := uint64(binary.BigEndian.Uint32(e)), int64(int32(binary.BigEndian.Uint32(e[4:])))
		if width == 20 {
			seg, at = binary.BigEndian.Uint64(e), int64(binary.BigEndian.Uint64(e[8:]))
		}
		if at < 0 {
			continue // an empty edit
		}
		if !media {
			mediaTime, media = uint64(at), true
		}
		played, stated = satAdd(played, seg), stated && seg > 0
	}
	return mediaTime, media, played, stated && media
}

// mulDivRound is a*b/c rounded to the nearest, saturated at MaxUint64; c is not 0.
func mulDivRound(a, b, c uint64) uint64 {
	hi, lo := mathbits.Mul64(a, b)
	lo, carry := mathbits.Add64(lo, c/2, 0)
	if hi += carry; hi >= c {
		return math.MaxUint64
	}
	q, _ := mathbits.Div64(hi, lo, c)
	return q
}

// productLess reports whether a*b < c*d.
func productLess(a, b, c, d uint64) bool {
	h1, l1 := mathbits.Mul64(a, b)
	h2, l2 := mathbits.Mul64(c, d)
	return h1 < h2 || h1 == h2 && l1 < l2
}

// refineFromFirstSample settles what the sample entry leaves open and the stream itself states:
// the layer of MPEG audio, and the rate and word length of TrueHD.
func refineFromFirstSample(src core.ReaderAtSized, stbl node, d *doc, limit int64) error {
	switch fourcc := string(d.cfg.codec[:]); {
	case fourcc == "mp4a" && d.track.Codec == "MP3":
		head, err := firstSample(src, stbl, d, 4, limit)
		if err != nil {
			return err
		}
		if name := mpegAudioLayer(head); name != "" {
			d.track.Codec = name
		}
	case fourcc == "mlpa":
		head, err := firstSample(src, stbl, d, trueHDSyncLen, limit)
		if err != nil {
			return err
		}
		// The sample entry's own width is the 16 every writer stores there.
		d.track.BitsPerSample = 0
		sync, ok := parseTrueHDMajorSync(head)
		if !ok {
			return nil
		}
		d.track.BitsPerSample = sync.bits
		if sync.rate > 0 {
			d.track.SampleRate = sync.rate
		}
		if sync.mlp {
			d.track.Codec = "MLP"
		}
	}
	return nil
}

// firstSample reads up to n bytes of the track's first sample, which opens its first chunk, and
// nothing when the chunk table places none inside the file.
func firstSample(src core.ReaderAtSized, stbl node, d *doc, n, limit int64) ([]byte, error) {
	t, ok := d.chunkTable(stbl)
	if !ok || len(t.entries) == 0 || t.entries[0] >= uint64(src.Size()) {
		return nil, nil
	}
	off := int64(t.entries[0])
	b, err := bits.ReadSlice(src, off, min(n, src.Size()-off), limit)
	return b, bits.Fatal(err)
}

// sampleTableOf returns a trak's sample table: trak > mdia > minf > stbl.
func sampleTableOf(trak node) (node, bool) {
	mdia, _ := trak.find("mdia")
	minf, _ := mdia.find("minf")
	return minf.find("stbl")
}

// readSoundChunks sets the audio essence from the sample tables of moov's sound tracks: the bytes
// of each chunk, as the sizes of its samples sum. It returns what the first sound track's samples
// add up to, its bytes the bitrate is of, and whether it counted them: the essence's bytes count
// where it did not. A table that cannot be read, or tables that place nothing in the file, leave the
// essence to the mdats. A track whose samples lie in another file places none of its chunks here and
// needs none placed; the first sound track's sizes count all the same. It keeps the chunk lengths a
// write checks as well: past what the essence needs, the tables are read for those alone, and a read
// that fails there fails nothing but leaves the lengths it does not reach unknown.
func readSoundChunks(src core.ReaderAtSized, moov node, tr movieTracks, d *doc, limit int64) (first soundSamples, counted bool, err error) {
	var ranges [][2]int64
	// The first sound track's samples lie in another file, and its tables were read through.
	audioElsewhere, read := false, false
	placed := true
	for i, trak := range tr.traks {
		if tr.handlers[i] != "soun" || !ownTrak(moov, trak) {
			continue
		}
		stbl, ok := sampleTableOf(trak)
		if !ok {
			placed = false
			continue
		}
		at, ok := d.chunkTableAt(stbl)
		if !ok {
			placed = false
			continue
		}
		table := &d.offTables[at]
		table.sound = true
		if sampleSized(stbl) {
			table.lengths = slices.Repeat([]int64{unknownLength}, len(table.entries))
		}
		if table.external {
			if i == tr.audio {
				_, first, _, _ = trackChunks(src, stbl, d, table, limit, false)
				audioElsewhere, read = true, table.lengths != nil && !slices.Contains(table.lengths, unknownLength)
			}
			continue
		}
		chunks, samples, ok, err := trackChunks(src, stbl, d, table, limit, placed)
		if err != nil {
			return soundSamples{}, false, err
		}
		if i == tr.audio {
			first = samples
		}
		placed = placed && ok
		ranges = append(ranges, chunks...)
	}
	if ranges = mergeRanges(ranges); placed && len(ranges) > 0 {
		d.soundChunks, d.sampleExtent = ranges, true
	}
	return first, audioElsewhere && read || !audioElsewhere && d.sampleExtent, nil
}

// sampleSized reports whether a sample table has the stsc and stsz that give its chunks bytes.
func sampleSized(stbl node) bool {
	_, runs := stbl.find("stsc")
	_, sizes := stbl.find("stsz")
	return runs && sizes
}

// trackChunks reads a sound track's sample tables, setting each chunk's length on table, and
// returns what its samples the file holds add up to: those whose bytes end inside it, or all of a
// track whose samples lie in another file, the chunk the file cuts counted sample by sample. While
// placing, it returns the bytes each chunk holds in the mdat it starts in as well; ok is false where
// the tables do not place the track's audio in the file. Past that point, a chunk that starts in no
// mdat, or from the start when placing is false, it reads for the lengths and samples alone: a read
// that fails then fails nothing, and the lengths it does not reach stay unknown.
func trackChunks(src core.ReaderAtSized, stbl node, d *doc, table *offsetTable, limit int64, placing bool) (ranges [][2]int64, held soundSamples, ok bool, err error) {
	defer func() {
		if !placing {
			ranges, ok, err = nil, false, nil
		}
	}()
	runs, ok, err := openChunkRuns(src, stbl, limit)
	if err != nil || !ok {
		return nil, soundSamples{}, false, err
	}
	stsz, found := stbl.find("stsz")
	if !found {
		return nil, soundSamples{}, false, nil
	}
	head, err := readPayloadPrefix(src, stsz, 12, limit)
	if err != nil || len(head) < 12 {
		return nil, soundSamples{}, false, bits.Fatal(err)
	}
	shared := int64(binary.BigEndian.Uint32(head[4:8]))
	count := int64(binary.BigEndian.Uint32(head[8:12]))
	if shared == 0 && !boundedCount(count, 12, 4, stsz.size-stsz.headerLen) {
		return nil, soundSamples{}, false, nil
	}
	sizes := tableReader{src: src, off: stsz.payloadOff() + 12, left: count, width: 4, limit: limit}
	times, timed, err := openSampleDurations(src, stbl, limit)
	if err != nil {
		return nil, soundSamples{}, false, err
	}
	// One size for every sample is a byte size, or the mark of a track that counts frames.
	ratio := frameRatio{samples: 1, bytes: shared}
	if shared != 0 {
		if ratio, ok, err = frameCounted(src, stbl, ratio, limit); err != nil || !ok {
			return nil, soundSamples{}, false, err
		}
	}
	// part reads the next n samples of the chunk, the bytes from the first of which to the file's end
	// are room: their bytes, how many of them from the first end within room and their bytes, and
	// those samples' durations.
	part := func(n, room int64) (length, kept, keptBytes int64, ticks uint64, ok bool, err error) {
		// Both factors are 32 bits, so their product can pass an int64.
		length = n / ratio.samples * ratio.bytes
		if ratio.bytes > 0 && n/ratio.samples > math.MaxInt64/ratio.bytes {
			length = math.MaxInt64
		}
		kept, keptBytes = n, length
		switch {
		case shared == 0:
			if length, kept, keptBytes, ok, err = sumSizes(&sizes, n, room); err != nil || !ok {
				return 0, 0, 0, 0, false, err
			}
		case room < length:
			kept = 0
			if room >= 0 {
				kept = min(n, room/ratio.bytes*ratio.samples)
			}
			keptBytes = kept / ratio.samples * ratio.bytes
		}
		if timed {
			ticks, ok, err = times.take(kept)
			if ok && err == nil {
				_, ok, err = times.take(n - kept)
			}
			if err != nil {
				return 0, 0, 0, 0, false, err
			}
			timed = ok
		}
		return length, kept, keptBytes, ticks, true, nil
	}
	size := src.Size()
	// The first samples are read one at a time and kept, while each ends in the file.
	keeping := !table.external && ratio.samples == 1
	next := int64(0) // the first sample of the chunk
	for c, e := range table.entries {
		n, ok, err := runs.samples(c + 1)
		if err != nil || !ok {
			return nil, soundSamples{}, false, err
		}
		samples := min(int64(n), count-next)
		// The bytes from the chunk's start to the file's end, which its samples must end within.
		room := int64(math.MaxInt64)
		if !table.external {
			room = -1
			if e <= uint64(size) {
				room = size - int64(e)
			}
		}
		lead := int64(0)
		if keeping {
			lead = min(samples, int64(firstSamples-len(held.first)))
		}
		var length, kept, keptBytes int64
		var ticks uint64
		for i := int64(0); i <= lead; i++ {
			n := int64(1)
			if i == lead {
				n = samples - lead
			}
			l, k, kb, tk, ok, err := part(n, room)
			if err != nil || !ok {
				return nil, soundSamples{}, false, err
			}
			if i < lead && k == 1 {
				held.first = append(held.first, sample{off: int64(e) + length, size: l, ticks: tk})
			}
			length = int64(min(satAdd(uint64(length), uint64(l)), math.MaxInt64))
			kept, keptBytes, ticks = kept+k, keptBytes+kb, satAdd(ticks, tk)
			if room -= l; room < 0 {
				room = -1
			}
		}
		keeping = keeping && kept >= lead
		held.ticks = satAdd(held.ticks, ticks)
		held.add(soundSamples{held: keptBytes})
		next += samples
		table.lengths[c] = length
		if placing && e < uint64(size) && length > 0 {
			// A chunk lies in an mdat and ends with it, whatever its sizes say: past it are
			// bytes a write may move or change. One that starts in none places no audio this
			// can vouch for.
			start := int64(e)
			i := mdatAt(d.mdats, start)
			if i < 0 {
				placing = false
				continue
			}
			ranges = append(ranges, [2]int64{start, start + min(length, d.mdats[i][0]+d.mdats[i][1]-start)})
		}
	}
	held.timed = timed
	return ranges, held, true, nil
}

// tableBlock is how much of a sample table a tableReader reads at once.
const tableBlock = 64 << 10

// tableReader reads the fixed-width entries of a sample table in order, a block at a time: a
// long track's stsz and stsc run to megabytes, and only what they add up to is kept. The
// allocation limit bounds a block, not the table.
type tableReader struct {
	src   core.ReaderAtSized
	off   int64 // where the next block starts
	left  int64 // entries not yet read
	width int64
	limit int64
	buf   []byte
}

// fill makes buf hold at least one entry, reading the next block when it holds none. more is
// false at the table's end; ok is false when the source ends inside the table.
func (t *tableReader) fill() (more, ok bool, err error) {
	if int64(len(t.buf)) >= t.width {
		return true, true, nil
	}
	if t.left == 0 {
		return false, true, nil
	}
	// At least one entry: a limit under an entry's width refuses the read.
	want := min(t.left*t.width, max(min(t.limit, tableBlock)/t.width*t.width, t.width))
	b, err := bits.ReadSlice(t.src, t.off, want, t.limit)
	if err != nil || int64(len(b)) < want {
		return false, false, bits.Fatal(err)
	}
	t.buf, t.off, t.left = b, t.off+want, t.left-want/t.width
	return true, true, nil
}

// sumSizes adds up the next n entries of an stsz, of the count the caller holds it to, and how many
// of them, from the first, and how many of their bytes fit in room.
func sumSizes(t *tableReader, n, room int64) (total, fit, fitBytes int64, ok bool, err error) {
	for n > 0 {
		if more, ok, err := t.fill(); err != nil || !ok || !more {
			return 0, 0, 0, false, err
		}
		k := min(n, int64(len(t.buf))/4)
		for i := range k {
			if total += int64(binary.BigEndian.Uint32(t.buf[i*4:])); total <= room {
				fit, fitBytes = fit+1, total
			}
		}
		t.buf, n = t.buf[k*4:], n-k
	}
	return total, fit, fitBytes, true, nil
}

// sampleDurations walks an stts: the durations of a track's samples, asked in sample order.
type sampleDurations struct {
	table tableReader
	left  uint64 // samples the entry read last has not yet given
	delta uint64
}

// openSampleDurations reads an stts's header. ok is false when the table is missing or does not hold
// the entries it declares.
func openSampleDurations(src core.ReaderAtSized, stbl node, limit int64) (*sampleDurations, bool, error) {
	stts, found := stbl.find("stts")
	if !found {
		return nil, false, nil
	}
	head, err := readPayloadPrefix(src, stts, 8, limit)
	if err != nil || len(head) < 8 {
		return nil, false, bits.Fatal(err)
	}
	count := int64(binary.BigEndian.Uint32(head[4:8]))
	if !boundedCount(count, 8, 8, stts.size-stts.headerLen) {
		return nil, false, nil
	}
	return &sampleDurations{table: tableReader{src: src, off: stts.payloadOff() + 8, left: count, width: 8, limit: limit}}, true, nil
}

// take returns the summed durations of the next n samples; samples past the table's count have
// none. ok is false when the source ends inside the table.
func (s *sampleDurations) take(n int64) (ticks uint64, ok bool, err error) {
	for n > 0 {
		if s.left == 0 {
			more, ok, err := s.table.fill()
			if err != nil || !ok || !more {
				return ticks, ok, err
			}
			b := s.table.buf
			s.left, s.delta = uint64(binary.BigEndian.Uint32(b[0:4])), uint64(binary.BigEndian.Uint32(b[4:8]))
			s.table.buf = b[8:]
			continue
		}
		k := min(uint64(n), s.left)
		ticks = satAdd(ticks, satMul(k, s.delta))
		s.left, n = s.left-k, n-int64(k)
	}
	return ticks, true, nil
}

// chunkRuns walks an stsc: how many samples each chunk holds, asked in chunk order.
type chunkRuns struct {
	table     tableReader
	cur, next stscEntry
	haveNext  bool
}

// openChunkRuns reads an stsc's header. ok is false when the table is missing or does not hold
// the entries it declares.
func openChunkRuns(src core.ReaderAtSized, stbl node, limit int64) (*chunkRuns, bool, error) {
	stsc, found := stbl.find("stsc")
	if !found {
		return nil, false, nil
	}
	head, err := readPayloadPrefix(src, stsc, 8, limit)
	if err != nil || len(head) < 8 {
		return nil, false, bits.Fatal(err)
	}
	count := int64(binary.BigEndian.Uint32(head[4:8]))
	if !boundedCount(count, 8, 12, stsc.size-stsc.headerLen) {
		return nil, false, nil
	}
	return &chunkRuns{table: tableReader{src: src, off: stsc.payloadOff() + 8, left: count, width: 12, limit: limit}}, true, nil
}

// samples returns how many samples the 1-based chunk holds: the count of the last run that
// starts at or before it, none ahead of the first run. Chunks are asked in ascending order.
func (r *chunkRuns) samples(chunk int) (n uint32, ok bool, err error) {
	for {
		if !r.haveNext {
			more, ok, err := r.table.fill()
			if err != nil || !ok {
				return 0, false, err
			}
			if !more {
				break
			}
			b := r.table.buf
			r.next = stscEntry{firstChunk: binary.BigEndian.Uint32(b[0:4]), samplesPerChunk: binary.BigEndian.Uint32(b[4:8])}
			r.table.buf, r.haveNext = b[12:], true
		}
		if int64(r.next.firstChunk) > int64(chunk) {
			break
		}
		r.cur, r.haveNext = r.next, false
	}
	return r.cur.samplesPerChunk, true, nil
}

// frameRatio sizes the samples of a track whose stsz gives one size for all: every `samples` of
// them span `bytes`.
type frameRatio struct{ samples, bytes int64 }

// frameCounted settles what a shared stsz size means. A track whose one stts entry gives each
// sample a duration of 1 counts audio frames, as QuickTime writes uncompressed and fixed-ratio
// audio, and its stsz size is no byte count (often 1): the sample entry sizes a frame, or the
// packet a run of frames makes, as ffmpeg's demuxer takes it. Any other track keeps asStored. ok is
// false for a frame-counted track of a codec whose packets the entry does not size.
func frameCounted(src core.ReaderAtSized, stbl node, asStored frameRatio, limit int64) (frameRatio, bool, error) {
	stts, found := stbl.find("stts")
	if !found {
		return asStored, true, nil
	}
	t, err := readPayloadPrefix(src, stts, 16, limit)
	if err != nil || len(t) < 16 || binary.BigEndian.Uint32(t[4:8]) != 1 || binary.BigEndian.Uint32(t[12:16]) != 1 {
		return asStored, true, bits.Fatal(err)
	}
	stsd, found := stbl.find("stsd")
	if !found {
		return asStored, asStored.bytes != 1, nil
	}
	// The entry as the track's own properties read it: a width can lie in a pcmC box or a
	// version 2 entry's fields.
	var entry doc
	if err := parseStsd(src, stsd, &entry, 0, limit); err != nil {
		return asStored, false, err
	}
	b, err := readPayloadPrefix(src, stsd, 60, limit)
	if err != nil || len(b) < 44 {
		return asStored, asStored.bytes != 1, bits.Fatal(err)
	}
	// A version 1 entry states its packet: samples per packet, and the bytes a packet of every
	// channel takes.
	var stated frameRatio
	if binary.BigEndian.Uint16(b[24:26]) == 1 && len(b) >= 60 {
		stated = frameRatio{int64(binary.BigEndian.Uint32(b[44:48])), int64(binary.BigEndian.Uint32(b[52:56]))}
	}
	channels := int64(entry.track.Channels)
	layout, known := core.FourccSampleLayout(string(entry.cfg.codec[:]))
	switch {
	case known && layout.PacketBytes == 0:
		// Uncompressed: a frame is a sample of the track's width for each channel.
		if frame := channels * int64((entry.track.BitsPerSample+7)/8); frame > 0 {
			return frameRatio{1, frame}, true, nil
		}
	case stated.samples > 1 && stated.bytes > 0:
		return stated, true, nil
	case known && channels > 0:
		return frameRatio{int64(layout.FramesPerPacket), int64(layout.PacketBytes) * channels}, true, nil
	}
	return asStored, asStored.bytes != 1, nil
}

// mergeRanges sorts [start, end) ranges and merges those that touch or overlap.
func mergeRanges(ranges [][2]int64) [][2]int64 {
	slices.SortFunc(ranges, func(a, b [2]int64) int { return cmp.Or(cmp.Compare(a[0], b[0]), cmp.Compare(a[1], b[1])) })
	out := ranges[:0]
	for _, r := range ranges {
		if n := len(out); n > 0 && r[0] <= out[n-1][1] {
			out[n-1][1] = max(out[n-1][1], r[1])
			continue
		}
		out = append(out, r)
	}
	return out
}

// handlerType returns a hdlr atom's 4-character handler type (e.g. "soun").
func handlerType(src core.ReaderAtSized, hdlr node, limit int64) (string, error) {
	b, err := readPayloadPrefix(src, hdlr, 12, limit)
	if err != nil || len(b) < 12 {
		return "", bits.Fatal(err)
	}
	return string(b[8:12]), nil
}

// parseStsd fills the codec name and audio geometry from the first sample entry, read from
// the first 1024 bytes of the stsd payload.
func parseStsd(src core.ReaderAtSized, stsd node, d *doc, timescale uint32, limit int64) error {
	b, err := readPayloadPrefix(src, stsd, 1024, limit)
	if err != nil || len(b) < 44 {
		return bits.Fatal(err)
	}
	copy(d.cfg.codec[:], b[12:16])
	fourcc := string(d.cfg.codec[:])
	d.track.Codec = fourcc
	if tag, ok := core.QuickTimeWaveFormatTag(fourcc); ok {
		// QTFF's spelling for a Windows codec, read as ffmpeg's mov demuxer reads the same
		// bytes.
		d.track.Codec = core.WaveFormatCodec(tag)
	}

	// Asked once: the width the fourcc fixes drives the v0/v1 arm below, and membership
	// alone drives the two rules after the switch.
	layout, fixedLayout := core.FourccSampleLayout(fourcc)
	end := len(b)
	if size := int64(binary.BigEndian.Uint32(b[8:12])); size > 0 && 8+size < int64(end) {
		end = int(8 + size)
	}

	// The sound sample-entry version lives 16 bytes into the entry (which starts at b[8]).
	version := binary.BigEndian.Uint16(b[24:26])
	extOff := 8 + 36 // extensions follow the fixed AudioSampleEntry fields
	switch {
	case version >= 2:
		off, ok := parseSoundEntryV2(b, end, d)
		if !ok {
			return nil
		}
		extOff = off
	default:
		d.cfg.channels = binary.BigEndian.Uint16(b[32:34])
		d.cfg.sampleSize = binary.BigEndian.Uint16(b[34:36])
		d.cfg.sampleRate = uint32(binary.BigEndian.Uint16(b[40:42])) // integer part of 16.16
		d.track.Channels = int(d.cfg.channels)
		d.track.BitsPerSample = int(d.cfg.sampleSize)
		d.track.SampleRate = int(d.cfg.sampleRate)
		if layout.Depth > 0 {
			d.track.BitsPerSample = layout.Depth
		}
		if version == 1 {
			extOff += 16 // v1 appends four QuickTime bytes-per-packet/frame/sample fields
		}
	}
	var cfg entryConfig
	switch fourcc {
	case "alac", "fLaC", "mp4a", "ipcm", "fpcm", "mlpa", "Opus":
		cfg = scanEntryConfig(b, extOff, end, fourcc)
		applyEntryConfig(d, cfg)
	}
	// ffmpeg stores a TrueHD rate as a whole 32-bit number, which the 16.16 field above reads
	// as none; the stream's own major sync settles it later, where one is found.
	if fourcc == "mlpa" && d.track.SampleRate == 0 && timescale > 0 && timescale < math.MaxInt32 {
		d.track.SampleRate = int(timescale)
	}
	if fixedLayout {
		if fourcc == "fpcm" && cfg.bitDepth == 0 {
			// No readable pcmC. The entry's samplesize is the fixed 16 every writer stores
			// there, and no 16-bit float format exists, so report no width.
			d.track.BitsPerSample = 0
		}
		// A v0 entry stores the rate as 16.16, which holds nothing above 65535, so ffmpeg
		// writes zero for a hi-res ISOBMFF ipcm/fpcm track.
		if d.track.SampleRate == 0 && timescale > 0 && timescale < math.MaxInt32 {
			d.track.SampleRate = int(timescale)
		}
	}
	return nil
}

// parseSoundEntryV2 decodes a QuickTime version 2 sound sample entry's geometry onto
// d.track and returns where its extension boxes start. d.cfg stays zero: filling it
// would change the essence-digest salt for every such file.
func parseSoundEntryV2(b []byte, end int, d *doc) (extOff int, ok bool) {
	if len(b) < 68 {
		return 0, false
	}
	// size > end-8 rather than 8+size > end: the declared size is attacker-controlled, and
	// 8+size overflows to a negative extOff on a 32-bit build, which then indexes out of
	// range. A size too large to be an int at all is already negative, so size < 72 rejects it.
	size := int(binary.BigEndian.Uint32(b[44:48]))
	if size < 72 || size > end-8 {
		return 0, false
	}
	// NaN, an infinity, or an absurd magnitude is not a rate; int(NaN) is
	// implementation-defined.
	if f := math.Float64frombits(binary.BigEndian.Uint64(b[48:56])); f > 0 && f < math.MaxInt32 {
		d.track.SampleRate = int(f)
	}
	if ch := binary.BigEndian.Uint32(b[56:60]); ch > 0 && ch <= 255 {
		d.track.Channels = int(ch)
	}
	if depth := binary.BigEndian.Uint32(b[64:68]); depth > 0 && depth <= 64 {
		d.track.BitsPerSample = int(depth)
	}
	// formatSpecificFlags, the word after constBitsPerChannel (size >= 72 above guarantees
	// the bytes).
	if flags := binary.BigEndian.Uint32(b[68:72]); string(b[12:16]) == "lpcm" && flags&1 != 0 {
		switch d.track.BitsPerSample {
		case 32:
			d.track.Codec = "IEEE float"
		case 64:
			d.track.Codec = "IEEE float64"
		}
	}
	return 8 + size, true
}

// dfLaStreamInfoEnd is where a dfLa box's first metadata block body ends, relative to the
// box: the 8-byte box header, the 4-byte FullBox version/flags, the 4-byte
// METADATA_BLOCK_HEADER, and the STREAMINFO body.
const dfLaStreamInfoEnd = 8 + 4 + 4 + vorbis.StreamInfoLen

// entryConfig is what a codec's own configuration declares.
type entryConfig struct {
	sampleRate, channels, bitDepth int
	streamInfo                     *core.AudioTrack
	codec                          string
	asc                            *mpeg4audio.Config
	preSkip                        int // an Opus dOps's, at 48 kHz
}

func (c entryConfig) empty() bool { return c == entryConfig{} }

// scanEntryConfig walks sibling boxes in b[off:end] for the sample entry's codec
// configuration, descending into a QuickTime 'wave' wrapper.
func scanEntryConfig(b []byte, off, end int, fourcc string) entryConfig {
	for off+8 <= end {
		size := int(binary.BigEndian.Uint32(b[off : off+4]))
		switch name := string(b[off+4 : off+8]); {
		case name == "dfLa" && fourcc == "fLaC":
			// STREAMINFO sits at a fixed offset, so a dfLa declaring more bytes than the
			// bounded prefix read returned is still usable. The size still has to be large
			// enough to hold one, or the read would take its geometry from the next box.
			return entryConfig{streamInfo: dfLaStreamInfo(b, off, size, end)}
		case name == "esds" && fourcc == "mp4a" && size > end-off:
			// Cut by the prefix read, as an esds holding a whole Vorbis header set is. The
			// object type sits ahead of what is missing.
			return esdsConfig(b, off, end, true)
		case size < 8 || size > end-off:
			return entryConfig{} // malformed or truncated by the prefix read: keep the entry values
		case name == "esds" && fourcc == "mp4a":
			// Matched on the box name, never the four-cc: a QuickTime v1 entry wraps its esds
			// in a wave box beside a 12-byte child literally named "mp4a", and the recursion
			// below has to find the real one inside.
			return esdsConfig(b, off, off+size, false)
		case name == "alac" && fourcc == "alac":
			return alacCookieConfig(b, off, size)
		case name == "pcmC" && (fourcc == "ipcm" || fourcc == "fpcm"):
			return pcmCConfig(b, off, size, fourcc)
		case name == "dmlp" && fourcc == "mlpa" && size >= 9:
			return entryConfig{sampleRate: mlpSampleRate(b[off+8] >> 4)}
		case name == "dOps" && fourcc == "Opus" && size >= 12:
			return entryConfig{preSkip: int(binary.BigEndian.Uint16(b[off+10 : off+12]))}
		case name == "wave":
			if cfg := scanEntryConfig(b, off+8, off+size, fourcc); !cfg.empty() {
				return cfg
			}
		}
		off += size
	}
	return entryConfig{}
}

// alacCookieConfig decodes the ALACSpecificConfig at b[off:], dropping each field the
// cookie leaves implausible. An all-ones rate would convert to a negative int on a 32-bit
// build.
func alacCookieConfig(b []byte, off, size int) entryConfig {
	if size < 36 {
		return entryConfig{}
	}
	var cfg entryConfig
	if depth := int(b[off+17]); depth > 0 && depth <= 32 {
		cfg.bitDepth = depth
	}
	if ch := int(b[off+21]); ch > 0 && ch <= 8 {
		cfg.channels = ch
	}
	if r := binary.BigEndian.Uint32(b[off+32 : off+36]); r > 0 && r < math.MaxInt32 {
		cfg.sampleRate = int(r)
	}
	return cfg
}

// pcmCConfig decodes the PCM configuration box an ISOBMFF ipcm or fpcm entry carries, a
// FullBox whose 8-byte header and 4 version/flags bytes are followed by format_flags
// and then PCM_sample_size. A width the entry's fourcc does not define is dropped.
func pcmCConfig(b []byte, off, size int, fourcc string) entryConfig {
	if size < 14 {
		return entryConfig{}
	}
	var cfg entryConfig
	switch depth := int(b[off+13]); {
	case fourcc == "ipcm" && (depth == 16 || depth == 24 || depth == 32):
		cfg.bitDepth = depth
	case fourcc == "fpcm" && depth == 32:
		cfg.bitDepth = depth
	case fourcc == "fpcm" && depth == 64:
		// The fourcc alone canonicalizes to "IEEE float", the 32-bit form; only the width
		// separates the two, so name the codec here.
		cfg.bitDepth, cfg.codec = depth, "IEEE float64"
	}
	return cfg
}

// dfLaStreamInfo decodes the STREAMINFO the dfLa box at b[off:] must open with, or nil
// when the box is too small to hold one, opens with another block type, or is cut short
// of its 34 bytes by the prefix read.
func dfLaStreamInfo(b []byte, off, size, end int) *core.AudioTrack {
	if size < dfLaStreamInfoEnd || off+dfLaStreamInfoEnd > end || b[off+12]&0x7F != vorbis.BlockStreamInfo {
		return nil
	}
	t, err := vorbis.ParseStreamInfo(b[off+16 : off+dfLaStreamInfoEnd])
	if err != nil {
		return nil
	}
	return &t
}

// applyEntryConfig overrides the sample entry's reported geometry with the codec
// configuration's. Its four-cc stands unless the configuration names the codec more
// precisely, as an esds objectTypeIndication and a 64-bit pcmC width do.
func applyEntryConfig(d *doc, cfg entryConfig) {
	if si := cfg.streamInfo; si != nil {
		d.track.SampleRate = si.SampleRate
		d.track.Channels = si.Channels
		d.track.BitsPerSample = si.BitsPerSample
		d.track.MinBlockSize = si.MinBlockSize
		d.track.MaxBlockSize = si.MaxBlockSize
		d.track.MD5 = si.MD5
		return
	}
	if cfg.codec != "" {
		// The raw spelling; the root parse canonicalizes it and keeps this as the profile.
		d.track.Codec = cfg.codec
	}
	if d.asc = cfg.asc; cfg.asc != nil {
		applyAACConfig(d, *cfg.asc)
	}
	if cfg.sampleRate > 0 {
		d.track.SampleRate = cfg.sampleRate
	}
	if cfg.channels > 0 {
		d.track.Channels = cfg.channels
	}
	if cfg.bitDepth > 0 {
		d.track.BitsPerSample = cfg.bitDepth
	}
	d.preSkip = cfg.preSkip
}

// applyAACConfig reconciles an AudioSpecificConfig with the geometry the sample entry
// already put on the track.
func applyAACConfig(d *doc, asc mpeg4audio.Config) {
	entryRate, entryChannels := d.track.SampleRate, d.track.Channels
	switch {
	case asc.SBR:
		// Declared outright, including the downsampled case where the extension rate equals
		// the core rate and doubling would be wrong.
		if r := asc.OutputSampleRate(); r > 0 {
			d.track.SampleRate = r
		}
		if ch := asc.OutputChannels(); ch > 0 {
			d.track.Channels = ch
		}
	case !asc.SBRSignalled && asc.ObjectType == aacLC && asc.SampleRate > 0 && entryRate == 2*asc.SampleRate:
		// An implicitly signalled HE-AAC stream copied into MP4: the config is the core
		// coder's, but the muxer decoded the stream and wrote the played geometry into the
		// entry.
		d.track.Codec = "HE-AAC"
		if entryChannels == 2 && asc.ChannelConfig == 1 {
			d.track.Codec = "HE-AAC v2"
		}
	default:
		if asc.SampleRate > 0 {
			d.track.SampleRate = asc.SampleRate
		}
		if asc.Channels > 0 {
			d.track.Channels = asc.Channels
		}
	}
}

// setEssence records the audio-essence byte ranges: the sound tracks' chunks, or the mdats when
// their sample tables do not give them.
func setEssence(d *doc, media *core.Media) {
	ranges := d.soundChunks
	if !d.sampleExtent {
		ranges = essenceMdats(d)
	}
	switch len(ranges) {
	case 0:
		// metadata-only file: no essence (the fingerprint then hashes it whole).
	case 1:
		media.AudioStart = ranges[0][0]
		media.AudioEnd = ranges[0][1]
	default:
		media.AudioRanges = ranges
		media.AudioStart = ranges[0][0]
		media.AudioEnd = ranges[len(ranges)-1][1]
	}
}

// essenceMdats returns the mdat ranges that hold media essence, as [start, end): each mdat from
// the first chunk a media table places in it. When the tables place none anywhere, as damaged ones
// do, every mdat counts whole but those chapter samples fill; when every media table is of a track
// whose samples lie in another file, none counts, as the file holds no media of its own.
func essenceMdats(d *doc) [][2]int64 {
	tables := nonChapterTables(d)
	first := chunkStarts(d.mdats, tables)
	var out, whole [][2]int64
	for i, m := range d.mdats {
		end := m[0] + m[1]
		if first[i] >= 0 {
			out = append(out, [2]int64{first[i], end})
		}
		if !d.chapterMdat(m[0]) {
			whole = append(whole, [2]int64{m[0], end})
		}
	}
	if len(out) == 0 && len(tables) == 0 && slices.ContainsFunc(d.offTables, func(t offsetTable) bool {
		return t.external && !withinChapTrak(d, t) && len(t.entries) > 0
	}) {
		return nil
	}
	if len(out) == 0 {
		return whole
	}
	return out
}

// chunkStarts returns, for each mdat payload (offset, length; in file order), the smallest
// offset the tables place in it, or -1 when they place none there.
func chunkStarts(mdats [][2]int64, tables []offsetTable) []int64 {
	first := make([]int64, len(mdats))
	for i := range first {
		first[i] = -1
	}
	for _, t := range tables {
		for _, e := range t.entries {
			// A co64 offset >= 2^63 is no position in an int64-addressed file.
			if e > math.MaxInt64 {
				continue
			}
			off := int64(e)
			if i := mdatAt(mdats, off); i >= 0 && (first[i] < 0 || off < first[i]) {
				first[i] = off
			}
		}
	}
	return first
}

// strayChunks is the refusal of a file whose chunk offsets point behind the bytes at off, which form
// no atom. A table of a track whose samples lie in another file places none there, unless the track is
// the chapter track, which counts as this file's.
func strayChunks(off int64) error {
	return fmt.Errorf("%w: the bytes at %d form no atom, and the chunk offsets point behind them",
		waxerr.ErrInvalidData, off)
}

// mdatAt returns the index of the mdat payload (offset, length; in file order) holding off, or -1.
func mdatAt(mdats [][2]int64, off int64) int {
	i := sort.Search(len(mdats), func(i int) bool { return mdats[i][0]+mdats[i][1] > off })
	if i < len(mdats) && off >= mdats[i][0] {
		return i
	}
	return -1
}

// tablesReach reports whether a table that counts places a chunk at or past off.
func tablesReach(off int64, counts func(offsetTable) bool, groups ...[]offsetTable) bool {
	for _, g := range groups {
		for _, t := range g {
			if counts(t) && slices.ContainsFunc(t.entries, func(e uint64) bool { return e >= uint64(off) }) {
				return true
			}
		}
	}
	return false
}

// nonChapterTables returns non-empty offset tables outside the chapter text track being
// rewritten, but those of a track whose samples lie in another file. Their chunks mark an mdat as
// media essence rather than chapter samples.
func nonChapterTables(d *doc) []offsetTable {
	var out []offsetTable
	for _, t := range d.offTables {
		if !withinChapTrak(d, t) && !t.external && len(t.entries) > 0 {
			out = append(out, t)
		}
	}
	return out
}

// readPayloadPrefix reads up to prefixLen bytes of an atom's payload, bounded by the
// alloc limit.
func readPayloadPrefix(src core.ReaderAtSized, n node, prefixLen, limit int64) ([]byte, error) {
	return bits.ReadSlice(src, n.payloadOff(), min(n.size-n.headerLen, prefixLen), limit)
}

// readPayloadWhole reads an atom's entire payload, failing with ErrSizeTooLarge when it
// exceeds capBytes rather than truncating it.
func readPayloadWhole(src core.ReaderAtSized, n node, capBytes, limit int64) ([]byte, error) {
	payloadSize := n.size - n.headerLen
	// capBytes <= 0 means no cap; bits.ReadSlice still refuses a read over limit, and any limit
	// that is not positive.
	if capBytes > 0 && payloadSize > capBytes {
		return nil, fmt.Errorf("%w: MP4 atom %q payload %d exceeds %d", waxerr.ErrSizeTooLarge, n.id(), payloadSize, capBytes)
	}
	return bits.ReadSlice(src, n.payloadOff(), payloadSize, limit)
}

// refOf / refPtr capture a node as a lightweight atomRef for the writer.
func refOf(n node) atomRef {
	return atomRef{name: n.name, offset: n.offset, headerLen: n.headerLen, size: n.size}
}

func refPtr(n node) *atomRef {
	r := refOf(n)
	return &r
}

package aiff

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"slices"

	"github.com/colespringer/waxlabel/internal/bits"
	"github.com/colespringer/waxlabel/internal/core"
	"github.com/colespringer/waxlabel/internal/id3"
	"github.com/colespringer/waxlabel/internal/iff"
	"github.com/colespringer/waxlabel/internal/mapping"
	"github.com/colespringer/waxlabel/tag"
	"github.com/colespringer/waxlabel/waxerr"
)

// maxCommChunk bounds the "COMM" read: the 18 common bytes plus an AIFF-C compression
// type. The compression name is not decoded; the chunk is copied verbatim on rewrite.
const maxCommChunk = 64

// ssndHeaderLen is the size of SSND's offset + blockSize sub-header, which
// precedes the sample frames and is not itself audio.
const ssndHeaderLen = 8

// parse reads an AIFF file into a Media: audio geometry from "COMM", canonical tags
// from the ID3 chunk (authoritative) or the native text chunks (fallback), the family
// view for both, and every chunk recorded as the base for a preservation-first rewrite.
func parse(ctx context.Context, src core.ReaderAtSized, opts core.ParseOptions) (*core.Media, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	size := src.Size()
	limit := opts.Limits.MaxAllocBytes

	hdr, err := bits.ReadSlice(src, 0, min(size, 12), limit)
	if fatal := bits.Fatal(err); fatal != nil {
		return nil, fatal
	}
	if err != nil || len(hdr) < 12 {
		return nil, fmt.Errorf("%w: AIFF file shorter than a FORM header", waxerr.ErrInvalidData)
	}
	if string(hdr[0:4]) != "FORM" {
		return nil, fmt.Errorf("%w: missing FORM marker", waxerr.ErrInvalidData)
	}
	formType := string(hdr[8:12])
	if formType != "AIFF" && formType != "AIFC" {
		return nil, fmt.Errorf("%w: FORM type %q is not AIFF/AIFC", waxerr.ErrInvalidData, formType)
	}

	// The FORM size delimits the container; bytes beyond it are out-of-FORM data, not
	// chunks. A bogus size (0, 0xFFFFFFFF) falls back to the file size.
	formEnd := 8 + int64(binary.BigEndian.Uint32(hdr[4:8]))
	if formEnd < 12 || formEnd > size {
		formEnd = size
	}

	d := &doc{size: size, commIdx: -1, ssndIdx: -1, id3Idx: -1}
	copy(d.formType[:], hdr[8:12])
	distrusted, err := walkChunks(ctx, src, d, formEnd, limit, opts.Limits.MaxElements)
	if err != nil {
		return nil, err
	}

	var warnings []core.Warning
	if distrusted {
		warnings = core.Warn(warnings, core.WarnDistrustedBlockSize,
			fmt.Sprintf("the FORM header declared %d bytes, short of the file's own chunks; the file size was used instead",
				binary.BigEndian.Uint32(hdr[4:8])))
	}
	isAIFC := formType == "AIFC"

	// First pass: decode COMM and collect the native text chunks and ID3 candidates. The
	// authoritative ID3 and duplicates are resolved afterward, which handles a
	// corrupt-then-valid ID3 pair.
	commFound := false
	var id3Idxs []int
	var hidden int64 // bytes behind the NUL that ends a text chunk's value
	for i := range d.chunks {
		ch := d.chunks[i]
		switch {
		case ch.id4() == "COMM" && !commFound:
			body, err := bits.ReadSlice(src, ch.bodyOff, min(ch.bodyLen, maxCommChunk), limit)
			if err != nil {
				return nil, err
			}
			if c, ok := parseCOMM(body, isAIFC); ok {
				d.comm = c
				d.commIdx = i
				commFound = true
			}
		case isTextChunk(ch.id4()):
			body, err := bits.ReadSlice(src, ch.bodyOff, ch.bodyLen, limit)
			if err != nil {
				return nil, err
			}
			d.textIdx = append(d.textIdx, i)
			value, tail := textValue(body)
			d.texts = append(d.texts, textItem{id: ch.id, raw: value, tail: tail})
			hidden += tail
		case isID3Chunk(ch.id4()):
			id3Idxs = append(id3Idxs, i)
		}
	}

	if hidden > 0 {
		warnings = core.Warn(warnings, core.WarnMalformedTagEntry, fmt.Sprintf(
			"%d byte(s) follow the NUL that ends a native text chunk's value; kept until an edit rewrites that chunk", hidden))
	}

	// The first ID3 chunk that parses and holds frames is authoritative, else the first that
	// parses ([id3.PickTag]). Every other ID3 chunk, a duplicate, an empty one or a corrupt one
	// beside a valid one, is marked dropped so the output never carries two, its digest kept for
	// the writer to grade against what it stores.
	pick, picked, digests, err := id3.PickTag(len(id3Idxs), func(k int) ([]byte, error) {
		ch := d.chunks[id3Idxs[k]]
		return bits.ReadSlice(src, ch.bodyOff, ch.bodyLen, limit)
	}, opts.Limits.MaxElements)
	if err != nil {
		return nil, err
	}
	if pick < 0 && len(id3Idxs) > 0 {
		warnings = core.Warn(warnings, core.WarnMalformedTagEntry, fmt.Sprintf(
			"%d ID3 chunk(s) could not be read as an ID3v2 tag; kept until an edit writes a new ID3 chunk in their place", len(id3Idxs)))
	}
	if pick >= 0 {
		d.id3, d.id3Idx = picked, id3Idxs[pick]
		warnings = id3.WarnBehind(warnings, d.id3)
		for k, i := range id3Idxs {
			if k != pick {
				d.chunks[i].dupTag, d.chunks[i].dupID3 = true, digests[k]
			}
		}
	}
	if len(id3Idxs) > 1 && d.id3Idx >= 0 {
		warnings = core.Warn(warnings, core.WarnDuplicateTagBlock,
			"more than one ID3 chunk; the first readable one holding frames, else the first readable one, is authoritative and the rest are dropped on rewrite")
	}

	// ssndAlign is the SSND "offset" field: block-alignment bytes that precede the first
	// sample frame (almost always 0).
	var ssndAlign int64
	if d.ssndIdx >= 0 {
		ch := d.chunks[d.ssndIdx]
		d.audioOff = soundDataStart(ch.bodyOff, ch.bodyLen)
		d.audioEnd = ch.bodyOff + ch.bodyLen
		if ch.bodyLen >= ssndHeaderLen {
			hdr, err := bits.ReadSlice(src, ch.bodyOff, 4, limit)
			if fatal := bits.Fatal(err); fatal != nil {
				return nil, fatal
			}
			if err == nil {
				ssndAlign = int64(binary.BigEndian.Uint32(hdr))
			}
		}
		d.audioOff = min(d.audioOff+ssndAlign, d.audioEnd)
		d.ssndAlign = ssndAlign // reused when building the plan's result
	}
	// The SSND chunk declared more bytes than the file holds: a truncated AIFF.
	if d.ssndTruncated {
		warnings = core.WarnTruncated(warnings, "the SSND chunk")
	}
	// A non-audio chunk declared more bytes than the file holds and was clamped.
	for _, id := range d.oversizedChunks {
		warnings = core.WarnNamed(warnings, core.WarnOversizedChunk,
			fmt.Sprintf("the %q chunk declares more bytes than the file holds and was clamped to EOF", string(id[:])), textChunkName(id))
	}
	// A chunk declared the size-unknown sentinel, so everything past it was read as its
	// body. Not truncation, but the reader loses whatever followed.
	warnings = core.WarnUnknownSize(warnings, d.unknownSizeChunks, textChunkName)

	// Audio bytes: the SSND body past its 8-byte sub-header and the declared alignment
	// bytes (bodyLen is EOF-clamped in walkChunks). buildTrack caps the declared count by
	// them, so a truncated file and an overstating COMM both report the frames present.
	audioBytes := ssndAudioBytes(d.chunks, d.ssndIdx, ssndAlign)
	d.track = buildTrack(d.comm, audioBytes)
	if !d.ssndTruncated && d.comm.overstates(audioBytes) {
		warnings = core.Warn(warnings, core.WarnTruncatedAudio, overstatedMessage)
	}

	media := &core.Media{
		Format:     core.FormatAIFF,
		Native:     d,
		AudioStart: d.audioOff,
		AudioEnd:   d.audioEnd,
	}

	numericGenre, projWs := project(d, media)
	warnings = append(warnings, projWs...)
	warnings = append(warnings, mediaWarnings(d, numericGenre)...)

	media.Properties = core.Properties{Container: formType, Tracks: []core.AudioTrack{d.track}}
	media.Warnings = warnings
	if err := core.SetIdentity(src, media); err != nil {
		return nil, err
	}
	return media, nil
}

// project fills m's canonical view from a parsed or rewritten document: the ID3 chunk is
// authoritative when present, and the native text chunks fill in any canonical key ID3 does
// not carry, so a native-only value (a "(c) " Copyright, say) survives a rewrite.
func project(d *doc, m *core.Media) (numericGenre bool, projWarnings []core.Warning) {
	m.Tags = tag.NewTagSet()
	switch {
	case d.id3 != nil:
		proj := id3.Project(d.id3)
		m.Tags = proj.Tags
		m.Substituted = core.NewSubstitutedText(proj.Substituted, nil, nil)
		m.Pictures = proj.Pictures
		// Chapters and synced lyrics live only in the embedded ID3 chunk (CHAP/CTOC, SYLT);
		// AIFF's native text chunks have no chapter or synced-lyrics concept.
		m.Chapters = proj.Chapters
		core.OpenPastDurationEnds(m.Chapters, d.track.Duration)
		m.SyncedLyrics = proj.SyncedLyrics
		m.Comments, m.Lyrics = proj.Comments, proj.Lyrics
		m.Families = proj.Families
		// ID3 wins on conflict; the native chunks fill keys ID3 lacks (precedence merge).
		nativeSet := textTags(d.texts)
		for _, k := range nativeSet.Keys() {
			if m.Tags.Has(k) {
				continue
			}
			vs, _ := nativeSet.Get(k)
			m.Tags.Add(k, vs...)
		}
		m.Families = append(m.Families, textFamilies(m.Tags, d.texts)...)
		numericGenre, projWarnings = proj.NumericGenre, proj.Warnings
	case len(d.texts) > 0:
		m.Tags = textTags(d.texts)
		m.Families = textFamilies(m.Tags, d.texts)
	}
	core.SyncTextItems(m)
	return numericGenre, projWarnings
}

// mediaWarnings returns the content-derived warnings for a parsed document: a
// resolved numeric genre and an inherited-encoder stamp in the ID3 chunk's
// TSSE/TENC frame (ffmpeg writes "Lavf..." into ID3, not the native chunks).
func mediaWarnings(d *doc, numericGenre bool) []core.Warning {
	var ws []core.Warning
	if numericGenre {
		ws = core.Warn(ws, core.WarnNumericGenre, "a numeric genre reference was resolved to a name")
	}
	ws = append(ws, id3.EncoderNoise(d.id3)...)
	// Both regions survive a rewrite byte for byte (write.go), so only this place
	// mentions them. The in-FORM one counts toward the recomputed container size; the
	// outer one does not.
	ws = core.WarnTrailing(ws, d.trailingLen, "after the last IFF chunk", d.trailingWhat())
	ws = core.WarnTrailing(ws, d.outerLen, "after the FORM container", "")
	return ws
}

// formDialect parameterizes the shared IFF/RIFF walker for AIFF: big-endian chunk sizes
// and an "SSND" audio chunk.
var formDialect = iff.Dialect{
	Order: binary.BigEndian, AudioID: [4]byte{'S', 'S', 'N', 'D'},
	FormatID: [4]byte{'C', 'O', 'M', 'M'}, Noun: "IFF chunks",
}

// walkChunks records every top-level IFF chunk by identifier and source range via the
// shared iff walker. It reads only chunk headers, so a large SSND chunk costs nothing.
func walkChunks(ctx context.Context, src core.ReaderAtSized, d *doc, formEnd, limit int64, maxElements int) (distrusted bool, err error) {
	res, distrusted, err := iff.WalkChunksRecovering(ctx, src, iff.WalkOptions{
		Size: d.size, End: formEnd, Limit: limit, MaxElements: maxElements, Dialect: formDialect,
	})
	if err != nil {
		return false, err
	}
	d.chunks = make([]chunk, len(res.Chunks))
	for i, c := range res.Chunks {
		d.chunks[i] = chunk{id: c.ID, bodyOff: c.BodyOff, bodyLen: c.BodyLen}
	}
	d.ssndIdx = res.AudioIdx
	d.ssndTruncated = res.AudioTruncated
	d.oversizedChunks = res.OversizedChunks
	d.unknownSizeChunks = res.UnknownSizeChunks
	d.trailingOff, d.trailingLen = res.TrailingOff, res.TrailingLen
	d.trailingID3v1 = res.TrailingIsID3v1
	d.outerOff, d.outerLen = res.OuterOff, res.OuterLen
	return distrusted, nil
}

// ssndAudioBytes is the count of SSND sample bytes a chunk list holds: the body past the
// 8-byte sub-header and the declared alignment bytes, never negative, and 0 with no SSND.
// Parse and the plan's result derive the track from it the same way.
func ssndAudioBytes(chunks []chunk, ssndIdx int, ssndAlign int64) int64 {
	if ssndIdx < 0 {
		return 0
	}
	return max(int64(0), chunks[ssndIdx].bodyLen-ssndHeaderLen-ssndAlign)
}

// soundDataStart returns the offset of the first sample frame within an SSND
// chunk: the body offset advanced past the 8-byte offset/blockSize sub-header.
// A too-short SSND (no room for the sub-header) falls back to the body offset.
func soundDataStart(bodyOff, bodyLen int64) int64 {
	if bodyLen >= ssndHeaderLen {
		return bodyOff + ssndHeaderLen
	}
	return bodyOff
}

// isTextChunk reports whether a chunk identifier is a native AIFF text chunk
// (NAME/AUTH/"(c) "/ANNO).
func isTextChunk(id string) bool {
	_, ok := mapping.AIFFTextKey(id)
	return ok
}

// textChunkName is what a warning quoting chunk id names: the chunk where it is a text field,
// nothing where it is structure.
func textChunkName(id [4]byte) []string {
	if isTextChunk(string(id[:])) {
		return []string{string(id[:])}
	}
	return nil
}

// isID3Chunk reports whether a chunk identifier holds an embedded ID3v2 tag.
func isID3Chunk(id string) bool { return id == "ID3 " || id == "id3 " }

// textValue splits a native text chunk's body at its first NUL: the value ahead of it, which
// keeps an interior NUL from truncating an ID3 text frame the value is promoted to, and the count
// of the bytes behind it unless they are all zero, the padding such chunks commonly carry.
func textValue(body []byte) (value []byte, tail int64) {
	value, rest, _ := bytes.Cut(body, []byte{0})
	if len(bytes.TrimRight(rest, "\x00")) > 0 {
		tail = int64(len(rest))
	}
	return slices.Clone(value), tail
}

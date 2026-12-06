package id3

import (
	"bytes"
	"encoding/binary"
	"slices"
	"unicode/utf8"

	"github.com/colespringer/waxlabel/internal/bits"
	"github.com/colespringer/waxlabel/internal/core"
)

// knownFrameIDs are the v2.3 and v2.4 frame IDs the specifications define, plus the ones iTunes and
// its peers write. The dry walks of [v24FrameSizesArePlain] count them: a walk that reads the wrong
// sizes lands inside frame bodies, where four uppercase letters of text are common but a known ID
// rarely is.
var knownFrameIDs = func() map[string]bool {
	m := map[string]bool{}
	for _, id := range []string{
		"AENC", "APIC", "ASPI", "COMM", "COMR", "ENCR", "EQU2", "EQUA", "ETCO", "GEOB", "GRID",
		"IPLS", "LINK", "MCDI", "MLLT", "OWNE", "PCNT", "POPM", "POSS", "PRIV", "RBUF", "RVA2",
		"RVAD", "RVRB", "SEEK", "SIGN", "SYLT", "SYTC", "TALB", "TBPM", "TCOM", "TCON", "TCOP",
		"TDAT", "TDEN", "TDLY", "TDOR", "TDRC", "TDRL", "TDTG", "TENC", "TEXT", "TFLT", "TIME",
		"TIPL", "TIT1", "TIT2", "TIT3", "TKEY", "TLAN", "TLEN", "TMCL", "TMED", "TMOO", "TOAL",
		"TOFN", "TOLY", "TOPE", "TORY", "TOWN", "TPE1", "TPE2", "TPE3", "TPE4", "TPOS", "TPRO",
		"TPUB", "TRCK", "TRDA", "TRSN", "TRSO", "TSIZ", "TSOA", "TSOP", "TSOT", "TSRC", "TSSE",
		"TSST", "TXXX", "TYER", "UFID", "USER", "USLT", "WCOM", "WCOP", "WOAF", "WOAR", "WOAS",
		"WORS", "WPAY", "WPUB", "WXXX",
		// iTunes and later conventions.
		"CHAP", "CTOC", "GRP1", "MVIN", "MVNM", "PCST", "TCAT", "TCMP", "TDES", "TGID", "TKWD",
		"TSO2", "TSOC", "WFED",
	} {
		m[id] = true
	}
	return m
}()

// knownID reports whether id is a known frame ID of a tag of major version major: one
// [knownFrameIDs] holds, or for v2.2 one [v22Upgrade] maps.
func knownID(id string, major byte) bool {
	if major == 2 {
		_, ok := v22Upgrade[id]
		return ok
	}
	return knownFrameIDs[id]
}

// v24FrameSizesArePlain reports whether an ID3v2.4 frame region's sizes are plain 32-bit integers
// rather than the sync-safe ones the specification requires, as iTunes once wrote them. A size under
// 128 reads the same either way, and so does one holding a byte of 0x80 or more ([frameSize]), so
// only another frame can tell; a region where no size reads differently is sync-safe. The headers
// are walked both ways, counting the known frame IDs each walk meets and how far past the region it
// ends: plain wins with more known IDs, or as many while the sync-safe walk runs past the end and
// the plain one does not (mutagen's rule), or a frame the walks meet alike ahead of the first that
// reads differently holds a size byte of 0x80 or more, which no sync-safe writer writes. A tie
// otherwise reads sync-safe, as mutagen, ffmpeg and TagLib read it; where that is wrong, the frame
// walk stops inside a frame and reports the rest unreadable ([parseFrames]). Each walk stops after
// maxElements headers.
func v24FrameSizesArePlain(body []byte, maxElements int) bool {
	plainKnown, plainPast, differs, high := countWalk(body, true, maxElements)
	if !differs {
		return false
	}
	safeKnown, safePast, _, _ := countWalk(body, false, maxElements)
	return plainKnown > safeKnown || plainKnown == safeKnown && (high || safePast >= 1 && plainPast <= 1)
}

// frameSize reads the size field of the v2.4 frame header h, plain or sync-safe. A field holding a
// byte of 0x80 or more is no sync-safe size, and reads plain either way, as TagLib reads it.
func frameSize(h []byte, plain bool) int64 {
	if plain || !syncSafeField(h[4:8]) {
		return int64(binary.BigEndian.Uint32(h[4:8]))
	}
	return syncSafe(h[4:8])
}

// syncSafeField reports whether every byte of b leaves its high bit clear, as a sync-safe integer's do.
func syncSafeField(b []byte) bool {
	for _, c := range b {
		if !syncSafeByte(c) {
			return false
		}
	}
	return true
}

// countWalk walks the frame headers of body with plain or sync-safe sizes as mutagen does: it goes on
// by each size whatever the ID, counts the known IDs, and stops at ten zero bytes or the end. past is
// how far past the end of body the walk ended, at most 0 when it stopped at zeros. differs reports a
// size met that reads differently the other way, and high one holding a byte of 0x80 or more met
// ahead of it.
func countWalk(body []byte, plain bool, maxElements int) (known int, past int64, differs, high bool) {
	n := int64(len(body))
	o := int64(0)
	for steps := 0; o < n-10; steps++ {
		if maxElements > 0 && steps >= maxElements {
			break
		}
		h := body[o : o+10]
		if allZero(h) {
			return known, -((n - o) % 10), differs, high
		}
		size := frameSize(h, plain)
		high = high || !differs && !syncSafeField(h[4:8])
		differs = differs || size != frameSize(h, !plain)
		o += 10 + size
		if knownFrameIDs[string(h[:4])] {
			known++
		}
	}
	return known, o - n, differs, high
}

// allZero reports whether every byte of b is zero.
func allZero(b []byte) bool {
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
	return true
}

// dataLength reports which reading of the size of the v2.4 frame at at, where two walks of a tag's
// frames part, its data-length indicator states, the frame neither compressed, encrypted nor
// unsynchronised (tagUnsync is the tag's flag for every frame): plain, where it states the plain
// reading alone; ok is false where it states neither or both, or the plain walk does not step over
// the frame. Only the plain reading so stated is hard evidence ([ContentEnd]). Every size byte of a
// frame where the readings part is under 0x80, so an indicator that a writer of plain sizes writes
// plain too states, read sync-safe, the sync-safe reading, as a sync-safe writer's does. Neither
// writes one stating the plain reading; a writer of sync-safe indicators and plain sizes does, as a
// rewrite writes the frame holding the bytes ahead of a stream ([keptHead]).
func (w *headWindow) dataLength(at int64, tagUnsync bool) (plain, ok bool, err error) {
	b, err := w.at(at)
	if err != nil {
		return false, false, err
	}
	h := [10]byte(b[:10])
	flags := h[9]
	safeSize, plainSize := syncSafe(h[4:8]), int64(binary.BigEndian.Uint32(h[4:8]))
	if flags&v24DataLen == 0 || at+10+plainSize > w.frames || flags&(v24Compression|v24Encryption|v24Unsync) != 0 || tagUnsync {
		return false, false, nil
	}
	skip := 10 // the group byte ahead of the indicator
	if flags&v24Grouping != 0 {
		skip++
	}
	if n := int64(skip) + 4; n-10 > safeSize || int64(len(b)) < n || !syncSafeField(b[skip:n]) {
		return false, false, nil
	}
	stated := syncSafe(b[skip:skip+4]) + 4 + int64(skip-10)
	return stated == plainSize, (stated == safeSize) != (stated == plainSize), nil
}

// settle tells apart two readings of a v2.4 tag's frame sizes that tie ([ContentEnd]) by the frame
// at, where the walks part, read sync-safe and plain, and the bytes about the two ends of it. The
// first of these signs that speaks settles it, own reporting one of the first three, the frame's
// own bytes:
//   - a data-length indicator states one reading ([headWindow.dataLength]), by then the sync-safe
//     one;
//   - a picture's image or a text frame's characters ([headWindow.own]);
//   - only zeros lie between the two ends, or ten behind the sync-safe end and none behind the plain
//     one: padding, so sync-safe;
//   - remains of an older tag in the bytes only the plain reading takes ([headWindow.remains]).
//
// A frame the plain walk does not step over settles nothing.
func (w *headWindow) settle(at int64, tagUnsync bool) (plain, settled, own bool, err error) {
	p, ok, err := w.parted(at, tagUnsync)
	if err != nil || !ok {
		return false, false, false, err
	}
	if byPlain, stated, err := w.dataLength(at, tagUnsync); err != nil || stated {
		return byPlain, stated, stated, err
	}
	if byPlain, spoke, err := w.own(p); err != nil || spoke {
		return byPlain, spoke, spoke, err
	}
	if zeros, err := w.zeros(p.safeEnd, p.plainEnd); err != nil || zeros {
		return false, zeros, false, err
	}
	if p.plainEnd < w.src.Size() {
		behind, err := w.bytesAt(p.safeEnd, p.safeEnd+10)
		if err != nil {
			return false, false, false, err
		}
		next, err := w.bytesAt(p.plainEnd, p.plainEnd+1)
		if err != nil || len(behind) == 10 && allZero(behind) && len(next) == 1 && next[0] != 0 {
			return false, err == nil, false, err
		}
	}
	remains, err := w.remains(p)
	return false, remains, false, err
}

// against reports which reading of a v2.4 tag's frame sizes the frame at, where two walks of its
// frames part ([ContentEnd]), bears out against one whose walk alone ends at the bound or where a
// stream or another tag begins: its own bytes ([headWindow.own]), or remains of an older tag in the
// bytes only the plain reading takes ([headWindow.remains]). spoke is false where neither says
// anything. A data-length indicator stating the sync-safe reading is no such sign, as a writer of
// plain sizes that writes it plain too states that one ([headWindow.dataLength]), nor is zero
// padding, which a frame's own body may hold where the other walk ends.
func (w *headWindow) against(at int64, tagUnsync bool) (plain, spoke bool, err error) {
	p, ok, err := w.parted(at, tagUnsync)
	if err != nil || !ok {
		return false, false, err
	}
	if plain, spoke, err = w.own(p); err != nil || spoke {
		return plain, spoke, err
	}
	spoke, err = w.remains(p)
	return false, spoke, err
}

// parting is the frame where two walks of a tag's frames part, as [headWindow.parted] reads it.
type parting struct {
	id                    string
	at, safeEnd, plainEnd int64
	// content is the head of the frame's content, past a group byte and a data-length indicator,
	// which skip counts, de-unsynchronised where unsync.
	content              []byte
	skip                 int
	text, opaque, unsync bool
}

// parted reads the header and the content's head of the v2.4 frame at, where two walks of a tag's
// frames part. ok is false where the plain walk does not step over it.
func (w *headWindow) parted(at int64, tagUnsync bool) (p parting, ok bool, err error) {
	b, err := w.at(at)
	if err != nil {
		return parting{}, false, err
	}
	h := [10]byte(b[:10])
	flags := h[9]
	safeSize, plainSize := syncSafe(h[4:8]), int64(binary.BigEndian.Uint32(h[4:8]))
	p = parting{id: string(h[:4]), at: at, safeEnd: at + 10 + safeSize, plainEnd: at + 10 + plainSize,
		unsync: tagUnsync || flags&v24Unsync != 0, opaque: flags&(v24Compression|v24Encryption) != 0}
	if p.plainEnd > w.frames {
		return parting{}, false, nil
	}
	if flags&v24Grouping != 0 {
		p.skip++
	}
	if flags&v24DataLen != 0 {
		p.skip += 4
	}
	p.content = slices.Clone(b[10:min(int64(len(b)), 10+safeSize, core.SniffWindow)])
	if p.unsync {
		p.content = deunsync(p.content) // the group byte and the indicator too, as decodeFrame undoes it
	}
	p.content = p.content[min(p.skip, len(p.content)):]
	p.text = p.id[0] == 'T' || p.id == "COMM" || p.id == "USLT"
	return p, true, nil
}

// own reports which reading of its size the parting frame p's own bytes bear out, spoke false where
// they say nothing:
//   - a picture's image, a JPEG or a PNG, ends at one reading's end;
//   - the sync-safe reading, the shorter, cuts a UTF-8 sequence or a UTF-16 surrogate pair of a text
//     frame that the bytes behind the cut complete, and the plain one ends on a character's end:
//     plain. A UTF-16 unit is cut by both readings or by neither, as they differ by a multiple of
//     128.
func (w *headWindow) own(p parting) (plain, spoke bool, err error) {
	if !p.opaque && p.id == "APIC" {
		if mark := imageEnd(p.content); mark != nil {
			bySafe, err := w.endsWith(p.safeEnd, mark)
			if err != nil {
				return false, false, err
			}
			byPlain, err := w.endsWith(p.plainEnd, mark)
			if err != nil || bySafe != byPlain {
				return byPlain, err == nil, err
			}
		}
	}
	off := 1 // where the encoded text begins: past the encoding, and a comment's language
	if p.id[0] != 'T' {
		off = 4
	}
	if p.opaque || p.unsync || !p.text || len(p.content) <= off {
		return false, false, nil
	}
	cut, err := w.cutsCharacter(p.id, p.content[0], p.content[off:], p.at+10+int64(p.skip+off), p.safeEnd, p.plainEnd)
	return cut, cut, err
}

// remains reports whether frames of known IDs, one ending where the next begins, open in the bytes
// only the plain reading takes of the parting frame p, a text frame: remains of an older tag, so the
// sync-safe reading.
func (w *headWindow) remains(p parting) (bool, error) {
	if p.opaque || !p.text {
		return false, nil
	}
	for pos := p.safeEnd; pos < p.plainEnd; pos++ {
		if chain, err := w.chainAt(pos); err != nil || chain {
			return chain, err
		}
	}
	return false, nil
}

// imageEnd is the bytes the image of the picture frame body opens with must end with, a JPEG's end
// of image or a PNG's IEND chunk, nil for neither or a body whose head does not reach the image.
func imageEnd(body []byte) []byte {
	_, _, _, _, img, ok := apicHeader(body)
	switch {
	case !ok:
		return nil
	case bytes.HasPrefix(img, []byte("\x89PNG\r\n\x1a\n")):
		return []byte("\x00\x00\x00\x00IEND\xae\x42\x60\x82")
	case bytes.HasPrefix(img, []byte{0xFF, 0xD8, 0xFF}):
		return []byte{0xFF, 0xD9}
	}
	return nil
}

// cutsCharacter reports whether the sync-safe reading of a text frame of id, ending at safeEnd, cuts
// a character of encoding enc that the bytes behind it complete, where the plain one, ending at
// plainEnd, ends on a character's end. The encoded fields begin at origin, with text.
func (w *headWindow) cutsCharacter(id string, enc byte, text []byte, origin, safeEnd, plainEnd int64) (bool, error) {
	before, err := w.bytesAt(max(origin, safeEnd-3), safeEnd)
	if err != nil {
		return false, err
	}
	after, err := w.bytesAt(safeEnd, safeEnd+3)
	if err != nil {
		return false, err
	}
	tail, err := w.bytesAt(max(origin, plainEnd-3), plainEnd)
	if err != nil {
		return false, err
	}
	switch enc {
	case encUTF8:
		i := openSequence(before)
		if i < 0 || openSequence(tail) >= 0 {
			return false, nil
		}
		seq := append(before[i:], after[:min(utf8SeqLen(before[i])-(len(before)-i), len(after))]...)
		return len(seq) == utf8SeqLen(before[i]) && utf8.Valid(seq), nil
	case encUTF16, encUTF16BE:
		le, ok := false, true
		if enc == encUTF16 {
			le, ok = valueLittleEndian(id, text)
		}
		if !ok || (safeEnd-origin)%2 != 0 || len(before) < 2 || len(after) < 2 || len(tail) < 2 {
			return false, nil
		}
		return isSurrogate(before[len(before)-2:], le, 0xD800) && isSurrogate(after, le, 0xDC00) &&
			!isSurrogate(tail[len(tail)-2:], le, 0xD800), nil
	}
	return false, nil
}

// valueLittleEndian reports whether the UTF-16 value of a text frame of id is little-endian, as the
// decoder reads it from fields, the frame's encoded fields from their start: by the byte-order mark
// opening the value, else one opening the description ahead of it, else big-endian. ok is false
// where fields end inside the description.
func valueLittleEndian(id string, fields []byte) (le, ok bool) {
	var order utf16Order
	if id == "COMM" || id == "USLT" || id == "TXXX" {
		i := indexTerm(fields, 2)
		if i < 0 {
			return false, false
		}
		order.resolve(fields[:i])
		fields = fields[i+2:]
	}
	return order.resolve(fields), true
}

// openSequence is where the UTF-8 sequence that b ends inside begins, -1 where b ends on a
// character's end.
func openSequence(b []byte) int {
	for i, c := range slices.Backward(b) {
		if c&0xC0 == 0x80 {
			continue
		}
		if utf8SeqLen(c) > len(b)-i {
			return i
		}
		return -1
	}
	return -1
}

// utf8SeqLen is the length of the UTF-8 sequence lead opens, 0 for a byte that opens none.
func utf8SeqLen(lead byte) int {
	switch {
	case lead < 0x80:
		return 1
	case lead&0xE0 == 0xC0:
		return 2
	case lead&0xF0 == 0xE0:
		return 3
	case lead&0xF8 == 0xF0:
		return 4
	}
	return 0
}

// isSurrogate reports whether the UTF-16 unit b opens with, little-endian or not, is a surrogate of
// the half base opens: 0xD800 the high, 0xDC00 the low.
func isSurrogate(b []byte, le bool, base uint16) bool {
	u := uint16(b[0])<<8 | uint16(b[1])
	if le {
		u = uint16(b[1])<<8 | uint16(b[0])
	}
	return u&0xFC00 == base
}

// bytesAt returns a copy of the bytes of src from from up to to, or the end of src, no more than a
// sniff takes.
func (w *headWindow) bytesAt(from, to int64) ([]byte, error) {
	b, err := w.at(from)
	if err != nil {
		return nil, err
	}
	return slices.Clone(b[:min(int64(len(b)), to-from)]), nil
}

// endsWith reports whether the bytes of src ahead of end are suffix.
func (w *headWindow) endsWith(end int64, suffix []byte) (bool, error) {
	b, err := w.bytesAt(end-int64(len(suffix)), end)
	return bytes.Equal(b, suffix), err
}

// zeros reports whether the bytes of src from from up to to are all zero.
func (w *headWindow) zeros(from, to int64) (bool, error) {
	for pos := from; pos < to; {
		b, err := w.at(pos)
		if err != nil {
			return false, err
		}
		if b = b[:min(int64(len(b)), to-pos)]; !allZero(b) {
			return false, nil
		}
		pos += int64(len(b))
	}
	return true, nil
}

// chainAt reports whether a frame of a known ID begins at pos whose size, read either way, ends where
// another frame of a known ID begins. That ID is read apart, leaving the window where it was, so a
// scan meeting such frames reads each byte once.
func (w *headWindow) chainAt(pos int64) (bool, error) {
	b, err := w.at(pos)
	if err != nil || len(b) < 10 || !knownFrameIDs[string(b[:4])] {
		return false, err
	}
	h := [10]byte(b[:10])
	var id [4]byte
	for _, plain := range []bool{false, true} {
		ok, err := bits.FillWithin(w.src, id[:], pos+10+frameSize(h[:], plain))
		if err != nil || ok && knownFrameIDs[string(id[:])] {
			return err == nil, err
		}
	}
	return false, nil
}

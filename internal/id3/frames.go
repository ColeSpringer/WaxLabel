package id3

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"slices"
	"strings"

	"github.com/colespringer/waxlabel/internal/bits"
	"github.com/colespringer/waxlabel/internal/core"
	"github.com/colespringer/waxlabel/tag"
	"github.com/colespringer/waxlabel/waxerr"
)

// maxFrameSize is the largest a v2.4 frame body or the whole frame region can be: the
// sync-safe 28-bit size field caps both just under 256 MiB. A larger value would
// truncate the size field and corrupt the tag.
const maxFrameSize = 1<<28 - 1

// CheckSize rejects a frame list that cannot be encoded: more than maxElements frames, or
// a frame region overflowing the sync-safe size fields. The element cap is checked first
// so a write never mints a tag the read path would refuse to re-parse. These are a write's
// limits, so the refusal is ErrContentTooLarge, or ErrPictureTooLarge where an embedded
// picture alone is past the limit; ErrSizeTooLarge is a parse's, for a size a file declares.
//
// The cap test is a strict len(frames) > maxElements, not bits.CheckElementCap: the
// reader calls CheckElementCap with the pre-append count, so it accepts exactly
// maxElements frames, and a final-count CheckElementCap would reject a tag the reader
// reads back fine. Pass bits.DefaultLimits.MaxElements, the read-path default.
func CheckSize(writeVersion byte, frames []Frame, maxElements int) error {
	return checkSize(writeVersion, frames, -1, maxElements)
}

// CheckFrontSize is [CheckSize] for the tag [RenderFrontTag] renders from e, counting the frame that
// holds the bytes ahead of the audio where e holds them in one ([FrontTagEdit.InFrame]).
func CheckFrontSize(e FrontTagEdit, maxElements int) error {
	kept := int64(-1)
	if e.InFrame {
		kept = keptBodyLen(e.Gap)
	}
	return checkSize(e.Version, e.Frames, kept, maxElements)
}

// checkSize is [CheckSize] for frames and a GEOB whose body is kept bytes long, none where kept is
// negative.
func checkSize(writeVersion byte, frames []Frame, kept int64, maxElements int) error {
	n := len(frames)
	if kept >= 0 {
		n++
	}
	if maxElements > 0 && n > maxElements {
		return fmt.Errorf("%w: ID3v2 tag has %d frames, exceeding the %d-frame limit",
			waxerr.ErrContentTooLarge, n, maxElements)
	}
	var total int64 // int64 so a sum of large frames cannot wrap on 32-bit
	class := waxerr.ErrContentTooLarge
	for _, f := range frames {
		fl := int64(f.renderedLen())
		if writeVersion == 4 && fl > maxFrameSize {
			return sizeErr(f.ID, fl)
		}
		total += 10 + fl
		if f.ID == "APIC" && 10+fl > maxFrameSize {
			class = waxerr.ErrPictureTooLarge // no tag holds this picture, even alone
		}
	}
	if kept >= 0 {
		if writeVersion == 4 && kept > maxFrameSize {
			return sizeErr("GEOB", kept)
		}
		total += 10 + kept
	}
	if total > maxFrameSize {
		got, max := bits.SizeOverLimit(total, maxFrameSize)
		return fmt.Errorf("%w: ID3v2 tag is %s, over the 28-bit size field limit of %s", class, got, max)
	}
	return nil
}

func sizeErr(id string, n int64) error {
	got, max := bits.SizeOverLimit(n, maxFrameSize)
	if id == "APIC" {
		return fmt.Errorf("%w: APIC frame is %s, max %s", waxerr.ErrPictureTooLarge, got, max)
	}
	return fmt.Errorf("%w: %s frame is %s, max %s", waxerr.ErrContentTooLarge, id, got, max)
}

// Frame is one ID3v2 frame. ID is always the 4-character v2.3/v2.4 identifier (a v2.2
// 3-character ID is upgraded on read). A normal frame's Body is the clean, re-renderable
// payload (de-unsynchronised, grouping byte and data-length indicator stripped, a v2.4
// chapter frame's subframes sized sync-safe) and Flags is zero; its status flag byte and
// grouping identity are kept in Status, Group and HasGroup, so an unrelated edit renders it
// as read, less what a clean body does not need, while a frame an edit renders has neither
// status nor group (the spec has an edit clear a read-only bit). An opaque frame (compressed,
// encrypted, or otherwise unsafe to reinterpret) keeps Body and Flags exactly as read so it
// round-trips byte-for-byte.
type Frame struct {
	ID       string
	Flags    [2]byte
	Body     []byte
	Opaque   bool
	Status   byte
	Group    byte
	HasGroup bool
}

// renderedLen is the size field renderFrame writes for f: the body, and a normal frame's
// grouping byte.
func (f Frame) renderedLen() int {
	if f.HasGroup && !f.Opaque {
		return len(f.Body) + 1
	}
	return len(f.Body)
}

// Clone returns a deep copy of the frame.
func (f Frame) Clone() Frame {
	f.Body = slices.Clone(f.Body)
	return f
}

// v2.3 frame format-flag bits (the second flag byte).
const (
	v23Compression = 0x80
	v23Encryption  = 0x40
	v23Grouping    = 0x20
)

// v2.4 frame format-flag bits (the second flag byte).
const (
	v24Grouping    = 0x40
	v24Compression = 0x08
	v24Encryption  = 0x04
	v24Unsync      = 0x02
	v24DataLen     = 0x01
)

// tailCause is why the frame walk stopped with bytes left that it could not read.
type tailCause uint8

const (
	tailOverrun   tailCause = iota // a frame declares more bytes than the region holds
	tailBadID                      // a frame ID holds a byte outside printable ASCII
	tailCutHeader                  // the region ends inside a frame header
	tailDirtyPad                   // what follows a zero ID byte is not all zeros
)

// frameSizes is how the frame sizes of an ID3v2.4 tag are read.
type frameSizes uint8

const (
	sizesSyncSafe frameSizes = iota // sync-safe, as the specification says and Render emits
	// sizesPlain reads them as plain 32-bit integers ([v24FrameSizesArePlain]), but a frame whose
	// own size is sync-safe (two writers edited the tag) by the size that lands on the next frame.
	sizesPlain
	sizesPlainOnly // plain, every one: the reading [ContentEnd] ended the tag by
)

// frameHeaderLen is the length of a frame header of major, and of the ID that opens it.
func frameHeaderLen(major byte) (hdr, idLen int) {
	if major == 2 {
		return 6, 3
	}
	return 10, 4
}

// frameHead reads the frame header h, of major's geometry: its ID, the size it declares (plain
// says how a v2.4 size is read) and its flags. ok is false for an ID with a byte outside
// printable ASCII, whose size is not read: junk IDs carry junk sizes. [parseFrames] and
// [ContentEnd] both step by it, so they walk the same frames.
func frameHead(h []byte, major byte, plain bool) (id string, size int64, flags [2]byte, ok bool) {
	hdr, idLen := frameHeaderLen(major)
	if id = string(h[:idLen]); !printableFrameID(id) {
		return id, 0, flags, false
	}
	switch major {
	case 2:
		return id, int64(h[3])<<16 | int64(h[4])<<8 | int64(h[5]), flags, true
	case 3:
		size = int64(binary.BigEndian.Uint32(h[4:8]))
	default:
		size = frameSize(h[:hdr], plain)
	}
	return id, size, [2]byte{h[8], h[9]}, true
}

// parseFrames walks the frame region, decoding each frame and stopping at padding (a zero
// ID byte), an ID with a byte outside printable ASCII, a frame that overruns the region, or a
// header the region ends inside. Padding is zeros to the end of the region: non-zero bytes
// after a zero ID byte (stale frames, junk, or the rest of a frame whose size was misread) are
// unreadable, not free. A printable ID that is not A-Z and 0-9 is read by its size and kept
// opaque.
// major selects the header geometry; tagUnsync (v2.4) forces per-frame de-unsynchronisation
// even when a frame does not set its own flag, and sizes says how v2.4 frame sizes are read.
// rest is the byte count after the last frame read: free padding when the walk stopped on a
// zero ID, the unread remainder otherwise. malformed names the frame header the walk stopped
// at, and is empty when it stopped cleanly; it tells ParseTag whether rest is padding or
// unreadable, and cause says why it stopped. high reports a frame read whose v2.4 size holds a
// byte of 0x80 or more, which reads plain whatever sizes says ([frameSize]).
func parseFrames(body []byte, major byte, tagUnsync bool, sizes frameSizes, maxElements int) (frames []Frame, rest int, malformed string, cause tailCause, high bool, err error) {
	pos := 0
	hdr, idLen := frameHeaderLen(major)
	for pos+hdr <= len(body) {
		if body[pos] == 0 {
			break // padding, unless bytes after it are not zeros (checked below)
		}
		// The body is bounded by the caller's MaxAllocBytes, but a body full of
		// minimum-size (6/10 B) frames still amplifies into one Frame descriptor each;
		// cap the count.
		if err := bits.CheckElementCap(len(frames), maxElements, "ID3 frames"); err != nil {
			return nil, 0, "", 0, false, err
		}
		id, size, flags, ok := frameHead(body[pos:pos+hdr], major, sizes != sizesSyncSafe)
		if !ok {
			return frames, len(body) - pos, id, tailBadID, high, nil
		}
		if major == 4 && sizes == sizesPlain {
			if alt := frameSize(body[pos:pos+hdr], false); alt != size && !landsOnHeader(body, pos+hdr, size) && landsOnHeader(body, pos+hdr, alt) {
				size = alt
			}
		}
		start := pos + hdr
		// Compare in int64: a v2.3 plain 32-bit size can be up to 0xFFFFFFFF, which
		// on a 32-bit platform would wrap to a negative int and slip past the guard.
		if int64(start)+size > int64(len(body)) {
			// The frame declares more bytes than the tag holds. Stop and name it: what
			// follows is unreadable, not padding. Report the id the rest of the output uses,
			// so a v2.2 tag does not warn about a "TAL" frame that dump lists as TALB.
			return frames, len(body) - pos, reportedFrameID(id, major), tailOverrun, high, nil
		}
		high = high || major == 4 && !syncSafeField(body[pos+4:pos+8])
		raw := body[start : start+int(size)]
		pos = start + int(size)

		frames = append(frames, decodeFrame(id, flags, raw, major, tagUnsync))
	}
	if pos < len(body) && !allZero(body[pos:]) {
		cause := tailCutHeader
		if body[pos] == 0 {
			cause = tailDirtyPad
		}
		return frames, len(body) - pos, string(body[pos:min(pos+idLen, len(body))]), cause, high, nil
	}
	return frames, len(body) - pos, "", 0, high, nil
}

// landsOnHeader reports whether a frame body of size bytes at start ends where the region ends, or
// where a frame with a known ID begins whose size, read either way, fits the region.
func landsOnHeader(body []byte, start int, size int64) bool {
	n := int64(len(body))
	next := int64(start) + size
	if size < 0 || next > n {
		return false
	}
	if next == n {
		return true
	}
	if next+10 > n || !knownFrameIDs[string(body[next:next+4])] {
		return false
	}
	h, rest := body[next:next+10], n-next-10
	return frameSize(h, false) <= rest || frameSize(h, true) <= rest
}

// contentWindow is how many bytes [ContentEnd] reads at a time.
const contentWindow = 64 << 10

// ContentEnd reads what the ID3v2 tag at off in src holds, for a tag whose declared size may be
// wrong: past the extended header where one is flagged, the frames, the zero padding behind them
// and the footer of a v2.4 tag that flags one, each reading of their sizes ending where they do
// ([core.ContentReading]). The frames are stepped header to header through a sliding window, so
// no body is read and a cover of any size is passed, but where two readings tie. No frame is taken
// past bound. The walk stops at the header of another tag and where a codec that skips leading ID3
// sniffs its stream, "MPCK" and the like being valid frame IDs.
//
// A v2.4 tag is walked with its frame sizes read sync-safe and, where one that a reading steps over
// reads differently so, plain: two readings. [v24FrameSizesArePlain] and [landsOnHeader] cannot
// choose between them, as both judge by the end of the region. The likelier comes first. Hard
// evidence leads: a frame the walks step alike ahead of where they part whose size holds a byte of
// 0x80 or more, which no sync-safe writer writes, puts the plain reading first, though the
// sync-safe walk ends where a codec sniffs a stream, as one may inside a cover's bytes; else a
// data-length indicator of the frame where they part that states the plain reading of its size
// alone puts that one first ([headWindow.dataLength]), whatever the bytes either walk lands on
// behind it. Else one whose walk ends at the bound or where a stream or another tag begins beats
// one that ends on bytes no frame's, unless the frame where the walks part speaks for the other
// ([headWindow.against]), which then leads on hard evidence: stale bytes exactly as long as the
// readings differ, behind a frame written sync-safe, end where the plain reading ends it, on the
// stream. Where that frame says nothing, as a text frame with text right behind it does not, the
// walk's end decides, a rule, as no byte of the file tells more. Then one that steps over more
// frames of a known ID leads. Where neither leads, the frame where the walks part settles it by its
// own bytes, hard evidence too, and those about its two ends ([headWindow.settle]). Where they say
// nothing, as text-like bytes right behind a text frame do not, the specification's sync-safe
// reading comes first, [core.ContentReading.Tied]: a rewrite could write that frame cut short or run
// on. [parseClipped] reads the tag as the reading taken walked it.
//
// No reading is returned for a major version outside 2 to 4, the v2.2 compression flag or
// whole-tag unsynchronisation, as such frames cannot be stepped over unread, nor for src holding
// no tag at off.
//
// More than limits.MaxElements frames are refused as [parseFrames] refuses them, and a window
// over limits.MaxAllocBytes as [bits.CheckAlloc] does.
func ContentEnd(src core.ReaderAtSized, off, bound int64, limits bits.Limits) ([]core.ContentReading, error) {
	w := &headWindow{src: src, bound: min(bound, src.Size()), limit: limits.MaxAllocBytes}
	h, err := w.at(off)
	if err != nil {
		return nil, err
	}
	total, ok := TagSize(h)
	if !ok {
		return nil, nil
	}
	major, flags := h[3], h[5]
	if w.frames = w.bound; flags&hdrFooter != 0 {
		w.frames = min(w.frames, off+total-10) // where [ParseTag] ends the frames of such a tag
	}
	if major < 2 || major > 4 || major == 2 && flags&hdrCompression != 0 || major != 4 && flags&hdrUnsync != 0 {
		return nil, nil
	}
	start := off + 10
	if major != 2 && flags&hdrExtHeader != 0 {
		ext, err := w.at(start)
		if err != nil {
			return nil, err
		}
		start += extHeaderLen(ext, major, w.frames-start)
	}
	for _, c := range core.Codecs() {
		if c.SkipsLeadingID3() {
			w.skippers = append(w.skippers, c)
		}
	}
	footer := major == 4 && flags&hdrFooter != 0
	safe, err := w.walk(start, major, false, footer, limits.MaxElements)
	if err != nil {
		return nil, err
	}
	readings := []core.ContentReading{safe.reading(start, false)}
	if !safe.differs {
		return readings, nil
	}
	plain, err := w.walk(start, major, true, footer, limits.MaxElements)
	if err != nil {
		return nil, err
	}
	alt := plain.reading(start, true)
	if safe.high {
		alt.Hard = true
		return []core.ContentReading{alt, readings[0]}, nil
	}
	statesPlain, _, err := w.dataLength(safe.part, flags&hdrUnsync != 0)
	switch {
	case err != nil:
		return nil, err
	case statesPlain:
		alt.Hard = true
		return []core.ContentReading{alt, readings[0]}, nil
	case plain.landed != safe.landed:
		byPlain, spoke, err := w.against(safe.part, flags&hdrUnsync != 0)
		if err != nil {
			return nil, err
		}
		if spoke && byPlain != plain.landed {
			if !byPlain {
				readings[0].Hard = true
				return append(readings, alt), nil
			}
			alt.Hard = true
			return []core.ContentReading{alt, readings[0]}, nil
		}
		if plain.landed {
			return []core.ContentReading{alt, readings[0]}, nil
		}
	case plain.known > safe.known:
		return []core.ContentReading{alt, readings[0]}, nil
	case plain.known == safe.known:
		byPlain, settled, own, err := w.settle(safe.part, flags&hdrUnsync != 0)
		if err != nil {
			return nil, err
		}
		if byPlain {
			alt.Hard = own
			return []core.ContentReading{alt, readings[0]}, nil
		}
		readings[0].Hard, readings[0].Tied = own, !settled
	}
	return append(readings, alt), nil
}

// headWindow is the sliding window [ContentEnd] steps frame headers through.
type headWindow struct {
	src      core.ReaderAtSized
	bound    int64 // where the tag ends at the latest
	frames   int64 // no frame runs past it
	limit    int64
	skippers []core.Codec // the codecs that skip leading ID3
	base     int64        // where buf sits in src
	buf      []byte
}

// at returns the bytes of src from pos on that the window holds: as many as a sniff takes
// ([core.SniffWindow]), fewer at the end of src. It reads on from pos where it holds fewer, no
// further past bound than a sniff looks.
func (w *headWindow) at(pos int64) ([]byte, error) {
	left := w.src.Size() - pos
	need := min(core.SniffWindow, left)
	if pos >= w.base && pos+need <= w.base+int64(len(w.buf)) {
		return w.buf[pos-w.base:], nil
	}
	n := min(contentWindow, max(w.bound-pos, 0)+core.SniffWindow, left)
	if w.limit > 0 {
		n = max(min(n, w.limit), need)
	}
	if err := bits.CheckAlloc(n, w.limit); err != nil {
		return nil, err
	}
	if int64(cap(w.buf)) < n {
		w.buf = make([]byte, n)
	}
	w.base, w.buf = pos, w.buf[:max(n, 0)]
	if ok, err := bits.FillWithin(w.src, w.buf, pos); !ok {
		w.buf = w.buf[:0]
		return nil, err
	}
	return w.buf, nil
}

// stepped is what one walk of a tag's frames finds: where they, the zeros behind them and a flagged
// footer end, and whether that footer is there; where the first frame begins that is not followed by
// a frame of a known ID ([core.ContentReading.Last]), whose own ID bears out the frame ahead of it
// though its size runs past the frames, and where that frame ends by its size, lastEnd, 0 where its
// ID is no known one; how many it steps over carry a known ID; whether it ends at the bound or where
// a stream or another tag begins; and whether it meets a frame whose v2.4 size reads differently the
// other way that one reading steps over, and where the first such frame begins, part: the two walks
// step alike up to it. high reports a frame it steps over ahead of part whose size holds a byte of
// 0x80 or more, which no sync-safe writer writes.
type stepped struct {
	end, last, lastEnd, part      int64
	known                         int
	footer, landed, differs, high bool
}

// reading is the [core.ContentReading] of the walk r of the frames from start, alt for the reading
// other than the format's own.
func (r stepped) reading(start int64, alt bool) core.ContentReading {
	c := core.ContentReading{End: r.end, Last: r.last, LastEnd: r.lastEnd, Borne: r.last > start, Landed: r.landed, Alt: alt, Footer: r.footer}
	if r.differs {
		c.Part = r.part
	}
	return c
}

// walk steps the frames from pos by their headers, v2.4 sizes read plain or sync-safe.
func (w *headWindow) walk(pos int64, major byte, plain, footer bool, maxElements int) (stepped, error) {
	hdr, _ := frameHeaderLen(major)
	r := stepped{last: pos}
	vouched := true // every frame stepped over so far is followed by a frame of a known ID
	for n := 0; pos+int64(hdr) <= w.frames; n++ {
		b, err := w.at(pos)
		if err != nil {
			return stepped{}, err
		}
		if b[0] == 0 || w.opensStream(b[:min(len(b), core.SniffWindow)]) {
			break
		}
		if err := bits.CheckElementCap(n, maxElements, "ID3 frames"); err != nil {
			return stepped{}, err
		}
		id, size, _, ok := frameHead(b[:hdr], major, plain)
		if !ok {
			break
		}
		known := knownID(id, major)
		if n > 0 {
			if vouched = vouched && known; vouched {
				r.last = pos
			}
		}
		if r.last == pos && known {
			r.lastEnd = pos + int64(hdr) + size
		}
		// A header neither reading steps over, its size past the frames, stops both walks alike.
		if major == 4 && !r.differs {
			if other := frameSize(b[:hdr], !plain); other != size && min(size, other) <= w.frames-pos-int64(hdr) {
				r.differs, r.part = true, pos
			}
		}
		if size > w.frames-pos-int64(hdr) {
			break
		}
		r.high = r.high || major == 4 && !r.differs && !syncSafeField(b[4:8])
		if known {
			r.known++
		}
		pos += int64(hdr) + size
	}
	for pos < w.bound {
		b, err := w.at(pos)
		if err != nil {
			return stepped{}, err
		}
		b = b[:min(int64(len(b)), w.bound-pos)]
		pad := len(b) - len(bytes.TrimLeft(b, "\x00"))
		pos += int64(pad)
		if pad < len(b) {
			break
		}
	}
	if footer && pos+10 <= w.bound {
		b, err := w.at(pos)
		if err != nil {
			return stepped{}, err
		}
		if r.footer = opensFooter(b); r.footer {
			pos += 10
		}
	}
	r.end, r.landed = pos, pos >= w.bound
	if !r.landed {
		b, err := w.at(pos)
		if err != nil {
			return stepped{}, err
		}
		r.landed = w.opensStream(b[:min(len(b), core.SniffWindow)])
	}
	return r, nil
}

// opensStream reports whether b opens another ID3v2 tag or a stream one of the codecs sniffs.
func (w *headWindow) opensStream(b []byte) bool {
	if _, ok := TagSize(b); ok {
		return true
	}
	for _, c := range w.skippers {
		if c.Sniff(b) {
			return true
		}
	}
	return false
}

// opensFooter reports whether b opens with the footer of an ID3v2.4 tag. Its version byte is no
// printable one, so a frame walk stops at a footer as at any ID that is no frame's.
func opensFooter(b []byte) bool {
	return len(b) >= 10 && b[0] == '3' && b[1] == 'D' && b[2] == 'I' && b[3] == 4
}

// extHeaderLen is the length of the extended header b opens with, in a frame region of n bytes of
// a tag of major: v2.3's size field counts the bytes after it (6 or 10), v2.4's sync-safe size
// the whole extended header. A malformed size gives 0, so no frame is discarded with it.
func extHeaderLen(b []byte, major byte, n int64) int64 {
	if len(b) < 4 || n < 4 {
		return 0
	}
	size := 4 + int64(binary.BigEndian.Uint32(b[:4]))
	if major == 4 {
		size = syncSafe(b[:4])
	}
	if size < 4 || size > n {
		return 0
	}
	return size
}

// reportedFrameID renders a frame identifier the way the decoded frame list does: a v2.2
// id is upgraded to its v2.3/v2.4 spelling, or space-padded when the table does not know
// it. [decodeFrame] applies the same two rules, so a diagnostic cannot spell a frame
// differently from the listing beside it.
func reportedFrameID(id string, major byte) string {
	if major != 2 {
		return id
	}
	if up, ok := upgradeV22ID(id); ok {
		return up
	}
	return padID(id)
}

// decodeFrame normalises one raw frame: it upgrades a v2.2 identifier, converts
// a v2.2 PIC body to APIC form, and either cleans the body (keeping the grouping
// byte and status flags apart, stripping the data-length indicator and
// de-unsynchronising) or marks it opaque when it is compressed or encrypted.
func decodeFrame(id string, flags [2]byte, raw []byte, major byte, tagUnsync bool) Frame {
	if major == 2 {
		up, ok := upgradeV22ID(id)
		if !ok {
			// Unknown v2.2 frame: keep it opaque under a best-effort upgraded ID so
			// it is preserved rather than dropped.
			return Frame{ID: padID(id), Body: slices.Clone(raw), Opaque: true}
		}
		if id == "PIC" {
			raw = convertPICtoAPIC(raw)
		}
		return Frame{ID: up, Body: slices.Clone(raw)}
	}

	compressed, encrypted, grouping, unsync, dataLen := decodeFrameFlags(flags, major)
	// Preserve verbatim (opaque) when the body cannot be reinterpreted (compressed or
	// encrypted) or the ID is not spec-conformant. A non-conformant ID is a space-padded
	// v2.2 upgrade ("TXY " from padID) rendered into this v2.3/2.4 tag and now re-read.
	// Marking it opaque here, the single decode entry point, keeps it out of the projection
	// and the managed-frame rebuild, since every f.Opaque short-circuit (projection,
	// rebuild, DecodeText) covers it.
	if compressed || encrypted || !conformantFrameID(id) {
		// v2.4 unsync still applies to an opaque body. Render writes a tag header without
		// tag-level unsync, so normalize the body here and clear the frame-level unsync bit when
		// it no longer applies.
		if unsync || (major == 4 && tagUnsync) {
			raw = deunsync(raw)
			flags[1] &^= v24Unsync
		}
		return Frame{ID: id, Flags: flags, Body: slices.Clone(raw), Opaque: true}
	}
	// De-unsynchronise first: per the v2.4 spec the transform covers the whole frame-data
	// region, including the group byte and data-length indicator. Stripping first would
	// strand a 0x00 stuffing byte in the payload as an extra empty value. v2.3 whole-tag
	// unsync is undone in ParseTag, so only v2.4 frames reach deunsync here.
	b := raw
	if unsync || (major == 4 && tagUnsync) {
		b = deunsync(b)
	}
	f := Frame{ID: id, Status: flags[0]}
	if grouping && len(b) >= 1 {
		f.Group, f.HasGroup = b[0], true
		b = b[1:] // the group identity byte, kept apart from the body
	}
	if dataLen && len(b) >= 4 {
		b = b[4:] // drop the sync-safe data-length indicator
	}
	f.Body = slices.Clone(b)
	return f
}

// decodeFrameFlags interprets the second format-flag byte for the version.
func decodeFrameFlags(flags [2]byte, major byte) (compressed, encrypted, grouping, unsync, dataLen bool) {
	f := flags[1]
	if major == 3 {
		return f&v23Compression != 0, f&v23Encryption != 0, f&v23Grouping != 0, false, false
	}
	return f&v24Compression != 0, f&v24Encryption != 0, f&v24Grouping != 0, f&v24Unsync != 0, f&v24DataLen != 0
}

// printableFrameID reports whether every byte of id is printable ASCII, space included: the
// frame walk reads such a frame by its size, a conformant one or not.
func printableFrameID(id string) bool {
	for i := range len(id) {
		if id[i] < 0x20 || id[i] > 0x7E {
			return false
		}
	}
	return true
}

// preservedV22ID reports whether id is how an unknown ID3v2.2 frame is kept in a v2.3 tag: its
// three-character ID padded with a space ([padID]). Such a frame is opaque by design, not a
// malformed one.
func preservedV22ID(id string) bool {
	return len(id) == 4 && id[3] == ' ' && isUpperAlnum(id[0]) && isUpperAlnum(id[1]) && isUpperAlnum(id[2])
}

// isUpperAlnum reports whether c is an uppercase ASCII letter or a digit, the character
// class of an ID3 frame identifier. conformantFrameID, preservedV22ID and ownTextFrameKey
// share it.
func isUpperAlnum(c byte) bool {
	return c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}

// conformantFrameID reports whether id is a spec-conformant 4-character frame identifier:
// exactly four bytes, each A-Z or 0-9. It rejects a trailing space, so an unknown ID3v2.2
// frame preserved under a space-padded ID ("TXY " from padID) fails.
// decodeFrame uses it to mark such a re-read frame opaque; ownTextFrameKey builds on it.
func conformantFrameID(id string) bool {
	if len(id) != 4 {
		return false
	}
	for i := range 4 {
		if !isUpperAlnum(id[i]) {
			return false
		}
	}
	return true
}

// padID widens a 3-character identifier to four characters so it fits the
// v2.3/v2.4 header when an unknown v2.2 frame must be preserved.
func padID(id string) string {
	for len(id) < 4 {
		id += " "
	}
	return id[:4]
}

// clampPadding bounds padding so the rendered tag's payload (frames plus padding, after
// the 10-byte header) fits the sync-safe 28-bit size field. nonPad is the rendered
// non-padding size including that header (RenderedSize). It returns the clamped padding
// and whether a clamp was applied. An over-limit frame set, which CheckSize rejects
// first, yields maxPad 0 rather than a negative padding.
func clampPadding(nonPad, padSize int64) (int64, bool) {
	maxPad := max(0, int64(maxFrameSize)-(nonPad-10))
	if padSize > maxPad {
		return maxPad, true
	}
	return padSize, false
}

// Render assembles a full ID3v2 tag: the 10-byte header (no unsynchronisation,
// no extended header), the frames, and padding zeros. writeVersion is 3 or 4.
func Render(writeVersion byte, frames []Frame, padding int) []byte {
	fb := renderFrames(writeVersion, frames)
	// Clamp for direct Render callers: padding must not push frames+padding past the
	// 28-bit size field. RenderFrontTag clamps earlier and CheckSize checks the frame bytes.
	if clamped, _ := clampPadding(int64(len(fb))+10, int64(padding)); clamped < int64(padding) {
		padding = int(clamped)
	}
	out := renderHeader(writeVersion, int64(len(fb)+padding), 10+len(fb)+padding)
	out = append(out, fb...)
	return append(out, make([]byte, padding)...)
}

// renderFrames renders frames back to back for the write version.
func renderFrames(writeVersion byte, frames []Frame) []byte {
	var fb []byte
	for _, f := range frames {
		fb = append(fb, renderFrame(writeVersion, f)...)
	}
	return fb
}

// renderHeader renders the 10-byte header of a tag of writeVersion declaring size bytes behind it,
// with no flag set, into a slice of room bytes' capacity.
func renderHeader(writeVersion byte, size int64, room int) []byte {
	out := make([]byte, 0, room)
	out = append(out, 'I', 'D', '3', writeVersion, 0, 0)
	var sz [4]byte
	putSyncSafe(sz[:], size)
	return append(out, sz[:]...)
}

// RenderChunk renders t for a WAV or AIFF chunk in place of src, the tag the chunk held in srcLen
// bytes, nil for a new chunk. A tag that had padding keeps its size while the frames fit; padding
// in these chunks is not the caller's to set, so no other tag gets any and no option removes it.
func RenderChunk(t, src *Tag, srcLen int64) []byte {
	return Render(t.WriteVersion(), t.Frames(), int(ChunkPadding(t, src, srcLen)))
}

// ChunkPaddingAfter is the padding a WAV or AIFF id3 chunk holds once written, which is not the
// caller's to size: what src had when the chunk is kept, what the frames of t leave of it when
// it is rewritten in place of src ([ChunkPadding]; none for a new chunk), none when no chunk
// is emitted.
func ChunkPaddingAfter(t, src *Tag, srcLen int64, kept, emitted bool) int64 {
	switch {
	case kept:
		return FrontTagPadding(src)
	case emitted:
		return ChunkPadding(t, src, srcLen)
	}
	return 0
}

// ChunkPadding is the padding [RenderChunk] leaves in the chunk.
func ChunkPadding(t, src *Tag, srcLen int64) int64 {
	if src != nil && src.Padding() > 0 {
		if region, n := srcLen-src.behind, RenderedSize(t.Frames()); n <= region {
			return region - n
		}
	}
	return 0
}

// FramesEqual reports whether a and b hold the same frames in the same order.
func FramesEqual(a, b []Frame) bool {
	return slices.EqualFunc(a, b, func(x, y Frame) bool {
		return x.ID == y.ID && x.Flags == y.Flags && x.Opaque == y.Opaque && x.Status == y.Status &&
			x.Group == y.Group && x.HasGroup == y.HasGroup && bytes.Equal(x.Body, y.Body)
	})
}

// RenderedSize returns the on-disk length [Render] would emit for frames with no padding:
// a 10-byte tag header plus each frame's 10-byte header and body. Codecs that size
// padding by reuse-in-place use it instead of rendering the whole tag a second time. The
// length is independent of the write version; only the size field's encoding differs.
func RenderedSize(frames []Frame) int64 {
	total := int64(10) // tag header
	for _, f := range frames {
		total += int64(10 + f.renderedLen())
	}
	return total
}

// FrameNote is the dump --native note for one frame: what it is beyond its four-character
// id. A described frame (COMM, USLT, TXXX, GEOB) carries its identity in a description the id
// does not show, so a bare "COMM 20 B" line cannot tell an iTunes normalization block
// from a real comment, or show which descriptions [mapping.ID3TechnicalCommentDesc] keeps
// out of the canonical view. The description is a stored string, so it goes through
// [tag.SanitizeLine]. MP3 and AAC share it.
func FrameNote(f Frame) string {
	if f.Opaque {
		return "preserved (opaque)"
	}
	var desc string
	switch f.ID {
	case "COMM":
		desc, _, _ = decodeCommentFrame(f.Body)
	case "TXXX":
		desc, _, _ = decodeUserText(f.Body)
	case "USLT":
		desc, _, _ = decodeLangText(f.Body)
	case "GEOB":
		desc = decodeObjectDescription(f.Body)
	}
	var notes []string
	if desc != "" {
		notes = append(notes, "description: "+tag.SanitizeLine(desc))
	}
	if f.HasGroup {
		notes = append(notes, fmt.Sprintf("group 0x%02X", f.Group))
	}
	return strings.Join(notes, ", ")
}

// FramesNote is the native-view note for a described ID3v2 tag: its frame count, plus the
// byte count of a region the frame walk could not read (see [Tag.MalformedTail]) and whether
// its v2.4 frame sizes are plain integers, which a rewrite makes sync-safe. Padding
// is not counted as unparsed, but a malformed tail is not padding either; without it the
// block size would disagree with the frames listed under it. All four ID3-backed codecs
// render through it.
func FramesNote(t *Tag) string {
	if t == nil {
		return "0 frames"
	}
	_, tail := t.MalformedTail()
	note := fmt.Sprintf("%d frames", len(t.Frames())) + core.UnparsedNote(tail)
	if t.plainSizes {
		note += ", non-sync-safe frame sizes"
	}
	return note
}

// FrontTagPadding reports the free padding inside a front ID3v2 region, or 0 for a file
// with no front tag. ID3 padding lives inside the tag's declared size and has no block of
// its own, so this is what Document.Padding reports for the ID3-fronted codecs. The number
// is [Tag.Padding], measured at parse.
func FrontTagPadding(t *Tag) int64 {
	if t == nil {
		return 0
	}
	return t.Padding()
}

// renderFrame renders one frame's on-disk bytes for the write version. An opaque frame
// keeps its preserved flags; a normal frame writes its status byte and, in a group, the
// grouping flag and identity byte ahead of the body.
func renderFrame(writeVersion byte, f Frame) []byte {
	n := f.renderedLen()
	out := make([]byte, 0, 10+n)
	out = append(out, f.ID[:4]...)
	out = appendFrameSize(out, writeVersion, false, int64(n))
	switch {
	case f.Opaque:
		out = append(out, f.Flags[0], f.Flags[1])
	case f.HasGroup:
		group := byte(v23Grouping)
		if writeVersion == 4 {
			group = v24Grouping
		}
		out = append(out, f.Status, group, f.Group)
	default:
		out = append(out, f.Status, 0)
	}
	out = append(out, f.Body...)
	return out
}

// appendFrameSize appends the size field of a frame of n bytes in a tag of major version major: three
// bytes for v2.2, else four, plain or, for v2.4 where plain is false, sync-safe.
func appendFrameSize(out []byte, major byte, plain bool, n int64) []byte {
	if major == 2 {
		return append(out, byte(n>>16), byte(n>>8), byte(n))
	}
	if major == 4 && !plain {
		var sz [4]byte
		putSyncSafe(sz[:], n)
		return append(out, sz[:]...)
	}
	return binary.BigEndian.AppendUint32(out, uint32(n))
}

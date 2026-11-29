package asf

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"iter"
	"unicode/utf16"

	"github.com/colespringer/waxlabel/internal/bits"
	"github.com/colespringer/waxlabel/internal/core"
	"github.com/colespringer/waxlabel/waxerr"
)

// Object prefix: 16-byte GUID + 64-bit total size (includes the 24-byte prefix).
const objectHeaderLen = 24

// object is one ASF object: type and body after the 24-byte prefix.
type object struct {
	id   guid
	body []byte
}

// parent is a kind of object whose children are walked: its name, and the bytes of all such objects
// in a parse that no object could be read from, warned once however many objects hold them.
type parent struct {
	name   string
	unread int
}

// warn appends the warning for the bytes of p no object could be read from.
func (p parent) warn(ws []core.Warning) []core.Warning {
	if p.unread == 0 {
		return ws
	}
	return core.Warn(ws, core.WarnMalformedTagEntry,
		fmt.Sprintf("%d byte(s) of the %s Object could not be read as objects", p.unread, p.name))
}

// walkObjects yields, by their sizes, the objects in b: the part of an object of kind p its children
// fill, past the Header's count and reserved bytes or the Header Extension's reserved fields and
// data size. It stops at a Data Object, never a header child but in reach of the window [parse]
// reads for a header size past the end of the file; at the element limit, with a warning; and at
// bytes that are not a whole object, which it adds to p's unread bytes.
func (r *reading) walkObjects(p *parent, b []byte) iter.Seq[object] {
	return func(yield func(object) bool) {
		for n, pos := 0, 0; pos < len(b); n++ {
			at := b[pos:]
			if len(at) >= 16 && guid(at[:16]) == guidData {
				return
			}
			size := uint64(0) // too few bytes for a prefix
			if len(at) >= objectHeaderLen {
				size = binary.LittleEndian.Uint64(at[16:24])
			}
			if size < objectHeaderLen || size > uint64(len(at)) {
				p.unread += len(at)
				return
			}
			if bits.CheckElementCap(n, r.maxElements, "ASF objects") != nil {
				r.warnings = core.Warn(r.warnings, core.WarnElementCap,
					"the "+p.name+" Object has more objects than the element limit allows; the rest are not read")
				return
			}
			if !yield(object{id: guid(at[:16]), body: at[objectHeaderLen:size]}) {
				return
			}
			pos += int(size)
		}
	}
}

// parseHeaderObject validates the leading Header Object and returns the bytes its children fill.
// Prefix is object header + child count + two reserved bytes (30 bytes). The count is
// not read: ffmpeg leaves its Marker Object out of it, so the header's size bounds the walk.
func parseHeaderObject(b []byte) ([]byte, error) {
	if len(b) < 30 {
		return nil, fmt.Errorf("%w: ASF file shorter than a Header Object", waxerr.ErrInvalidData)
	}
	var id guid
	copy(id[:], b[0:16])
	if id != guidHeader {
		return nil, fmt.Errorf("%w: missing the ASF Header Object GUID", waxerr.ErrInvalidData)
	}
	size := binary.LittleEndian.Uint64(b[16:24])
	if size < 30 {
		return nil, fmt.Errorf("%w: ASF Header Object declares %d bytes", waxerr.ErrInvalidData, size)
	}
	if size > uint64(len(b)) {
		size = uint64(len(b)) // truncated: read what is present
	}
	return b[30:size], nil
}

// utf16String decodes UTF-16LE up to the first NUL, as Windows reads a string: ASF counts the
// terminator in the length. cut reports that more than NUL padding follows it.
func utf16String(b []byte) (s string, cut bool) {
	u := make([]uint16, 0, len(b)/2)
	for i := 0; i+1 < len(b); i += 2 {
		c := binary.LittleEndian.Uint16(b[i : i+2])
		if c == 0 {
			rest := b[i:]
			return string(utf16.Decode(u)), len(bytes.TrimRight(rest[:len(rest)&^1], "\x00")) > 0
		}
		u = append(u, c)
	}
	return string(utf16.Decode(u)), false
}

// Descriptor value types shared by Extended Content Description, Metadata, Library.
const (
	valUnicode = 0
	valBytes   = 1
	valBool    = 2
	valDWord   = 3
	valQWord   = 4
	valWord    = 5
)

// descriptorText renders a descriptor for the canonical model. Numerics as decimal;
// byte arrays have no text form (caller routes cover art or skips). cut reports a string read
// up to a NUL that more than padding follows ([utf16String]).
func descriptorText(valueType uint16, v []byte) (text string, cut, ok bool) {
	switch valueType {
	case valUnicode:
		text, cut = utf16String(v)
		return text, cut, true
	case valBool:
		// Spec says 32-bit; some writers emit 16. Accept either.
		var n uint64
		switch len(v) {
		case 2:
			n = uint64(binary.LittleEndian.Uint16(v))
		case 4:
			n = uint64(binary.LittleEndian.Uint32(v))
		default:
			return "", false, false
		}
		if n != 0 {
			return "1", false, true
		}
		return "0", false, true
	case valDWord:
		if len(v) < 4 {
			return "", false, false
		}
		return fmt.Sprint(binary.LittleEndian.Uint32(v)), false, true
	case valQWord:
		if len(v) < 8 {
			return "", false, false
		}
		return fmt.Sprint(binary.LittleEndian.Uint64(v)), false, true
	case valWord:
		if len(v) < 2 {
			return "", false, false
		}
		return fmt.Sprint(binary.LittleEndian.Uint16(v)), false, true
	}
	return "", false, false // valBytes and unrecognized
}

package id3

import (
	"strconv"
	"strings"
	"unicode/utf16"

	"github.com/colespringer/waxlabel/internal/core"
	"github.com/colespringer/waxlabel/tag"
)

// V1 is a decoded ID3v1 / ID3v1.1 tag, the fixed 128-byte trailer. It is read
// for the family view and preserved verbatim; ID3v2 is authoritative.
type V1 struct {
	Title   string
	Artist  string
	Album   string
	Year    string
	Comment string
	Track   int    // ID3v1.1 only (0 if absent)
	Genre   string // resolved name, or "" if unset/unknown
}

// v1Size is the length of an ID3v1 tag.
const v1Size = 128

// ParseV1 decodes a 128-byte ID3v1 trailer. ok is false if b is not a tag.
func ParseV1(b []byte) (*V1, bool) {
	if len(b) != 128 || string(b[:3]) != "TAG" {
		return nil, false
	}
	v := &V1{
		Title:  v1Field(b[3:33]),
		Artist: v1Field(b[33:63]),
		Album:  v1Field(b[63:93]),
		Year:   v1Field(b[93:97]),
	}
	comment := b[97:127]
	// ID3v1.1 stores the track number in the final two comment bytes when the
	// 29th is zero and the 30th is not.
	if comment[28] == 0 && comment[29] != 0 {
		v.Track = int(comment[29])
		comment = comment[:28]
	}
	v.Comment = v1Field(comment)
	if g, ok := genreName(int(b[127])); ok {
		v.Genre = g
	}
	return v, true
}

// v1Field decodes a fixed-width Latin-1 field, trimming trailing NULs and
// spaces.
func v1Field(b []byte) string {
	s := decodeLatin1(b)
	return strings.TrimRight(s, "\x00 ")
}

// LooksLikeID3v1 reports whether b is likely a 128-byte ID3v1/v1.1 trailer
// rather than audio bytes that begin with "TAG" at size-128. The 3-byte magic is too weak
// to gate an essence boundary: a false positive pulls the audio end back 128 bytes and
// drops real audio from the essence digest and structural fingerprint. It adds structural
// checks every real Latin-1/Windows-1252 tag passes but a random audio tail almost never
// does: the year is digits/space/NUL and the text fields carry no binary control bytes.
// The strict year is a trade-off: a non-standard year ("90s", "200?") is not detected and
// its 128 bytes count as audio. ParseV1 stays lenient for the display path.
func LooksLikeID3v1(b []byte) bool {
	if len(b) != 128 || string(b[:3]) != "TAG" {
		return false
	}
	// Year "YYYY": ASCII digits, space, or NUL padding.
	for _, c := range b[93:97] {
		if !(c >= '0' && c <= '9') && c != 0x20 && c != 0x00 {
			return false
		}
	}
	// Title, Artist, Album (contiguous b[3:93]): no binary control bytes.
	for _, c := range b[3:93] {
		if !v1TextByte(c) {
			return false
		}
	}
	// Comment b[97:127], with the ID3v1.1 carve-out: ParseV1 reads b[126] as a binary
	// track byte when b[125]==0 && b[126]!=0 (values like 3 fall in the rejected control
	// range), so validate only the 28-byte comment text there; otherwise the full 30
	// bytes are text.
	commentEnd := 127
	if b[125] == 0 && b[126] != 0 {
		commentEnd = 125
	}
	for _, c := range b[97:commentEnd] {
		if !v1TextByte(c) {
			return false
		}
	}
	return true
}

// BareV1 reports whether b opens with a block of an ID3v1 tag's length and magic, whatever its
// fields hold: Debian's id3v2 stores the low byte of each UTF-16 unit there, a control byte for
// Cyrillic or a curly quote, and other taggers a year that is none. Nothing in it tells it from
// audio, so it is a tag only where what stands around it says so: where the audio ends, or between
// joined streams ([PassJoint]).
func BareV1(b []byte) bool { return len(b) >= v1Size && string(b[:3]) == "TAG" }

// v1TextByte reports whether c is acceptable in an ID3v1 Latin-1 text field. It
// rejects only the C0/C1-style binary control bytes a real tag never contains,
// allowing NUL/space padding, tab/CR/LF, printable ASCII, and every high-bit
// Latin-1 byte (0x80-0xFF).
func v1TextByte(c byte) bool {
	switch {
	case c >= 1 && c <= 8:
		return false
	case c == 11 || c == 12:
		return false
	case c >= 14 && c <= 31:
		return false
	case c == 127:
		return false
	}
	return true
}

// Pairs returns the canonical key/value pairs ID3v1 supplies, in a stable order,
// skipping empty fields. Used to build the family/source view.
func (v *V1) Pairs() []struct {
	Key   tag.Key
	Value string
} {
	type kv = struct {
		Key   tag.Key
		Value string
	}
	var out []kv
	add := func(k tag.Key, val string) {
		if val != "" {
			out = append(out, kv{k, val})
		}
	}
	add(tag.Title, v.Title)
	add(tag.Artist, v.Artist)
	add(tag.Album, v.Album)
	add(tag.RecordingDate, v.Year)
	add(tag.Comment, v.Comment)
	add(tag.Genre, v.Genre)
	if v.Track > 0 {
		add(tag.TrackNumber, strconv.Itoa(v.Track))
	}
	return out
}

// width is how many bytes the ID3v1 field key reads from holds: 30 for the text fields, 28 for a
// v1.1 comment beside its track byte, 4 for the year, and 0 for the coded genre and track.
func (v *V1) width(key tag.Key) int {
	switch key {
	case tag.Title, tag.Artist, tag.Album:
		return 30
	case tag.Comment:
		if v.Track > 0 {
			return 28
		}
		return 30
	case tag.RecordingDate:
		return 4
	}
	return 0
}

// V1Echoes reports whether value, read from an ID3v1 field width bytes wide, echoes a value auth
// holds for key: that value cut to the width, as ID3v1 stores it (a title past 30 bytes, a date to
// its 4-digit year), trailing spaces aside and case folded, or the low bytes of its UTF-16 units, as
// Debian's id3v2 stores it. A width of 0 echoes nothing.
func V1Echoes(auth tag.TagSet, key tag.Key, value string, width int) bool {
	if width <= 0 {
		return false
	}
	return auth.AnyValue(key, func(v string) bool {
		if lowBytes(v, width) == value {
			return true
		}
		if r := []rune(v); len(r) > width {
			v = string(r[:width])
		}
		return core.EqualFoldValue(strings.TrimRight(v, " "), value)
	})
}

// lowBytes is what an ID3v1 field width bytes wide reads as where it holds the low byte of each
// UTF-16 unit of v.
func lowBytes(v string, width int) string {
	var field []byte
	for _, u := range utf16.Encode([]rune(v)) {
		if len(field) == width {
			break
		}
		field = append(field, byte(u))
	}
	return v1Field(field)
}

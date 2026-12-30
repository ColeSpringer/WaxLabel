package id3

import (
	"slices"
	"strings"

	"github.com/colespringer/waxlabel/internal/mapping"
	"github.com/colespringer/waxlabel/tag"
)

// DecodeText decodes a plain text frame's value(s) for callers outside the package, such
// as encoder-noise detection. It returns nil for non-text, TXXX, or opaque frames, and
// for TIPL and TMCL, whose bodies are NUL-separated function/name pairs. IPLS begins with
// 'I', so the leading-'T' check already excludes it.
func DecodeText(f Frame) []string {
	if f.Opaque || f.ID == "TXXX" || f.ID == "TIPL" || f.ID == "TMCL" || len(f.ID) == 0 || f.ID[0] != 'T' {
		return nil
	}
	return decodeTextFrame(f.Body)
}

// decodeTextFrame decodes a text frame body (encoding byte + values) into one or
// more strings.
func decodeTextFrame(body []byte) []string {
	if len(body) == 0 {
		return nil
	}
	enc := body[0]
	if !validEncoding(enc) {
		enc = encLatin1
	}
	return decodeStrings(enc, body[1:])
}

// decodeUserText decodes a TXXX frame: encoding, a description, then the
// value(s). It returns the description and values; the caller maps the
// description to a canonical key.
func decodeUserText(body []byte) (desc string, vals []string, ok bool) {
	if len(body) < 1 {
		return "", nil, false
	}
	enc := body[0]
	if !validEncoding(enc) {
		return "", nil, false
	}
	// Share byte-order state across the descriptor and values. Some foreign frames put a
	// UTF-16 BOM only on the descriptor, then omit it from the values.
	order := &utf16Order{}
	desc, rest, ok := cutEncodedTracked(enc, body[1:], order)
	if !ok {
		return "", nil, false
	}
	return desc, decodeStringsTracked(enc, rest, order), true
}

// decodeObjectDescription decodes the description of a GEOB frame, behind its encoding, its MIME type
// and its filename; "" where the body does not hold it.
func decodeObjectDescription(body []byte) string {
	if len(body) < 1 || !validEncoding(body[0]) {
		return ""
	}
	_, rest, ok := cutLatin1(body[1:])
	if ok {
		_, rest, ok = cutEncoded(body[0], rest)
	}
	if !ok {
		return ""
	}
	desc, _, _ := cutEncoded(body[0], rest)
	return desc
}

// decodeUFID decodes a UFID frame: an owner identifier (Latin-1, terminated)
// followed by the raw identifier bytes.
func decodeUFID(body []byte) (owner, id string, ok bool) {
	owner, rest, ok := cutLatin1(body)
	if !ok {
		return "", "", false
	}
	return owner, string(rest), true
}

// decodeCommentFrame decodes a COMM frame: encoding, a 3-byte language, a short
// description, then the comment text (possibly multi-value).
func decodeCommentFrame(body []byte) (desc string, vals []string, ok bool) {
	if len(body) < 4 {
		return "", nil, false
	}
	enc := body[0]
	if !validEncoding(enc) {
		return "", nil, false
	}
	// Share byte-order state across the descriptor and values. Some foreign frames put a
	// UTF-16 BOM only on the descriptor, then omit it from the values.
	order := &utf16Order{}
	desc, rest, ok := cutEncodedTracked(enc, body[4:], order) // skip the language bytes
	if !ok {
		return "", nil, false
	}
	return desc, decodeStringsTracked(enc, rest, order), true
}

// decodeLangText decodes a USLT frame: encoding, a 3-byte language, a content
// descriptor, then the lyrics text (newlines preserved, trailing terminators dropped).
func decodeLangText(body []byte) (desc, text string, ok bool) {
	if len(body) < 4 {
		return "", "", false
	}
	enc := body[0]
	if !validEncoding(enc) {
		return "", "", false
	}
	// Share byte-order state across the descriptor and text. Some foreign frames put a
	// UTF-16 BOM only on the descriptor, then omit it from the text.
	order := &utf16Order{}
	desc, rest, ok := cutEncodedTracked(enc, body[4:], order)
	if !ok {
		return "", "", false
	}
	tl := termLen(enc)
	for len(rest) >= tl && len(rest)%tl == 0 && indexTerm(rest[len(rest)-tl:], tl) == 0 {
		rest = rest[:len(rest)-tl]
	}
	return desc, decodeStringTracked(enc, rest, order), true
}

// involvedPerson is one function/name pair from a TIPL, TMCL or IPLS involved-people list, in
// which the involvement function (an instrument in TMCL) comes first and the person's name second.
type involvedPerson struct {
	Function string
	Name     string
}

// involvedFrame reports whether id is a frame of function/name pairs: v2.4's production credits
// and musicians, or v2.3's one list of both.
func involvedFrame(id string) bool { return id == "TIPL" || id == "TMCL" || id == "IPLS" }

// noRole is the function Picard gives a performer who has no role. TagLib reads nothing of a TMCL
// in which one is empty.
const noRole = "performer"

// credit is what pair p of the involved-people frame id reads as: the name under the key of its
// production role, or a PERFORMER value, the function as the role, but for noRole. Every pair of
// TMCL is a performer's, and so, as Picard reads them, is one of TIPL or IPLS whose function is no
// production role: v2.3 has the one list, which mutagen carries into TIPL whole.
func credit(id string, p involvedPerson) (tag.Key, string) {
	if id != "TMCL" {
		if k, ok := mapping.ID3InvolvedRoleKey(p.Function); ok {
			return k, p.Name
		}
	}
	c := tag.PerformerCredit{Name: p.Name, Role: p.Function}
	if strings.EqualFold(c.Role, noRole) {
		c.Role = ""
	}
	return tag.Performer, c.String()
}

// performersBesideRoles are the pairs of f, a TIPL or IPLS frame, that read as performers.
func performersBesideRoles(f Frame) []involvedPerson {
	if f.Opaque || f.ID != "TIPL" && f.ID != "IPLS" {
		return nil
	}
	return slices.DeleteFunc(decodeInvolvedPeople(f.Body), func(p involvedPerson) bool {
		k, _ := credit(f.ID, p)
		return k != tag.Performer
	})
}

// decodeInvolvedPeople decodes a TIPL, TMCL or IPLS body (an encoding byte then a NUL-separated
// function/name list) into ordered pairs. The body is byte-identical to a multi-value
// text frame, so it reuses decodeStrings and pairs the flat list as [func, name, ...]. A
// trailing unpaired function is dropped, as is a pair with an empty name (Picard's "and
// name" guard: a nameless involvement carries no data).
func decodeInvolvedPeople(body []byte) []involvedPerson {
	if len(body) == 0 {
		return nil
	}
	enc := body[0]
	if !validEncoding(enc) {
		enc = encLatin1
	}
	flat := decodeStrings(enc, body[1:])
	var out []involvedPerson
	for i := 0; i+1 < len(flat); i += 2 {
		if flat[i+1] == "" {
			continue // nameless involvement: nothing to project
		}
		out = append(out, involvedPerson{Function: flat[i], Name: flat[i+1]})
	}
	return out
}

// isDateFrame reports whether id is one of the date frames the projector
// composes into the canonical date keys, those [mapping.ID3RuleFrameKeys] reads as a date.
func isDateFrame(id string) bool {
	keys, ok := mapping.ID3RuleFrameKeys(id)
	return ok && tag.IsDateKey(keys[0])
}

// dateParts accumulates the date frames of either version so they can be
// composed into the three canonical date keys after the frame walk.
type dateParts struct {
	tyer, tdat, ttime, tory string // v2.3
	tdrc, tdrl, tdor        string // v2.4
}

func (d *dateParts) add(id string, vals []string) {
	v := ""
	if len(vals) > 0 {
		v = vals[0]
	}
	switch id {
	case "TYER":
		d.tyer = v
	case "TDAT":
		d.tdat = v
	case "TIME":
		d.ttime = v
	case "TORY":
		d.tory = v
	case "TDRC":
		d.tdrc = v
	case "TDRL":
		d.tdrl = v
	case "TDOR":
		d.tdor = v
	}
}

func (d *dateParts) emit(emit func(tag.Key, string, string)) {
	put := func(id, v string) { emit(ruleKeys(id)[0], v, id) }
	switch {
	case d.tdrc != "":
		put("TDRC", d.tdrc)
	case d.tyer != "":
		put("TYER", composeV23Date(d.tyer, d.tdat, d.ttime))
	}
	if d.tdrl != "" {
		put("TDRL", d.tdrl)
	}
	switch {
	case d.tdor != "":
		put("TDOR", d.tdor)
	case d.tory != "":
		put("TORY", d.tory)
	}
}

// composeV23Date assembles an ISO-8601 date from the v2.3 TYER (YYYY), TDAT
// (DDMM), and TIME (HHMM) frames, including only the parts that are present and
// well-formed.
func composeV23Date(year, ddmm, hhmm string) string {
	year = strings.TrimSpace(year)
	if len(year) != 4 || !allDigits(year) {
		return year
	}
	out := year
	if len(ddmm) == 4 && allDigits(ddmm) {
		dd, mm := ddmm[0:2], ddmm[2:4]
		out += "-" + mm + "-" + dd
		if len(hhmm) == 4 && allDigits(hhmm) {
			out += "T" + hhmm[0:2] + ":" + hhmm[2:4]
		}
	}
	return out
}

func allDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return len(s) > 0
}

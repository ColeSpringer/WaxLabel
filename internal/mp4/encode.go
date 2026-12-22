package mp4

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/colespringer/waxlabel/internal/core"
	"github.com/colespringer/waxlabel/internal/id3"
	"github.com/colespringer/waxlabel/internal/mapping"
	"github.com/colespringer/waxlabel/tag"
)

// buildItems renders the edited canonical tags into ilst items, appends the cover
// item(s) coverItemsToWrite resolved (re-encoded edited pictures or the parsed covr
// verbatim), then the preserved items (unknown atoms and foreign freeforms) in their
// original order.
func buildItems(edited tag.TagSet, covr []item, preserved []item, numericGenre bool) []item {
	var out []item
	consumed := map[tag.Key]bool{}

	for _, key := range edited.Keys() {
		if consumed[key] {
			continue
		}
		vals, _ := edited.Get(key)
		switch key {
		case tag.TrackNumber, tag.TrackTotal:
			consumed[tag.TrackNumber] = true
			consumed[tag.TrackTotal] = true
			if it, ok := pairItem("trkn", edited, tag.TrackNumber, tag.TrackTotal, true); ok {
				out = append(out, it)
			}
		case tag.DiscNumber, tag.DiscTotal:
			consumed[tag.DiscNumber] = true
			consumed[tag.DiscTotal] = true
			if it, ok := pairItem("disk", edited, tag.DiscNumber, tag.DiscTotal, false); ok {
				out = append(out, it)
			}
		case tag.Compilation:
			if it, ok := boolItem("cpil", vals); ok {
				out = append(out, it)
			}
		case tag.MediaType:
			if it, ok := intItem("stik", 1, vals); ok {
				out = append(out, it)
			}
		case tag.ITunesAdvisory:
			if it, ok := intItem("rtng", 1, vals); ok {
				out = append(out, it)
			}
		case tag.Movement:
			if it, ok := intItem("\xa9mvi", 2, vals); ok {
				out = append(out, it)
			}
		case tag.MovementTotal:
			if it, ok := intItem("\xa9mvc", 2, vals); ok {
				out = append(out, it)
			}
		case tag.BPM:
			if it, ok := tmpoItem(vals); ok {
				out = append(out, it)
			}
		case tag.ITunesGapless:
			if it, ok := boolItem("pgap", vals); ok {
				out = append(out, it)
			}
		case tag.ShowMovement:
			if it, ok := boolItem("shwm", vals); ok {
				out = append(out, it)
			}
		case tag.EpisodeNumber, tag.SeasonNumber:
			if len(vals) == 0 {
				continue
			}
			name := "tves"
			if key == tag.SeasonNumber {
				name = "tvsn"
			}
			it, ok := tvNumberItem(name, vals)
			if !ok {
				it = freeformItem(mapping.MP4KeyFreeform(key), vals)
			}
			out = append(out, it)
		default:
			if len(vals) == 0 {
				continue // present-but-empty: nothing to store
			}
			if key == tag.Genre {
				if it, ok := genreItem(vals, numericGenre); ok {
					out = append(out, it)
					continue
				}
			}
			if name, ok := mapping.MP4KeyText(key); ok {
				out = append(out, textItem(atomName(name), vals))
			} else {
				out = append(out, freeformItem(mapping.MP4KeyFreeform(key), vals))
			}
		}
	}

	out = append(out, covr...)
	return dedupePreservedItems(out, preserved)
}

// conflicts is what a rebuild does about the keys more than one item holds: items of several
// identities, or several of the identity read.
type conflicts struct {
	// frozen holds the keys of those the edit leaves alone. They are not rebuilt: every item
	// holding one is kept as it is, so the file's disagreement stays for the user to settle.
	frozen map[tag.Key]bool
	// settled records that the edit names such a key: its values not read go, or its several
	// items become one, a change the canonical view cannot show. removed counts the items that
	// go whole with values not read, and echoes those among them that only repeated the year
	// of a date read.
	settled bool
	removed int
	echoes  int
	// duplicated holds, by key (the number of a number and total), the items past the first
	// that it was read from when the edit names it: rebuilt, the key is one item.
	duplicated map[tag.Key]int
	// elsewhere holds the keys read from the second store alone, which the store written leaves
	// to it.
	elsewhere map[tag.Key]bool
	changed   map[tag.Key]bool // the keys the edit changes or names
}

// resolveConflicts settles each value an item holds without being read for it against the keys an
// edit changes. A track or disc number and its total are settled together, as one item can hold
// both.
func resolveConflicts(rd reading, changed map[tag.Key]bool) conflicts {
	c := conflicts{frozen: map[tag.Key]bool{}, duplicated: map[tag.Key]int{}, changed: changed}
	thawed := map[tag.Key]bool{}
	edited := func(group []tag.Key) bool {
		return slices.ContainsFunc(group, func(g tag.Key) bool { return changed[g] })
	}
	read := map[tag.Key]int{}
	for i := range rd.items {
		for _, k := range rd.keys[i] {
			if rd.read(i, k) {
				read[k]++
				continue
			}
			group, into := keyGroup(k), c.frozen
			if edited(group) {
				into, c.settled = thawed, true
			}
			for _, g := range group {
				into[g] = true
			}
		}
	}
	// A key read from several items is frozen too: rebuilt, they would be one item of several
	// values, and a reader that takes the last item would read the first value. An edit that
	// names the key settles it into that one item.
	for k, n := range read {
		group := keyGroup(k)
		switch {
		case n < 2:
		case edited(group):
			c.settled, c.duplicated[group[0]] = true, max(c.duplicated[group[0]], n-1)
		default:
			for _, g := range group {
				c.frozen[g] = true
			}
		}
	}
	for i := range rd.items {
		if !rd.shadowed(i) || !slices.ContainsFunc(rd.keys[i], func(k tag.Key) bool { return thawed[k] }) {
			continue
		}
		if slices.ContainsFunc(rd.results[i].contribs, func(c core.Contribution) bool { return !rd.echo(c) }) {
			c.removed++
		} else {
			c.echoes++
		}
	}
	return c
}

// keyGroup returns the keys one item can hold together with key.
func keyGroup(key tag.Key) []tag.Key {
	if num, ok := pairNumberKey(key); ok {
		return []tag.Key{num, tag.TotalKey(num)}
	}
	return []tag.Key{key}
}

// ops names what the edit removes, for the report, edited being the tags it leaves: the items
// of a key it clears are no duplicates of one that stays.
func (c conflicts) ops(edited tag.TagSet) []string {
	var ops []string
	if c.removed > 0 {
		ops = append(ops, fmt.Sprintf("%d conflicting ilst item%s removed", c.removed, pluralS(c.removed)))
	}
	duplicates := 0
	for k, n := range c.duplicated {
		if slices.ContainsFunc(keyGroup(k), edited.Has) {
			duplicates += n
		}
	}
	if duplicates > 0 {
		ops = append(ops, fmt.Sprintf("%d duplicate ilst item%s removed", duplicates, pluralS(duplicates)))
	}
	if c.echoes > 0 {
		ops = append(ops, fmt.Sprintf("%d year echo%s of an edited date removed", c.echoes, map[bool]string{true: "es"}[c.echoes > 1]))
	}
	return ops
}

// rebuilt returns the tags a rebuild renders: all but the frozen keys and those the second store
// alone holds.
func (c conflicts) rebuilt(ts tag.TagSet) tag.TagSet {
	if len(c.frozen)+len(c.elsewhere) == 0 {
		return ts
	}
	out := ts.Clone()
	for k := range c.frozen {
		out.Delete(k)
	}
	for k := range c.elsewhere {
		out.Delete(k)
	}
	return out
}

// respelled counts the items read whose keys the edit leaves alone and whose atom the rebuild
// did not write: their values moved to the atom of their key (a freeform DATE to the date atom).
func (c conflicts) respelled(rd reading, out []item) int {
	written := map[itemKey]bool{}
	for _, it := range out {
		written[itemIdentity(it)] = true
	}
	n := 0
	for i := range rd.items {
		if len(rd.keys[i]) == 0 || rd.shadowed(i) || written[rd.ids[i]] {
			continue
		}
		touched := slices.ContainsFunc(rd.keys[i], func(k tag.Key) bool {
			return slices.ContainsFunc(keyGroup(k), func(g tag.Key) bool { return c.changed[g] })
		})
		if !touched {
			n++
		}
	}
	return n
}

// reuseParsedItems puts the parsed item in place of each built one that says the same: the same
// atom holding the same values. The file's own encoding of a value (a trkn with no total field,
// an 8-byte disk, an implicit-typed text) then survives every edit that leaves the value alone.
func reuseParsedItems(built []item, parsed reading) []item {
	byID := map[itemKey][]int{}
	for i, r := range parsed.results {
		if r.owned && len(r.pics) == 0 {
			byID[parsed.ids[i]] = append(byID[parsed.ids[i]], i)
		}
	}
	for i, it := range built {
		cands := byID[itemIdentity(it)]
		if len(cands) == 0 {
			continue
		}
		r := decodeItem(it)
		for _, c := range cands {
			if p := parsed.results[c]; r.owned && r.numericGenre == p.numericGenre && slices.Equal(r.contribs, p.contribs) {
				built[i] = parsed.items[c]
				break
			}
		}
	}
	return built
}

// dedupePreservedItems appends the preserved items (unknown atoms and foreign freeforms
// kept verbatim) after the rebuilt canonical items, dropping any preserved item whose
// atom identity a rebuilt item already emits.
func dedupePreservedItems(built, preserved []item) []item {
	emitted := map[itemKey]bool{}
	for _, it := range built {
		emitted[itemIdentity(it)] = true
	}
	out := built
	for _, it := range preserved {
		if !emitted[itemIdentity(it)] {
			out = append(out, it)
		}
	}
	return out
}

// itemKey is an ilst item's de-duplication identity: the four-cc name, plus the mean
// and name of a freeform "----" atom.
type itemKey struct {
	name    [4]byte
	mean    string
	subName string
}

// mdtaItemKey keys an mdta item by its resolved key name rather than its four-byte
// index: the index is an artifact of the keys table, so two items naming the same key
// can carry different indices and must still de-duplicate.
func mdtaItemKey(key string) itemKey { return itemKey{subName: key} }

// itemIdentity keys an ilst item by the atom slot a rebuilt canonical item would
// occupy.
func itemIdentity(it item) itemKey {
	if it.mdta() {
		return mdtaItemKey(it.key)
	}
	if it.id() == "----" {
		mean, name, _, _ := parseMeanName(it.payload)
		return itemKey{name: it.name, mean: mean, subName: name}
	}
	return itemKey{name: it.name}
}

// covrItems returns the owned (successfully decoded) covr item(s) among parsed ilst
// items, so an edit that leaves the picture set unchanged can carry the original cover
// verbatim.
func covrItems(items []item) []item {
	var out []item
	for _, it := range items {
		if isCoverItem(it) && owned(it) {
			out = append(out, it)
		}
	}
	return out
}

// isCoverItem reports whether an item is cover art. An mdta store names it by keys index, so
// the four-cc test alone would miss it and a tag-only edit would carry no cover forward.
func isCoverItem(it item) bool {
	if it.mdta() {
		return isMdtaCoverKey(it.key)
	}
	return it.name == atomName("covr")
}

// coverWrite is the cover art a rebuild writes: the parsed items as they are, or fresh ones
// rendered from the edited pictures.
type coverWrite struct {
	items []item
	fresh bool
}

// coverItemsToWrite resolves the covr ilst item(s) to emit past the fast path. The sound track's own
// come into the store written where they are the ones read.
func coverItemsToWrite(d *doc, pics []core.Picture, picturesChanged bool) coverWrite {
	if !picturesChanged {
		if d.trackStore != nil && viewStores(d).trackCovers {
			return coverWrite{items: covrItems(d.trackStore.items), fresh: true}
		}
		return coverWrite{items: covrItems(d.items)}
	}
	if len(pics) > 0 {
		return coverWrite{items: []item{coverItem(pics)}, fresh: true}
	}
	return coverWrite{fresh: true}
}

// structuredSingleAtomKeys are the canonical keys buildItems routes to a structured
// single-value encoder rather than the per-value text/freeform path: the trkn/disk pair
// slots (pairItem packs each pair into one atom) and the boolean, integer, and BPM
// atoms (boolItem/intItem/tmpoItem read only the first value).
var structuredSingleAtomKeys = map[tag.Key]bool{
	tag.TrackNumber: true, tag.TrackTotal: true, tag.DiscNumber: true, tag.DiscTotal: true,
	tag.Compilation: true, tag.MediaType: true, tag.ITunesAdvisory: true, tag.BPM: true,
	tag.Movement: true, tag.MovementTotal: true, tag.ITunesGapless: true, tag.ShowMovement: true,
}

// multiValueDataKeys returns the canonical keys this edit writes as more than one MP4
// data atom.
func multiValueDataKeys(edited tag.TagSet) []tag.Key {
	var keys []tag.Key
	for _, key := range edited.Keys() {
		if structuredSingleAtomKeys[key] {
			continue
		}
		if vals, _ := edited.Get(key); len(vals) > 1 {
			keys = append(keys, key)
		}
	}
	return keys
}

// extraStructuredValues returns the structured single-atom keys holding more than one
// value. buildItems drops the surplus: every structured encoder consumes only the first
// value, or for trkn/disk the First of each slot key.
func extraStructuredValues(ts tag.TagSet) []droppedValue {
	var out []droppedValue
	for _, key := range ts.Keys() {
		if !structuredSingleAtomKeys[key] {
			continue
		}
		if vals, _ := ts.Get(key); len(vals) > 1 {
			out = append(out, droppedValue{Key: key, Value: strings.Join(vals[1:], " | ")})
		}
	}
	return out
}

// textItem builds a text item: one UTF-8 data atom per value.
func textItem(name [4]byte, vals []string) item {
	var payload []byte
	for _, v := range vals {
		payload = append(payload, renderData(typeUTF8, []byte(v))...)
	}
	return item{name: name, payload: payload}
}

// allGenreIndices resolves every value to its 0-based ID3v1 genre index, reporting
// false if any value is not a standard genre (so the field stays a text atom). It
// requires at least one value, mirroring the present-but-empty skip in buildItems.
func allGenreIndices(vals []string) ([]int, bool) {
	if len(vals) == 0 {
		return nil, false
	}
	indices := make([]int, 0, len(vals))
	for _, v := range vals {
		idx := id3.GenreIndex(v)
		if idx < 0 {
			return nil, false
		}
		indices = append(indices, idx)
	}
	return indices, true
}

// gnreItem builds the legacy numeric-genre item: one implicit-type (class 0) data
// atom per genre holding the 1-based ID3v1 index as a big-endian uint16, the exact
// form decodeGnre reads back (id3.GenreName(n-1)). The implicit type is what makes it
// a classic "gnre" rather than a UTF-8 text atom.
func gnreItem(indices []int) item {
	var payload []byte
	for _, idx := range indices {
		var v [2]byte
		binary.BigEndian.PutUint16(v[:], uint16(idx+1))
		payload = append(payload, renderData(typeImplicit, v[:])...)
	}
	return item{name: atomName("gnre"), payload: payload}
}

// genreItem builds the genre's ilst item: the legacy numeric "gnre" atom (a 1-based
// ID3v1 index) when the encoding was requested and every value resolves to a standard
// genre, else the text "\xa9gen" atom, which keeps a mix of standard and custom genres
// verbatim.
func genreItem(vals []string, numericGenre bool) (item, bool) {
	if len(vals) == 0 {
		return item{}, false
	}
	if numericGenre {
		if indices, ok := allGenreIndices(vals); ok {
			return gnreItem(indices), true
		}
	}
	name, ok := mapping.MP4KeyText(tag.Genre)
	if !ok {
		return item{}, false
	}
	return textItem(atomName(name), vals), true
}

// genreEncodingChanged reports whether writing the edited genre numerically would store
// it differently from the parsed ilst.
func genreEncodingChanged(source []item, edited tag.TagSet) bool {
	vals, _ := edited.Get(tag.Genre)
	built, bOK := genreItem(vals, true)
	sName, sPayload, sOK := findGenreItem(source)
	if !sOK || !bOK {
		return false
	}
	if sName != built.id() {
		return true
	}
	return sName == "gnre" && !bytes.Equal(sPayload, built.payload)
}

// numericGenreEncoding reports whether the rebuild writes the genre as the numeric gnre
// atom: because this edit asked for it, or because the parsed ilst already stores it
// that way and still holds the value being written.
func numericGenreEncoding(source []item, edited tag.TagSet, requested bool) bool {
	if requested {
		return true
	}
	name, payload, ok := findGenreItem(source)
	if !ok || name != "gnre" {
		return false
	}
	vals, _ := edited.Get(tag.Genre)
	built, ok := genreItem(vals, true)
	return ok && bytes.Equal(built.payload, payload)
}

// findGenreItem finds the genre item among parsed ilst items, returning its atom name and
// payload. Both spellings count: the text "\xa9gen" that mapping.MP4KeyText writes and the
// numeric "gnre" that gnreItem writes.
func findGenreItem(items []item) (name string, payload []byte, ok bool) {
	for _, it := range items {
		if it.name == atomName("\xa9gen") || it.name == atomName("gnre") {
			return it.id(), it.payload, true
		}
	}
	return "", nil, false
}

// freeformItem builds a "----" freeform item under the com.apple.iTunes mean.
func freeformItem(name string, vals []string) item {
	payload := renderLabel("mean", itunesMean)
	payload = append(payload, renderLabel("name", name)...)
	for _, v := range vals {
		payload = append(payload, renderData(typeUTF8, []byte(v))...)
	}
	return item{name: atomName("----"), payload: payload}
}

// pairItem builds a trkn/disk number/total atom. trkn carries a trailing
// reserved 16 bits (8-byte value); disk does not (6-byte value), matching iTunes.
func pairItem(name string, ts tag.TagSet, numKey, totKey tag.Key, trailing bool) (item, bool) {
	num, total := numTotal(ts, numKey, totKey)
	if num == 0 && total == 0 {
		return item{}, false
	}
	n := 8
	if !trailing {
		n = 6
	}
	v := make([]byte, n)
	binary.BigEndian.PutUint16(v[2:4], num)
	binary.BigEndian.PutUint16(v[4:6], total)
	return item{name: atomName(name), payload: renderData(typeImplicit, v)}, true
}

// intItem builds an unsigned iTunes integer atom (stik, rtng, ©mvi, ©mvc) from the
// canonical value (a decimal integer), rendered as width big-endian bytes. A value the
// atom's width cannot hold, or a non-numeric one, is rejected (item{}, false).
func intItem(name string, width int, vals []string) (item, bool) {
	if len(vals) == 0 {
		return item{}, false
	}
	n, err := strconv.ParseUint(strings.TrimSpace(vals[0]), 10, 64)
	if err != nil || n >= uint64(1)<<(8*width) {
		return item{}, false
	}
	v := make([]byte, width)
	for i := width - 1; i >= 0; i-- {
		v[i] = byte(n)
		n >>= 8
	}
	return item{name: atomName(name), payload: renderData(typeSignedInt, v)}, true
}

// tvNumberItem builds a TV season or episode atom, a signed 32-bit integer, from one value written
// as a plain decimal that fits. Any other value is the caller's to store as text: unlike the other
// integer atoms' keys, these take free text elsewhere, and nothing is dropped for the atom's sake.
func tvNumberItem(name string, vals []string) (item, bool) {
	if len(vals) != 1 {
		return item{}, false
	}
	n, err := strconv.ParseUint(vals[0], 10, 31)
	if err != nil || strconv.FormatUint(n, 10) != vals[0] {
		return item{}, false
	}
	return item{name: atomName(name), payload: renderData(typeSignedInt, binary.BigEndian.AppendUint32(nil, uint32(n)))}, true
}

// tmpoItem builds the iTunes "tmpo" BPM atom (a two-byte big-endian integer) from the
// canonical BPM value via tag.BPMStoredWhole, the stored-form decision the drop report
// (bpmValueDropped), the coercion report (bpmValueCoerced), and the diff fold share.
func tmpoItem(vals []string) (item, bool) {
	if len(vals) == 0 {
		return item{}, false
	}
	stored, _, ok := tag.BPMStoredWhole(vals[0])
	if !ok {
		return item{}, false
	}
	n, err := strconv.ParseUint(stored, 10, 16)
	if err != nil {
		return item{}, false
	}
	var b [2]byte
	binary.BigEndian.PutUint16(b[:], uint16(n))
	return item{name: atomName("tmpo"), payload: renderData(typeSignedInt, b[:])}, true
}

// boolItem builds a single-byte boolean atom (cpil) from a canonical boolean
// value (parsed the same way as the typed projection, so "TRUE"/" yes " agree).
func boolItem(name string, vals []string) (item, bool) {
	// Drop a present-empty value rather than fabricating a definite 0.
	if len(vals) == 0 || strings.TrimSpace(vals[0]) == "" {
		return item{}, false
	}
	b := byte(0)
	if tag.ParseBool(vals[0]) {
		b = 1
	}
	return item{name: atomName(name), payload: renderData(typeSignedInt, []byte{b})}, true
}

// coverItem builds a covr atom with one image data atom per picture.
func coverItem(pics []core.Picture) item {
	var payload []byte
	for _, p := range pics {
		payload = append(payload, renderData(coverType(p.MIME), p.Data)...)
	}
	return item{name: atomName("covr"), payload: payload}
}

// numTotal resolves the number/total a trkn/disk atom encodes.
func numTotal(ts tag.TagSet, numKey, totKey tag.Key) (num, total uint16) {
	numPart, totPart := resolvePairSlots(ts, numKey, totKey)
	return clampUint16(slotInt(numPart)), clampUint16(slotInt(totPart))
}

// slotInt parses a resolved trkn/disk slot as a plain integer (trimmed), treating any
// parse failure as 0.
func slotInt(s string) int {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil {
		return 0
	}
	return n
}

// clampUint16 returns n as a uint16, or 0 if it is out of range.
func clampUint16(n int) uint16 {
	if n < 0 || n > 0xFFFF {
		return 0
	}
	return uint16(n)
}

// droppedValue records a canonical (key, value) the iTunes atom encoders cannot
// represent and would otherwise drop.
type droppedValue struct {
	Key       tag.Key
	Value     string
	ZeroUnset bool
	Stored    string
}

// droppedValues returns the canonical values the iTunes encoders do not write at all: a
// trkn/disk slot outside the uint16 the atom holds (numTotal -> clampUint16), an
// integer-atom value intItem cannot store (non-numeric, or past the stik/rtng byte or
// ©mvi/©mvc uint16), or a BPM tmpoItem rejects (non-decimal, or past 65535).
func droppedValues(ts tag.TagSet) []droppedValue {
	var out []droppedValue
	out = appendDroppedPair(out, ts, tag.TrackNumber, tag.TrackTotal)
	out = appendDroppedPair(out, ts, tag.DiscNumber, tag.DiscTotal)
	// The integer atoms and BPM use the value-drop predicates exposed to transfer. An empty
	// value is exempt because it stores nothing; intItem/tmpoItem return no atom for a
	// value they reject.
	for _, d := range []struct {
		key     tag.Key
		dropped func(string) bool
	}{
		{tag.MediaType, mediaTypeValueDropped},
		{tag.ITunesAdvisory, advisoryValueDropped},
		{tag.Movement, movementValueDropped},
		{tag.MovementTotal, movementTotalValueDropped},
		{tag.BPM, bpmValueDropped},
	} {
		if v, ok := ts.First(d.key); ok && d.dropped(v) {
			out = append(out, droppedValue{Key: d.key, Value: strings.TrimSpace(v)})
		}
	}
	return out
}

// itunesDroppedValues, itunesCoercedValues and itunesExtraStructuredValues gate their
// iTunes-atom passes on the store: an mdta ilst holds every value as UTF-8 text, so nothing
// they model is lost or coerced there.
func itunesDroppedValues(ts tag.TagSet, itunes bool) []droppedValue {
	if !itunes {
		return nil
	}
	return droppedValues(ts)
}

func itunesCoercedValues(ts tag.TagSet, itunes bool) []droppedValue {
	if !itunes {
		return nil
	}
	return coercedValues(ts)
}

func itunesExtraStructuredValues(ts tag.TagSet, itunes bool) []droppedValue {
	if !itunes {
		return nil
	}
	return extraStructuredValues(ts)
}

// coercedValues returns the canonical values this edit stores in a normalized form
// because the iTunes atom cannot hold the literal. The boolean atoms (cpil, pgap, shwm)
// each hold a single byte, so boolItem coerces a non-boolean like "maybe" to 0 (false).
func coercedValues(ts tag.TagSet) []droppedValue {
	var out []droppedValue
	for _, c := range []struct {
		key     tag.Key
		coerced func(string) bool
	}{
		{tag.Compilation, compilationValueDropped},
		{tag.ITunesGapless, gaplessValueDropped},
		{tag.ShowMovement, showMovementValueDropped},
	} {
		if v, ok := ts.First(c.key); ok && c.coerced(v) {
			out = append(out, droppedValue{Key: c.key, Value: strings.TrimSpace(v), Stored: "0"})
		}
	}
	if v, ok := ts.First(tag.BPM); ok {
		if stored, coerced := bpmValueCoerced(v); coerced {
			out = append(out, droppedValue{Key: tag.BPM, Value: strings.TrimSpace(v), Stored: stored})
		}
	}
	return out
}

// resolvePairSlots resolves the two slots a trkn/disk number/total pair edits through
// tag.NumberTotalSplit, so it matches the canonical model and restoreUnstorableSlots,
// not a lenient cut on the first '/'.
func resolvePairSlots(ts tag.TagSet, numKey, totKey tag.Key) (numPart, totPart string) {
	numStr, _ := ts.First(numKey)
	totStr, _ := ts.First(totKey)
	if num, tot, split := tag.NumberTotalSplit(numKey, numStr); split {
		numPart, totPart = num, tot
	} else {
		numPart, totPart = strings.TrimSpace(numStr), ""
	}
	if totStr != "" {
		totPart = strings.TrimSpace(totStr)
	}
	return numPart, totPart
}

// appendDroppedPair adds the dropped slot(s) of one trkn/disk pair. It resolves the two
// slots via resolvePairSlots, so the report names the same slots the encoder reads.
func appendDroppedPair(out []droppedValue, ts tag.TagSet, numKey, totKey tag.Key) []droppedValue {
	numPart, totPart := resolvePairSlots(ts, numKey, totKey)
	// decodePair drops a literal 0 in either slot on read (its num>0/total>0 checks treat
	// 0 as unset), so a 0 written to a slot never round-trips. Report it per slot, not
	// only when the whole pair collapses to absent.
	out = appendSlotDrop(out, numKey, numPart)
	out = appendSlotDrop(out, totKey, totPart)
	return out
}

// appendSlotDrop records one trkn/disk slot the encoder would lose: a value the uint16
// atom cannot represent, or a literal 0, which decodePair drops on read so it never
// round-trips. MP4 keeps its 0-as-unset write semantics; this only reports the loss.
func appendSlotDrop(out []droppedValue, key tag.Key, slot string) []droppedValue {
	switch {
	case uint16ValueDropped(slot):
		return append(out, droppedValue{Key: key, Value: slot})
	case isRepresentableZero(slot):
		return append(out, droppedValue{Key: key, Value: strings.TrimSpace(slot), ZeroUnset: true})
	}
	return out
}

// isRepresentableZero reports whether a slot holds a present, parseable numeric zero
// such as "0", " 0 ", "+0", or "-0". That value fits uint16, but pairItem may still
// drop it by treating the whole pair as absent.
func isRepresentableZero(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" {
		return false
	}
	n, err := strconv.Atoi(s)
	return err == nil && n == 0
}

// slotValueDropped reports whether a resolved trkn/disk slot value is lost on write: a
// value the uint16 atom cannot hold, or a literal 0 (decodePair drops a 0 slot on read,
// so it never round-trips).
func slotValueDropped(s string) bool {
	return uint16ValueDropped(s) || isRepresentableZero(s)
}

// uint16ValueDropped reports whether the trimmed slot string holds a value the uint16
// trkn/disk atom cannot represent: a non-numeric value, a negative, or one past 65535.
func uint16ValueDropped(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" {
		return false
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return true
	}
	return n < 0 || n > 0xFFFF
}

// pairSlotKeys are the trkn/disk pair slots stored as fixed binary uint16 fields, in the
// order restoreUnstorableSlots scans them.
var pairSlotKeys = []tag.Key{tag.TrackNumber, tag.TrackTotal, tag.DiscNumber, tag.DiscTotal}

// restoreUnstorableSlots returns a copy of edited with any fixed-width slot whose edited
// value is unstorable restored from base, and the keys restored.
func restoreUnstorableSlots(base, edited tag.TagSet) (tag.TagSet, map[tag.Key]bool) {
	out := edited
	var restored map[tag.Key]bool
	restore := func(key tag.Key, dropped func(string) bool) {
		ev, _ := edited.First(key)
		if !dropped(ev) {
			return // storable, empty, or a representable 0: leave the edited slot as-is
		}
		bv, ok := base.First(key)
		if !ok || bv == "" || dropped(bv) {
			return // base has no storable value to restore for this slot
		}
		if restored == nil {
			out, restored = edited.Clone(), map[tag.Key]bool{}
		}
		out.Set(key, bv)
		restored[key] = true
	}
	for _, key := range pairSlotKeys {
		// A number left holding its total is judged by the number, which is what the
		// encoder stores of it ([resolvePairSlots]).
		restore(key, func(s string) bool {
			num, _, _ := tag.NumberTotalSplit(key, s)
			return uint16ValueDropped(num)
		})
	}
	restore(tag.MediaType, mediaTypeValueDropped)
	restore(tag.ITunesAdvisory, advisoryValueDropped)
	restore(tag.Movement, movementValueDropped)
	restore(tag.MovementTotal, movementTotalValueDropped)
	restore(tag.BPM, bpmValueDropped)
	return out, restored
}

// numberComponentDropped builds the transfer-layer value-drop predicate for a
// TRACKNUMBER or DISCNUMBER key.
func numberComponentDropped(k tag.Key) func(string) bool {
	return func(s string) bool {
		num, _, _ := tag.NumberTotalSplit(k, s)
		return slotValueDropped(num)
	}
}

// vocabValueDropped builds the value-drop predicate for a vocabulary atom such as stik or
// cpil. The transfer layer passes raw values for these keys, so trim here and exempt empty
// values, which store nothing.
func vocabValueDropped(k tag.Key, valid func(tag.Key, string) bool) func(string) bool {
	return func(val string) bool {
		v := strings.TrimSpace(val)
		return v != "" && !valid(k, v)
	}
}

// The per-key drop predicates shared by transfer grading and the writer's dropped-value and
// coercion reports.
var (
	mediaTypeValueDropped     = vocabValueDropped(tag.MediaType, tag.ValidMP4IntValue)
	advisoryValueDropped      = vocabValueDropped(tag.ITunesAdvisory, tag.ValidMP4IntValue)
	movementValueDropped      = vocabValueDropped(tag.Movement, tag.ValidMP4IntValue)
	movementTotalValueDropped = vocabValueDropped(tag.MovementTotal, tag.ValidMP4IntValue)
	bpmValueDropped           = vocabValueDropped(tag.BPM, tag.ValidBPMValue)
	compilationValueDropped   = vocabValueDropped(tag.Compilation, tag.ValidBooleanValue)
	gaplessValueDropped       = vocabValueDropped(tag.ITunesGapless, tag.ValidBooleanValue)
	showMovementValueDropped  = vocabValueDropped(tag.ShowMovement, tag.ValidBooleanValue)
)

// bpmValueCoerced reports whether a valid BPM value is stored in a normalized form: the
// tmpo atom holds a whole number, so a fraction rounds to nearest, and the warning
// fires only when rounding changes the numeric value ("174.99" -> "175" is coerced).
func bpmValueCoerced(val string) (stored string, coerced bool) {
	stored, roundChanged, ok := tag.BPMStoredWhole(val)
	if !ok || !roundChanged {
		return "", false
	}
	return stored, true
}

// renderData builds a "data" sub-atom: [size]["data"][version=0][type:24][locale=0][value].
func renderData(typ uint32, value []byte) []byte {
	b := make([]byte, 16+len(value))
	binary.BigEndian.PutUint32(b[0:4], uint32(16+len(value)))
	copy(b[4:8], "data")
	binary.BigEndian.PutUint32(b[8:12], typ&0x00FFFFFF) // version 0 in the high byte
	copy(b[16:], value)
	return b
}

// renderLabel builds a "mean" or "name" FullBox: [size][label][version/flags=0][text].
func renderLabel(label, text string) []byte {
	b := make([]byte, 12+len(text))
	binary.BigEndian.PutUint32(b[0:4], uint32(12+len(text)))
	copy(b[4:8], label)
	copy(b[12:], text)
	return b
}

// itemBytes renders a full ilst item atom from its name and payload.
func itemBytes(it item) []byte {
	return renderAtom(it.name, it.payload)
}

// renderAtom wraps a payload in an atom header: [size][name][payload].
const freeAtomHeaderLen = 8

func renderAtom(name [4]byte, payload []byte) []byte {
	b := make([]byte, 8+len(payload))
	binary.BigEndian.PutUint32(b[0:4], uint32(8+len(payload)))
	copy(b[4:8], name[:])
	copy(b[8:], payload)
	return b
}

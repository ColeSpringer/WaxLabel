package id3

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/colespringer/waxlabel/internal/core"
	"github.com/colespringer/waxlabel/internal/mapping"
	"github.com/colespringer/waxlabel/tag"
)

// musicBrainzOwner is the UFID owner identifier under which the MusicBrainz
// recording ID is stored.
const musicBrainzOwner = "http://musicbrainz.org"

// Projection is the canonical view decoded from an ID3v2 tag: tags, embedded pictures,
// navigation chapters, family/source entries, and parse facts the caller turns into
// warnings.
type Projection struct {
	Tags         tag.TagSet
	Pictures     []core.Picture
	Chapters     []core.Chapter
	SyncedLyrics []core.SyncedLyrics
	// Comments and Lyrics hold an item per text of each COMM and USLT frame read, in frame
	// order, with the frame's description and language.
	Comments, Lyrics []core.TextItem
	Families         []core.FamilyValue
	NumericGenre     bool
	Warnings         []core.Warning
	// Substituted holds, for each key a frame of which shows U+FFFD for bytes that are no text
	// in its encoding, the bodies of the key's frames as stored ([core.SubstitutedText]).
	Substituted map[tag.Key][]string
}

// EncoderNoise reports inherited-encoder warnings for the tag's TSSE/TENC frames (ffmpeg
// writes "Lavf..." there), the signature of a transcoded or acquired file, each keyed by the
// field that holds the stamp. The codecs that embed ID3v2 (MP3 and WAV) share it. A nil tag
// yields no warnings.
func EncoderNoise(t *Tag) []core.Warning {
	if t == nil {
		return nil
	}
	var ws []core.Warning
	for _, f := range t.Frames() {
		if f.ID != "TSSE" && f.ID != "TENC" {
			continue
		}
		key, _ := mapping.ID3FrameKey(f.ID)
		for _, v := range DecodeText(f) {
			if core.IsTranscoderStamp(v) {
				ws = core.WarnKeyed(ws, core.WarnInheritedEncoder, "inherited encoder stamp: "+core.WarnSnippet(v), key)
			}
		}
	}
	return ws
}

// RewriteBase selects the diff base for rebuilding an ID3 chunk inside a container that
// also has native metadata (WAV LIST/INFO, AIFF text chunks). WAV and AIFF share it so
// their rewrite rules stay aligned. With no existing ID3 chunk the base is empty, so the
// full promoted tag set is written; when the native metadata is being stripped the base
// is only the parsed ID3 frames, so native values count as additions; otherwise it is the
// merged projection, so unchanged frames are reused. srcTag is read only in the
// stripNative case, which implies id3Present.
func RewriteBase(base tag.TagSet, srcTag *Tag, id3Present, stripNative bool) tag.TagSet {
	switch {
	case !id3Present:
		return tag.NewTagSet()
	case stripNative:
		return Project(srcTag).Tags
	default:
		return base
	}
}

// Project decodes an ID3v2 tag into the canonical model. A nil tag projects to the
// empty Projection: a write that drops the front ID3v2 entirely (an edit clearing every
// frame, or a --legacy strip on a tagless file) passes nil here for the plan's result,
// which must equal a fresh parse of the now-tagless output.
func Project(t *Tag) Projection {
	if t == nil {
		return Projection{}
	}
	var contribs []core.Contribution
	var pics []core.Picture
	var comments, lyrics []core.TextItem
	var dp dateParts
	var warnings []core.Warning
	numeric := false

	// A frame header the walk could not get past stopped it, so everything from there on is
	// unread. Every ID3-backed codec projects through here and inherits the diagnostic.
	if id, n := t.MalformedTail(); id != "" {
		stop, ids := t.tailStop()
		warnings = core.WarnNamed(warnings, core.WarnMalformedTagEntry,
			fmt.Sprintf("the frame walk stops at %s; the %d byte(s) from there to the end of the tag could not be read", stop, n), ids)
	}
	if ids := nonStandardIDs(t.frames); len(ids) > 0 {
		quoted := make([]string, len(ids))
		for i, id := range ids {
			quoted[i] = strconv.Quote(id)
		}
		warnings = core.WarnNamed(warnings, core.WarnMalformedTagEntry, fmt.Sprintf(
			"frame(s) with a non-standard ID (%s) are kept verbatim but not read", strings.Join(quoted, ", ")), ids)
	}
	if r := t.Ignored(); r != "" {
		warnings = core.Warn(warnings, core.WarnMalformedTagEntry, r)
	}

	emit := func(key tag.Key, val, src string) {
		contribs = append(contribs, core.Contribution{Key: key, Value: val, Source: src})
	}

	// The credits TMCL lists, which TIPL may repeat: Picard leaves it a v2.3 tag's one list where it
	// saves the tag as v2.4 and has no production credit to write there.
	musicians := map[string]bool{}
	for _, f := range t.frames {
		if f.ID == "TMCL" && !f.Opaque {
			for _, p := range decodeInvolvedPeople(f.Body) {
				_, val := credit(f.ID, p)
				musicians[val] = true
			}
		}
	}

	for _, f := range t.frames {
		if f.Opaque {
			continue
		}
		switch {
		case f.ID == "APIC":
			if p, ok := decodeAPIC(f.Body); ok {
				pics = append(pics, p)
			} else {
				// A malformed APIC is dropped from the picture set; warn so dump and lint
				// report the bad cover, matching the FLAC PICTURE-block warning. decodeAPIC
				// returns only ok, so the message is static.
				warnings = core.WarnNamed(warnings, core.WarnInvalidPicture, "APIC: invalid picture data", []string{f.ID})
			}
		case f.ID == "TXXX":
			if desc, vals, ok := decodeUserText(f.Body); ok {
				key, kok := mapping.ID3TXXXKey(desc)
				if !kok {
					// The description is not representable as a canonical key (lowercase-only
					// or punctuation-bearing), so the frame is preserved but its value never
					// reaches the tag set. Warn so it does not vanish from every view.
					warnings = core.WarnInvalidKey(warnings, desc)
					continue
				}
				src := "TXXX\x00" + strings.ToUpper(strings.TrimSpace(desc))
				for _, v := range vals {
					// A TXXX:TRACKNUMBER holds "n/total" as TRCK does.
					contribs = core.AppendSplit(contribs, core.Contribution{Key: key, Value: v, Source: src})
				}
			}
		case f.ID == "UFID":
			if owner, id, ok := decodeUFID(f.Body); ok {
				if key, ok := mapping.ID3UFIDKey(owner); ok {
					emit(key, id, "UFID")
				}
			}
		case f.ID == "COMM" || f.ID == "USLT":
			// The source label is the frame ID, not the description: core.BuildFamilies reads
			// distinct values from distinct sources as a conflict, which a plain and a
			// described comment are not.
			desc, lang, texts, ok := textFrameItems(f)
			if !ok {
				continue
			}
			items := &comments
			if f.ID == "USLT" {
				items = &lyrics
			}
			key := ruleKeys(f.ID)[0]
			for _, text := range texts {
				emit(key, text, f.ID)
				*items = append(*items, core.TextItem{Text: text, Description: desc, Language: lang})
			}
		case f.ID == "TCON":
			key := ruleKeys(f.ID)[0]
			for _, v := range decodeTextFrame(f.Body) {
				names, wasNum := resolveGenres(v)
				numeric = numeric || wasNum
				for _, name := range names {
					if name != "" {
						emit(key, name, "TCON")
					}
				}
			}
		case f.ID == "TRCK" || f.ID == "TPOS":
			keys := ruleKeys(f.ID)
			emitNumTotal(emit, decodeTextFrame(f.Body), keys[0], keys[1], f.ID)
		case isDateFrame(f.ID):
			dp.add(f.ID, decodeTextFrame(f.Body))
		case involvedFrame(f.ID):
			// One function/name pair per credit; decodeInvolvedPeople drops nameless ones. The
			// performers share a label, as pairs spread over two frames are no conflict.
			for _, p := range decodeInvolvedPeople(f.Body) {
				key, val := credit(f.ID, p)
				src := f.ID
				if key == tag.Performer {
					if src != "TMCL" && musicians[val] {
						continue
					}
					src = "TMCL"
				}
				emit(key, val, src)
			}
		case f.ID == "MVIN":
			// Apple's movement number/total frame, an "n/total" pair like TRCK.
			keys := ruleKeys(f.ID)
			for _, v := range decodeTextFrame(f.Body) {
				num, total, _ := movementSplit(v)
				if num != "" {
					emit(keys[0], num, "MVIN")
				}
				if total != "" {
					emit(keys[1], total, "MVIN")
				}
			}
		default:
			key, ok := plainTextKey(f.ID)
			if !ok {
				continue // W***, POPM, PRIV, RVA2, GEOB, ...: kept in the native document, not read
			}
			for _, v := range decodeTextFrame(f.Body) {
				emit(key, v, f.ID)
			}
		}
	}

	// Compose the date frames gathered above into canonical date keys.
	dp.emit(emit)

	substituted, shown := substitutedValues(t)
	for _, k := range shown {
		warnings = core.WarnKeyed(warnings, core.WarnInvalidText,
			string(k)+" is not valid text in its frame's encoding; its invalid bytes are shown as U+FFFD", k)
	}

	// Decode CHAP/CTOC navigation chapters. See chapters.go for ordering rules.
	chapters, chapterWarnings := ProjectChapters(t)
	// Decode SYLT synchronized lyrics. See synced_lyrics.go.
	syncedLyrics, syncedWarnings := ProjectSyncedLyrics(t)

	return Projection{
		Tags:         core.BuildTagSet(contribs),
		Pictures:     pics,
		Chapters:     chapters,
		SyncedLyrics: syncedLyrics,
		Comments:     comments,
		Lyrics:       lyrics,
		Families:     core.BuildFamilies(contribs, core.FamilyID3v2),
		NumericGenre: numeric,
		Warnings:     append(append(chapterWarnings, syncedWarnings...), warnings...),
		Substituted:  substituted,
	}
}

// substitutedFrames maps each key a frame reads as that shows U+FFFD for bytes no text holds in its
// encoding to the names of such frames, in frame order, each once: a frame's ID, and a user text
// frame's description, as [core.WarnInvalidKey] and the name table name that field.
func (t *Tag) substitutedFrames() map[tag.Key][]string {
	out := map[tag.Key][]string{}
	for _, f := range t.frames {
		if f.Opaque || !frameSubstituted(f) {
			continue
		}
		name := f.ID
		if f.ID == "TXXX" {
			name, _, _ = decodeUserText(f.Body)
		}
		for _, k := range frameKeys(f) {
			if !slices.Contains(out[k], name) {
				out[k] = append(out[k], name)
			}
		}
	}
	return out
}

// substitutedValues finds the keys a text, user-text, comment or lyrics frame of which decodes
// with U+FFFD in place of bytes that are no text in its encoding, in frame order, and the
// bodies of every frame of each.
func substitutedValues(t *Tag) (values map[tag.Key][]string, keys []tag.Key) {
	for _, f := range t.frames {
		if f.Opaque || !frameSubstituted(f) {
			continue
		}
		for _, k := range frameKeys(f) {
			if _, seen := values[k]; !seen {
				if values == nil {
					values = map[tag.Key][]string{}
				}
				values[k], keys = nil, append(keys, k)
			}
		}
	}
	if values == nil {
		return nil, nil
	}
	for _, f := range t.frames {
		if f.Opaque {
			continue
		}
		for _, k := range frameKeys(f) {
			if _, bad := values[k]; bad {
				values[k] = append(values[k], string(f.Body))
			}
		}
	}
	return values, keys
}

// frameSubstituted reports whether the text of f decodes with a substitution.
func frameSubstituted(f Frame) bool {
	text := 1 // past the encoding byte
	switch {
	case f.ID == "COMM", f.ID == "USLT":
		text = 4 // and the language
	case !strings.HasPrefix(f.ID, "T"):
		return false
	}
	return len(f.Body) > text && textSubstituted(f.Body[0], f.Body[text:])
}

// textSubstituted reports whether data decodes in enc with U+FFFD standing for bytes that are
// no text: invalid UTF-8, or a UTF-16 surrogate with no partner. A U+FFFD the data spells is
// the text's own.
func textSubstituted(enc byte, data []byte) bool {
	switch enc {
	case encUTF8:
		return !utf8.Valid(data)
	case encUTF16, encUTF16BE:
		shown, stored := 0, 0
		for _, s := range decodeStrings(enc, data) {
			shown += strings.Count(s, string(utf8.RuneError))
		}
		for i := 0; i+1 < len(data); i += 2 {
			if a, b := data[i], data[i+1]; a == 0xFF && b == 0xFD || a == 0xFD && b == 0xFF {
				stored++
			}
		}
		return shown > stored
	}
	return false
}

// textFrameItems decodes a COMM or USLT frame the canonical view reads as COMMENT or LYRICS: its
// description, its modeled language ([frameLanguage]) and its texts. A described comment, as
// Windows Explorer writes one, is still a comment; ok is false for any other frame, one that does
// not decode, and a comment under a machine description (iTunes normalization, ReplayGain).
func textFrameItems(f Frame) (desc, lang string, texts []string, ok bool) {
	if f.Opaque {
		return "", "", nil, false
	}
	switch f.ID {
	case "COMM":
		desc, texts, ok = decodeCommentFrame(f.Body)
		ok = ok && !mapping.ID3TechnicalCommentDesc(desc)
	case "USLT":
		var text string
		desc, text, ok = decodeLangText(f.Body)
		texts = []string{text}
	}
	if !ok {
		return "", "", nil, false
	}
	return desc, frameLanguage(string(f.Body[1:4])), texts, true
}

// carried reports whether the canonical view carries all of f's content, f read from a tag of the
// given major version, root reporting whether f is that tag's root table of contents ([rootTOC]):
// a frame it reads as a key, a well-formed picture, a chapter holding no more than its times and
// title, the root table holding only its child list, a lyrics SYLT. A frame it keeps without
// reading (a URL, POPM, PRIV, a machine-described comment, an opaque frame), or reads in part, is
// not carried, so dropping it loses content.
func carried(f Frame, major byte, root bool) bool {
	if f.Opaque {
		return false
	}
	switch f.ID {
	case "APIC":
		return validAPIC(f.Body)
	case "CHAP":
		return chapCarried(f.Body, max(major, 3))
	case "CTOC":
		return tocCarried(f.Body, root)
	case "SYLT":
		return syltProjectsLyrics(f.Body)
	}
	return len(frameKeys(f)) > 0
}

// uncarried lists the frames of t the canonical view does not carry whole ([carried]).
func (t *Tag) uncarried() []Frame {
	root := rootTOC(t.frames)
	var out []Frame
	for i, f := range t.frames {
		if !carried(f, t.srcVersion, i == root) {
			out = append(out, f)
		}
	}
	return out
}

// nonStandardIDs lists, in frame order and each once, the IDs of frames kept opaque because their
// ID is not A-Z and 0-9. An unknown ID3v2.2 frame kept under its space-padded ID is not one: that
// form is how this package preserves it.
func nonStandardIDs(frames []Frame) []string {
	var ids []string
	seen := map[string]bool{}
	for _, f := range frames {
		if !conformantFrameID(f.ID) && !preservedV22ID(f.ID) && !seen[f.ID] {
			seen[f.ID] = true
			ids = append(ids, f.ID)
		}
	}
	return ids
}

// ruleKeys returns the keys mapping lists for a frame read by a rule of its own.
func ruleKeys(id string) []tag.Key {
	keys, _ := mapping.ID3RuleFrameKeys(id)
	return keys
}

// plainTextKey returns the key a plain text frame reads as: the one mapping lists (MVNM's though it
// is not T-prefixed), else, for a T frame, the custom key its ID spells.
func plainTextKey(id string) (tag.Key, bool) {
	if k, ok := mapping.ID3FrameKey(id); ok {
		return k, true
	}
	if !strings.HasPrefix(id, "T") {
		return "", false
	}
	k, err := tag.ParseKey(strings.TrimSpace(id))
	return k, err == nil
}

// emitNumTotal splits text values that hold a number and its total ("n/total", "n of
// total") into a number key and a total key via the shared [tag.NumberTotalSplit], so the
// split and its validity gate match the edit-time pair normalization and the other read
// paths. A malformed pair ("abc/1", "1/2/3") stays verbatim on the number key; a
// well-formed "4/9" splits and keeps leading zeros.
func emitNumTotal(emit func(tag.Key, string, string), vals []string, numKey, totKey tag.Key, src string) {
	for _, v := range vals {
		num, total, _ := tag.NumberTotalSplit(numKey, v)
		if num != "" {
			emit(numKey, num, src)
		}
		if total != "" {
			emit(totKey, total, src)
		}
	}
}

// movementSplit splits an MVIN "number/total" value into its number and total, the
// movement analog of [tag.NumberTotalSplit], which is gated to the track/disc keys. A
// value splits only when it contains a '/', each side is empty or a valid movement
// integer ([tag.ValidMP4IntValue]: unsigned, within uint16), and the sides are not both
// empty; anything else (no slash, "abc/1", a bare "/") stays whole on the number side
// with split=false, matching NumberTotalSplit's malformed-stays-verbatim contract. The
// MVIN read case and composeMovementPair share it.
func movementSplit(v string) (num, total string, split bool) {
	if !strings.ContainsRune(v, '/') {
		return v, "", false
	}
	n, t := tag.SplitNumberTotal(v)
	if n == "" && t == "" {
		return v, "", false
	}
	valid := func(s string) bool { return s == "" || tag.ValidMP4IntValue(tag.Movement, s) }
	if !valid(n) || !valid(t) {
		return v, "", false
	}
	return n, t, true
}

// LegacyV1Families projects a preserved ID3v1 run, one or more stacked 128-byte tags, into
// legacy family entries, every tag in file order. MP3, raw AAC, FLAC, and the APEv2-native
// containers all carry one as a non-authoritative trailer, so the projection lives here rather
// than being written out per codec. A field that holds what ID3v1 can store of a value auth
// holds ([V1Echoes]) agrees with it.
func LegacyV1Families(auth tag.TagSet, raw []byte) []core.FamilyValue {
	var out []core.FamilyValue
	for block := range slices.Chunk(raw, 128) {
		v1, ok := ParseV1(block)
		if !ok {
			continue
		}
		var contribs []core.Contribution
		for _, p := range v1.Pairs() {
			contribs = append(contribs, core.Contribution{Key: p.Key, Value: p.Value})
		}
		fams := core.LegacyFamilies(auth, core.FamilyID3v1, contribs)
		for i, f := range fams {
			fams[i].Selected = f.Selected || V1Echoes(auth, f.Key, f.Values[0], v1.width(f.Key))
		}
		out = append(out, fams...)
	}
	return out
}

// LegacyV2View is a stray leading tag's legacy view ([LegacyV2Families]).
type LegacyV2View struct {
	Families []core.FamilyValue
	// Content is what the tag holds beside its family entries, one entry when it holds any: its
	// pictures, chapters and synced lyrics and its comment and lyric items.
	Content []core.LegacyContent
	// Warnings are what reading the tag raised, as an MP3 owning it warns, the tag named legacy and
	// no key named ([core.LegacyWarnings]). A tag that is its header alone adds none:
	// [ReadFrontStray] reports why it is.
	Warnings []core.Warning
	// Opaque reports content the canonical set does not fold in, which a legacy strip cannot prove
	// redundant: pictures, chapters or synced lyrics, a comment's or lyric's description or
	// language ([beyondDefault]), or what Uncarried reports.
	Opaque bool
	// Uncarried reports content neither Families nor Content carries: a frame the canonical view
	// does not carry whole ([carried]), or bytes it could not read.
	Uncarried bool
	// Read is what reading the tag could not take, for the native view ([Stray.Entries]).
	Read StrayRead
}

// StrayRead is what reading a stray tag's legacy view could not take: how many of its bytes could not
// be read, all of a tag that does not parse or is ignored whole ([Tag.Ignored]), which is opaque with
// no entries, and the frames the canonical view does not carry whole ([carried]), in frame order, as
// the native view lists them ([core.NotReadEntry]).
type StrayRead struct {
	Unread int64
	Frames []core.NativeEntry
}

// unreadOf parses raw, a tag the chain's resolution read as span, as its legacy view does, and
// returns it, nil where it is not parsed, with how many of its bytes could not be read: all of a tag
// that is not parsed, a major version no specification defines being ignored as an MP3 owning it
// ignores it ([readSpan]), or that is ignored whole ([Tag.Ignored]); else those from where its frame
// walk stopped ([Tag.MalformedTail]).
func unreadOf(raw []byte, span core.LeadingSpan, maxElements int) (*Tag, int64) {
	if len(raw) < 10 || !span.HeaderOnly && (raw[3] < 2 || raw[3] > 4) {
		return nil, int64(len(raw))
	}
	t, err := parseSpan(raw, span, maxElements)
	switch {
	case err != nil:
		return nil, int64(len(raw))
	case t.Ignored() != "":
		return t, int64(len(raw))
	}
	_, unread := t.MalformedTail()
	return t, unread
}

// strayBlock names a stray leading tag in its legacy warnings ([core.LegacyWarnings]).
const strayBlock = "leading ID3v2 tag"

// LegacyV2Families reads s, a preserved, non-authoritative ID3v2 tag, as the chain's resolution
// read it, into its legacy view. The stray leading tag of FLAC, Ogg, WavPack, Monkey's Audio,
// Musepack, WAV, AIFF, Matroska, MP4 and ASF takes this path.
func LegacyV2Families(auth tag.TagSet, s Stray, maxElements int) LegacyV2View {
	t, unread := unreadOf(s.Raw, s.span, maxElements)
	switch {
	case len(s.Raw) < 10: // no header: no tag at all, else bytes that cannot be one
		return LegacyV2View{Opaque: len(s.Raw) > 0, Uncarried: len(s.Raw) > 0, Read: StrayRead{Unread: unread}}
	case t == nil && !s.span.HeaderOnly && (s.Raw[3] < 2 || s.Raw[3] > 4):
		return LegacyV2View{Opaque: true, Uncarried: true, Read: StrayRead{Unread: unread},
			Warnings: core.LegacyWarnings(core.Warn(nil, core.WarnMalformedTagEntry, undefinedVersion(s.Raw[3])), strayBlock)}
	case t == nil:
		return LegacyV2View{Opaque: true, Uncarried: true, Read: StrayRead{Unread: unread}}
	}
	proj := Project(t)
	var contribs []core.Contribution
	for _, k := range proj.Tags.Keys() {
		vals, _ := proj.Tags.Get(k)
		for _, v := range vals {
			contribs = append(contribs, core.Contribution{Key: k, Value: v})
		}
	}
	// A region the frame walk could not read, a tag ignored whole (a v2.2 compression flag), or
	// a frame the canonical view keeps without reading (a rating, private data, a frame of a
	// non-standard ID) is content nothing can prove redundant; a strip would destroy it, so the
	// container is opaque. Without this an ignored tag would project nothing and read as
	// provably empty.
	// Why a tag is its header alone is reported where the chain is read ([ReadFrontStray]); the
	// header's own parse would report it again.
	if s.span.HeaderOnly {
		proj.Warnings = nil
	}
	// The owner names text that shows U+FFFD by its key alone, which the legacy copy drops; it
	// names the fields instead.
	var frames map[tag.Key][]string
	for i, w := range proj.Warnings {
		if w.Code == core.WarnInvalidText && len(w.NativeNames) == 0 && len(w.Keys) == 1 {
			if frames == nil {
				frames = t.substitutedFrames()
			}
			proj.Warnings[i].NativeNames = frames[w.Keys[0]]
		}
	}
	var notRead []core.NativeEntry
	for _, f := range t.uncarried() {
		notRead = append(notRead, core.NotReadEntry(f.ID, len(f.Body)))
	}
	uncarried := unread > 0 || len(notRead) > 0
	return LegacyV2View{
		Families: core.LegacyFamilies(auth, core.FamilyID3v2, contribs),
		Content: core.AppendLegacy(nil, core.LegacyContent{Family: core.FamilyID3v2, Pictures: proj.Pictures, Chapters: proj.Chapters,
			SyncedLyrics: proj.SyncedLyrics, Comments: proj.Comments, Lyrics: proj.Lyrics}),
		Warnings: core.LegacyWarnings(proj.Warnings, strayBlock),
		Opaque: uncarried || len(proj.Pictures) > 0 || len(proj.Chapters) > 0 || len(proj.SyncedLyrics) > 0 ||
			slices.ContainsFunc(proj.Comments, beyondDefault) || slices.ContainsFunc(proj.Lyrics, beyondDefault),
		Uncarried: uncarried,
		Read:      StrayRead{Unread: unread, Frames: notRead},
	}
}

package core

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/colespringer/waxlabel/tag"
)

// WarningCode categorizes non-fatal parse/plan conditions. WaxLabel warns instead of silent loss.
type WarningCode uint8

const (
	WarnUnknown WarningCode = iota
	// WarnStrayLeadingID3: ID3v2 before a stream or container that owns none there (FLAC, Ogg,
	// WavPack, Monkey's Audio, Musepack, WAV, AIFF, Matroska, MP4, ASF).
	// Preserved by default. Read path.
	WarnStrayLeadingID3
	// WarnTrailingID3v1: trailing 128-byte ID3v1. Preserved. Read path.
	WarnTrailingID3v1
	// WarnLegacyAPE: APEv2 alongside native tags. Read path.
	WarnLegacyAPE
	// WarnMultipleVorbisComment: extra comment blocks; first wins on rewrite. Read path.
	WarnMultipleVorbisComment
	// WarnInheritedEncoder: transcoder encoder stamp (Lavf/Lavc). Read path. Warning.Keys may name
	// the key the stamp reads under, and must where that is not ENCODER: lint --fix reaches a stamp
	// with no key (ENCODER's, a vendor string's, a WAV ISFT item's) or keyed ENCODER, and no other.
	WarnInheritedEncoder
	// WarnDistrustedBlockSize: declared block size disagreed with content. Read path.
	WarnDistrustedBlockSize
	// WarnUnknownBlock: unrecognized metadata block preserved verbatim. Read path.
	WarnUnknownBlock
	// WarnInvalidPicture: picture block not fully interpreted. Read path.
	WarnInvalidPicture
	// WarnConflictingFamilies: families disagree on one canonical key. Read path.
	WarnConflictingFamilies
	// WarnNumericGenre: numeric genre mapped to name on read. Read path.
	WarnNumericGenre
	// WarnChainedStream: streams of a kind of their own follow the first: a chained Ogg file, which
	// is read-only with no essence digest, or an MP3 or ADTS stream joined of several sample rates,
	// versions, layers, profiles or channel counts, which is neither. Properties but the length and
	// bitrate are the first's. Read path.
	WarnChainedStream
	// WarnID3MultiValue: multi-value written NUL-separated in ID3v2.3. Write path; not --strict.
	WarnID3MultiValue
	// WarnDuplicateTagBlock: duplicate tag container; first wins on rewrite. Read path.
	WarnDuplicateTagBlock
	// WarnChapterSourceConflict: MP4 chapter representations disagree. Read path.
	WarnChapterSourceConflict
	// WarnChaptersStale: obsolete; chapter edits rebuild both MP4 stores. Stable surface only.
	WarnChaptersStale
	// WarnChapterTitleTruncated: title trimmed to container limit on write. Plan; keyed N/A.
	WarnChapterTitleTruncated
	// WarnChaptersFlattened: nested/extra chapter structure dropped on projection. Read path.
	WarnChaptersFlattened
	// WarnNoAudioFrames: no decodable audio (tag-only or truncated). Read path.
	WarnNoAudioFrames
	// WarnTruncatedAudio: declared audio extends past file. Read path.
	WarnTruncatedAudio
	// WarnChapterPastDuration: chapter start past duration. Edit or lint. Keyless.
	WarnChapterPastDuration
	// WarnDuplicateChapter: duplicate chapter start times. Edit or lint. Keyless.
	WarnDuplicateChapter
	// WarnSingleValuedMulti: single-valued key holds multiple values after edit. Plan; Warning.Keys.
	WarnSingleValuedMulti
	// WarnDuplicatePicture: edit added duplicate image bytes. Plan; matches linter code.
	WarnDuplicatePicture
	// WarnMultipleFrontCovers: edit added second front cover. Plan; matches linter code.
	WarnMultipleFrontCovers
	// WarnPictureMetadataDropped: destination drops picture role/description, or under
	// [WriteOptions.AllowUnwritableDrop] an added picture's description no format stores is
	// cleared. Plan; keyless.
	WarnPictureMetadataDropped
	// WarnLegacyConflict: edit diverges from preserved legacy container. Plan; remedy --legacy strip.
	WarnLegacyConflict
	// WarnValueDropped: value cannot be encoded; lost on write. Under
	// [WriteOptions.AllowUnwritableDrop] also the edit of a key that is no key, or whose values
	// or qualifiers no writer stores as given. Plan; Warning.Keys; --strict.
	WarnValueDropped
	// WarnNativeValueReduced: multi-value reduced in native slot; full set in ID3. Write path.
	WarnNativeValueReduced
	// WarnValueReduced: partial-write fidelity loss when projection differs. Plan; Warning.Keys.
	WarnValueReduced
	// WarnChapterEndsDropped: rewrite dropped explicit chapter ends (Matroska). Plan; keyless.
	WarnChapterEndsDropped
	// WarnPaddingClamped: padding request exceeded format cap. Write path; keyless.
	WarnPaddingClamped
	// WarnTagStructureDropped: edited Matroska tag lost language/binary/nesting. Plan; Warning.Keys; --strict.
	WarnTagStructureDropped
	// WarnChapterStartOverflow: chapter time clamped to 32-bit field. Write path; keyless.
	WarnChapterStartOverflow
	// WarnChapterMetadataDropped: chapter edit loses fields per [ChapterLoss]. Plan; keyless.
	WarnChapterMetadataDropped
	// WarnOversizedChunk: RIFF/IFF chunk body clamped at EOF. Read path; not audio truncation.
	WarnOversizedChunk
	// WarnSyncedLyricsTimestampFormat: non-ms SYLT skipped on read. Read path; keyless.
	WarnSyncedLyricsTimestampFormat
	// WarnSyncedLyricsContentType: non-lyric SYLT skipped. Read path; keyless.
	WarnSyncedLyricsContentType
	// WarnSyncedLyricsMetadataDropped: LRC/SYLT per-set metadata loss on write. Plan; keyless.
	WarnSyncedLyricsMetadataDropped
	// WarnSyncedLyricsTimestampClamped: SYLT/LRC timestamp clamped. Write path; keyless.
	WarnSyncedLyricsTimestampClamped
	// WarnInvalidTagKey: native field the canonical tags do not carry; preserved in file. Its name
	// maps to no key, or it is an MP4 keys item holding no text where a key would show it
	// (Warning.Keys where that key is a known one). Read; Warning.NativeNames.
	WarnInvalidTagKey
	// WarnNumberTotalConflict: the total a number holds ("3/12", "3 of 12") and the explicit total
	// disagree, or the total is cleared beside it. Edit only; Warning.Keys; not --strict.
	WarnNumberTotalConflict
	// WarnValueCoerced: value normalized instead of dropped (vs WarnValueDropped). Plan; Warning.Keys; --strict.
	WarnValueCoerced
	// WarnChapterOverlapReconciled: edit overlap truncated stale end. Plan; keyless; not --strict.
	WarnChapterOverlapReconciled
	// WarnSyncedLyricsTruncated: per-set line cap exceeded on read (SYLT/LRC). Read; keyless.
	WarnSyncedLyricsTruncated
	// WarnSyncedLyricsUnsupported: no synced-lyrics store; whole set dropped. Under
	// [WriteOptions.AllowUnwritableDrop] also a set no writer stores as given, or the sets past
	// the count the format holds. Plan discard; keyless; --strict.
	WarnSyncedLyricsUnsupported
	// WarnPictureUnsupported: format cannot store cover; picture dropped. Under
	// [WriteOptions.AllowUnwritableDrop] also an added picture no writer stores as given (a
	// second icon, past the format's size, no recognized image). Plan discard; keyless; --strict.
	WarnPictureUnsupported
	// WarnChaptersUnsupported: no chapter store; list dropped. Under
	// [WriteOptions.AllowUnwritableDrop] also a list no writer stores as given (its text, its
	// times, its count). Plan discard; keyless; --strict.
	WarnChaptersUnsupported
	// WarnMP4MultiValue: MP4 multi-value round-trips but many readers show first only. Plan; Warning.Keys; not --strict.
	WarnMP4MultiValue
	// WarnSyncedLyricsLineDropped: LRC input lines dropped as unrecognized. Plan; keyless; --strict.
	WarnSyncedLyricsLineDropped
	// WarnPictureSelectorMiss: remove-by-role matched nothing. Plan discard; keyless; --strict.
	WarnPictureSelectorMiss
	// WarnFragmented: MP4 moof; unwritable, digest degraded. Read; keyless.
	WarnFragmented
	// WarnInvalidText: text that is not valid in its encoding, decoded via a legacy code page
	// or shown with U+FFFD in place of the invalid bytes (Warning.Keys where a key reads it).
	// Read path. Lint uses the code for text holding a NUL byte too.
	WarnInvalidText
	// WarnElementCap: parse element limit; partial model; write refused. Read path.
	WarnElementCap
	// WarnTrailingBytes: bytes outside container structure; preserved. Read; keyless.
	WarnTrailingBytes
	// WarnLegacyStripDropped: --legacy strip destroyed legacy-only data. Write; Warning.Keys if any; --strict.
	WarnLegacyStripDropped
	// WarnNonConformingIcon: type-1 icon not 32x32 PNG; still written. Plan; matches linter code.
	WarnNonConformingIcon
	// WarnDuplicateTagBlockDropped: rewrite dropped duplicate with extra content. Write; Warning.Keys; --strict.
	WarnDuplicateTagBlockDropped
	// WarnMalformedTagEntry: unparseable tag entry; bytes preserved. Read; not --strict.
	WarnMalformedTagEntry
	// WarnMalformedTagEntryDropped: rewrite omitted unreadable entry region. Write; --strict; not discard.
	WarnMalformedTagEntryDropped
	// WarnUnknownChunkSize: 0xFFFFFFFF chunk size; rest of file taken as body. Read; info severity.
	WarnUnknownChunkSize
	// WarnOutputGainUnsupported: output gain dropped (format stores none). Under
	// [WriteOptions.AllowUnwritableDrop] also a gain outside its field, or one an R128 tag
	// cannot be rebased for. Plan discard; --strict.
	WarnOutputGainUnsupported
	// WarnOutputGainR128Tags: R128 tags not rebased after gain edit ([WriteOptions.KeepR128Gains]). Advisory.
	WarnOutputGainR128Tags
	// WarnTrailingLyrics3: Lyrics3 block at the tail; preserved, never projected. Read; keyless.
	WarnTrailingLyrics3
	// WarnLeadingBytes: bytes ahead of the stream, behind a leading tag or opening the file; preserved.
	// Read; keyless.
	WarnLeadingBytes
	// WarnPageGap: bytes between Ogg pages; preserved. Read; keyless.
	WarnPageGap
	// WarnMultiplexedStream: concurrent Ogg logical streams; read, write refused. Read; keyless.
	WarnMultiplexedStream
)

func (c WarningCode) String() string {
	switch c {
	case WarnStrayLeadingID3:
		return "stray-leading-id3"
	case WarnTrailingID3v1:
		return "trailing-id3v1"
	case WarnLegacyAPE:
		return "legacy-ape"
	case WarnMultipleVorbisComment:
		return "multiple-vorbis-comment"
	case WarnInheritedEncoder:
		return "inherited-encoder"
	case WarnDistrustedBlockSize:
		return "distrusted-block-size"
	case WarnUnknownBlock:
		return "unknown-block"
	case WarnInvalidPicture:
		return "invalid-picture"
	case WarnConflictingFamilies:
		return "conflicting-families"
	case WarnNumericGenre:
		return "numeric-genre"
	case WarnChainedStream:
		return "chained-stream"
	case WarnID3MultiValue:
		return "id3-multi-value"
	case WarnDuplicateTagBlock:
		return "duplicate-tag-block"
	case WarnChapterSourceConflict:
		return "chapter-source-conflict"
	case WarnChaptersStale:
		return "chapters-stale"
	case WarnChapterTitleTruncated:
		return "chapter-title-truncated"
	case WarnChaptersFlattened:
		return "chapters-flattened"
	case WarnNoAudioFrames:
		return "no-audio"
	case WarnTruncatedAudio:
		return "truncated-audio"
	case WarnOversizedChunk:
		return "oversized-chunk"
	case WarnChapterPastDuration:
		return "chapter-past-duration"
	case WarnDuplicateChapter:
		return "duplicate-chapter"
	case WarnSingleValuedMulti:
		return "single-valued-multi"
	case WarnDuplicatePicture:
		return "duplicate-picture"
	case WarnMultipleFrontCovers:
		return "multiple-front-covers"
	case WarnPictureMetadataDropped:
		return "picture-metadata-dropped"
	case WarnLegacyConflict:
		return "legacy-conflict"
	case WarnValueDropped:
		return "value-dropped"
	case WarnNativeValueReduced:
		return "native-value-reduced"
	case WarnValueReduced:
		return "value-reduced"
	case WarnChapterEndsDropped:
		return "chapter-ends-dropped"
	case WarnPaddingClamped:
		return "padding-clamped"
	case WarnTagStructureDropped:
		return "tag-structure-dropped"
	case WarnChapterStartOverflow:
		return "chapter-start-overflow"
	case WarnChapterMetadataDropped:
		return "chapter-metadata-dropped"
	case WarnSyncedLyricsTimestampFormat:
		return "synced-lyrics-timestamp-format"
	case WarnSyncedLyricsContentType:
		return "synced-lyrics-content-type"
	case WarnSyncedLyricsMetadataDropped:
		return "synced-lyrics-metadata-dropped"
	case WarnSyncedLyricsTimestampClamped:
		return "synced-lyrics-timestamp-clamped"
	case WarnSyncedLyricsTruncated:
		return "synced-lyrics-truncated"
	case WarnSyncedLyricsUnsupported:
		return "synced-lyrics-unsupported"
	case WarnPictureUnsupported:
		return "picture-unsupported"
	case WarnChaptersUnsupported:
		return "chapters-unsupported"
	case WarnMP4MultiValue:
		return "mp4-multi-value"
	case WarnInvalidTagKey:
		return "invalid-tag-key"
	case WarnNumberTotalConflict:
		return "number-total-conflict"
	case WarnValueCoerced:
		return "value-coerced"
	case WarnChapterOverlapReconciled:
		return "chapter-overlap-reconciled"
	case WarnSyncedLyricsLineDropped:
		return "synced-lyrics-line-dropped"
	case WarnPictureSelectorMiss:
		return "picture-remove-role-miss"
	case WarnInvalidText:
		return "invalid-text"
	case WarnElementCap:
		return "element-cap"
	case WarnFragmented:
		return "fragmented"
	case WarnTrailingBytes:
		return "trailing-bytes"
	case WarnLegacyStripDropped:
		return "legacy-strip-dropped"
	case WarnNonConformingIcon:
		return "non-conforming-icon"
	case WarnDuplicateTagBlockDropped:
		return "duplicate-tag-block-dropped"
	case WarnMalformedTagEntry:
		return "malformed-tag-entry"
	case WarnMalformedTagEntryDropped:
		return "malformed-tag-entry-dropped"
	case WarnUnknownChunkSize:
		return "unknown-chunk-size"
	case WarnOutputGainUnsupported:
		return "output-gain-unsupported"
	case WarnOutputGainR128Tags:
		return "output-gain-r128-tags"
	case WarnTrailingLyrics3:
		return "trailing-lyrics3"
	case WarnLeadingBytes:
		return "leading-bytes"
	case WarnPageGap:
		return "page-gap"
	case WarnMultiplexedStream:
		return "multiplexed-stream"
	default:
		return "unknown"
	}
}

// Warning is a coded, human-readable note.
type Warning struct {
	Code    WarningCode
	Message string
	// Keys: canonical keys for keyed warnings (--strict). Empty when keyless. A key an edit
	// authored is given as authored, valid or not ([WarnValueDropped] for a key that is none). A
	// legacy container's warning has none, its fields being no tags of the file ([LegacyWarnings]).
	Keys []tag.Key
	// NativeNames: the names the file gives the fields the warning names, each once, whole and in
	// file order, every one where Message names only the first; a field named only through its key
	// in Keys, or in prose, is left out. An ID3v2.2 frame is named as the native frame list and the
	// message name it: by its v2.3 ID, or by its own ID space-padded where v2.3 has none. An ID the
	// frame walk cannot read (a byte outside printable ASCII, a header the tag ends inside) is named
	// by its bytes. Not sanitized: escape one before printing it ([tag.SanitizeLine]).
	NativeNames []string
}

// String renders "[code] message": [Warning.Text], sanitized via [tag.SanitizeLine].
func (w Warning) String() string { return "[" + w.Code.String() + "] " + tag.SanitizeLine(w.Text()) }

// Text is Message for one line of human output: each key the warning names is held to the
// length a key is shown at ([tag.ElideKey]). Message keeps them whole.
func (w Warning) Text() string {
	msg := w.Message
	for _, k := range w.Keys {
		if short := tag.ElideKey(k); len(short) < len(k) {
			msg = strings.ReplaceAll(msg, string(k), short)
		}
	}
	return msg
}

// Warn appends a warning to a slice, returning the new slice.
func Warn(ws []Warning, code WarningCode, msg string) []Warning {
	return append(ws, Warning{Code: code, Message: msg})
}

// WarnKeyed appends a warning with Warning.Keys set.
func WarnKeyed(ws []Warning, code WarningCode, msg string, keys ...tag.Key) []Warning {
	return append(ws, Warning{Code: code, Message: msg, Keys: keys})
}

// WarningsWithCode filters ws to listed codes, preserving order.
func WarningsWithCode(ws []Warning, codes ...WarningCode) []Warning {
	var out []Warning
	for _, w := range ws {
		if slices.Contains(codes, w.Code) {
			out = append(out, w)
		}
	}
	return out
}

// WarnNativeReduced appends WarnNativeValueReduced for a multi-value native slot.
func WarnNativeReduced(ws []Warning, key tag.Key, n int, container string) []Warning {
	return WarnKeyed(ws, WarnNativeValueReduced,
		fmt.Sprintf("%s: native %s stores only the first of %d values (full set kept in the ID3 chunk)", key, container, n),
		key)
}

// NativeReducedWarnings collects WarnNativeValueReduced for keys reduced in a native slot. The
// warning says the ID3 chunk keeps the full set, so it is given only for a key whose values
// id3, what that chunk reads back, holds whole: not for one whose frame holds a single value
// (a track number, a date) or joins them. id3 is asked only when a key holds several values.
func NativeReducedWarnings(ts tag.TagSet, id3 func() tag.TagSet, container string, reduces func(tag.Key) bool) []Warning {
	var ws []Warning
	var held tag.TagSet
	asked := false
	for _, k := range ts.Keys() {
		if !reduces(k) || ts.ValueCount(k) < 2 {
			continue
		}
		if v, ok := ts.First(k); !ok || v == "" {
			continue
		}
		if !asked {
			held, asked = id3(), true
		}
		want, _ := ts.Get(k)
		if got, _ := held.Get(k); slices.Equal(got, want) {
			ws = WarnNativeReduced(ws, k, len(want), container)
		}
	}
	return ws
}

// WarnTruncated appends WarnTruncatedAudio with shared phrasing.
func WarnTruncated(ws []Warning, subject string) []Warning {
	return Warn(ws, WarnTruncatedAudio, subject+" declares more audio than the file holds; file may be truncated")
}

// WarnBehindNUL appends WarnMalformedTagEntry for text read up to a NUL that bytes other than
// padding follow. subject names the text and keys the tags that read it.
func WarnBehindNUL(ws []Warning, subject string, keys ...tag.Key) []Warning {
	return WarnKeyed(ws, WarnMalformedTagEntry, subject+": bytes behind a NUL are not read", keys...)
}

// WarnTrailing appends WarnTrailingBytes. what identifies region (see TrailingID3v1What).
func WarnTrailing(ws []Warning, n int64, subject, what string) []Warning {
	if n <= 0 {
		return ws
	}
	if what == "" {
		what = "belong to no chunk or page"
	}
	return Warn(ws, WarnTrailingBytes, fmt.Sprintf("%d byte(s) %s %s; preserved verbatim", n, subject, what))
}

// WarnNamed appends a warning about the native fields names lists, keyed by keys. NativeNames
// holds each name once, in order. Callers name entries the reader keeps, so its element cap
// ([bits.Limits.MaxElements]) bounds NativeNames however many entries the file holds.
func WarnNamed(ws []Warning, code WarningCode, msg string, names []string, keys ...tag.Key) []Warning {
	return append(ws, Warning{Code: code, Message: msg, Keys: keys, NativeNames: distinct(names)})
}

// distinct returns names without repeats, each at its first place.
func distinct(names []string) []string {
	if len(names) < 2 {
		return names
	}
	seen := make(map[string]bool, len(names))
	out := make([]string, 0, len(names))
	for _, n := range names {
		if !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	return out
}

// LegacyWarnings marks ws, raised reading block, a legacy container, as that block's: each message
// names it legacy, the code and native names stay those a file owning the block warns with, and
// Keys go. Keys name the file's own tags, none of which is at fault, so a legacy warning keyed
// ARTIST would read as one about the file's ARTIST (in JSON and as a lint finding's key); the
// message, and native names where the owner gives them, still name the field. ws is changed in
// place.
func LegacyWarnings(ws []Warning, block string) []Warning {
	for i := range ws {
		ws[i].Message = block + " (legacy): " + ws[i].Message
		ws[i].Keys = nil
	}
	return ws
}

// WarnInvalidKey appends WarnInvalidTagKey for a native name the canonical tags do not carry,
// quoted so that whitespace at its edge shows, keyed by keys.
func WarnInvalidKey(ws []Warning, name string, keys ...tag.Key) []Warning {
	return WarnNamed(ws, WarnInvalidTagKey,
		`tag key not represented in canonical tags (not carried): "`+WarnSnippet(name)+`"`, []string{name}, keys...)
}

// WarnUnseparatedEntry: one WarnMalformedTagEntry for unseparated comment entries (aggregated).
func WarnUnseparatedEntry(ws []Warning, first string, n int) []Warning {
	if n <= 0 {
		return ws
	}
	msg := "comment entry has no '=' separator (preserved in place, not carried): " + WarnSnippet(first)
	if n > 1 {
		msg += fmt.Sprintf(" (and %d more)", n-1)
	}
	return Warn(ws, WarnMalformedTagEntry, msg)
}

// WarnUnknownSize appends WarnUnknownChunkSize for 0xFFFFFFFF chunk sizes. names gives the
// NativeNames of a chunk that is a field (an AIFF text chunk); nil where no chunk is one.
func WarnUnknownSize(ws []Warning, ids [][4]byte, names func(id [4]byte) []string) []Warning {
	for _, id := range ids {
		var named []string
		if names != nil {
			named = names(id)
		}
		ws = WarnNamed(ws, WarnUnknownChunkSize,
			fmt.Sprintf("the %q chunk declares the 0xFFFFFFFF size-unknown value; its extent was taken as the rest of the file, so any chunk after it is not read", string(id[:])), named)
	}
	return ws
}

// WarnSnippet sanitizes and elides file-derived text for a warning or one line of output.
func WarnSnippet(s string) string { return tag.SanitizeLine(tag.ElideSnippet(s)) }

// UnparsedNote suffix for unread bytes in a native block summary. Empty when none.
func UnparsedNote(n int64) string {
	if n <= 0 {
		return ""
	}
	return fmt.Sprintf(", %d unparsed byte(s)", n)
}

// NotReadNote words, for a native view's note, how many of a legacy block's units (frames, items)
// no reader takes, which the view lists under it ([NotReadEntry]); "" for none.
func NotReadNote(n int, unit string) string {
	if n <= 0 {
		return ""
	}
	return fmt.Sprintf(", %d %s(s) not read", n, unit)
}

// TrailingID3v1What is WarnTrailing's what for a preserved ID3v1 trailer.
const TrailingID3v1What = "are an ID3v1 tag this format preserves but does not read"

// ConflictingFamiliesMessage is shared dump/lint wording for family conflicts.
func ConflictingFamiliesMessage() string {
	return "multiple source fields supplied conflicting values"
}

// ChapterPastDurationMessage is shared editor/lint wording.
func ChapterPastDurationMessage(start, duration time.Duration) string {
	return fmt.Sprintf("chapter at %s starts past the file duration (%s); check the timestamp",
		FormatChapterTime(start), FormatChapterTime(duration))
}

// DuplicateChapterMessage is shared editor/lint wording.
func DuplicateChapterMessage(start time.Duration) string {
	return fmt.Sprintf("two or more chapters share the start %s", FormatChapterTime(start))
}

// ChaptersPastDuration returns chapters with Start > duration. None when duration <= 0.
func ChaptersPastDuration(chapters []Chapter, duration time.Duration) []Chapter {
	if duration <= 0 {
		return nil
	}
	var out []Chapter
	for _, c := range chapters {
		if c.Start > duration {
			out = append(out, c)
		}
	}
	return out
}

// DuplicateChapterStarts returns duplicate start times, first-seen order.
func DuplicateChapterStarts(chapters []Chapter) []time.Duration {
	counts := make(map[time.Duration]int, len(chapters))
	var out []time.Duration
	for _, c := range chapters {
		if counts[c.Start]++; counts[c.Start] == 2 {
			out = append(out, c.Start)
		}
	}
	return out
}

// IsDiscardWarning: edit requested storage that did not happen (whole item dropped).
func IsDiscardWarning(c WarningCode) bool {
	switch c {
	case WarnValueDropped, WarnLegacyStripDropped, WarnDuplicateTagBlockDropped,
		WarnSyncedLyricsUnsupported, WarnPictureUnsupported, WarnChaptersUnsupported,
		WarnPictureSelectorMiss, WarnOutputGainUnsupported:
		return true
	}
	return false
}

// HasDiscardWarning reports whether any warning in ws is a discard (see [IsDiscardWarning]).
func HasDiscardWarning(ws []Warning) bool {
	for _, w := range ws {
		if IsDiscardWarning(w.Code) {
			return true
		}
	}
	return false
}

// NoChangesLine summarizes a no-op plan; distinguishes discard vs already up to date.
func NoChangesLine(discarded bool) string {
	if discarded {
		return "no changes written (the edit was discarded)"
	}
	return "no changes (already up to date)"
}

// maxDroppedNames bounds how many losses a duplicate-tag-block-dropped message lists; Keys keeps
// every key.
const maxDroppedNames = 12

// AppendDuplicateBlockDropped warns when a dropped duplicate held content the write omits: a value
// neither before (the parsed set) nor written holds, the pictures, chapters and synced lyric sets
// each duplicate counts as lost, and its other content, summed by kind.
func AppendDuplicateBlockDropped(ws []Warning, container string, before, written tag.TagSet, dups []DuplicateContent) []Warning {
	seen := map[tag.Key]bool{}
	var keys []tag.Key
	var tally Tally
	var pics, chaps, lyrics int
	for _, d := range dups {
		for _, k := range UnsubsumedKeys(d.Tags, before, written) {
			if !seen[k] {
				seen[k] = true
				keys = append(keys, k)
			}
		}
		pics += d.Pictures
		chaps += d.Chapters
		lyrics += d.SyncedLyrics
		for _, o := range d.Other {
			tally.Add(o.Kind, o.N)
		}
	}
	other := tally.Counts()
	names := make([]string, 0, len(keys)+3+len(other))
	for _, k := range keys {
		names = append(names, string(k))
	}
	for _, c := range []struct {
		n    int
		unit string
	}{{pics, "picture"}, {chaps, "chapter"}, {lyrics, "synced lyric set"}} {
		if c.n > 0 {
			names = append(names, fmt.Sprintf("%d %s(s)", c.n, c.unit))
		}
	}
	for _, o := range other {
		names = append(names, fmt.Sprintf("%d %s", o.N, o.Kind))
	}
	if len(names) == 0 {
		return ws
	}
	if len(names) > maxDroppedNames {
		names = append(names[:maxDroppedNames], fmt.Sprintf("%d more", len(names)-maxDroppedNames))
	}
	return WarnKeyed(ws, WarnDuplicateTagBlockDropped,
		fmt.Sprintf("a duplicate %s held content no other container does (%s); this rewrite drops it",
			container, strings.Join(names, ", ")), keys...)
}

// CloneWarnings deep-copies warnings and their Keys and NativeNames slices. Nil/empty in, nil out.
func CloneWarnings(ws []Warning) []Warning {
	if len(ws) == 0 {
		return nil
	}
	out := slices.Clone(ws)
	for i := range out {
		out[i].Keys = slices.Clone(out[i].Keys)
		out[i].NativeNames = slices.Clone(out[i].NativeNames)
	}
	return out
}

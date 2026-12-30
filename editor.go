package waxlabel

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/colespringer/waxlabel/internal/core"
	"github.com/colespringer/waxlabel/internal/mapping"
	"github.com/colespringer/waxlabel/tag"
	"github.com/colespringer/waxlabel/waxerr"
)

// ResolveAlias maps DATE/YEAR -> RECORDINGDATE, TOTALTRACKS -> TRACKTOTAL, etc.
// Non-aliases returned unchanged.
func ResolveAlias(key tag.Key) tag.Key { return mapping.ResolveAlias(key) }

// Editor records mutations against a [Document]. [Editor.Prepare] builds a [Plan].
// Methods return the editor for chaining.
type Editor struct {
	doc         *Document
	base        *core.Media
	patch       tag.TagPatch
	pictures    []core.Picture
	picsTouched bool
	// After ClearPictures: FLAC and Ogg drop the pictures that did not decode too.
	picsCleared bool
	// Parallel to pictures: true if AddPicture added it (Prepare validates those).
	addedMask []bool
	// Parallel to pictures, so Prepare can undo a replacement it drops ([WithAllowUnwritableDrop]).
	// Nothing else has an undo.
	notes []pictureNote
	// replacements counts the ReplacePictures calls, which name what they place and take out.
	replacements    int
	chapters        []core.Chapter
	chaptersTouched bool
	// After ClearChapters: Vorbis comments drop the CHAPTERxxx comments nothing read too.
	chaptersCleared     bool
	syncedLyrics        []core.SyncedLyrics
	syncedLyricsTouched bool
	// After ClearSyncedLyrics: ID3 SYLT must not inherit dest language/descriptor.
	syncedLyricsCleared bool
	// Qualifiers from SetComments/SetLyrics; Prepare aligns them to the patched values.
	comments, lyrics       []core.TextItem
	commentsSet, lyricsSet bool
	outputGain             int
	outputGainTouched      bool
	// Transfer carry: suppress authoring sanity warnings.
	carried bool
	// 1-based LRC lines dropped; Prepare warns WarnSyncedLyricsLineDropped.
	syncedLyricsDroppedLines []int
	// Roles that matched no picture; Prepare warns WarnPictureSelectorMiss.
	pictureSelectorMisses []string
}

// pictureNote is what the editor keeps beside a picture of the set: the [Editor.ReplacePictures]
// call that placed it, 0 for none, and the pictures such calls took out that stand between it and
// the next one.
type pictureNote struct {
	placed int
	behind []pictureSlot
}

// pictureSlot is a picture of the set or one a ReplacePictures call took out, where it stands.
// placed numbers the call that put it in and by the call that took it out, 0 for none.
type pictureSlot struct {
	pic        core.Picture
	added      bool
	placed, by int
}

// key is the key an edit of k means: an alias resolved ([ResolveAlias]), and, in a file whose own tag
// is APEv2, the key its item of that name reads as, as CATALOG is CATALOGNUMBER there. A key a copy
// carries is another file's, and names no item; one that is not [tag.Key.Valid] is refused as it is.
func (e *Editor) key(k tag.Key) tag.Key {
	k = ResolveAlias(k)
	if k.Valid() && e.base != nil && e.base.Format.TagsAPE() && !e.carried {
		if own, ok := mapping.CanonicalAPE(string(k)); ok {
			return own
		}
	}
	return k
}

// Apply appends a patch (later ops win). Keys go through [ResolveAlias], and in a file whose own tag
// is APEv2 the name of an item is the key it reads as, as in [Editor.Set], [Editor.Clear] and
// [Editor.Add].
func (e *Editor) Apply(p tag.TagPatch) *Editor {
	p = p.MapKeys(e.key)
	for _, key := range []tag.Key{tag.Comment, tag.Lyrics} {
		if p.Clears(key) {
			e.forgetQualifiers(key)
		}
	}
	e.patch.Append(p)
	return e
}

// forgetQualifiers drops the descriptions and languages key's values would take, the file's own
// and any set so far: a cleared comment or lyric hands none on to what is added after it.
func (e *Editor) forgetQualifiers(key tag.Key) {
	switch key {
	case tag.Comment:
		e.comments, e.commentsSet = nil, true
	case tag.Lyrics:
		e.lyrics, e.lyricsSet = nil, true
	}
}

// Set replaces a key's values ([ResolveAlias]). No values -> absent at Prepare.
// Set(key, "") stores one empty value. A track/disc "n/total" or "n of total" splits at Prepare.
func (e *Editor) Set(key tag.Key, vals ...string) *Editor {
	e.patch.Set(e.key(key), vals...)
	return e
}

// Clear removes a key ([ResolveAlias]).
func (e *Editor) Clear(key tag.Key) *Editor {
	key = e.key(key)
	e.forgetQualifiers(key)
	e.patch.Clear(key)
	return e
}

// Add appends values ([ResolveAlias]).
func (e *Editor) Add(key tag.Key, vals ...string) *Editor {
	e.patch.Add(e.key(key), vals...)
	return e
}

// SetTags applies non-empty [tag.Tags] fields as Sets (cannot clear). A field that says what the
// document's own does ([Document.Fields]) is no edit, unless an earlier one touches its key: a field
// may hold one value where the file holds several, or a number the file spells its own way, so the
// fields written back with one changed change that one alone.
func (e *Editor) SetTags(t tag.Tags) *Editor {
	p := t.Patch()
	if e.base != nil {
		want, own := p.Apply(tag.NewTagSet()), tag.Project(e.base.Tags).Patch().Apply(tag.NewTagSet())
		p = p.Without(slices.DeleteFunc(p.Keys(), func(k tag.Key) bool {
			v, _ := want.Get(k)
			has, _ := own.Get(k)
			return e.patch.Touches(k) || !slices.Equal(v, has)
		})...)
	}
	return e.Apply(p)
}

// AddPicture appends a picture. Sniff sets MIME/dimensions; unrecognized needs
// [WithUnrecognizedPictures].
func (e *Editor) AddPicture(p Picture) *Editor {
	p.SniffAuthoritative()
	return e.appendPicture(p)
}

// addStoredPicture appends a picture another file holds, for a carry. Its type is settled as a
// read settles it ([core.SniffStored]), so one declared for bytes the sniffer cannot verify
// arrives under the type its file gave it, not as an unrecognized picture.
func (e *Editor) addStoredPicture(p Picture) *Editor {
	core.SniffStored(&p)
	return e.appendPicture(p)
}

// appendPicture adds a picture whose type is settled.
func (e *Editor) appendPicture(p Picture) *Editor {
	p.Data = append([]byte(nil), p.Data...)
	for len(e.addedMask) < len(e.pictures) {
		e.addedMask = append(e.addedMask, false)
	}
	e.pictures = append(e.pictures, p)
	e.addedMask = append(e.addedMask, true)
	e.picsTouched = true
	return e
}

// RemovePictures drops pictures where match is true (evaluated once each).
func (e *Editor) RemovePictures(match func(Picture) bool) *Editor {
	slots := e.pictureSlots()
	kept := slots[:0]
	for _, s := range slots {
		if s.by == 0 {
			// Edit seeds e.pictures with the shallow core.ClonePictures, so a picture's Data
			// aliases the Document's bytes. Hand match a Data-detached copy, so a predicate that
			// writes Data cannot mutate the Document or race doc.Pictures(). The retained
			// e.pictures keeps the shallow share.
			probe := s.pic
			probe.Data = append([]byte(nil), s.pic.Data...)
			if match(probe) {
				continue
			}
		}
		kept = append(kept, s)
	}
	e.setPictureSlots(kept)
	e.picsTouched = true
	return e
}

// added reports whether picture i is one the edit added.
func (e *Editor) added(i int) bool { return i < len(e.addedMask) && e.addedMask[i] }

// pictureSlots lists the set and what [Editor.ReplacePictures] took out, in the order they stand.
func (e *Editor) pictureSlots() []pictureSlot {
	out := make([]pictureSlot, 0, len(e.pictures))
	for i, p := range e.pictures {
		var note pictureNote
		if i < len(e.notes) {
			note = e.notes[i]
		}
		out = append(append(out, pictureSlot{pic: p, added: e.added(i), placed: note.placed}), note.behind...)
	}
	return out
}

// setPictureSlots makes the slots no replacement took out the set and keeps each taken one behind
// the picture ahead of it. One with no picture ahead of it was taken out by a picture since
// removed, so it cannot come back, and goes.
func (e *Editor) setPictureSlots(slots []pictureSlot) {
	pics := make([]core.Picture, 0, len(slots))
	mask := make([]bool, 0, len(slots))
	notes := make([]pictureNote, 0, len(slots))
	for _, s := range slots {
		switch {
		case s.by == 0:
			pics, mask, notes = append(pics, s.pic), append(mask, s.added), append(notes, pictureNote{placed: s.placed})
		case len(notes) > 0:
			notes[len(notes)-1].behind = append(notes[len(notes)-1].behind, s)
		}
	}
	e.pictures, e.addedMask, e.notes = pics, mask, notes
}

// ReplacePictures puts p where the first picture match selects stands and drops every other
// match, so the pictures around it keep their order; with no match p is appended. p is sniffed
// and validated as [Editor.AddPicture] does.
func (e *Editor) ReplacePictures(match func(Picture) bool, p Picture) *Editor {
	p.SniffAuthoritative()
	p.Data = append([]byte(nil), p.Data...)
	e.replacements++
	placed := pictureSlot{pic: p, added: true, placed: e.replacements}
	slots := e.pictureSlots()
	out := make([]pictureSlot, 0, len(slots)+1)
	found := false
	for _, s := range slots {
		if s.by == 0 {
			// match gets a Data-detached copy, as in RemovePictures.
			probe := s.pic
			probe.Data = append([]byte(nil), s.pic.Data...)
			if match(probe) {
				if !found {
					out, found = append(out, placed), true
				}
				s.by = placed.placed
			}
		}
		out = append(out, s)
	}
	if !found {
		out = append(out, placed)
	}
	e.setPictureSlots(out)
	e.picsTouched = true
	return e
}

// ClearPictures removes all pictures. In FLAC and Ogg it also removes picture comments and
// PICTURE blocks that did not decode, and in WavPack, Monkey's Audio and Musepack the cover
// items that did not, which an edit of the pictures otherwise keeps.
func (e *Editor) ClearPictures() *Editor {
	e.dropPictures()
	e.picsCleared = true
	return e
}

// dropPictures empties the picture set, for a clear or for pictures that take the set's place.
// Only a clear also asks for what the file holds unread to go.
func (e *Editor) dropPictures() {
	e.pictures, e.addedMask, e.notes, e.picsTouched = nil, nil, nil, true
}

// SetChapters replaces chapters (sorted by start). The cap and the times are checked at Prepare.
func (e *Editor) SetChapters(chs ...Chapter) *Editor {
	e.chapters = normalizeChapters(chs)
	e.chaptersTouched = true
	return e
}

// normalizeChapters copies and sorts by start ([Editor]/[Transfer].SetChapters).
func normalizeChapters(chs []Chapter) []core.Chapter {
	out := core.CloneChapters(chs)
	core.SortChaptersByStart(out)
	return out
}

// ClearChapters removes all chapters. In FLAC and Ogg it also removes CHAPTERxxx comments
// that were not read as chapters.
func (e *Editor) ClearChapters() *Editor {
	e.chapters = nil
	e.chaptersTouched = true
	e.chaptersCleared = true
	return e
}

// SetSyncedLyrics replaces synced-lyrics sets (lines sorted, deep-copied).
// After ClearSyncedLyrics, does not inherit dest ID3 SYLT language.
func (e *Editor) SetSyncedLyrics(sls ...SyncedLyrics) *Editor {
	e.syncedLyrics = normalizeSyncedLyrics(sls)
	e.syncedLyricsTouched = true
	return e
}

// normalizeSyncedLyrics drops empty sets; deep-copies and sorts lines by time.
func normalizeSyncedLyrics(sls []SyncedLyrics) []core.SyncedLyrics {
	out := make([]core.SyncedLyrics, 0, len(sls))
	for _, sl := range sls {
		if len(sl.Lines) == 0 {
			continue
		}
		sl.Lines = slices.Clone(sl.Lines)
		slices.SortStableFunc(sl.Lines, func(a, b SyncedLine) int { return cmp.Compare(a.Time, b.Time) })
		out = append(out, sl)
	}
	return out
}

// SetComments replaces the COMMENT values with cs, each with its description and language. A
// format that cannot store one drops it with a warning; ID3 stores a comment given no language
// as eng, and keeps comments of one description and language together. As for the file's own
// comments, a later Set or Add keeps both on a text that stays and hands a replaced text's on;
// a Clear hands on none.
func (e *Editor) SetComments(cs ...Comment) *Editor {
	e.comments, e.commentsSet = core.TextItemsAs[core.TextItem](cs), true
	return e.Set(tag.Comment, core.TextsOf(e.comments)...)
}

// SetLyrics replaces the LYRICS values with ls, as [Editor.SetComments].
func (e *Editor) SetLyrics(ls ...Lyrics) *Editor {
	e.lyrics, e.lyricsSet = core.TextItemsAs[core.TextItem](ls), true
	return e.Set(tag.Lyrics, core.TextsOf(e.lyrics)...)
}

// NoteSyncedLyricsDropped records dropped LRC line numbers for Prepare warnings.
func (e *Editor) NoteSyncedLyricsDropped(lines ...int) *Editor {
	if len(lines) > 0 {
		e.syncedLyricsDroppedLines = append(e.syncedLyricsDroppedLines, lines...)
	}
	return e
}

// NotePictureSelectorMiss records roles that matched no picture (Prepare warns).
func (e *Editor) NotePictureSelectorMiss(roles ...string) *Editor {
	if len(roles) > 0 {
		e.pictureSelectorMisses = append(e.pictureSelectorMisses, roles...)
	}
	return e
}

// ClearSyncedLyrics removes synced lyrics and marks clear-then-set as fresh. In FLAC and Ogg
// it also removes SYNCEDLYRICS comments that were not read as synced lyrics.
func (e *Editor) ClearSyncedLyrics() *Editor {
	e.syncedLyrics = nil
	e.syncedLyricsTouched = true
	e.syncedLyricsCleared = true
	return e
}

// SetOutputGain sets Opus output_gain (signed Q7.8 dB, 256 = +1 dB). Prepare
// rebases R128_* unless [WithKeepR128Gains] or an explicit Set/Clear of those keys.
func (e *Editor) SetOutputGain(gain int) *Editor {
	e.outputGain = gain
	e.outputGainTouched = true
	return e
}

// Native returns the parsed native document (no pending editor changes).
func (e *Editor) Native() NativeEditor {
	return NativeEditor{base: e.base}
}

// codecForFormat finds the codec Prepare plans with. Tests replace it.
var codecForFormat = core.ForFormat

// Prepare resolves mutations into a [Plan]. No I/O; Report matches Execute. A Document parsed with
// [WithUnmeasuredAudio] is refused with [waxerr.ErrUnmeasured], whatever the edit.
func (e *Editor) Prepare(opts ...WriteOption) (*Plan, error) {
	if err := refuseUnmeasured(e.base); err != nil {
		return nil, err
	}
	plan, err := e.prepare(opts)
	// A copy onto a file with no audio (see prepare) is refused for that unless its plan writes
	// nothing: a copy that finds everything already there has nothing to refuse. No audio is
	// the first thing to say of such a file, ahead of any other check the copy fails, and it
	// covers a plan the write options alone make (a padding policy, a legacy strip).
	if e.carried && e.base != nil && hasNoAudioWarning(e.base) && (err != nil || !plan.plan.NoOp) {
		return nil, errNoAudioWrite()
	}
	return plan, err
}

func (e *Editor) prepare(opts []WriteOption) (*Plan, error) {
	wo := resolveWriteOptions(opts)
	// An editor from a zero-value Document has no base media to plan against.
	if e.base == nil {
		return nil, fmt.Errorf("%w: document is not initialized; use ParseFile/Parse", waxerr.ErrInvalidData)
	}
	// writer finds the codec and its capabilities under these options, once. Capabilities
	// read none of the fields the edit sets on wo below.
	var codec core.Codec
	var caps core.Capabilities
	writer := func() error {
		if codec != nil {
			return nil
		}
		c, ok := codecForFormat(e.base.Format)
		if !ok {
			return fmt.Errorf("%w: no writer for %s", waxerr.ErrUnsupportedFormat, e.base.Format)
		}
		codec, caps = c, capabilitiesOf(c, e.base, wo)
		return nil
	}
	// Under the drop option the items no writer stores as given leave the edit here, and the
	// rest runs on what is left, so every reader of the patch and the pictures below agrees.
	// It needs the capabilities, so with it a file with no audio or no writer is refused ahead
	// of the checks it stands in for (filtered). A carry is graded by its projection, and a
	// file that cannot be written is refused as without the option.
	var unwritable []core.Warning
	filtered := false
	if wo.AllowUnwritableDrop && !e.carried {
		if hasNoAudioWarning(e.base) {
			return nil, errNoAudioWrite()
		}
		if err := writer(); err != nil {
			return nil, err
		}
		if filtered = !caps.ReadOnly; filtered {
			var err error
			if e, unwritable, err = e.withoutUnwritable(caps, wo); err != nil {
				return nil, err
			}
		}
	}
	// Carried lets codecs skip author-convenience heuristics on a transfer (e.g. the
	// ID3 SYLT language fallback). transfer.go sets it for every carry path.
	wo.Carried = e.carried
	wo.Touched = touchedKeys(e.patch)
	// SyncedLyricsCleared makes an ID3 SYLT rewrite skip its language/descriptor
	// fallback, so a cleared-then-authored set does not inherit the destination's SYLT
	// metadata. Distinct from Carried, which would mislabel the edit.
	wo.SyncedLyricsCleared = e.syncedLyricsCleared
	wo.ChaptersCleared = e.chaptersCleared
	wo.PicturesCleared = e.picsCleared

	if reason := outputGainRangeReason(e.outputGain); e.outputGainTouched && reason != "" && !filtered {
		return nil, fmt.Errorf("%w: %s", waxerr.ErrInvalidData, reason)
	}

	// Refuse to plan a write for a file with no audio (WarnNoAudioFrames): it would
	// re-render metadata around non-audio bytes. Every editing path (set/plan, lint
	// --fix, a copy's destination editor) funnels through Prepare, so this check and the one
	// there cover them all (exit 4). A no-audio file is still readable, so copying tags out
	// of one is allowed. A copy onto one goes on to the plan, which Prepare judges.
	if hasNoAudioWarning(e.base) && !e.carried {
		return nil, errNoAudioWrite()
	}

	// Reject an invalid key (e.g. one containing '=') before it reaches the native
	// writer. patchKeys is reused by the NUL scan below.
	patchKeys := e.patch.Keys()
	for _, k := range patchKeys {
		if !k.Valid() {
			return nil, fmt.Errorf("%w: %q (%s)", waxerr.ErrInvalidKey, k, invalidKeyHint)
		}
	}

	// Share the native document and properties instead of deep-copying: planning
	// only reads the native and re-clones the blocks it keeps. Only the canonical
	// tags (cloned by the patch) and the picture set are replaced.
	editedTags := e.patch.Apply(e.base.Tags)
	// Make a key with a zero-length value slice absent before the codec plans or
	// Changes diffs. A Set/Add of no values leaves the key present-but-empty, which
	// no codec persists, so the plan would report a phantom change. A present [""]
	// (what `set KEY=` produces) is a distinct value and is kept.
	dropEmptyValuedKeys(&editedTags)
	// Reject a NUL byte or invalid UTF-8 in any value, chapter title, or picture
	// description this edit introduces. A NUL truncates the field on C-string
	// formats; invalid UTF-8 is reprojected on read (ID3 to U+FFFD, an MP4 chapter
	// title as Mac OS Roman), so the written result would not equal a fresh parse.
	if !filtered {
		if err := e.rejectInvalidValues(editedTags, patchKeys); err != nil {
			return nil, err
		}
	}
	// Trim numeric values this edit introduces before the number-pair split, so the
	// stored form matches what validation and parsing use. Carried values are kept.
	trimTokenValues(&editedTags, e.patch)
	// Split a track or disc number this edit introduced that holds its total too
	// ("n/total", "n of total") into the pair every format stores. It runs after rejectInvalidValues: that scan
	// covers only patched keys, so splitting first would move a NUL from "3/\x00"
	// into an unscanned derived TRACKTOTAL. The conflict warnings it returns are
	// surfaced below, gated on !e.carried.
	numberConflicts := splitNumberPairs(&editedTags, e.patch)
	edited := &core.Media{
		Format:       e.base.Format,
		Properties:   e.base.Properties,
		Tags:         editedTags,
		Pictures:     e.base.Pictures,
		Chapters:     e.base.Chapters,
		SyncedLyrics: e.base.SyncedLyrics,
		Comments:     e.base.Comments,
		Lyrics:       e.base.Lyrics,
		Native:       e.base.Native,
		Identity:     e.base.Identity,
	}
	if e.commentsSet {
		edited.Comments = e.comments
	}
	if e.lyricsSet {
		edited.Lyrics = e.lyrics
	}
	core.SyncTextItems(edited)
	if e.picsTouched {
		edited.Pictures = e.pictures
	}
	if e.chaptersTouched {
		edited.Chapters = e.chapters
	}
	if e.syncedLyricsTouched {
		edited.SyncedLyrics = e.syncedLyrics
	}
	// Enforce the icon-count rule only when this edit authored the picture set, so
	// duplicate type-1 or type-2 icons already in the file do not block a tags-only
	// edit or lint fix. A carry authors nothing, so a copy must not reject the
	// source's own duplicate icons; lint still flags the carried result. Under the drop
	// option the icons the edit added are judged already, and the file's are not its own.
	if e.picsTouched && !e.carried && !filtered {
		if err := validatePictures(edited.Pictures); err != nil {
			return nil, err
		}
	}
	// Validate only pictures added on this editor, not the file's pre-existing ones.
	// Without it, junk or empty AddPicture bytes would embed as
	// application/octet-stream. The CLI checks earlier in loadCovers; this is the
	// library-side net. WithUnrecognizedPictures opts an exotic cover back in; the
	// transfer engine opts out wholesale.
	if !wo.AllowUnrecognizedPictures && !filtered {
		if err := validateAddedPictures(e.pictures, e.addedMask); err != nil {
			return nil, err
		}
	}

	// The chapter gate below and the value-reduction check after planning read the same
	// capabilities, and so the same write policy.
	if err := writer(); err != nil {
		return nil, err
	}
	// The output gain lives in the stream header, so no tag/picture/chapter/lyric
	// comparison sees it, and the ASF and fragmented-MP4 planners return a no-op when
	// those are equal. Without this gate a gain edit on such a file would exit 0
	// having written nothing. A read-only file refuses with the codec's own reason.
	var outputGainDropped bool
	gainChanged := e.outputGainTouched && e.outputGain != e.base.Properties.First().OutputGain
	if gainChanged {
		switch {
		case caps.ReadOnly:
			return nil, readOnlyRefusal(caps)
		case caps.OutputGain < core.AccessFull:
			if !wo.AllowUnsupportedDrop {
				return nil, outputGainRefusal(caps)
			}
			outputGainDropped = true
		}
	}
	// RFC 7845 applies the R128 tags on top of the header gain, so rebase them by the
	// same delta to keep the loudness. edited copied the TagSet by value, so
	// editedTags is reassigned onto it.
	var r128Warnings []core.Warning
	if gainChanged && !outputGainDropped {
		// On a clone: a rebase that overflows stops part way.
		rebased := editedTags.Clone()
		ws, overflow := rebaseR128Gains(&rebased, e.patch,
			e.outputGain-e.base.Properties.First().OutputGain, wo.KeepR128Gains)
		switch {
		case overflow == "":
			r128Warnings, editedTags = ws, rebased
			edited.Tags = editedTags
		case !filtered:
			return nil, fmt.Errorf("%w: %s; set or clear it in the same edit, or pass WithKeepR128Gains (--keep-r128) to leave it alone",
				waxerr.ErrUnsupportedTag, overflow)
		default:
			// The tag cannot follow the gain, so the gain stays where it is.
			gainChanged = false
			unwritable = core.Warn(unwritable, core.WarnOutputGainUnsupported, outputGainDroppedPrefix+overflow)
		}
	}

	// A structural edit the destination cannot store is a hard error by default, or
	// under AllowUnsupportedDrop is removed with a warning so the storable part still
	// applies. A dropped item resets edited.X and skips its metadata-loss and sanity
	// warnings below, so exactly one warning surfaces per drop. The drops run before
	// the chapter reconcile and codec.Plan. In a transfer, the projection marks such
	// an item Dropped before it is set, so the touched flags are false and none of
	// this fires.
	var chaptersDropped, syncedLyricsDropped, picturesDropped bool

	// Skip the structural gates for a read-only file. Dropping an item there would
	// report the format's storage limits ("a WMA file cannot store chapters") and let
	// the edit collapse into an exit-0 no-op, while the same tag edit exits 3.
	// Leaving the item in place lets the codec's own refusal name the reason.
	structuralGates := !caps.ReadOnly

	// Chapters: refuse or drop a chapter edit on a format that cannot write chapters,
	// whether it has no store or a read-only one (Musepack's SV8 packets). The gate
	// is a change against the file's own list, so ClearChapters on a chapterless
	// format is a no-op while a clear on a read-only store is refused.
	if structuralGates && e.chaptersTouched && caps.Chapters.Write < core.AccessPartial && !core.EqualChapters(e.chapters, e.base.Chapters) {
		if !wo.AllowUnsupportedDrop {
			return nil, fmt.Errorf("%w: chapters cannot be written to %s %s file",
				waxerr.ErrUnsupportedTag, core.IndefiniteArticle(e.base.Format.String()), e.base.Format)
		}
		edited.Chapters = e.base.Chapters
		chaptersDropped = true
	}
	// The chapter-count limit is a hard error even under AllowUnsupportedDrop: ID3 CTOC
	// and MP4 Nero chpl use single-byte counts, so 256 entries would be malformed,
	// and truncating a list is worse than refusing. Under AllowUnwritableDrop the list is
	// dropped whole before here. Transfers apply the limit before SetChapters, so this
	// is for direct edits.
	if reason := e.tooManyChapters(caps); !chaptersDropped && e.chaptersTouched && reason != "" {
		return nil, fmt.Errorf("%w: %s", waxerr.ErrUnsupportedTag, reason)
	}
	// A list that is written has times a writer can store; a carried one is its source's.
	if !chaptersDropped && !e.carried {
		if reason := core.ChapterTimesReason(e.chapters); reason != "" {
			return nil, fmt.Errorf("%w: %s", waxerr.ErrInvalidData, reason)
		}
	}
	// Synced lyrics: refuse or drop an authored set on a format with no store. MP4
	// and Matroska timed lyric tracks are outside this model. A clear is a no-op.
	if structuralGates && e.syncedLyricsTouched && len(e.syncedLyrics) > 0 && caps.SyncedLyrics.Write < core.AccessPartial {
		if !wo.AllowUnsupportedDrop {
			return nil, fmt.Errorf("%w: synced lyrics cannot be written to %s %s file",
				waxerr.ErrUnsupportedTag, core.IndefiniteArticle(e.base.Format.String()), e.base.Format)
		}
		edited.SyncedLyrics = nil
		syncedLyricsDropped = true
	}
	// The synced-lyrics set-count limit is a hard error the same way (the LRC store holds a
	// single set).
	if reason := e.tooManySyncedLyrics(caps, len(e.syncedLyrics)); !syncedLyricsDropped && e.syncedLyricsTouched && reason != "" {
		return nil, fmt.Errorf("%w: %s", waxerr.ErrUnsupportedTag, reason)
	}
	// Cover art: WebM excludes the Attachments element. Under the drop option, drop
	// the cover edit here; otherwise the Matroska writer's plan-time refusal (keyed on
	// the same capability) applies. The gate is a change against the file's own set,
	// so clearing a WebM file's cover is dropped with a warning.
	if structuralGates && wo.AllowUnsupportedDrop && e.picsTouched && caps.Pictures.Write < core.AccessPartial && !core.EqualPictures(e.pictures, e.base.Pictures) {
		edited.Pictures = e.base.Pictures
		picturesDropped = true
	}
	// Cover format: a destination that labels only some image formats (MP4's covr:
	// JPEG/PNG/BMP) drops the covers it cannot label and keeps the rest, so the rest
	// of the edit still applies. Without the drop option the codec's checkCoverFormats
	// refuses (a direct AddPicture of a GIF still fails). The >= AccessPartial guard
	// and !picturesDropped exclude the WebM whole-set case above. An added cover goes
	// first, as a picture no writer stores goes under AllowUnwritableDrop: a replacement
	// puts back what it took the place of, and a clear whose every added picture goes is
	// no edit. The file's own covers go after, partitioned once so the kept slice and its
	// added-mask stay aligned for the sanity warnings.
	var droppedPictureMIMEs []string
	if wo.AllowUnsupportedDrop && e.picsTouched && !picturesDropped && caps.Pictures.Write >= core.AccessPartial {
		c, mimes, err := e.withoutUnlabelled(caps)
		if err != nil {
			return nil, err
		}
		if len(mimes) > 0 {
			e, droppedPictureMIMEs = c, mimes
			wo.PicturesCleared = e.picsCleared
			edited.Pictures = e.base.Pictures
			if e.picsTouched {
				edited.Pictures = e.pictures
			}
		}
	}
	keptPics, keptMask := e.pictures, e.addedMask
	if wo.AllowUnsupportedDrop && e.picsTouched && !picturesDropped && len(e.pictures) > 0 &&
		caps.Pictures.Write >= core.AccessPartial {
		kept, keptIdx, dropped := core.PartitionRepresentable(caps.Pictures, e.pictures)
		if len(dropped) > 0 {
			mask := make([]bool, len(kept))
			for i, orig := range keptIdx {
				mask[i] = e.added(orig)
			}
			edited.Pictures = kept
			keptPics, keptMask = kept, mask
			droppedPictureMIMEs = append(droppedPictureMIMEs, dropped...)
		}
	}
	pictureFormatsDropped := len(droppedPictureMIMEs) > 0
	// Picture slots: a store of uniquely-named slots (APE's Cover Art items: a picture the
	// file holds keeps its item's name, any other takes its role's) holds one picture per
	// slot. The added-aware partition resolves the set here, where the authored pictures
	// are known: an added picture claims the slot of a pre-existing one under its role's
	// name (adding a front cover replaces the file's front), and an added picture with no
	// slot is refused, or dropped with a warning under the drop option. A displaced
	// pre-existing picture is dropped with its own warning, unless the picture added in
	// its place equals it, which changes nothing. A transfer never conflicts here:
	// PrepareTransfer filters the source set through the same partition, which keeps what
	// it kept when asked again. Resolving before the plan keeps the picture sanity warnings
	// below accurate about the set written.
	var slotDroppedRoles, slotReplacedRoles []core.PictureType
	var slotReason string
	if structuralGates && e.picsTouched && !picturesDropped && len(keptPics) > 0 &&
		caps.Pictures.Write >= core.AccessPartial {
		if keptIdx, reason, ok := core.PartitionPictureSlotsEdited(caps.Pictures, keptPics, keptMask); ok && len(keptIdx) < len(keptPics) {
			slotReason = reason
			keptFlag := make([]bool, len(keptPics))
			for _, i := range keptIdx {
				keptFlag[i] = true
			}
			added := func(i int) bool { return i < len(keptMask) && keptMask[i] }
			// An added picture equal to the pre-existing one it displaces is that picture: the
			// file's stays where it stands and the added one goes unremarked.
			same := make([]bool, len(keptPics))
			for i, p := range keptPics {
				if keptFlag[i] || added(i) {
					continue
				}
				for j, q := range keptPics {
					if keptFlag[j] && added(j) && core.EqualPictures([]core.Picture{p}, []core.Picture{q}) {
						keptFlag[i], keptFlag[j], same[j] = true, false, true
						break
					}
				}
			}
			for i, p := range keptPics {
				switch {
				case keptFlag[i] || same[i]:
				case added(i):
					slotDroppedRoles = append(slotDroppedRoles, p.Type)
				default:
					slotReplacedRoles = append(slotReplacedRoles, p.Type)
				}
			}
			if len(slotDroppedRoles) > 0 && !wo.AllowUnsupportedDrop {
				return nil, fmt.Errorf("%w: the %s picture cannot be stored in %s %s file (%s)",
					waxerr.ErrUnsupportedTag, slotDroppedRoles[0],
					core.IndefiniteArticle(e.base.Format.String()), e.base.Format, slotReason)
			}
			kept := make([]core.Picture, 0, len(keptIdx))
			mask := make([]bool, 0, len(keptIdx))
			for i, p := range keptPics {
				if keptFlag[i] {
					kept = append(kept, p)
					mask = append(mask, added(i))
				}
			}
			edited.Pictures = kept
			keptPics, keptMask = kept, mask
		}
	}
	// Truncate an over-cap synced-lyrics set to the per-set line cap before planning,
	// so the plan result and the written file agree on the line count.
	var syncedLyricsTruncated bool
	if e.syncedLyricsTouched && !syncedLyricsDropped && len(edited.SyncedLyrics) > 0 {
		if capped, truncated := core.TruncateSyncedLyrics(edited.SyncedLyrics); truncated {
			edited.SyncedLyrics = capped
			syncedLyricsTruncated = true
		}
	}
	// Do not reject a parsed 1-2 byte SYLT language here: some files store NUL-padded
	// short codes, which the writer preserves; longer values are truncated to SYLT's
	// three bytes. The CLI validates --synced-lyrics-lang before this path.
	//
	// Reconcile any overlap this chapter edit introduced before planning. Inserting a
	// start-only chapter between ended chapters leaves the preceding end overlapping
	// the insert; truncating it to the next start fixes the ID3/Matroska overlap and
	// the spurious MP4 chapter-metadata-dropped warning. Reconcile into a clone so a
	// repeated Prepare recomputes identically. Skipped on a carry.
	var chaptersReconciled bool
	if e.chaptersTouched && !e.carried && !chaptersDropped {
		reconciled := core.CloneChapters(e.chapters)
		if core.ReconcileChapterOverlaps(reconciled, e.base.Chapters) {
			edited.Chapters = reconciled
			chaptersReconciled = true
		}
	}
	// A format with no size fields reads a picture's size from its bytes, so a size they do not
	// give (one a FLAC file declared for a link) is not in what the plan writes.
	if e.picsTouched && !caps.Pictures.PictureGeometry {
		edited.Pictures = core.WithoutDeclaredGeometry(edited.Pictures)
	}
	// edited shares the base's Properties, so overlay a clone. Every format that
	// writes an output gain reports a track; the length check is defensive.
	if gainChanged && !outputGainDropped && len(e.base.Properties.Tracks) > 0 {
		props := e.base.Properties.Clone()
		props.Tracks[0].OutputGain = e.outputGain
		edited.Properties = props
	}
	wp, err := codec.Plan(context.Background(), e.base, edited, wo)
	if err != nil {
		return nil, err
	}
	if err := core.CheckPlanResult(edited, wp.Result, wp.Report); err != nil {
		return nil, err
	}
	// After the check: a discard warning stands it down, and these items are not in edited.
	wp.Report.Warnings = append(wp.Report.Warnings, unwritable...)
	// Chapter sanity warnings (a start past the file end, two chapters sharing a
	// start) go on the plan report. Only chapters this edit introduces are checked:
	// the CLI's --add-chapter merges the file's chapters into the SetChapters list. A
	// carry authors nothing and a dropped list is not written, so both skip these.
	if e.chaptersTouched && !e.carried && !chaptersDropped {
		wp.Report.Warnings = appendChapterWarnings(wp.Report.Warnings, e.chapters, e.base.Chapters, e.base.Properties.Duration())
		// Matroska/WebM store explicit chapter ends. A CLI chapter rebuild has no
		// end-time syntax, so warn when it replaces ended chapters with open-ended ones.
		if matroskaChapterEndsDropped(e.base.Format, e.chapters, e.base.Chapters) {
			wp.Report.Warnings = core.Warn(wp.Report.Warnings, core.WarnChapterEndsDropped,
				"chapters rewrite drops explicit end times (CLI-built chapters are open-ended)")
		}
		// Warn when the destination cannot store every field of the authored chapters.
		// This reads edited.Chapters (the reconciled list), not e.chapters: a stale end
		// truncated to the next start is inferable, so a start-title format does not
		// report a spurious gapped-end loss. An interior gap (End < next.Start) or an
		// on-disk overlap still warns. Chapters the file already holds as asked are not written,
		// so they lose nothing: a WebM file may hold the flags its subset lacks.
		if loss := caps.Chapters.ChapterLoss; !core.EqualChapters(e.base.Chapters, edited.Chapters) && core.ChaptersLoseMetadata(edited.Chapters, loss) {
			wp.Report.Warnings = core.Warn(wp.Report.Warnings, core.WarnChapterMetadataDropped,
				core.ChapterMetadataDroppedMessage(loss))
		}
		// Note the truncation. Informational; it does not escalate --strict.
		if chaptersReconciled {
			wp.Report.Warnings = core.Warn(wp.Report.Warnings, core.WarnChapterOverlapReconciled,
				"a chapter's end overlapped the next chapter's start and was truncated to keep the chapters non-overlapping")
		}
	}
	// A carry still warns about chapters past the destination's duration (a
	// destination-fit signal) while skipping the authoring warnings above. Every
	// copied chapter is new, so no isNew gate: one that equals a pre-existing
	// destination chapter and still overshoots must warn.
	if e.chaptersTouched && e.carried && !chaptersDropped {
		dur := e.base.Properties.Duration()
		for _, c := range core.ChaptersPastDuration(e.chapters, dur) {
			wp.Report.Warnings = core.Warn(wp.Report.Warnings, core.WarnChapterPastDuration,
				core.ChapterPastDurationMessage(c.Start, dur))
		}
	}
	// Warn when the destination cannot store every field of the authored synced
	// lyrics: the LRC store drops the per-set language and descriptor. A transfer is
	// graded in its transfer report; a set dropped whole is not written.
	if e.syncedLyricsTouched && !e.carried && !syncedLyricsDropped {
		if loss := caps.SyncedLyrics.SyncedLyricsLoss; core.SyncedLyricsLoseMetadata(e.syncedLyrics, loss) {
			wp.Report.Warnings = core.Warn(wp.Report.Warnings, core.WarnSyncedLyricsMetadataDropped,
				core.SyncedLyricsMetadataDroppedMessage())
		}
	}
	// Warn when the destination drops or alters a description or language this edit authored. A
	// transfer grades the loss in its report. stored is what the plan leaves in the file.
	stored := edited
	if wp.Result != nil {
		stored = wp.Result
	}
	if !e.carried {
		if e.commentsSet {
			wp.Report.Warnings = appendTextQualifierWarnings(wp.Report.Warnings, caps, tag.Comment, edited.Comments, stored.Comments)
		}
		if e.lyricsSet {
			wp.Report.Warnings = appendTextQualifierWarnings(wp.Report.Warnings, caps, tag.Lyrics, edited.Lyrics, stored.Lyrics)
		}
	}
	// LegacyStrip destroys legacy-only values; warn what goes. Against edited tags
	// (setting a key the legacy held is not a loss). Outside !carried: user asked for
	// strip. PlanLintFix never reaches this. WAV/AIFF reuse LegacyStrip differently.
	if wo.Legacy == core.LegacyStrip {
		// A key the file already carried canonically was never legacy-only, whatever
		// this edit did to it. Without the filter, --clear TITLE --legacy strip would
		// report TITLE as held only in the legacy container. It also keeps lint --fix
		// consistent: PlanLintFix clears a stamped ENCODER, and a legacy container
		// echoing that stamp would otherwise read as legacy-only and fail under --strict.
		lost := slices.DeleteFunc(core.LegacyOnlyKeys(e.base.Families, editedTags),
			func(k tag.Key) bool { return e.base.Tags.Has(k) })
		if len(lost) > 0 || e.base.LegacyOpaqueContent {
			wp.Report.Warnings = core.WarnKeyed(wp.Report.Warnings, core.WarnLegacyStripDropped,
				core.LegacyStripDroppedMessage(lost, e.base.LegacyOpaqueContent), lost...)
		}
	}
	// Report the structural drops and the synced-lyrics truncation on the plan
	// report, where --strict escalates them. A drop surfaces even when the remaining
	// edit is a byte-identical no-op.
	if chaptersDropped {
		msg := core.ChaptersUnsupportedMessage(e.base.Format)
		if caps.Chapters.Read != core.AccessNone {
			msg = core.ChaptersReadOnlyMessage(e.base.Format, len(e.base.Chapters) > 0)
		}
		wp.Report.Warnings = core.Warn(wp.Report.Warnings, core.WarnChaptersUnsupported, msg)
	}
	if syncedLyricsDropped {
		wp.Report.Warnings = core.Warn(wp.Report.Warnings, core.WarnSyncedLyricsUnsupported,
			core.SyncedLyricsUnsupportedMessage(e.base.Format))
	}
	if outputGainDropped {
		msg := core.OutputGainUnsupportedMessage(e.base.Format)
		if why := caps.OutputGainReason(); why != nil {
			msg = core.RefusalText(why) + "; the gain was dropped"
		}
		wp.Report.Warnings = core.Warn(wp.Report.Warnings, core.WarnOutputGainUnsupported, msg)
	}
	wp.Report.Warnings = append(wp.Report.Warnings, r128Warnings...)
	if picturesDropped {
		msg := core.PictureUnsupportedMessage()
		if len(e.base.Pictures) > 0 {
			msg = core.PicturesReadOnlyMessage()
		}
		wp.Report.Warnings = core.Warn(wp.Report.Warnings, core.WarnPictureUnsupported, msg)
	}
	// A cover-format drop warns from the drop flag, not the plan: when every added
	// cover is unrepresentable the kept set equals base and the codec's
	// checkCoverFormats never runs. It names the MIMEs and uses
	// WarnPictureUnsupported so --strict escalates it like WebM.
	if pictureFormatsDropped {
		wp.Report.Warnings = core.Warn(wp.Report.Warnings, core.WarnPictureUnsupported,
			core.UnrepresentableReason(e.base.Format, droppedPictureMIMEs))
	}
	// Slot losses resolved above: an added picture with no slot, and a pre-existing
	// picture an added one displaced. Worded like the APE writer's own warning, and
	// emitted from the recorded lists so the loss survives a byte-identical no-op.
	for _, role := range slotDroppedRoles {
		wp.Report.Warnings = core.Warn(wp.Report.Warnings, core.WarnPictureUnsupported,
			fmt.Sprintf("the %s picture was dropped: %s", role, slotReason))
	}
	for _, role := range slotReplacedRoles {
		wp.Report.Warnings = core.Warn(wp.Report.Warnings, core.WarnPictureUnsupported,
			fmt.Sprintf("the file's %s picture was replaced by this edit's picture: %s", role, slotReason))
	}
	if syncedLyricsTruncated {
		wp.Report.Warnings = core.Warn(wp.Report.Warnings, core.WarnSyncedLyricsTruncated,
			core.SyncedLyricsTruncatedMessage())
	}
	// Input diagnostics the CLI recorded on the editor: LRC lines dropped during
	// parse, and a picture-removal role that matched nothing. Both go on the plan
	// report so --strict escalates them.
	if n := len(e.syncedLyricsDroppedLines); n > 0 {
		wp.Report.Warnings = core.Warn(wp.Report.Warnings, core.WarnSyncedLyricsLineDropped, fmt.Sprintf(
			"%d synced-lyric line(s) had no timestamp and were dropped (lines: %s)", n, formatLineList(e.syncedLyricsDroppedLines)))
	}
	for _, role := range e.pictureSelectorMisses {
		wp.Report.Warnings = core.Warn(wp.Report.Warnings, core.WarnPictureSelectorMiss, fmt.Sprintf(
			"no %s picture to remove; the role matched nothing in this file", role))
	}
	// Picture sanity warnings for the pictures this edit added (addedMask): an
	// unrecognized image embedded under WithUnrecognizedPictures, an added duplicate,
	// or an added second front cover. Pre-existing art is the linter's concern. A
	// carry authors nothing and a dropped set is not written, so both skip these.
	if e.picsTouched && !e.carried && !picturesDropped {
		// The kept set and its mask equal e.pictures/e.addedMask unless a cover format
		// was dropped; a dropped --force GIF then draws no invalid/duplicate note.
		wp.Report.Warnings = appendPictureWarnings(wp.Report.Warnings, keptPics, keptMask)
	}
	// Warn about a known single-valued key the edit leaves holding multiple values,
	// which the typed projection collapses to its first value. The warning names the
	// keys the CLI's --strict gate acts on. A carry must not flag the source's own
	// values, so it is suppressed.
	if !e.carried {
		// The single-valued-multi check judges the edit intent (edited.Tags), not the
		// codec's result: a format that collapses the value in its result (Matroska's
		// Info.Title) would otherwise hide the loss. Diffing base->intent avoids
		// re-flagging an untouched pre-existing multi.
		wp.Report.Warnings = appendSingleValuedWarnings(wp.Report.Warnings, e.base.Tags, edited.Tags, stored.Lyrics)
		// The legacy-conflict check judges the plan's result tags (what the codec
		// writes): a re-projected value such as GENRE=17 written as "Rock" must not read
		// as a conflict when the written value still agrees.
		result := planResultTags(wp, edited)
		wp.Report.Warnings = appendLegacyConflictWarnings(wp.Report.Warnings, e.base.Families, e.patch, result, wo.Legacy, stripRefusal(e.base) != nil)
		// Warn when a patched value is reduced by the destination's field-level write
		// capability, using the same projected result tags as the legacy conflict check.
		wp.Report.Warnings = appendValueReducedWarnings(wp.Report.Warnings, caps, patchKeys, editedTags, result)
		// The conflicts between an explicit total and a number's own, from the number-pair split.
		wp.Report.Warnings = append(wp.Report.Warnings, numberConflicts...)
	}
	return &Plan{doc: e.doc, plan: wp, opts: wo, commentsAuthored: e.commentsSet, lyricsAuthored: e.lyricsSet}, nil
}

func errNoAudioWrite() error {
	return fmt.Errorf("%w: file has no audio essence; refusing to write metadata to a no-audio file", waxerr.ErrInvalidData)
}

// rejectInvalidValues refuses NUL or invalid UTF-8 in what the edit authors: touched tag values,
// comment and lyrics qualifiers, added picture descriptions, and the chapters and synced lyric
// sets the file does not already hold (C-string / round-trip safety). What the file holds is its
// own: an edit beside it is not refused for it. [Editor.withoutUnwritable] drops the same items.
func (e *Editor) rejectInvalidValues(editedTags tag.TagSet, keys []tag.Key) error {
	for _, k := range keys {
		vals, ok := editedTags.Get(k)
		if !ok {
			continue
		}
		for _, v := range vals {
			if err := checkWritableText(v, fmt.Sprintf("tag value for %q", k)); err != nil {
				return err
			}
		}
	}
	for _, k := range []tag.Key{tag.Comment, tag.Lyrics} {
		if reason, sentinel := e.unwritableQualifier(k); reason != "" {
			return fmt.Errorf("%w: %s", sentinel, reason)
		}
	}
	for i, p := range e.pictures {
		if e.added(i) {
			if err := checkWritableText(p.Description, "picture description"); err != nil {
				return err
			}
		}
	}
	// Matroska writes chapter languages verbatim and sanitizes them on parse, and synced-lyrics
	// text, descriptor and language are read back through sanitization, so both get the rule.
	if reason := core.ChaptersUnwritableReason(e.unheldChapters()); reason != "" {
		return fmt.Errorf("%w: %s", waxerr.ErrInvalidData, reason)
	}
	for _, sl := range e.syncedLyrics {
		if reason := core.SyncedLyricsUnwritableReason(sl); reason != "" && !e.holdsSyncedLyrics(sl) {
			return fmt.Errorf("%w: %s", waxerr.ErrInvalidData, reason)
		}
	}
	return nil
}

// unwritableQualifier is why no writer stores a description or language set on the values of
// key ([Editor.SetComments], [Editor.SetLyrics]) as given, and the error an edit holding it is
// refused with; "" when they are stored, and for any other key.
func (e *Editor) unwritableQualifier(key tag.Key) (reason string, sentinel error) {
	var what string
	var items []core.TextItem
	switch key {
	case tag.Comment:
		what, items = "comment", e.comments
	case tag.Lyrics:
		what, items = "lyrics", e.lyrics
	}
	for _, it := range items {
		if r := core.WritableTextReason(it.Description); r != "" {
			return what + " description " + r, waxerr.ErrInvalidData
		}
		// A COMM under a machine description is kept, never read as COMMENT: the comment
		// would vanish into a frame no edit reaches.
		if key == tag.Comment && mapping.ID3TechnicalCommentDesc(it.Description) {
			return fmt.Sprintf("comment description %q names machine data (iTunes normalization, ReplayGain), not a comment", it.Description),
				waxerr.ErrUnsupportedTag
		}
		if r := core.WritableTextReason(it.Language); r != "" {
			return what + " language " + r, waxerr.ErrInvalidData
		}
	}
	return "", nil
}

// unheldChapters are the chapters of the edit's list the file does not hold: those it authors.
func (e *Editor) unheldChapters() []core.Chapter {
	held := make(map[core.Chapter]bool, len(e.base.Chapters))
	for _, c := range e.base.Chapters {
		held[c] = true
	}
	var out []core.Chapter
	for _, c := range e.chapters {
		if !held[c] {
			out = append(out, c)
		}
	}
	return out
}

// holdsSyncedLyrics reports whether the file holds the set sl as given.
func (e *Editor) holdsSyncedLyrics(sl core.SyncedLyrics) bool {
	return slices.ContainsFunc(e.base.SyncedLyrics, func(held core.SyncedLyrics) bool {
		return core.EqualSyncedLyrics([]core.SyncedLyrics{held}, []core.SyncedLyrics{sl})
	})
}

// tooManyChapters is why the edit's chapter list is past the count the format stores, "" when
// it is not.
func (e *Editor) tooManyChapters(caps core.Capabilities) string {
	if limit := caps.Chapters.MaxItems; limit > 0 && len(e.chapters) > limit {
		return fmt.Sprintf("%d chapters exceeds the %d %s can store", len(e.chapters), limit, e.base.Format)
	}
	return ""
}

// tooManySyncedLyrics is [Editor.tooManyChapters] for n synced lyrics sets.
func (e *Editor) tooManySyncedLyrics(caps core.Capabilities, n int) string {
	if limit := caps.SyncedLyrics.MaxItems; limit > 0 && n > limit {
		return fmt.Sprintf("%d synced-lyrics sets exceeds the %d %s can store", n, limit, e.base.Format)
	}
	return ""
}

// What a refusal and the warning of a drop both say.
const (
	invalidKeyHint          = "keys are uppercase ASCII 0x20-0x7D without '=' (spaces and punctuation are allowed, '~' is not); build them with tag.ParseKey or tag.MustKey, which accept any case"
	outputGainDroppedPrefix = "the output gain edit was dropped: "
	// unrecognizedPictureHint ends the sentence that says a picture's bytes are no image
	// [IsRecognizedImage] knows.
	unrecognizedPictureHint = "is not a recognized image (" + RecognizedImageFormats + "); pass WithUnrecognizedPictures to embed it anyway"
)

// outputGainRangeReason is why gain has no encoding, "" when it has: the field is a signed
// 16-bit Q7.8 one.
func outputGainRangeReason(gain int) string {
	if gain < math.MinInt16 || gain > math.MaxInt16 {
		return fmt.Sprintf("output gain %d is outside the signed 16-bit Q7.8 range", gain)
	}
	return ""
}

// withoutUnwritable returns a copy of the edit less each item no writer stores as given, and a
// warning for each that says why ([WithAllowUnwritableDrop]). It drops what a transfer's
// projection drops ([core.ProjectTransferOnto]) and judges what a refusal judges: the values of
// the keys the patch writes, as they stand with it applied, the pictures the edit added, and the
// chapters and synced lyrics sets the file does not hold. An edit dropped whole is undone, its
// clear with it, so the file keeps what it held. Where the format stores nothing of a kind the
// item stays, for the format's own reason to speak. Every slice the copy changes is built
// anew, so e is as it was and prepares again the same.
func (e *Editor) withoutUnwritable(caps core.Capabilities, wo core.WriteOptions) (*Editor, []core.Warning, error) {
	c := *e
	ws := c.dropUnwritableKeys(caps)
	if caps.Pictures.Write >= core.AccessPartial {
		var err error
		if ws, err = c.dropUnwritablePictures(caps, wo, ws); err != nil {
			return nil, nil, err
		}
	}
	if c.chaptersTouched && caps.Chapters.Write >= core.AccessPartial {
		// The list goes whole, as the projection drops one.
		reason := core.ChaptersUnwritableReason(c.unheldChapters())
		if reason == "" {
			reason = c.tooManyChapters(caps)
		}
		if reason == "" {
			reason = core.ChapterTimesReason(c.chapters)
		}
		if reason != "" {
			c.chapters, c.chaptersTouched, c.chaptersCleared = nil, false, false
			ws = core.Warn(ws, core.WarnChaptersUnsupported, "the chapter edit was dropped: "+reason)
		}
	}
	if c.syncedLyricsTouched && caps.SyncedLyrics.Write >= core.AccessPartial {
		ws = c.dropUnwritableSyncedLyrics(caps, ws)
	}
	if reason := outputGainRangeReason(c.outputGain); c.outputGainTouched && reason != "" && caps.OutputGain >= core.AccessFull {
		c.outputGain, c.outputGainTouched = 0, false
		ws = core.Warn(ws, core.WarnOutputGainUnsupported, outputGainDroppedPrefix+reason)
	}
	return &c, ws, nil
}

// dropUnwritableKeys takes out of the patch every operation on a key that is no key, or whose
// values or qualifiers no writer stores as given, and with a comment's or lyric's the
// qualifiers set for it: the file keeps its own.
func (e *Editor) dropUnwritableKeys(caps core.Capabilities) []core.Warning {
	var ws []core.Warning
	var dropped []tag.Key
	applied := e.patch.Apply(e.base.Tags)
	for _, k := range e.patch.Keys() {
		if !k.Valid() {
			dropped = append(dropped, k)
			ws = core.WarnKeyed(ws, core.WarnValueDropped,
				fmt.Sprintf("%s is not a valid key and was dropped (%s)", core.WarnSnippet(string(k)), invalidKeyHint), k)
			continue
		}
		// The values as they are written: a refusal judges the trimmed ones too.
		var reason string
		vals, _ := applied.Get(k)
		for _, v := range core.GradedTransferValues(k, vals) {
			if reason = core.UnwritableValueReason(caps, v); reason != "" {
				break
			}
		}
		if reason == "" {
			reason, _ = e.unwritableQualifier(k)
		}
		if reason == "" {
			continue
		}
		dropped = append(dropped, k)
		ws = core.WarnKeyed(ws, core.WarnValueDropped, fmt.Sprintf("%s: %s; the edit of this key was dropped", k, reason), k)
		switch k {
		case tag.Comment:
			e.comments, e.commentsSet = nil, false
		case tag.Lyrics:
			e.lyrics, e.lyricsSet = nil, false
		}
	}
	if len(dropped) > 0 {
		e.patch = e.patch.Without(dropped...)
	}
	return ws
}

// dropUnwritablePictures takes out each added picture no writer stores, one at a time, since
// what a replacement puts back is judged in its turn. With none of the added left, the edit of
// the set is undone where it came to nothing: a set made by a clear and adds is dropped whole,
// as a copy with no storable picture leaves its destination, and a set equal to the file's is
// untouched. A removal stands. Then a description no format stores is cleared and its picture
// kept, as a transfer leaves one behind.
func (e *Editor) dropUnwritablePictures(caps core.Capabilities, wo core.WriteOptions, ws []core.Warning) ([]core.Warning, error) {
	err := e.dropAddedPictures(func() (int, string) { return e.unwritablePicture(caps, wo) }, func(p core.Picture, reason string) {
		ws = core.Warn(ws, core.WarnPictureUnsupported, fmt.Sprintf("the added %s picture was dropped: %s", p.Type, reason))
	})
	if err != nil {
		return nil, err
	}
	described := false
	for i := range e.pictures {
		reason := core.WritableTextReason(e.pictures[i].Description)
		if reason == "" || !e.added(i) {
			continue
		}
		if !described {
			e.pictures, described = slices.Clone(e.pictures), true
		}
		ws = core.Warn(ws, core.WarnPictureMetadataDropped,
			fmt.Sprintf("the added %s picture's description %s and was dropped", e.pictures[i].Type, reason))
		e.pictures[i].Description = ""
	}
	return ws, nil
}

// dropAddedPictures takes out each added picture find names, one at a time, since what a
// replacement puts back is judged in its turn, and tells drop of it, with find's reason. With none
// of the added left, the edit of the set is undone where it came to nothing: a set made by a clear
// and adds is dropped whole, and a set equal to the file's is untouched. A removal stands.
func (e *Editor) dropAddedPictures(find func() (int, string), drop func(p core.Picture, reason string)) error {
	dropped := false
	// A drop takes its picture out for good, so there are no more drops than the set holds with
	// what it took out: one past them took nothing out, and would come round again.
	for left := len(e.pictureSlots()); ; left-- {
		i, reason := find()
		if i < 0 {
			break
		}
		if left == 0 {
			return errors.New("internal error: a dropped picture stayed in the set")
		}
		drop(e.pictures[i], reason)
		e.undoPicture(i)
		dropped = true
	}
	if dropped && !slices.Contains(e.addedMask, true) {
		switch {
		case e.picsCleared:
			e.pictures, e.addedMask, e.notes = core.ClonePictures(e.base.Pictures), nil, nil
			e.picsTouched, e.picsCleared = false, false
		case core.EqualPictures(e.pictures, e.base.Pictures):
			e.picsTouched = false
		}
	}
	return nil
}

// withoutUnlabelled is a copy of e with each added picture the format cannot label taken out as
// [Editor.dropAddedPictures] takes it out, and their image types; e is as it was.
func (e *Editor) withoutUnlabelled(caps core.Capabilities) (*Editor, []string, error) {
	c := *e
	var mimes []string
	err := c.dropAddedPictures(func() (int, string) {
		for i, p := range c.pictures {
			if c.added(i) && !core.MIMERepresentable(caps.Pictures, p.EffectiveMIME()) {
				return i, ""
			}
		}
		return -1, ""
	}, func(p core.Picture, _ string) { mimes = append(mimes, p.EffectiveMIME()) })
	if err != nil {
		return nil, nil, err
	}
	return &c, mimes, nil
}

// unwritablePicture finds the first added picture no writer stores as given and says why: bytes
// that are no recognized image, unless the options allow them; more bytes than the format holds
// in one picture; or a second file icon of its type. The file's own icons stand wherever they
// are in the set, so an added one beside them is the second. -1 when every picture is stored.
func (e *Editor) unwritablePicture(caps core.Capabilities, wo core.WriteOptions) (int, string) {
	icons := map[core.PictureType]bool{}
	for i, p := range e.pictures {
		if !e.added(i) && p.Type.SingleIcon() {
			icons[p.Type] = true
		}
	}
	for i, p := range e.pictures {
		if !e.added(i) {
			continue
		}
		if !wo.AllowUnrecognizedPictures && !IsRecognizedImage(p.Data) {
			return i, "it " + unrecognizedPictureHint
		}
		if kept, reason := core.PartitionPictureSize(caps.Pictures, []core.Picture{p}); len(kept) == 0 {
			return i, reason
		}
		if p.Type.SingleIcon() {
			if icons[p.Type] {
				return i, "a file holds one picture of this type, and the set has one already"
			}
			icons[p.Type] = true
		}
	}
	return -1, ""
}

// undoPicture takes picture i out of the set and puts back, each where it stands, what the
// [Editor.ReplacePictures] call that placed it took out.
func (e *Editor) undoPicture(i int) {
	var call int
	if i < len(e.notes) {
		call = e.notes[i].placed
	}
	slots := e.pictureSlots()
	kept := slots[:0]
	n := -1
	for _, s := range slots {
		switch s.by {
		case 0:
			if n++; n == i {
				continue
			}
		case call:
			s.by = 0
		}
		kept = append(kept, s)
	}
	e.setPictureSlots(kept)
}

// dropUnwritableSyncedLyrics takes out each set the file does not hold whose text no format
// stores, then every set where more are left than the format holds, as a transfer grades them.
// With no set left the edit is undone, its clear with it.
func (e *Editor) dropUnwritableSyncedLyrics(caps core.Capabilities, ws []core.Warning) []core.Warning {
	kept := make([]core.SyncedLyrics, 0, len(e.syncedLyrics))
	for _, sl := range e.syncedLyrics {
		if reason := core.SyncedLyricsUnwritableReason(sl); reason != "" && !e.holdsSyncedLyrics(sl) {
			ws = core.Warn(ws, core.WarnSyncedLyricsUnsupported, "a synced-lyrics set was dropped: "+reason)
			continue
		}
		kept = append(kept, sl)
	}
	if reason := e.tooManySyncedLyrics(caps, len(kept)); reason != "" {
		ws = core.Warn(ws, core.WarnSyncedLyricsUnsupported, "the synced-lyrics edit was dropped: "+reason)
		kept = nil
	}
	if len(kept) == 0 && len(e.syncedLyrics) > 0 {
		e.syncedLyrics, e.syncedLyricsTouched, e.syncedLyricsCleared = nil, false, false
	} else if len(kept) < len(e.syncedLyrics) {
		e.syncedLyrics = kept
	}
	return ws
}

// WritableTextReason returns "" when s can be written to every supported format,
// else a reason phrase ("contains a NUL byte" / "contains invalid UTF-8").
// checkWritableText and [ValidWritableText] wrap it in [waxerr.ErrInvalidData];
// the CLI reads the bare phrase to build its own message.
func WritableTextReason(s string) string { return core.WritableTextReason(s) }

// ValidWritableText returns nil when s can be written to every supported format,
// else an error wrapping [waxerr.ErrInvalidData]: a NUL byte truncates a C-string
// field, and invalid UTF-8 is reprojected on read so it would not round-trip.
// Editor edits enforce this on authored text; callers may pre-check with it or
// with [WritableTextReason].
func ValidWritableText(s string) error {
	if r := WritableTextReason(s); r != "" {
		return fmt.Errorf("%w: %s", waxerr.ErrInvalidData, r)
	}
	return nil
}

// checkWritableText is [ValidWritableText] with the field (what) named in the
// error. A value read through the sanitizing parse path is always valid, so this
// fires only on freshly authored input.
func checkWritableText(s, what string) error {
	if r := WritableTextReason(s); r != "" {
		return fmt.Errorf("%w: %s %s", waxerr.ErrInvalidData, what, r)
	}
	return nil
}

// planResultTags returns the tag set the plan will write: the codec's result when
// present, else the edited set (a NoOp plan may carry no result). [Plan.Changes]
// diffs against the same source.
func planResultTags(wp *core.WritePlan, edited *core.Media) tag.TagSet {
	if wp.Result != nil {
		return wp.Result.Tags
	}
	return edited.Tags
}

// appendTextQualifierWarnings warns value-reduced, keyed, when the items an edit authored hold a
// description or language the destination's key capability drops, or one it stores in another
// form (stored is what the plan leaves).
func appendTextQualifierWarnings(ws []core.Warning, caps core.Capabilities, key tag.Key, authored, stored []core.TextItem) []core.Warning {
	loss := caps.Field(key).TextLoss
	if reason := core.TextItemLossReason(authored, loss); reason != "" {
		return core.WarnKeyed(ws, core.WarnValueReduced, fmt.Sprintf("%s: %s", key, reason), key)
	}
	if qualifier, want, got, differs := core.QualifierStoredAs(authored, stored, loss); differs {
		ws = core.WarnKeyed(ws, core.WarnValueReduced,
			fmt.Sprintf("%s: %s %q reads back as %q", key, qualifier, tag.ElideSnippet(want), tag.ElideSnippet(got)), key)
	}
	return ws
}

// appendSingleValuedWarnings adds a WarnSingleValuedMulti for every known
// single-valued key the edit changes into holding more than one value. It diffs
// base against the edit intent, so a format that collapses the value in its result
// (Matroska's Info.Title) is still flagged and an untouched pre-existing multi is
// not. The shared [tag.Key.SingleValuedMulti] predicate keeps this, the linter, and
// the CLI's --strict gate in agreement. Each warning carries the key (Warning.Keys).
// storedLyrics is the lyrics items the plan leaves, for [core.SingleValuedMulti].
func appendSingleValuedWarnings(ws []core.Warning, base, intent tag.TagSet, storedLyrics []core.TextItem) []core.Warning {
	for _, c := range tag.Diff(base, intent) {
		if core.SingleValuedMulti(c.Key, len(c.New), storedLyrics) {
			ws = core.WarnKeyed(ws, core.WarnSingleValuedMulti, fmt.Sprintf(
				"%s is single-valued but is being given %d values; the typed projection reads only the first",
				c.Key, len(c.New)), c.Key)
		}
	}
	return ws
}

// appendLegacyConflictWarnings flags keys this edit changes that still live in a
// preserved legacy container (ID3v1/APEv2 under LegacyPreserve). Only edit-introduced
// divergence (agreed before, disagrees after). Uses [core.FamilySelected] against
// result tags. One warning per key. stripRefused says the codec refuses the strip that
// would drop the container, which the warning then does not advise.
func appendLegacyConflictWarnings(ws []core.Warning, fams []core.FamilyValue, patch tag.TagPatch, result tag.TagSet, legacy core.LegacyPolicy, stripRefused bool) []core.Warning {
	if legacy != core.LegacyPreserve {
		return ws
	}
	seen := map[tag.Key]bool{}
	for _, f := range fams {
		// Gate on the Legacy marker, not the family name: APEv2 is legacy in MP3 but
		// the native store in WavPack, Monkey's Audio, and Musepack. The parser sets
		// Legacy on exactly the entries a rewrite does not update.
		if !f.Legacy {
			continue
		}
		// Skip an already-warned key, an untouched key, a pre-existing conflict
		// (!f.Selected), or an empty entry. Legacy entries are single-valued.
		if seen[f.Key] || !patch.Touches(f.Key) || !f.Selected || len(f.Values) == 0 {
			continue
		}
		// No conflict while the legacy value agrees with the written values (present
		// among them, or the key was cleared), by the family view's rule.
		if core.FamilySelected(result, f.Key, f.Values[0]) {
			continue
		}
		seen[f.Key] = true
		// --legacy strip drops the stale container where the codec does not refuse it.
		// lint --fix does so only when every legacy container is redundant with the
		// canonical set, so the message qualifies it.
		advice := "use --legacy strip to drop it (lint --fix does so only when the legacy container is fully redundant)"
		if stripRefused {
			advice = "a legacy strip, which would drop it, is refused for this file"
		}
		ws = core.Warn(ws, core.WarnLegacyConflict, fmt.Sprintf(
			"preserved %s tag still holds the old %s value and now conflicts with the edit; %s", f.Family, f.Key, advice))
	}
	return ws
}

// appendValueReducedWarnings reports patched values the destination stores with
// reduced fidelity, e.g. an MP3 ORIGINALDATE written as ID3v2.3 TORY (year only).
// It compares the edited tags with the codec's result, so a value already in the
// reduced form does not warn. The AccessPartial gate keeps ordinary
// canonicalization (GENRE=17 becoming "Rock") out. The reason text is
// Capability.Reason, shared with transfer.
func appendValueReducedWarnings(ws []core.Warning, caps core.Capabilities, patchKeys []tag.Key, edited, result tag.TagSet) []core.Warning {
	for _, k := range patchKeys {
		editedVals, ok := edited.Get(k)
		// Empty values are handled by the empty-value note. If the codec omits one, that
		// is not a fidelity reduction.
		if !ok || !slices.ContainsFunc(editedVals, func(v string) bool { return v != "" }) {
			continue
		}
		fc := caps.Field(k)
		if fc.Write != core.AccessPartial {
			continue
		}
		resultVals, _ := result.Get(k)
		if slices.Equal(editedVals, resultVals) {
			continue // the write did not reduce the value
		}
		if hasKeyedWarning(ws, core.WarnNumericGenre, k) {
			// The numeric-genre warning already reports this loss.
			continue
		}
		ws = core.WarnKeyed(ws, core.WarnValueReduced, fmt.Sprintf("%s: %s", k, fc.Reason()), k)
	}
	return ws
}

// hasKeyedWarning reports whether ws already carries a warning with the given
// code keyed to k.
func hasKeyedWarning(ws []core.Warning, code core.WarningCode, k tag.Key) bool {
	for _, w := range ws {
		if w.Code == code && slices.Contains(w.Keys, k) {
			return true
		}
	}
	return false
}

// appendChapterWarnings adds chapter sanity warnings for the chapters in chapters
// but not in base: WarnChapterPastDuration for a start beyond the file's playable
// length, and WarnDuplicateChapter for a start shared with another chapter. A
// pre-existing chapter merged in by the CLI's --add-chapter is not flagged, but a
// collision a new chapter causes is. chapters is sorted by Start, so each distinct
// collision is reported once. Duration 0 (a truncated or header-only file, which
// already warns no-audio) skips the past-duration check.
func appendChapterWarnings(ws []core.Warning, chapters, base []core.Chapter, duration time.Duration) []core.Warning {
	baseSet := make(map[core.Chapter]bool, len(base))
	for _, c := range base {
		baseSet[c] = true
	}
	isNew := func(c core.Chapter) bool { return !baseSet[c] }

	for _, c := range core.ChaptersPastDuration(chapters, duration) {
		if isNew(c) {
			ws = core.Warn(ws, core.WarnChapterPastDuration,
				core.ChapterPastDurationMessage(c.Start, duration))
		}
	}
	// Warn about a collision only when a new chapter is part of it; lint reports
	// collisions among pre-existing chapters.
	for _, start := range core.DuplicateChapterStarts(chapters) {
		for _, c := range chapters {
			if c.Start == start && isNew(c) {
				ws = core.Warn(ws, core.WarnDuplicateChapter, core.DuplicateChapterMessage(start))
				break
			}
		}
	}
	return ws
}

// matroskaChapterEndsDropped reports whether a Matroska/WebM chapter rewrite
// replaces explicit ChapterTimeEnd values with an open-ended list. MP4 infers ends
// from the next start. A bare clear does not warn; an append keeps the existing
// ended chapters.
func matroskaChapterEndsDropped(format core.Format, newCh, baseCh []core.Chapter) bool {
	if format != core.FormatMatroska || len(newCh) == 0 {
		return false
	}
	baseHadEnd := false
	for _, c := range baseCh {
		if c.End > 0 {
			baseHadEnd = true
			break
		}
	}
	if !baseHadEnd {
		return false
	}
	for _, c := range newCh {
		if c.End > 0 {
			return false // the rewrite still carries explicit ends
		}
	}
	return true
}

// appendPictureWarnings: invalid/duplicate/multi-front for AddPicture pics only.
func appendPictureWarnings(ws []core.Warning, pics []core.Picture, addedMask []bool) []core.Warning {
	added := func(i int) bool { return i < len(addedMask) && addedMask[i] }

	// One pass without hashing: flag added unrecognized images, tally front covers,
	// and record added byte lengths for the duplicate scan below.
	var anyAdded, frontAdded bool
	fronts := 0
	addedLens := map[int]bool{}
	for i, p := range pics {
		if added(i) {
			anyAdded = true
			addedLens[len(p.Data)] = true
			if p.Unrecognized() {
				ws = core.Warn(ws, core.WarnInvalidPicture, fmt.Sprintf(
					"added %s picture is not a recognized image type (%s)", p.Type, p.MIME))
			}
			// The file-icon shape rule, scoped to added pictures like the other checks.
			if reason, bad := core.NonConformingIcon(p); bad {
				ws = core.Warn(ws, core.WarnNonConformingIcon, "added "+reason)
			}
		}
		if p.Type == core.PicFrontCover {
			fronts++
			if added(i) {
				frontAdded = true
			}
		}
	}
	// Nothing added (a removal-only edit): nothing to warn about, nothing hashed.
	if !anyAdded {
		return ws
	}

	// Duplicates: hash only pictures whose byte length some added picture shares, so
	// a large pre-existing cover of another size is never hashed. Warn once per
	// duplicate group an added picture belongs to.
	hashes := map[int][32]byte{}
	counts := map[[32]byte]int{}
	for i, p := range pics {
		if !addedLens[len(p.Data)] {
			continue
		}
		h := p.Hash()
		hashes[i] = h
		counts[h]++
	}
	warned := map[[32]byte]bool{}
	for i := range pics { // pic order, so the warnings are deterministic
		if h, ok := hashes[i]; ok && added(i) && counts[h] > 1 && !warned[h] {
			warned[h] = true
			// Name every role the identical bytes appear under, so the message
			// matches the linter's finding.
			ws = core.Warn(ws, core.WarnDuplicatePicture, duplicatePictureMessage(distinctSortedRoles(pics, hashes, h)))
		}
	}

	if frontAdded && fronts > 1 {
		ws = core.Warn(ws, core.WarnMultipleFrontCovers, multipleFrontCoversMessage(fronts))
	}
	return ws
}

// validateAddedPictures rejects an added picture (addedMask[i] true) whose bytes
// [IsRecognizedImage] does not know, including an empty payload. It sniffs Data
// and ignores the declared MIME. Library counterpart to the CLI's loadCovers
// check; WithUnrecognizedPictures (the CLI's --force) skips it. Pre-existing
// pictures are never re-judged.
func validateAddedPictures(pics []core.Picture, addedMask []bool) error {
	for i, p := range pics {
		if i < len(addedMask) && addedMask[i] && !IsRecognizedImage(p.Data) {
			return fmt.Errorf("%w: added %q picture %s", waxerr.ErrInvalidData, p.Type, unrecognizedPictureHint)
		}
	}
	return nil
}

// dropEmptyValuedKeys makes every key present with a zero-length value slice
// absent. An Add/Set of no values produces such a key, and no codec stores it, so
// leaving it would make IsNoOp/Changes disagree with the bytes written. A present
// [""] is a distinct state and is kept.
func dropEmptyValuedKeys(ts *tag.TagSet) {
	for _, k := range ts.Keys() {
		if vs, ok := ts.Get(k); ok && len(vs) == 0 {
			ts.Delete(k)
		}
	}
}

// touchedKeys is the set of canonical keys this edit named, whatever the op. A
// native store that can hold a value the projection did not select (WAV LIST/INFO,
// AIFF text chunks) re-renders exactly these, so an explicit set resolves such a
// conflict.
func touchedKeys(p tag.TagPatch) map[tag.Key]bool {
	keys := p.Keys()
	if len(keys) == 0 {
		return nil
	}
	out := make(map[tag.Key]bool, len(keys))
	for _, k := range keys {
		out[k] = true
	}
	return out
}

// trimTokenValues applies [tag.TrimTokenValue] to the trimmable keys
// ([tag.IsTrimmableKey]) this edit touches, so stored values match the form the
// validators accept. Carried source values are not rewritten.
func trimTokenValues(ts *tag.TagSet, patch tag.TagPatch) {
	for _, k := range patch.Keys() {
		if !tag.IsTrimmableKey(k) {
			continue
		}
		vals, ok := ts.Get(k)
		if !ok {
			continue
		}
		changed := false
		for i, v := range vals {
			if trimmed := tag.TrimTokenValue(k, v); trimmed != v {
				vals[i] = trimmed
				changed = true
			}
		}
		if changed {
			ts.Set(k, vals...)
		}
	}
}

// rebaseR128Gains adjusts R128_* by -delta (RFC 7845, same Q7.8 scale as output
// gain). Skips keys the patch touches; keep leaves values and warns. overflow is why a
// rebased value does not fit its field: the gain edit cannot stand, and ts is rebased in part.
func rebaseR128Gains(ts *tag.TagSet, patch tag.TagPatch, delta int, keep bool) (warnings []core.Warning, overflow string) {
	for _, k := range ts.Keys() {
		if !tag.IsR128GainKey(k) || patch.Touches(k) {
			continue
		}
		if keep {
			warnings = core.WarnKeyed(warnings, core.WarnOutputGainR128Tags,
				fmt.Sprintf("output gain changed and %s was kept as requested; RFC 7845 applies it on top of the header gain, so a compliant player's loudness moves with the header", k), k)
			continue
		}
		vals, _ := ts.Get(k)
		rebased := make([]string, 0, len(vals))
		for _, v := range vals {
			if !tag.ValidR128GainValue(k, v) {
				warnings = core.WarnKeyed(warnings, core.WarnOutputGainR128Tags,
					fmt.Sprintf("output gain changed but %s=%q is not a Q7.8 integer, so it was not rebased; RFC 7845 applies it on top of the header gain, so set or clear it in the same edit", k, v), k)
				rebased = nil
				break
			}
			old, _ := strconv.Atoi(strings.TrimSpace(v)) // the validator already accepted it
			n := old - delta
			if n < math.MinInt16 || n > math.MaxInt16 {
				// The file is fine; this one tag cannot hold the result.
				return nil, fmt.Sprintf("rebasing %s from %d by %d leaves %d, outside the signed 16-bit range the field holds", k, old, delta, n)
			}
			rebased = append(rebased, strconv.Itoa(n))
		}
		if rebased != nil {
			ts.Set(k, rebased...)
		}
	}
	return warnings, ""
}

// splitNumberPairs turns an edit-introduced "n/total" or "n of total" on
// TRACKNUMBER/DISCNUMBER ([tag.NumberTotalSplit]) into the number+total pair every
// format stores. Only touched number keys; explicit total in the same edit wins.
// Multi-valued numbers are left alone. Returns conflict warnings when the explicit
// total disagrees with the number's own, or is cleared or set empty beside one.
func splitNumberPairs(ts *tag.TagSet, patch tag.TagPatch) []core.Warning {
	var ws []core.Warning
	for _, numKey := range []tag.Key{tag.TrackNumber, tag.DiscNumber} {
		if !patch.Touches(numKey) {
			continue
		}
		vals, ok := ts.Get(numKey)
		if !ok || len(vals) != 1 {
			continue // absent, or multi-valued (out of scope; never lose a value)
		}
		totKey := tag.TotalKey(numKey)
		touchesTotal := patch.Touches(totKey)
		// An explicit total in the same edit wins; warn when it numerically disagrees
		// with the one the number holds. A leading-zero-only difference ("1/07" +
		// TRACKTOTAL=7) is not a conflict. A malformed number derives no total.
		_, derived, split := tag.NumberTotalSplit(numKey, vals[0])
		if touchesTotal && split && derived != "" {
			explicit, present := ts.Get(totKey)
			switch {
			case len(explicit) == 0 || explicit[0] == "":
				state := "cleared"
				if present {
					state = "set empty"
				}
				ws = core.WarnKeyed(ws, core.WarnNumberTotalConflict,
					fmt.Sprintf("%s is %s in the same edit, so the total %s in %s %q is not stored",
						totKey, state, derived, numKey, vals[0]), totKey, numKey)
			case !sameTotal(explicit[0], derived):
				ws = core.WarnKeyed(ws, core.WarnNumberTotalConflict,
					fmt.Sprintf("%s %s overrides the total %s derived from %s %q",
						totKey, explicit[0], derived, numKey, vals[0]), totKey, numKey)
			}
		}
		// The shared helper ([tag.NormalizeNumberPairs] uses it too) leaves a value with
		// no total or a malformed pair ("abc/1", "1/2/3") verbatim; the set-time note
		// flags it. The total is written unless the patch touches the total key, so an
		// explicit Set/Clear wins while the number's own total still updates a base-carried one.
		tag.SplitNumberValue(ts, numKey, vals[0], !touchesTotal)
	}
	return ws
}

// sameTotal reports whether two total strings denote the same number, so "07" vs
// "7" is not a conflict. A non-numeric or out-of-range explicit total never parses
// equal and still counts as a disagreement; its own malformed-value note fires
// separately.
func sameTotal(explicit, derived string) bool {
	if explicit == derived {
		return true
	}
	e, eerr := strconv.Atoi(explicit)
	d, derr := strconv.Atoi(derived)
	return eerr == nil && derr == nil && e == d
}

// formatLineList renders 1-based line numbers as a comma-separated string for a warning message.
func formatLineList(lines []int) string {
	s := make([]string, len(lines))
	for i, n := range lines {
		s[i] = strconv.Itoa(n)
	}
	return strings.Join(s, ", ")
}

// validatePictures enforces the single-icon rule: picture types 1 and 2 each
// appear at most once. The sentinel is ErrUnsupportedTag, not ErrInvalidData: the
// file parsed fine and only the write is impossible, and a bad flag combination
// must not outrank a corrupt file in a multi-file run's exit code.
func validatePictures(pics []core.Picture) error {
	icon, otherIcon := core.CountIcons(pics)
	if icon > 1 {
		return fmt.Errorf("%w: more than one file-icon picture (type 1)", waxerr.ErrUnsupportedTag)
	}
	if otherIcon > 1 {
		return fmt.Errorf("%w: more than one other-file-icon picture (type 2)", waxerr.ErrUnsupportedTag)
	}
	return nil
}

// NativeEditor exposes the native document's structure for inspection, so a
// caller can see exactly what is preserved. It does not mutate native metadata.
type NativeEditor struct {
	base *core.Media
}

// Entries summarizes the native metadata blocks.
func (n NativeEditor) Entries() []NativeEntry {
	if n.base == nil || n.base.Native == nil {
		return nil
	}
	return n.base.Native.Describe()
}

package main

import (
	"cmp"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	wl "github.com/colespringer/waxlabel"
	"github.com/colespringer/waxlabel/internal/core"
	"github.com/colespringer/waxlabel/tag"
)

// displayName is the text header path: "-" becomes "<stdin>"; other paths pass through
// [tag.SanitizeLine] so hostile names cannot forge lines in a multi-file listing.
// JSON has [jsonFileName].
func displayName(path string) string {
	if s := stdinDisplay(path); s != "" {
		return s
	}
	return tag.SanitizeLine(path)
}

// stdinDisplay returns "<stdin>" for the "-" sentinel, else "".
// Shared by displayName and jsonFileName so both outputs label stdin the same way.
func stdinDisplay(path string) string {
	if path == stdinArg {
		return "<stdin>"
	}
	return ""
}

// jsonFileName is a path as JSON carries it: "-" as "<stdin>", else [jsonText].
func jsonFileName(path string) string {
	if s := stdinDisplay(path); s != "" {
		return s
	}
	return jsonText(path)
}

// jsonText is a file name, a native field name, or a message that holds a file name, as JSON
// carries it: each byte that is not UTF-8 as \xNN, the way text output shows it, where the
// encoder would write U+FFFD for every such byte. It is a display form: a literal backslash is
// not escaped. Valid text is unchanged (no SanitizeLine: JSON escapes controls itself).
func jsonText(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			fmt.Fprintf(&b, `\x%02x`, s[i])
		} else {
			b.WriteString(s[i : i+size])
		}
		i += size
	}
	return b.String()
}

// jsonTexts is [jsonText] of each of ss, nil for none.
func jsonTexts(ss []string) []string {
	if len(ss) == 0 {
		return nil
	}
	out := make([]string, len(ss))
	for i, s := range ss {
		out[i] = jsonText(s)
	}
	return out
}

// renderDocument writes the human-readable view of a parsed file.
func renderDocument(w io.Writer, path string, doc *wl.Document, native bool) {
	fmt.Fprintf(w, "%s\n", displayName(path))
	// Container name when it differs from the codec family (RF64/BW64, AIFC, WebM).
	fmt.Fprintf(w, "  format:  %s\n", transferFormatLabel(doc.Format(), doc.Properties().Container))
	if line := audioLine(doc.Properties()); line != "" {
		fmt.Fprintf(w, "  audio:   %s\n", line)
	}
	// Omitted when the format has no padding region (avoid reporting 0).
	if pad := doc.Padding(); pad > 0 {
		fmt.Fprintf(w, "  padding: %s\n", wl.HumanBytes(pad))
	}
	renderTags(w, doc.Tags(), tagNotesOf(doc))
	// Legacy-only tags and legacy content the tags do not show are separate notes. --native lists the
	// families and the legacy content, so its notes point there and name only what no reader returns.
	if lo := doc.LegacyOnlyKeys(); len(lo) > 0 {
		see := "see --native"
		if native {
			see = "see the families"
		}
		fmt.Fprintf(w, "  note:    %s only in a legacy container; %s\n", pluralUnit(len(lo), "tag"), see)
	}
	switch {
	case native && doc.HasUncarriedLegacyContent():
		fmt.Fprintln(w, "  note:    a legacy container holds content no reader returns (unread frame or item, Lyrics3 block, chained tag, leading bytes, or unreadable bytes); see the native blocks")
	case !native && doc.HasOpaqueLegacyContent():
		fmt.Fprintln(w, "  note:    a legacy container holds content not shown (picture, chapter, lyrics, comment, unread frame or item, Lyrics3 block, chained tag, leading bytes, or unreadable bytes); see --native")
	}
	renderPictures(w, doc.Pictures())
	renderChapters(w, doc.Chapters())
	renderSyncedLyrics(w, doc.SyncedLyrics())
	warnings := doc.Warnings()
	renderWarnings(w, warnings)
	// Parse warnings are a subset; lint finds malformed dates, cardinality, custom keys, etc.
	if len(warnings) > 0 {
		fmt.Fprintln(w, `  run "waxlabel lint" for the full issue set (e.g. malformed dates, custom keys)`)
	}
	if native {
		renderNative(w, doc)
	}
}

// audioLine summarizes the first audio track on one comma-separated line.
func audioLine(p wl.Properties) string {
	t := p.First()
	var parts []string
	// Drop a bare codec name with no rate/channels/duration (e.g. empty.mp3 header noise).
	hasSubstantive := false
	switch {
	case t.Codec != "":
		// Canonical codec name as --json gives it, escaped and bounded for one-line output.
		parts = append(parts, core.WarnSnippet(t.Codec))
	case p.Container != "":
		// Container parsed but codec did not; keep the line even without rate/channels.
		parts = append(parts, fmt.Sprintf("%s (codec unknown)", core.WarnSnippet(p.Container)))
		hasSubstantive = true
	}
	if t.SampleRate > 0 {
		parts = append(parts, fmt.Sprintf("%d Hz", t.SampleRate))
		hasSubstantive = true
	}
	if t.Channels > 0 {
		parts = append(parts, fmt.Sprintf("%d ch", t.Channels))
		hasSubstantive = true
	}
	// Bit depth only for codecs with fixed sample width; lossy containers often lie (e.g. AAC in MP4).
	if t.BitsPerSample > 0 && bitDepthMeaningful(t.Codec) {
		parts = append(parts, fmt.Sprintf("%d-bit", t.BitsPerSample))
		hasSubstantive = true
	}
	if d := p.Duration(); d > 0 {
		parts = append(parts, humanDuration(d))
		hasSubstantive = true
	}
	// Omit sub-1 kbps (would round to 0) and zero-duration files (header bitrate is meaningless).
	if t.Bitrate >= 1000 && p.Duration() > 0 {
		parts = append(parts, fmt.Sprintf("%d kbps", t.Bitrate/1000))
		hasSubstantive = true
	}
	if t.OutputGain != 0 {
		parts = append(parts, "gain "+wl.OutputGainDB(t.OutputGain))
		hasSubstantive = true
	}
	if !hasSubstantive {
		return ""
	}
	return strings.Join(parts, ", ")
}

// bitDepthMeaningful is true when bits-per-sample describes stored samples (not lossy decode depth).
// Blacklist the small lossy set; DTS omitted because DTS-HD Master is lossless under the same name.
func bitDepthMeaningful(codec string) bool {
	switch strings.ToUpper(codec) {
	case "AAC", "MP1", "MP2", "MP3", "OPUS", "VORBIS", "AC-3", "E-AC-3", "MPC", "MUSEPACK",
		"WMA V1", "WMA V2", "WMA PRO", "WMA VOICE":
		return false
	}
	return true
}

// keyColumn caps tag key column width.
const keyColumn = 24

// dupOrConflict labels duplicate vs conflicting values on a single-valued key (matches lint).
// Marker includes leading two spaces for direct append.
func dupOrConflict(k tag.Key, vals []string, lyrics []core.TextItem) (marker string, conflict bool) {
	switch cardinalityState(k, vals, lyrics) {
	case "duplicate":
		return "  (duplicate)", false
	case "conflict":
		return "  (conflict)", true
	}
	return "", false
}

// cardinalityState classifies duplicate vs conflict on a single-valued key (shared by text and
// JSON). lyrics is the file's lyrics items, for [core.SingleValuedMulti].
func cardinalityState(k tag.Key, vals []string, lyrics []core.TextItem) string {
	if !core.SingleValuedMulti(k, len(vals), lyrics) {
		return ""
	}
	if tag.DistinctValues(vals) == 1 {
		return "duplicate"
	}
	return "conflict"
}

// tagNotes is what the comment and lyrics items add to a tag listing: a suffix per value naming
// its language and description, as (eng, "My Desc"), for the keys that have any, and the lyrics
// items, which decide whether several lyrics are a conflict.
type tagNotes struct {
	suffixes map[tag.Key][]string
	lyrics   []core.TextItem
}

func tagNotesOf(doc *wl.Document) tagNotes {
	notes := tagNotes{suffixes: map[tag.Key][]string{}, lyrics: core.TextItemsAs[core.TextItem](doc.Lyrics())}
	add := func(key tag.Key, items []core.TextItem) {
		suffixes := make([]string, len(items))
		any := false
		for i, it := range items {
			suffixes[i] = textItemSuffix(it)
			any = any || suffixes[i] != ""
		}
		if any {
			notes.suffixes[key] = suffixes
		}
	}
	add(tag.Comment, core.TextItemsAs[core.TextItem](doc.Comments()))
	add(tag.Lyrics, notes.lyrics)
	return notes
}

// textItemSuffix names a comment's or lyric's language and description, as (eng, "My Desc"); ""
// for neither.
func textItemSuffix(it core.TextItem) string {
	var parts []string
	if it.Language != "" {
		parts = append(parts, core.WarnSnippet(it.Language))
	}
	if it.Description != "" {
		// %q escapes the description; SanitizeLine would escape it twice.
		parts = append(parts, fmt.Sprintf("%q", tag.ElideValue(it.Description)))
	}
	if len(parts) == 0 {
		return ""
	}
	return "  (" + strings.Join(parts, ", ") + ")"
}

// renderTags prints tags: one value per line, key repeated for multi-valued fields.
func renderTags(w io.Writer, ts tag.TagSet, notes tagNotes) {
	if ts.Len() == 0 {
		fmt.Fprintln(w, "  tags:    (none)")
		return
	}
	// Header counts distinct keys; conflict count includes extra "(conflict)" rows below.
	n := ts.Len()
	width, conflicts := 0, 0
	for _, k := range ts.Keys() {
		if len(k) > width {
			width = len(k)
		}
		if !k.SingleValuedMulti(ts.ValueCount(k)) {
			continue
		}
		vals, _ := ts.Get(k)
		if _, conflict := dupOrConflict(k, vals, notes.lyrics); conflict {
			conflicts++
		}
	}
	if width > keyColumn {
		width = keyColumn
	}
	fmt.Fprintf(w, "  tags (%s", pluralUnit(n, "key"))
	if conflicts > 0 {
		fmt.Fprintf(w, ", %d in conflict", conflicts)
	}
	fmt.Fprintln(w, "):")
	valueCol := 4 + width + 2
	for k, vals := range ts.All() {
		// Defensive sanitize: hostile keys could forge tag lines (SanitizeLine for single-line keys).
		ks := tag.SanitizeLine(tag.ElideKey(k))
		if len(vals) == 0 {
			fmt.Fprintf(w, "    %-*s  (present, no value)\n", width, ks)
			continue
		}
		marker, _ := dupOrConflict(k, vals, notes.lyrics)
		for i, v := range vals {
			suffix := marker
			if q := notes.suffixes[k]; i < len(q) {
				suffix = q[i] + marker
			}
			fmt.Fprintf(w, "    %-*s  ", width, ks)
			if v == "" {
				fmt.Fprintln(w, "(empty value)"+suffix)
				continue
			}
			// Elide huge values for terminal output; JSON keeps full bytes (shared tag.ElideValue).
			if proseKeys[k] {
				writeWrappedSuffix(w, valueCol, tag.ElideValue(v), suffix)
				continue
			}
			fmt.Fprintln(w, tag.SanitizeLine(tag.ElideValue(v))+suffix)
		}
	}
}

// proseKeys are multi-line text fields; other values print on one escaped line.
var proseKeys = map[tag.Key]bool{tag.Lyrics: true, tag.Comment: true, tag.Description: true, tag.LongDescription: true}

// writeWrapped prints a multi-line value with continuation lines indented to col.
func writeWrapped(w io.Writer, col int, value string) {
	writeWrappedSuffix(w, col, value, "")
}

// writeWrappedSuffix is writeWrapped with suffix on the first line only (fixed label, not sanitized).
func writeWrappedSuffix(w io.Writer, col int, value, suffix string) {
	indent := strings.Repeat(" ", col)
	lines := strings.Split(value, "\n")
	// Drop trailing empty element from a final newline; keep internal blank lines.
	if n := len(lines); n > 1 && lines[n-1] == "" {
		lines = lines[:n-1]
	}
	for i, line := range lines {
		line = tag.SanitizeText(strings.TrimSuffix(line, "\r"))
		if i == 0 {
			line += suffix
		} else {
			fmt.Fprint(w, indent)
		}
		fmt.Fprintln(w, line)
	}
}

// pictureRow formats type, MIME, dimensions, and size on one line (shared by dump and plan).
func pictureRow(p wl.Picture) string {
	dim := "--"
	if p.Width > 0 && p.Height > 0 {
		dim = fmt.Sprintf("%dx%d", p.Width, p.Height)
	}
	// Depth/colors append to size column; colors only for indexed images.
	size := wl.HumanBytes(int64(len(p.Data)))
	if p.Depth > 0 {
		if p.Colors > 0 {
			size = fmt.Sprintf("%s (%d-bit, %d colors)", size, p.Depth, p.Colors)
		} else {
			size = fmt.Sprintf("%s (%d-bit)", size, p.Depth)
		}
	}
	return fmt.Sprintf("%-12s %-22s %-9s %s", tag.SanitizeLine(p.Type.String()), tag.SanitizeLine(p.MIME), dim, size)
}

// renderPictures lists pictures 1-based. The file's own are numbered as --remove-picture and
// doc.Pictures count them; a legacy container's, which neither reaches, from 1 again under it.
func renderPictures(w io.Writer, pics []wl.Picture) {
	if len(pics) == 0 {
		return
	}
	fmt.Fprintf(w, "  pictures (%d):\n", len(pics))
	for i, p := range pics {
		fmt.Fprintf(w, "    %d. %s\n", i+1, pictureRow(p))
		if p.Description != "" {
			// %q escapes description; do not SanitizeLine (would double-escape).
			fmt.Fprintf(w, "       %q\n", tag.ElideValue(p.Description))
		}
	}
}

// renderChapters prints one line per navigation chapter with its start timestamp.
func renderChapters(w io.Writer, chs []wl.Chapter) {
	if len(chs) == 0 {
		return
	}
	fmt.Fprintf(w, "  chapters (%d):\n", len(chs))
	for _, c := range chs {
		title := tag.SanitizeLine(tag.ElideValue(c.Title))
		// JSON omits empty titles; text shows "(untitled)".
		if title == "" {
			title = "(untitled)"
		}
		fmt.Fprintf(w, "    %s  %s%s\n", wl.FormatChapterTime(c.Start), title, chapterAnnotations(c))
	}
}

// chapterAnnotations adds [lang: …], (hidden), and (disabled) suffixes; "" for the common case.
func chapterAnnotations(c wl.Chapter) string {
	var b strings.Builder
	if lang := cmp.Or(c.Language, c.LanguageIETF); lang != "" {
		fmt.Fprintf(&b, " [lang: %s]", core.WarnSnippet(lang))
	}
	if c.Hidden {
		b.WriteString(" (hidden)")
	}
	if c.Disabled {
		b.WriteString(" (disabled)")
	}
	return b.String()
}

// renderSyncedLyrics prints synced lyric sets; timestamps match chapter format.
func renderSyncedLyrics(w io.Writer, sets []wl.SyncedLyrics) {
	if len(sets) == 0 {
		return
	}
	// Header names both set count and line count (bare N would read as lines).
	lines := 0
	for _, sl := range sets {
		lines += len(sl.Lines)
	}
	fmt.Fprintf(w, "  synced lyrics (%s, %s):\n", pluralUnit(len(sets), "set"), pluralUnit(lines, "line"))
	for i, sl := range sets {
		if h := syncedLyricsHeader(sl, i, len(sets)); h != "" {
			fmt.Fprintf(w, "    %s\n", h)
		}
		for _, ln := range sl.Lines {
			fmt.Fprintf(w, "      %s  %s\n", wl.FormatChapterTime(ln.Time), syncedLineText(ln.Text))
		}
	}
}

// pluralUnit formats "1 key" vs "5 keys" for dump headers that name their unit.
func pluralUnit(n int, unit string) string {
	if n == 1 {
		return fmt.Sprintf("1 %s", unit)
	}
	return fmt.Sprintf("%d %ss", n, unit)
}

// syncedLyricsHeader renders [lang/desc] and optional "set N"; "" for a single unlabeled set.
func syncedLyricsHeader(sl wl.SyncedLyrics, idx, total int) string {
	var notes []string
	if sl.Language != "" {
		notes = append(notes, "lang: "+core.WarnSnippet(sl.Language))
	}
	if sl.Description != "" {
		notes = append(notes, "desc: "+tag.SanitizeLine(tag.ElideValue(sl.Description)))
	}
	if len(notes) == 0 && total <= 1 {
		return ""
	}
	label := ""
	if total > 1 {
		label = fmt.Sprintf("set %d", idx+1)
	}
	if len(notes) == 0 {
		return label
	}
	joined := "[" + strings.Join(notes, ", ") + "]"
	if label != "" {
		return label + " " + joined
	}
	return joined
}

// syncedLineText renders lyric text; empty becomes "(blank)".
func syncedLineText(s string) string {
	if t := tag.SanitizeLine(tag.ElideValue(s)); t != "" {
		return t
	}
	return "(blank)"
}

// renderWarnings prints the parse warnings (already "[code] message" formatted).
func renderWarnings(w io.Writer, ws []wl.Warning) {
	if len(ws) == 0 {
		return
	}
	fmt.Fprintf(w, "  warnings (%d):\n", len(ws))
	for _, x := range ws {
		fmt.Fprintf(w, "    %s\n", x.String())
	}
}

// renderNative prints the native block summary, the per-source view and what each legacy container
// holds beside its values.
func renderNative(w io.Writer, doc *wl.Document) {
	if nd := doc.Native(); nd != nil {
		if entries := nd.Describe(); len(entries) > 0 {
			fmt.Fprintf(w, "  native blocks (%d):\n", len(entries))
			for _, e := range entries {
				note := ""
				if e.Note != "" {
					note = "  - " + core.WarnSnippet(e.Note)
				}
				fmt.Fprintf(w, "    %-18s %8s%s\n", core.WarnSnippet(e.Kind), nativeSize(e), note)
			}
		}
	}
	if fams := doc.Families(); len(fams) > 0 {
		fmt.Fprintf(w, "  families (%d):\n", len(fams))
		fmt.Fprintln(w, "    (provenance of tag values across containers)")
		for _, f := range fams {
			flag := ""
			switch {
			case f.Targeted:
				flag = "  (" + f.Scope.String() + "'s, not the file's)"
			case !f.Selected:
				flag = "  (conflict)"
			}
			fmt.Fprintf(w, "    %-20s %-8s %s%s\n", tag.SanitizeLine(tag.ElideKey(f.Key)), f.Family, tag.ElideValues(f.Values, ", "), flag)
		}
	}
	if legacy := doc.LegacyContent(); len(legacy) > 0 {
		fmt.Fprintf(w, "  legacy content (%s):\n", pluralUnit(len(legacy), "container"))
		for _, l := range legacy {
			fmt.Fprintf(w, "    %s:\n", l.Family)
			// The renderers of the file's own content, indented under the container.
			var b strings.Builder
			renderPictures(&b, l.Pictures)
			renderChapters(&b, l.Chapters)
			renderSyncedLyrics(&b, l.SyncedLyrics)
			renderTextItems(&b, "comments", l.Comments)
			renderTextItems(&b, "lyrics", l.Lyrics)
			for line := range strings.Lines(b.String()) {
				fmt.Fprint(w, "    "+line)
			}
		}
	}
}

// renderTextItems lists comment or lyrics items under heading, each text as the tag listing shows
// the value, its qualifiers after it.
func renderTextItems[T ~struct{ Text, Description, Language string }](w io.Writer, heading string, items []T) {
	if len(items) == 0 {
		return
	}
	fmt.Fprintf(w, "  %s (%d):\n", heading, len(items))
	for _, it := range core.TextItemsAs[core.TextItem](items) {
		suffix := textItemSuffix(it)
		fmt.Fprint(w, "    ")
		if it.Text == "" {
			fmt.Fprintln(w, "(empty value)"+suffix)
			continue
		}
		writeWrappedSuffix(w, 4, tag.ElideValue(it.Text), suffix)
	}
}

// nativeSize formats size as "N unit", bytes, blank, or "0 B" for empty PADDING.
func nativeSize(e wl.NativeEntry) string {
	switch {
	case e.Unit != "":
		return fmt.Sprintf("%d %s", e.Size, tag.SanitizeLine(e.Unit))
	case e.Size > 0:
		return wl.HumanBytes(int64(e.Size))
	case e.Kind == "PADDING":
		return "0 B"
	default:
		return ""
	}
}

// renderNoChanges prints the preview of a plan that writes nothing: the headline, then the
// warnings it still carries.
func renderNoChanges(w io.Writer, path, headline string, warnings []wl.Warning) {
	fmt.Fprintf(w, "%s: %s\n", displayName(path), headline)
	for _, x := range warnings {
		fmt.Fprintf(w, "  warning: %s\n", x.String())
	}
}

// renderReport prints a write plan. addedPics detail picture adds under the count change.
func renderReport(w io.Writer, path string, plan *wl.Plan, addedPics []wl.Picture) {
	r := plan.Report()
	name := displayName(path)
	if plan.IsNoOp() {
		// No-op may still warn (e.g. value dropped); headline matches Plan.String via HasDiscardWarning.
		renderNoChanges(w, path, wl.NoChangesLine(wl.HasDiscardWarning(r.Warnings)), r.Warnings)
		return
	}
	fmt.Fprintf(w, "%s: plan\n", name)
	renderChanges(w, plan.Changes(), addedPics)
	// Separate "operations:" heading so "-" removals above are not confused with operation lines.
	fmt.Fprintln(w, "  operations:")
	if len(r.Operations) == 0 {
		fmt.Fprintln(w, "    rewrite metadata")
	}
	for _, op := range r.Operations {
		fmt.Fprintf(w, "    %s\n", op)
	}
	fmt.Fprintf(w, "  size:    %s -> %s\n", wl.HumanBytes(r.BytesBefore), wl.HumanBytes(r.BytesAfter))
	// The flags are named, and an absence stated, only where padding is the caller's to size; an
	// Opus comment header or a WAV or AIFF ID3 chunk has what the file gives it.
	switch controllable := wl.CapabilitiesFor(r.Format).Padding != wl.AccessNone; {
	case r.PaddingAfter > 0 && controllable:
		fmt.Fprintf(w, "  padding: %s  (--padding N / --no-padding to change)\n", wl.HumanBytes(r.PaddingAfter))
	case r.PaddingAfter > 0:
		fmt.Fprintf(w, "  padding: %s (not adjustable)\n", wl.HumanBytes(r.PaddingAfter))
	case controllable:
		fmt.Fprintln(w, "  padding: none")
	}
	for _, x := range r.Warnings {
		fmt.Fprintf(w, "  warning: %s\n", x.String())
	}
}

// Lowercase pseudo-keys for set-count changes (see countChange in plan.go); avoid canonical key collision.
const (
	picturesCountKey     = "pictures"
	chaptersCountKey     = "chapters"
	syncedLyricsCountKey = "synced lyrics"
)

// isCountChange is true for synthetic set-count keys (JSON emits integer Count, not Old/New strings).
func isCountChange(k tag.Key) bool {
	return k == picturesCountKey || k == chaptersCountKey || k == syncedLyricsCountKey
}

// renderChanges prints field diffs; lists addedPics under picture count changes.
func renderChanges(w io.Writer, changes []tag.Change, addedPics []wl.Picture) {
	if len(changes) == 0 {
		return
	}
	fmt.Fprintln(w, "  changes:")
	for _, c := range changes {
		renderChangeLine(w, "    ", c)
		if c.Key == picturesCountKey && (c.Kind == tag.ChangeAdded || c.Kind == tag.ChangeChanged) {
			for _, p := range addedPics {
				fmt.Fprintf(w, "      + %s\n", pictureRow(p))
				if p.Description != "" {
					fmt.Fprintf(w, "          %q\n", tag.ElideValue(p.Description))
				}
			}
		}
	}
}

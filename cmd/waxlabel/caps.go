package main

import (
	"context"
	"fmt"
	"io"
	"strings"

	wl "github.com/colespringer/waxlabel"
	"github.com/colespringer/waxlabel/tag"
	"github.com/spf13/cobra"
)

// newCapsCmd builds the "caps" command: report editable metadata and fidelity.
// File mode uses Document.Capabilities; --format uses wl.CapabilitiesFor.
func newCapsCmd() *cobra.Command {
	var format string
	cmd := &cobra.Command{
		Use:   "caps (<file>... | --format <name>)",
		Short: "Show which metadata a format can edit, and how",
		Example: "  waxlabel caps song.flac\n" +
			"  waxlabel caps --format mp3",
		Long: "Report what metadata each format can store and edit: the read/write level,\n" +
			"native representation, and fidelity for fields, pictures, and chapters, plus\n" +
			"every editable key with its cardinality (single- or multi-valued) and meaning.\n" +
			"For the format-independent key vocabulary on its own, see the keys command.\n\n" +
			"Pass files to describe them (a single \"-\" reads from standard input), or\n" +
			"--format <name> to describe a format with no file: an extension (flac, m4a) or\n" +
			"any format or container name this command prints (\"Ogg Vorbis\", rf64).",
		Args: cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if format != "" {
				if len(args) > 0 {
					return usagef("caps --format takes no file arguments")
				}
				f, opts, container, err := parseFormat(format)
				if err != nil {
					return usagef("%s", err)
				}
				return runCapsFormat(cmd, f, container, opts...)
			}
			if len(args) == 0 {
				// CommandPath + wantsHint: same usage hint as other commands.
				return &usageError{msg: "caps requires a file argument or --format", cmd: cmd.CommandPath(), wantsHint: true}
			}
			return runCapsFiles(cmd, args)
		},
	}
	cmd.Flags().StringVar(&format, "format", "", "describe a format with no file, by extension or by a name caps prints (e.g. flac, m4a, \"Ogg Vorbis\", rf64)")
	return markListCommand(cmd)
}

// runCapsFormat renders format capabilities (no file). opts narrow variant (e.g. WebM).
func runCapsFormat(cmd *cobra.Command, f wl.Format, container string, opts ...wl.WriteOption) error {
	jc := buildCaps("", container, wl.CapabilitiesFor(f, opts...))
	if jsonMode(cmd) {
		return writeJSON(cmd.OutOrStdout(), jc)
	}
	renderCaps(cmd.OutOrStdout(), jc)
	return nil
}

// runCapsFiles: per-file capabilities via perFile harness.
func runCapsFiles(cmd *cobra.Command, args []string) error {
	// Empty operand: usage error before parse (avoids exit 4 outranking not-found).
	// caps has no expandPaths, so check here.
	if err := checkEmptyOperands(args...); err != nil {
		return err
	}
	realOf, cleanup, stdinErr, err := readInputs(cmd.Context(), cmd.InOrStdin(), maxSizeFlag(cmd), args)
	if err != nil {
		return err
	}
	defer cleanup()
	// No-audio still has readable capabilities; caps exits 0 (unlike hash/write/lint).
	return perFile(cmd, args,
		guardPathErrors(operandErrors(true, stdinErr, args...), func(ctx context.Context, path string) (jsonCaps, error) {
			doc, err := parseInput(ctx, realOf(path), path)
			if err != nil {
				return jsonCaps{}, err
			}
			// WebM/Matroska distinction is container subtype only (same as copy.go).
			return buildCaps(path, doc.Properties().Container, doc.Capabilities()), nil
		}),
		func(_ string, jc jsonCaps) any { return jc },
		func(w io.Writer, _ string, jc jsonCaps) { renderCaps(w, jc) },
		false,
	)
}

// jsonCaps: machine capability report. Error matches jsonErrorEntry.
// Fields: generic field capability; Keys: per-key cardinality (avoids repeating uniform caps).
type jsonCaps struct {
	SchemaVersion int          `json:"schemaVersion"`
	File          string       `json:"file,omitempty"`
	Error         *jsonErrBody `json:"error,omitempty"`
	Format        string       `json:"format,omitempty"`
	// Subformat: container subtype ("WebM", "AIFC"). Format: codec family.
	// Same subtype signal dump exposes via properties.container.
	Subformat string `json:"subformat,omitempty"`
	ReadOnly  bool   `json:"readOnly,omitempty"`
	// ReadOnlyReason: why this file cannot be written, of a format that can be.
	ReadOnlyReason string `json:"readOnlyReason,omitempty"`
	// StripOnlyReason: why a write that keeps the file's legacy containers is refused, where one
	// with --legacy strip is written.
	StripOnlyReason string `json:"stripOnlyReason,omitempty"`
	// TagsReadOnlyReason: why a write that changes the file's tags is refused, where one that changes
	// only its output gain, or a --legacy strip that changes nothing else, is written.
	TagsReadOnlyReason string `json:"tagsReadOnlyReason,omitempty"`
	// OutputGainReason: why OutputGain is "none" for this file, of a format that stores a gain.
	OutputGainReason string      `json:"outputGainReason,omitempty"`
	Fields           *jsonCapDim `json:"fields,omitempty"`
	Pictures         *jsonCapDim `json:"pictures,omitempty"`
	Chapters         *jsonCapDim `json:"chapters,omitempty"`
	SyncedLyrics     *jsonCapDim `json:"syncedLyrics,omitempty"`
	// Qualifiers: which of "description" and "language" a COMMENT or LYRICS value keeps.
	Qualifiers []string `json:"qualifiers"`
	// Padding: "none", "partial" (an edit that fits reuses the existing region), or "full".
	Padding string `json:"padding,omitempty"`
	// OutputGain: "full" for Ogg Opus but a file whose OpusHead holds no gain (OutputGainReason),
	// "none" elsewhere.
	OutputGain string       `json:"outputGain,omitempty"`
	Keys       []jsonCapKey `json:"keys"`

	// humanFormat: human "format:" label (WebM/Matroska or bare Format). Unexported;
	// JSON format stays codec family. Use Subformat for exact subtype.
	humanFormat string
}

// jsonCapDim is one dimension's (fields/pictures/chapters) support.
type jsonCapDim struct {
	Read           string   `json:"read"`
	Write          string   `json:"write"`
	Representation string   `json:"representation,omitempty"`
	Fidelity       string   `json:"fidelity,omitempty"`
	Constraints    []string `json:"constraints,omitempty"`
	MaxItems       int      `json:"maxItems,omitempty"`
}

// jsonCapKey is one canonical key's editable detail.
type jsonCapKey struct {
	Key         string `json:"key"`
	Description string `json:"description,omitempty"`
	Cardinality string `json:"cardinality"` // "single" or "multi"
}

// buildCaps projects Capabilities to JSON. Lists writable keys only (see keys command).
// container: subtype for human format label.
func buildCaps(file, container string, caps wl.Capabilities) jsonCaps {
	format := caps.Format.String()
	jc := jsonCaps{
		SchemaVersion: schemaVersion,
		File:          jsonFileName(file),
		Format:        format,
		Subformat:     subformatOf(container, format),
		humanFormat:   transferFormatLabel(caps.Format, container),
		ReadOnly:      caps.ReadOnly,
		Fields:        capDim(caps.GenericField),
		Pictures:      capDim(caps.Pictures),
		Chapters:      capDim(caps.Chapters),
		SyncedLyrics:  capDim(caps.SyncedLyrics),
		Qualifiers:    nonNil(caps.Field(tag.Comment).TextLoss.Kept()),
		Padding:       caps.Padding.String(),
		OutputGain:    caps.OutputGain.String(),
		// Non-nil keys so read-only JSON emits "keys": [].
		Keys: []jsonCapKey{},
	}
	if err := caps.OutputGainReason(); err != nil {
		jc.OutputGainReason = perFileReason(err)
	}
	// Read-only: skip key loop (per-field levels still describe format; empty keys[]).
	if jc.ReadOnly {
		if err := caps.ReadOnlyReason(); err != nil && caps.Format.Writable() {
			jc.ReadOnlyReason = perFileReason(err)
		}
		return jc
	}
	if err := caps.StripOnlyReason(); err != nil {
		jc.StripOnlyReason = perFileReason(err)
	}
	// Tags read-only: no key is editable, though the output gain or a legacy strip is written.
	if err := caps.TagsReadOnlyReason(); err != nil {
		jc.TagsReadOnlyReason = perFileReason(err)
		return jc
	}
	for _, k := range tag.KnownKeys() {
		fc := caps.Field(k)
		if fc.Write < wl.AccessPartial {
			continue // skip non-writable keys
		}
		jc.Keys = append(jc.Keys, jsonCapKey{
			Key:         string(k),
			Description: k.Description(),
			Cardinality: cardinalityOf(k, fc),
		})
	}
	return jc
}

// capDim projects one capability dimension into its JSON form.
func capDim(c wl.Capability) *jsonCapDim {
	return &jsonCapDim{
		Read:           c.Read.String(),
		Write:          c.Write.String(),
		Representation: c.Representation,
		Fidelity:       c.Fidelity,
		Constraints:    c.Constraints,
		MaxItems:       c.MaxItems,
	}
}

// cardinalityOf: "single" or "multi". Key.Multivalued unless MaxValues == 1.
func cardinalityOf(key tag.Key, c wl.Capability) string {
	if !key.Multivalued() || c.MaxValues == 1 {
		return "single"
	}
	return "multi"
}

// renderCaps writes the human-readable capability report.
func renderCaps(w io.Writer, jc jsonCaps) {
	if jc.File != "" {
		fmt.Fprintln(w, displayName(jc.File))
	}
	// humanFormat distinguishes WebM/Matroska; fall back to jc.Format.
	format := jc.humanFormat
	if format == "" {
		format = jc.Format
	}
	fmt.Fprintf(w, "  %-*s %s\n", capLabelWidth, "format:", format)
	if jc.ReadOnly {
		// Per-file read-only (e.g. fragmented MP4): clarify dimension rows describe format.
		switch {
		case jc.ReadOnlyReason != "":
			fmt.Fprintf(w, "  (read-only: %s; the levels below describe the format)\n", tag.SanitizeLine(jc.ReadOnlyReason))
		case jc.File != "":
			fmt.Fprintln(w, "  (read-only: this file cannot be written; the levels below describe the format)")
		default:
			fmt.Fprintln(w, "  (read-only: this format cannot be written)")
		}
	}
	if jc.StripOnlyReason != "" {
		fmt.Fprintf(w, "  (written only with --legacy strip: %s)\n", tag.SanitizeLine(jc.StripOnlyReason))
	}
	if jc.TagsReadOnlyReason != "" {
		fmt.Fprintf(w, "  (tags read-only: %s; the levels below describe the format)\n", tag.SanitizeLine(jc.TagsReadOnlyReason))
	}
	if jc.OutputGainReason != "" {
		fmt.Fprintf(w, "  (output gain not written: %s)\n", tag.SanitizeLine(jc.OutputGainReason))
	}
	renderCapDim(w, "fields", jc.Fields)
	renderCapDim(w, "pictures", jc.Pictures)
	renderCapDim(w, "chapters", jc.Chapters)
	renderCapDim(w, "synced lyrics", jc.SyncedLyrics)
	qualifiers := "none"
	if len(jc.Qualifiers) > 0 {
		qualifiers = strings.Join(jc.Qualifiers, ", ") + " (COMMENT and LYRICS)"
	}
	fmt.Fprintf(w, "  %-*s %s\n", capLabelWidth, "qualifiers:", qualifiers)
	// Padding/output gain are scalar levels, not read/write dimensions.
	if jc.Padding != "" {
		fmt.Fprintf(w, "  %-*s %s\n", capLabelWidth, "padding:", jc.Padding)
	}
	if jc.OutputGain != "" {
		fmt.Fprintf(w, "  %-*s %s\n", capLabelWidth, "output gain:", jc.OutputGain)
	}

	fmt.Fprintf(w, "  editable keys (%d):\n", len(jc.Keys))
	rows := make([]keyRow, len(jc.Keys))
	for i, k := range jc.Keys {
		rows[i] = keyRow{key: k.Key, cardinality: k.Cardinality, description: k.Description}
	}
	renderKeyTable(w, "    ", rows)
}

// capLabelWidth fits the longest label ("synced lyrics:").
const capLabelWidth = 14

// renderCapDim writes one dimension line plus optional constraints.
func renderCapDim(w io.Writer, label string, d *jsonCapDim) {
	if d == nil {
		return
	}
	parts := []string{fmt.Sprintf("read %s, write %s", d.Read, d.Write)}
	if d.Representation != "" {
		parts = append(parts, d.Representation)
	}
	if d.Fidelity != "" {
		parts = append(parts, d.Fidelity)
	}
	line := strings.Join(parts, " · ")
	if d.MaxItems > 0 {
		line += fmt.Sprintf(" [max %d]", d.MaxItems)
	}
	fmt.Fprintf(w, "  %-*s %s\n", capLabelWidth, label+":", line)
	if len(d.Constraints) > 0 {
		// 12 spaces: align constraints under value column.
		fmt.Fprintf(w, "            constraints: %s\n", strings.Join(d.Constraints, "; "))
	}
}

// parseFormat resolves a format name to Format, write opts, and container label. It takes an
// extension, any name the tool prints for a format or a container, and the aliases below,
// ignoring case, spaces and punctuation ("AAC (ADTS)", "Monkey's Audio", ".flac").
// Ambiguous extensions (e.g. .oga) error with alternatives.
func parseFormat(s string) (f wl.Format, opts []wl.WriteOption, container string, err error) {
	norm := foldFormatName(s)
	switch norm {
	case "ogg", "vorbis":
		// "ogg" means Vorbis despite shared .ogg extension.
		return wl.FormatOggVorbis, nil, "", nil
	case "opus":
		return wl.FormatOggOpus, nil, "", nil
	case "webm":
		// WebM is Matroska subset (WithWebMSubset). Container label "WebM"; JSON format stays Matroska.
		return wl.FormatMatroska, []wl.WriteOption{wl.WithWebMSubset()}, "WebM", nil
	case "rf64", "bw64":
		return wl.FormatWAV, nil, strings.ToUpper(norm), nil
	case "aifc", "aiffc":
		return wl.FormatAIFF, nil, "AIFC", nil
	}
	var hits []wl.Format
	for _, cand := range wl.Formats() {
		// The printed name: "Ogg FLAC" is oggflac, which no extension is.
		if foldFormatName(cand.String()) == norm {
			return cand, nil, soleContainer(cand), nil
		}
		for _, ext := range wl.ExtensionsFor(cand) {
			if strings.TrimPrefix(ext, ".") == norm {
				hits = append(hits, cand)
				break
			}
		}
	}
	switch len(hits) {
	case 1:
		return hits[0], nil, soleContainer(hits[0]), nil
	case 0:
		return wl.FormatUnknown, nil, "", fmt.Errorf("unknown format %q; try one of: %s", s, formatHint())
	}
	names := make([]string, len(hits))
	for i, h := range hits {
		names[i] = h.String()
	}
	return wl.FormatUnknown, nil, "", fmt.Errorf("%q names more than one format (%s); name the one you mean",
		s, strings.Join(names, ", "))
}

// soleContainer is the container label every file of f reports beside the format's name.
func soleContainer(f wl.Format) string {
	if f == wl.FormatWMA {
		return "ASF"
	}
	return ""
}

// foldFormatName lowercases a format name and keeps its letters and digits.
func foldFormatName(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, strings.ToLower(s))
}

// formatHint lists representative format names for the unknown-format error.
func formatHint() string {
	return "flac, mp3, mp4 (m4a), wav, aiff, aac, ogg (vorbis), opus, oggflac, matroska (mka), webm, wv, ape, mpc, wma"
}

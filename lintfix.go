package waxlabel

import (
	"github.com/colespringer/waxlabel/internal/core"
	"github.com/colespringer/waxlabel/tag"
)

// LintFix is the safe remediation from lint findings: tag patch and write
// options that clear what can be cleared without data loss. Only the encoder
// stamp and provably-redundant legacy containers are touched.
type LintFix struct {
	Patch   tag.TagPatch
	Options []WriteOption
}

// PlanLintFix maps lint findings to safe remediation:
//
//   - inherited-encoder: remove transcoder-stamp values from ENCODER
//     ([tag.Encoder]), keeping its other values and any name another store of
//     the format's own holds, and clearing only when no such value is left;
//     neutralize vendor string / WAV ISFT and drop a Matroska stamp the tags
//     read past (a -c copy's muxer stamp beside the track's encoder) via
//     [WithStripEncoderStamp].
//   - stray-leading-id3 / trailing-id3v1 / legacy-ape: strip legacy containers
//     ([WithLegacyPolicy] [LegacyStrip]) only when fully redundant with the
//     canonical set: a key, a value under a shared key, or opaque content that
//     only a legacy container holds keeps it, as does a codec that refuses the
//     strip. Ahead of a WAV, AIFF, Matroska or MP4 the stray tag goes alone: a
//     WAV's LIST/INFO and an AIFF's text chunks stay as they are. An explicit
//     [LegacyStrip] strips whatever values they alone hold, with a warning; this
//     plan never triggers it.
//
// The fix is planned for a file that refuses every write too, so that preparing
// it reports the refusal; [Finding.Fixable] is false there. On a file only a
// legacy strip is written to (Capabilities.StripOnlyReason), or whose tags are
// read-only (Capabilities.TagsReadOnlyReason), it is what a plan of the file
// takes, the strip alone where the rest would be refused.
//
// No other findings are acted on. Derived from the parsed document only.
func (d *Document) PlanLintFix() LintFix {
	if d.zero() {
		return LintFix{}
	}
	return d.lintFixOf(d.fixFor(d.findings()))
}

// lintFixOf is the patch and options that apply fix.
func (d *Document) lintFixOf(fix safeFix) LintFix {
	var out LintFix
	if fix.encoder {
		// Keep clean ENCODER values; clear when all are stamps.
		switch {
		case !fix.stamped:
		case len(fix.left) == 0:
			out.Patch.Clear(tag.Encoder)
		default:
			out.Patch.Set(tag.Encoder, fix.left...)
		}
		out.Options = append(out.Options, WithStripEncoderStamp())
	}
	if fix.stripLegacy {
		out.Options = append(out.Options, WithLegacyPolicy(LegacyStrip), withLeadingStripOnly())
	}
	return out
}

// withLeadingStripOnly narrows the strip of a container that owns no ID3v2 tag at its start to the
// stray tag ahead of it ([core.WriteOptions.LeadingStripOnly]): a WAV's LIST/INFO and an AIFF's
// text chunks, which a strip asked for by hand moves into an ID3 chunk, stay as they are.
func withLeadingStripOnly() WriteOption {
	return func(o *core.WriteOptions) { o.LeadingStripOnly = true }
}

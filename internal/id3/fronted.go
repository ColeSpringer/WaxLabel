package id3

import (
	"cmp"
	"context"
	"fmt"
	"slices"

	"github.com/colespringer/waxlabel/internal/bits"
	"github.com/colespringer/waxlabel/internal/core"
	"github.com/colespringer/waxlabel/waxerr"
)

// StrayAhead is a stray leading ID3v2 tag ahead of a container that owns none at its start (WAV,
// AIFF, Matroska, MP4, ASF), as [ReadFronted] reads it. The container reads as the file it was
// before the tag was put ahead of it: its own offsets count from At ([core.SourceAt]).
type StrayAhead struct {
	Stray Stray
	// At is where the container starts, past the tag and any chained behind it.
	At int64
	// Read is what reading the tag could not take.
	Read StrayRead
}

// Entries lists the tag for a native view, ahead of the container's own entries ([Stray.Entries]).
func (f StrayAhead) Entries() []core.NativeEntry { return f.Stray.Entries(f.Read, f.At) }

// Clone returns f with a copy of the tag of its own.
func (f StrayAhead) Clone() StrayAhead {
	f.Stray = f.Stray.Clone()
	return f
}

// Refusals is [Stray.Refusals] for the file f is read from, copyRefusal being why its codec refuses
// a write that copies the container whole ([FrontedDoc.CopyRefusal]). A legacy strip under opts
// drops the tag, so it is no write the tag refuses: stripOnly is nil there.
func (f StrayAhead) Refusals(copyRefusal error, opts core.WriteOptions) (readOnly, stripOnly error) {
	readOnly, stripOnly = f.Stray.Refusals(copyRefusal)
	if opts.Legacy == core.LegacyStrip {
		stripOnly = nil
	}
	return readOnly, stripOnly
}

// FrontedDoc is the native document of a container a stray leading ID3v2 tag may precede.
type FrontedDoc interface {
	core.NativeDoc
	// StrayAhead is where the document keeps the tag ahead of it, the zero StrayAhead for none.
	StrayAhead() *StrayAhead
	// CopyRefusal is why the codec refuses a write that copies the container as the file holds it,
	// as a legacy strip that changes nothing else writes it, nil where it writes one.
	CopyRefusal() error
}

// ReadFronted parses src, a c container a stray leading ID3v2 tag may precede, whose native
// document is a [FrontedDoc]: the tag as [ReadFrontStray] reads it, stream naming the container in
// its warning, then the container with parse, over a source of its own from where it starts. Behind
// a tag, the container's audio is placed in src, the tag's legacy view joins its families, its
// content first in Legacy, the tag's warning opens the warnings, what note says of the container
// parsed behind its message (nil for nothing), and the identity is src's.
func ReadFronted(ctx context.Context, src core.ReaderAtSized, opts core.ParseOptions, c core.Codec, stream string,
	note func(*core.Media) string, parse func(context.Context, core.ReaderAtSized, core.ParseOptions) (*core.Media, error)) (*core.Media, error) {
	maxElements := opts.Limits.MaxElements
	stray, at, ws, err := ReadFrontStray(src, src.Size(), opts.Limits.MaxAllocBytes, maxElements, c, stream, opts.Leading, nil)
	if err != nil {
		return nil, err
	}
	if len(stray.Raw) == 0 {
		return parse(ctx, src, opts)
	}
	inner := opts
	inner.Leading = nil
	m, err := parse(ctx, core.SourceAt(src, at), inner)
	if err != nil {
		return nil, err
	}
	d, ok := m.Native.(FrontedDoc)
	if !ok {
		return nil, fmt.Errorf("%w: the %s native document keeps no leading tag", waxerr.ErrInvalidData, stream)
	}
	lead := LegacyV2Families(m.Tags, stray, maxElements)
	*d.StrayAhead() = StrayAhead{Stray: stray, At: at, Read: lead.Read}
	shiftEssence(m, at)
	m.Families = append(m.Families, lead.Families...)
	m.Legacy = slices.Concat(lead.Content, m.Legacy)
	// Tags chained behind the first are content no strip can prove redundant.
	behind := at > int64(len(stray.Raw))
	m.LegacyOpaqueContent = m.LegacyOpaqueContent || lead.Opaque || behind
	m.LegacyUncarried = m.LegacyUncarried || lead.Uncarried || behind
	if w, ok := stray.Warning(d.CopyRefusal()); ok {
		if note != nil {
			w.Message += note(m)
		}
		ws = slices.Insert(ws, 0, w)
	}
	m.Warnings = slices.Concat(ws, lead.Warnings, m.Warnings)
	if err := core.SetIdentity(src, m); err != nil {
		return nil, err
	}
	return m, nil
}

// PlanFronted plans the write of edited, a container [ReadFronted] read: plan plans the container
// as it reads over a source of its own, base and edited placed there, under the policy its own
// legacy stores take ([core.WriteOptions.ContainerLegacy]). Behind a tag the plan is moved into the
// file: a legacy strip drops the tag and any chained behind it, else they are written ahead of the
// container as [Stray.Head] writes them, unless the tag refuses that ([StrayAhead.Refusals]). A
// plan that changes nothing stays a no-op, whatever the tag refuses, but under a strip, which
// writes the container as the file holds it unless the codec refuses that
// ([FrontedDoc.CopyRefusal]). The report gives the file's sizes, and the result's audio is placed
// in the output.
func PlanFronted(ctx context.Context, base, edited *core.Media, opts core.WriteOptions,
	plan func(context.Context, *core.Media, *core.Media, core.WriteOptions) (*core.WritePlan, error)) (*core.WritePlan, error) {
	inner := opts
	inner.Legacy, inner.LeadingStripOnly = opts.ContainerLegacy(), false
	d, ok := edited.Native.(FrontedDoc)
	if !ok || len(d.StrayAhead().Stray.Raw) == 0 {
		return plan(ctx, base, edited, inner)
	}
	f := *d.StrayAhead()
	strip := opts.Legacy == core.LegacyStrip
	p, err := plan(ctx, viewOf(base, f.At), viewOf(edited, f.At), inner)
	if err != nil {
		return nil, err
	}
	size := edited.Identity.Size
	if p.NoOp && !strip {
		p.Segments = []bits.Segment{bits.Copy(0, size)}
		p.Report.BytesBefore, p.Report.BytesAfter, p.Result = size, size, base
		return p, nil
	}
	readOnly, stripOnly := f.Refusals(d.CopyRefusal(), opts)
	if err := cmp.Or(readOnly, stripOnly); err != nil {
		return nil, err
	}
	if p.NoOp {
		if err := d.CopyRefusal(); err != nil {
			return nil, err
		}
		p.NoOp, p.Report.NoOp, p.Report.Operations = false, false, nil
	}
	var segs []bits.Segment
	if strip {
		p.Report.Operations = append(p.Report.Operations, core.LeadingStripOp(int64(len(f.Stray.Raw)), f.At))
	} else {
		segs = f.Stray.Head(f.At)
		p.Report.Operations = append(p.Report.Operations, "leading ID3v2 preservation")
		p.Report.Operations = append(p.Report.Operations, f.Stray.Operations()...)
	}
	head := bits.OutputLen(segs)
	for _, s := range p.Segments {
		if s.Literal == nil {
			s.Off += f.At
		}
		segs = append(segs, s)
	}
	p.Segments = segs
	p.Report.BytesBefore, p.Report.BytesAfter = size, bits.OutputLen(segs)
	if p.Result != nil {
		r := *p.Result
		shiftEssence(&r, head)
		p.Result = &r
	}
	return p, nil
}

// viewOf is m as the container reads over a source of its own that starts at at: its audio placed
// there, and its size.
func viewOf(m *core.Media, at int64) *core.Media {
	v := *m
	shiftEssence(&v, -at)
	v.Identity.Size -= at
	return &v
}

// shiftEssence moves m's audio by n bytes. No audio stays none, which a fingerprint takes for the
// whole file ([core.ReadFingerprint]).
func shiftEssence(m *core.Media, n int64) {
	if m.AudioStart <= 0 && m.AudioEnd <= 0 && len(m.AudioRanges) == 0 {
		return
	}
	m.AudioStart += n
	m.AudioEnd += n
	if len(m.AudioRanges) == 0 {
		return
	}
	ranges := make([][2]int64, len(m.AudioRanges))
	for i, r := range m.AudioRanges {
		ranges[i] = [2]int64{r[0] + n, r[1] + n}
	}
	m.AudioRanges = ranges
}

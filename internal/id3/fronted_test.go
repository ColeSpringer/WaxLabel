package id3

import (
	"context"
	"errors"
	"testing"

	"github.com/colespringer/waxlabel/internal/core"
	"github.com/colespringer/waxlabel/waxerr"
)

// frontedDoc is a container document behind a stray tag, its copy refused as copy says.
type frontedDoc struct {
	ahead StrayAhead
	copy  error
}

func (*frontedDoc) Format() core.Format          { return core.FormatWAV }
func (d *frontedDoc) Clone() core.NativeDoc      { c := *d; return &c }
func (*frontedDoc) Describe() []core.NativeEntry { return nil }
func (d *frontedDoc) StrayAhead() *StrayAhead    { return &d.ahead }
func (d *frontedDoc) CopyRefusal() error         { return d.copy }

// A strip of the tag ahead of a container whose codec refuses to copy it, as mid3v2 leaves one
// ahead of a WMA, is refused with the codec's refusal, though the container's own plan changes
// nothing.
func TestPlanFrontedStripRefusedWhereTheCopyIs(t *testing.T) {
	const at, size = 30, 100
	tag := make([]byte, at)
	copy(tag, "ID3\x04")
	m := &core.Media{AudioStart: 50, AudioEnd: size, Identity: core.Identity{Size: size},
		Native: &frontedDoc{ahead: StrayAhead{Stray: Stray{Raw: tag}, At: at}, copy: waxerr.ErrUnsupportedFormat}}
	noOp := func(_ context.Context, base, edited *core.Media, _ core.WriteOptions) (*core.WritePlan, error) {
		return core.NoOpPlan(core.WriteReport{}, edited.Identity.Size, base), nil
	}
	if _, err := PlanFronted(context.Background(), m, m, core.WriteOptions{Legacy: core.LegacyStrip}, noOp); !errors.Is(err, waxerr.ErrUnsupportedFormat) {
		t.Errorf("err = %v, want %v", err, waxerr.ErrUnsupportedFormat)
	}
}

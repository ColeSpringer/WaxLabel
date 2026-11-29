package wavpack

import (
	"context"
	"fmt"

	"github.com/colespringer/waxlabel/internal/ape"
	"github.com/colespringer/waxlabel/internal/core"
	"github.com/colespringer/waxlabel/internal/tail"
	"github.com/colespringer/waxlabel/waxerr"
)

// Plan rebuilds the trailing APEv2 while copying blocks verbatim; legacy strip drops the ID3
// containers and Lyrics3 blocks. Delegates to [tail.PlanTrailingWrite]; only the plan's result is
// built here.
func (Codec) Plan(ctx context.Context, base, edited *core.Media, opts core.WriteOptions) (*core.WritePlan, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	d, ok := edited.Native.(*doc)
	if !ok || d == nil {
		return nil, fmt.Errorf("wavpack: edited media has no WavPack native document")
	}
	if opts.Legacy == core.LegacyStrip && d.leadingID3 != nil && d.stripRefusal != "" {
		return nil, fmt.Errorf("%w: %s; refusing to strip", waxerr.ErrInvalidData, d.stripRefusal)
	}
	w := tail.TrailingWrite{Format: core.FormatWavPack, Trailer: d.trailer, Leading: d.leadingID3, StreamAt: d.streamAt}
	return tail.PlanTrailingWrite(w, base, edited, opts, func(tp tail.TrailerPlan, audioStart, audioEnd int64) *core.Media {
		return buildResult(edited, tp, audioStart, audioEnd)
	})
}

// buildResult builds the plan's result, re-projecting the written items. The output's essence is
// [audioStart, audioEnd): the blocks, copied verbatim, and any junk it keeps.
func buildResult(edited *core.Media, tp tail.TrailerPlan, audioStart, audioEnd int64) *core.Media {
	proj := ape.Project(&ape.Tag{Items: tp.Items})
	m := &core.Media{
		Format:     core.FormatWavPack,
		Properties: edited.Properties.Clone(),
		Tags:       proj.Tags,
		Pictures:   proj.Pictures,
		AudioStart: audioStart,
		AudioEnd:   audioEnd,
	}
	core.SyncTextItems(m)
	return m
}

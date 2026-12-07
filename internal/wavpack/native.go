// Package wavpack implements WavPack (.wv) metadata for the public waxlabel
// package. The codec is internal.
//
// Layout: optional leading ID3v2, "wvpk" blocks, then the tail internal/tail reads: APE tags,
// Lyrics3 blocks, ID3v1 tags and junk. The APE tag nearest the end of the file (internal/ape) is
// authoritative; the ID3 containers and Lyrics3 blocks are preserved as legacy only. Blocks are
// copied verbatim; only the tags around them are rewritten.
//
// Correction files (.wvc) are out of scope; editing .wv leaves a companion .wvc
// valid because the blocks are unchanged.
//
// Reimplemented from the public WavPack block-format docs; reference code informed
// design only.
package wavpack

import (
	"fmt"

	"github.com/colespringer/waxlabel/internal/core"
	"github.com/colespringer/waxlabel/internal/id3"
	"github.com/colespringer/waxlabel/internal/tail"
	"github.com/colespringer/waxlabel/waxerr"
)

// doc is the native document: first-block config, optional leading ID3v2, the trailing tags.
// trailer.Start is the end of audio. Implements core.NativeDoc.
type doc struct {
	stray id3.Stray // stray ID3v2 before the first block, preserved
	// strayRead is what the parse could not take of the stray tag.
	strayRead id3.StrayRead
	streamAt  int64 // first block offset: past the stray tag and any leading bytes kept with it
	// stripRefusal is why a legacy strip, which drops the bytes ahead of streamAt, is refused
	// ([doc.refusal]); nil when it is not.
	stripRefusal error
	// overrun is how many bytes the first block states where they run past the end of the file, 0
	// for none ([tail.TrailingWrite]).
	overrun int64
	damaged damage // blocks of the stream whose marker or size is damaged

	trailer tail.Trailer

	header blockHeader // first block; properties and essence config
	track  core.AudioTrack
}

// TrailingWrite is what a rewrite of the file rewrites ([tail.PlanTrailingWrite]); its trailer holds
// the tag store ([tail.Capabilities]).
func (d *doc) TrailingWrite() tail.TrailingWrite {
	if d == nil {
		return tail.TrailingWrite{}
	}
	return tail.TrailingWrite{Format: core.FormatWavPack, Trailer: d.trailer, Leading: d.stray, StreamAt: d.streamAt,
		LeadingStripRefusal: d.leadingStripRefusal(), Overrun: d.overrun}
}

func (d *doc) Format() core.Format { return core.FormatWavPack }

// RefuseStrip is why a legacy strip is refused: it would leave the file opening with a damaged
// block or drop bytes that may hold the stream's first samples ([doc.refusal]), or read the tail
// otherwise ([tail.Layout.StripRefusal]).
func (d *doc) RefuseStrip() error {
	if err := d.leadingStripRefusal(); err != nil {
		return err
	}
	return d.trailer.StripRefusal()
}

// leadingStripRefusal is why a strip of the stray tag, which drops the bytes ahead of the stream, is
// refused ([doc.refusal]), nil where it is not.
func (d *doc) leadingStripRefusal() error {
	if d.stray.Raw == nil {
		return nil
	}
	return d.stripRefusal
}

// refusal is why a strip of the bytes ahead of the stream at streamAt, whose first block's marker is
// damaged where marker is false, is refused, nil where it is not: the file the strip writes opens
// with that block and is not recognized; or the stream starts past its first sample with bytes ahead
// of it, between where the frames and padding of the leading tags end, framesEnd
// ([id3.Stray.FramesEnd]), and the stream, that could hold a block, where the samples its index says
// lie ahead may be, in a block damaged past its header; or, the allocation limit keeping the tag
// that end lies in from being read, capped, the refusal of that read.
func (d *doc) refusal(marker bool, framesEnd int64, capped error) error {
	switch {
	case !marker:
		return fmt.Errorf("%w: the WavPack stream's first block, at offset %d, opens with a damaged marker, "+
			"so the file a strip of the leading ID3v2 tag writes, opening with that block, is not recognized as WavPack; refusing to strip",
			waxerr.ErrInvalidData, d.streamAt)
	case d.header.blockIndex == 0:
		return nil
	case capped != nil:
		return fmt.Errorf("%w; the WavPack stream starts at sample %d, so where that tag's frames end, and whether its samples "+
			"ahead of that lie in the bytes a strip of the tags would drop, is not known; refusing to strip under that limit", capped, d.header.blockIndex)
	case d.streamAt-framesEnd >= blockHeaderLen:
		return fmt.Errorf("%w: the WavPack stream starts at sample %d, so its samples ahead of that may lie in the %d bytes "+
			"between the end of the leading ID3v2 tags' frames and the stream, which a strip of the tags would drop; refusing to strip",
			waxerr.ErrInvalidData, d.header.blockIndex, d.streamAt-framesEnd)
	}
	return nil
}

// Clone deep-copies so Document accessors stay detached.
func (d *doc) Clone() core.NativeDoc {
	c := *d
	c.stray = d.stray.Clone()
	c.trailer = d.trailer.Clone()
	return &c
}

// Describe summarizes native structure for dump/native views.
func (d *doc) Describe() []core.NativeEntry {
	note := d.track.Codec
	if d.damaged.n > 0 {
		note += fmt.Sprintf(", %d block(s) whose marker or size is damaged", d.damaged.n)
	}
	return d.trailer.Describe(d.stray, d.strayRead, d.streamAt, "WavPack blocks", note)
}

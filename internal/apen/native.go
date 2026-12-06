package apen

import (
	"github.com/colespringer/waxlabel/internal/core"
	"github.com/colespringer/waxlabel/internal/id3"
	"github.com/colespringer/waxlabel/internal/tail"
)

// doc is the native document: decoded header, optional leading ID3v2, the trailing tags.
// trailer.Start is the end of audio. Implements core.NativeDoc.
type doc struct {
	stray id3.Stray // stray ID3v2 before the MAC marker, preserved
	// leadingUnread is how many bytes of stray.Raw the parse could not read.
	leadingUnread int64
	streamAt      int64 // MAC marker offset: past the stray tag and any leading bytes kept with it

	trailer tail.Trailer
	header  header
	track   core.AudioTrack
}

// TrailingWrite is what a rewrite of the file rewrites ([tail.PlanTrailingWrite]); its trailer holds
// the tag store ([tail.Capabilities]).
func (d *doc) TrailingWrite() tail.TrailingWrite {
	if d == nil {
		return tail.TrailingWrite{}
	}
	return tail.TrailingWrite{Format: core.FormatMonkeysAudio, Trailer: d.trailer, Leading: d.stray, StreamAt: d.streamAt}
}

func (d *doc) Format() core.Format { return core.FormatMonkeysAudio }

// RefuseStrip is why a legacy strip is refused ([tail.Layout.StripRefusal]).
func (d *doc) RefuseStrip() error { return d.trailer.StripRefusal() }

// Clone deep-copies so Document accessors stay detached.
func (d *doc) Clone() core.NativeDoc {
	c := *d
	c.stray = d.stray.Clone()
	c.trailer = d.trailer.Clone()
	return &c
}

// Describe summarizes native structure for dump/native views.
func (d *doc) Describe() []core.NativeEntry {
	return d.trailer.Describe(d.stray, d.leadingUnread, d.streamAt, "Monkey's Audio frames", d.track.Codec)
}

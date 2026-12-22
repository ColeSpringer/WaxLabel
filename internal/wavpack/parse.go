package wavpack

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/colespringer/waxlabel/internal/bits"
	"github.com/colespringer/waxlabel/internal/core"
	"github.com/colespringer/waxlabel/internal/id3"
	"github.com/colespringer/waxlabel/internal/tail"
	"github.com/colespringer/waxlabel/waxerr"
)

// maxChannelBlocks caps the channel-count walk. At most two channels per block, so
// 32 channels need 16; the cap stops a corrupt stream with no final-block flag.
const maxChannelBlocks = 64

// parse reads geometry from the first block, tags from the APE tag that is the store, and legacy
// containers (leading ID3v2, trailing ID3v1) into the family view. The block chain says where the
// audio ends; the blocks up to there are copied verbatim on write. A first block whose marker is
// damaged, or whose size is short of its header or runs past the file, is read past them where it
// leads into the block behind it ([damagedBlock]), and one whose size runs on into that block, or
// falls short of the block that continues it, ends where that one begins ([walkBlocks]), as a block
// further on does. A block further on damaged past its header fields is passed over to the next
// whole block in sequence ([walkBlocks]).
func parse(ctx context.Context, src core.ReaderAtSized, opts core.ParseOptions) (*core.Media, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	size := src.Size()
	limit := opts.Limits.MaxAllocBytes
	d := &doc{}

	// Optional leading ID3v2; preserved, never authoritative.
	stray, streamAt, warnings, err := id3.ReadFrontStray(src, size, limit, opts.Limits.MaxElements, Codec{}, "WavPack", opts.Leading, tail.Behind())
	if err != nil {
		return nil, err
	}
	d.stray, d.streamAt = stray, streamAt

	head, err := bits.ReadSlice(src, d.streamAt, min(size-d.streamAt, blockHeaderLen), limit)
	if fatal := bits.Fatal(err); fatal != nil {
		return nil, fatal
	}
	if err != nil {
		return nil, fmt.Errorf("%w: WavPack file shorter than a block header", waxerr.ErrInvalidData)
	}
	h, headErr := parseBlockHeader(head, size-d.streamAt)
	if headErr != nil {
		// A first block whole but for a size past the end of the file is read short, to the block it
		// leads into; an output that holds the bytes it states reads otherwise.
		if len(head) == blockHeaderLen && string(head[:4]) == blockMagic && h.supported() && h.blockSize >= blockHeaderLen-8 && h.totalLen() > size-d.streamAt {
			d.overrun = h.totalLen()
		}
		var ok bool
		var derr error
		if h, ok, derr = damagedBlock(src, d.streamAt, size, head, nil, limit); derr != nil || !ok {
			return nil, cmp.Or(derr, headErr)
		}
		d.damaged.add(d.streamAt, h.totalLen(), uint64(h.blockSamples))
	}
	d.header = h
	framesEnd, capped := d.streamAt, error(nil) // where the tags' frames end matters only past sample 0
	if h.blockIndex > 0 && d.stray.Raw != nil {
		if framesEnd, capped = d.stray.FramesEnd(src, limit, opts.Limits.MaxElements); capped != nil && !errors.Is(capped, waxerr.ErrSizeTooLarge) {
			return nil, capped
		}
	}
	d.stripRefusal = d.refusal(string(head[:min(len(head), len(blockMagic))]) == blockMagic, framesEnd, capped)

	// The tags start past the first block. The block walk kept is the one over the file, which is
	// asked first, not over a layout a rewrite leaves.
	var walk chain
	walked := false
	end := blockChainEnd
	if opts.Unmeasured && headErr == nil {
		end = settledEnd
	}
	d.trailer, err = tail.ScanTrailer(src, size, d.streamAt, d.streamAt+h.totalLen(), limit, opts.Limits.MaxElements,
		func(src core.ReaderAtSized, boundary int64) (int64, error) {
			w, err := end(ctx, src, d.streamAt, h, boundary, limit, opts.Limits.MaxElements)
			if !walked {
				walk, walked = w, true
			}
			return w.end, err
		})
	if err != nil {
		return nil, err
	}
	warnings = append(warnings, cutHeaderUnwarned(d.trailer, walk.header)...)
	if walk.firstLen > 0 {
		d.header.blockSize = uint32(walk.firstLen - 8)
	}
	// A damaged first block is the stream's where the block it leads into is: one past the audio, in
	// bytes a rewrite of the tags lays out anew, witnesses nothing.
	if headErr != nil && d.streamAt+d.header.totalLen() >= d.trailer.Start {
		return nil, headErr
	}
	if d.damaged = d.damaged.then(walk.damaged); d.damaged.n > 0 {
		warnings = core.Warn(warnings, core.WarnTrailingBytes, d.damaged.warning())
	}
	if walk.gaps.bytes > 0 {
		warnings = core.Warn(warnings, core.WarnTrailingBytes, walk.gaps.warning())
	}
	switch {
	case walk.cut && h.statedTotal() > 0:
		warnings = core.Warn(warnings, core.WarnTruncatedAudio, fmt.Sprintf(
			"the first WavPack block declares %d samples, but the whole blocks hold %d; file may be truncated", h.totalSamples, walk.samples))
	case walk.cut && walk.past > 0:
		warnings = core.WarnTruncated(warnings, fmt.Sprintf("the last WavPack block, by %d byte(s),", walk.past))
	case walk.cut:
		warnings = core.WarnTruncated(warnings, "the last WavPack block")
	}

	media := &core.Media{Format: core.FormatWavPack, Native: d}
	projected, audioLen, read := d.trailer.Project(media, stray, d.streamAt, opts.Limits.MaxElements)
	d.strayRead = read
	warnings = append(warnings, projected...)

	d.track, err = buildTrack(ctx, src, d, walk, audioLen, limit)
	if err != nil {
		return nil, err
	}
	media.Properties = core.Properties{Container: "WavPack", Tracks: []core.AudioTrack{d.track}}
	if walk.end >= 0 && !walk.audio && d.trailer.Start > d.streamAt {
		warnings = core.Warn(warnings, core.WarnNoAudioFrames,
			"no WavPack audio samples were found; the file may not be audio")
	}

	if w, ok := d.stray.Warning(cmp.Or(d.trailer.RewriteRefusal(), d.RefuseStrip())); ok {
		warnings = slices.Insert(warnings, 0, w)
	}
	media.Warnings = warnings
	if err := core.SetIdentity(src, media); err != nil {
		return nil, err
	}
	core.SyncTextItems(media)
	return media, nil
}

// buildTrack: first-block geometry, optional ID_SAMPLE_RATE sub-block, channel sum over the first
// sample group (multichannel chains several blocks), the length a first block at index 0 states or
// else the one walk measured, and the bitrate of the audioLen essence bytes. A read over limit is
// refused, and one that fails with a device error is that error. The length is what the file holds:
// the total the first block states, or the samples the walk counts by index, take in those of a
// block whose marker or size is damaged, or that is damaged past its header fields behind the
// first, which a decoder skips, stops at or refuses the file for; a stream cut short of the total
// holds its whole sample groups. A first block damaged past its header fields is no block: the
// stream starts behind it, past index 0, and the walk measures a length without its samples.
func buildTrack(ctx context.Context, src core.ReaderAtSized, d *doc, walk chain, audioLen, limit int64) (core.AudioTrack, error) {
	h := d.header
	t := core.AudioTrack{
		Codec:         "WavPack",
		SampleRate:    h.sampleRate(),
		Channels:      h.channels(),
		BitsPerSample: h.bitsPerSample(),
	}
	if h.float() {
		// Magnitude is the integer range samples came from, not storage; float is 32-bit.
		t.BitsPerSample = 32
	}
	switch {
	case h.blockIndex == 0 && h.statesTotal() && !walk.cut:
		t.TotalSamples = h.totalSamples
	case walk.end >= 0 || walk.cut:
		t.TotalSamples = walk.samples
	}

	off := d.streamAt
	channels := 0
	for i := 0; i < maxChannelBlocks && off+blockHeaderLen <= d.trailer.Start; i++ {
		if ctx.Err() != nil {
			break
		}
		bh := h // the first block as read
		if i > 0 {
			hb, err := bits.ReadSlice(src, off, blockHeaderLen, limit)
			if fatal := bits.Fatal(err); fatal != nil {
				return t, fatal
			}
			if err != nil {
				break
			}
			if bh, err = parseBlockHeader(hb, d.trailer.Start-off); err != nil || bh.blockIndex != h.blockIndex {
				break
			}
		}
		if i == 0 && (t.SampleRate == 0 || bh.dsd()) {
			body, err := bits.ReadSlice(src, off+blockHeaderLen, min(bh.totalLen()-blockHeaderLen, maxSubBlockScan), limit)
			if fatal := bits.Fatal(err); fatal != nil {
				return t, fatal
			}
			if err == nil {
				rate, isDSD := subBlockRate(body)
				if rate > 0 {
					t.SampleRate = rate
				}
				if isDSD {
					// DSD: 1 bit/sample at the sub-block rate; PCM depth flags do not apply.
					t.Codec, t.BitsPerSample = "WavPack DSD", 1
				}
			}
		}
		channels += bh.channels()
		if bh.flags&flagFinalBlock != 0 {
			break
		}
		off += bh.totalLen()
	}
	if channels > 0 {
		t.Channels = channels
	}

	t.Duration = core.SamplesToDuration(t.TotalSamples, t.SampleRate)
	t.Bitrate = core.AverageBitrate(audioLen, t.Duration.Seconds())
	return t, nil
}

// cutHeaderUnwarned is the trailer's warnings, but for the bytes after the stream where they are
// just the n bytes of a block header the cut lost, which the truncated-audio warning stands for.
func cutHeaderUnwarned(t tail.Trailer, n int64) []core.Warning {
	ws := t.Warnings("after the WavPack stream")
	if n == 0 || len(t.Regions) == 0 || t.Regions[0].Kind != tail.KindJunk || t.Regions[0].Len != n {
		return ws
	}
	// The first region's warning is the first of its code.
	if i := slices.IndexFunc(ws, func(w core.Warning) bool { return w.Code == core.WarnTrailingBytes }); i >= 0 {
		ws = slices.Delete(ws, i, i+1)
	}
	return ws
}

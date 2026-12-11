package aac

import (
	"context"

	"github.com/colespringer/waxlabel/internal/bits"
	"github.com/colespringer/waxlabel/internal/core"
	"github.com/colespringer/waxlabel/internal/mpeg4audio"
)

// ADTS has no SBR field: HE-AAC declares the core coder and carries the
// extension in-frame. This file walks raw data blocks so ADTS geometry matches
// a player (and the same audio in MP4).

// probeWindow holds several real frames and at least one at the 8191-byte ADTS
// length ceiling, so a frame cannot straddle a refill forever.
const probeWindow = 16 << 10

// detectSBR reports whether the first [mpeg4audio.ProbeFrames] frames carry SBR, and whether a
// mono core's SBR payload carries parametric stereo. Windows are read as [bits.FillWithin] reads:
// one past the end of the file ends the probe, and one that fails is an error. A window over limit
// is refused.
func detectSBR(ctx context.Context, src core.ReaderAtSized, start, end int64, h adtsHeader, limit int64) (sbr, ps bool, err error) {
	probe, ok := mpeg4audio.NewSBRProbe(h.sfIndex)
	if !ok {
		return false, false, nil
	}
	bufSize := min(int64(probeWindow), end-start)
	if err := bits.CheckAlloc(bufSize, limit); err != nil {
		return false, false, err
	}
	if bufSize <= int64(adtsHeaderSize) {
		return false, false, nil
	}
	buf := make([]byte, bufSize)
	for off := start; off+int64(adtsHeaderSize) <= end && !probe.Done(); {
		if e := ctx.Err(); e != nil {
			return false, false, e
		}
		n := min(end-off, int64(len(buf)))
		ok, err := bits.FillWithin(src, buf[:n], off)
		if err != nil {
			return false, false, err
		}
		if !ok {
			break
		}
		window := buf[:n]
		p := 0
		for p+adtsHeaderSize <= len(window) && !probe.Done() {
			fh, ok := decodeADTS(window[p:])
			if !ok || p+fh.frameLength > len(window) {
				break // corrupt or straddling: refill from off+p
			}
			frame := window[p : p+fh.frameLength]
			var block []byte // a frame of another object type or of several blocks abstains
			if fh.objectType == 2 && fh.rawBlocks == 0 && fh.headerLen() < len(frame) {
				block = frame[fh.headerLen():]
			}
			probe.Frame(block, mpeg4audio.FrameConfig{ObjectType: fh.objectType, SampleRateIdx: fh.sfIndex, ChannelConfig: fh.chanConfig})
			p += fh.frameLength
		}
		if p == 0 {
			break // nothing fit: do not spin
		}
		off += int64(p)
	}
	sbr, ps = probe.Result()
	return sbr, ps, nil
}

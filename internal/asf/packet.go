package asf

import (
	"encoding/binary"
	"math"
	"slices"
	"time"

	"github.com/colespringer/waxlabel/internal/bits"
	"github.com/colespringer/waxlabel/internal/core"
)

// packet is what a data packet says of its timing: its send time and duration, and the stream
// number and presentation time of each payload that carries one, all in milliseconds.
type packet struct {
	send, dur int64
	payloads  []payload
}

type payload struct {
	stream byte
	at     int64
}

// first is the presentation time of the packet's first payload of stream.
func (p packet) first(stream byte) (int64, bool) {
	for _, q := range p.payloads {
		if q.stream == stream {
			return q.at, true
		}
	}
	return 0, false
}

// times lists the presentation times of the packet's payloads of stream.
func (p packet) times(stream byte) []int64 {
	var ts []int64
	for _, q := range p.payloads {
		if q.stream == stream {
			ts = append(ts, q.at)
		}
	}
	return ts
}

// lengthOf is the width of a field whose length type is the two bits of flags at shift.
func lengthOf(flags byte, shift uint) int { return [4]int{0, 1, 2, 4}[flags>>shift&3] }

// readPacket reads the data packet b holds whole: past its error correction data, the length type
// and property flags, the packet length, sequence and padding length, the send time and duration,
// then each payload. A payload's presentation time is its replicated data's, or, compressed (its
// one byte of replicated data the delta between sub-payloads), its offset field. ok is false where
// a field runs past b.
func readPacket(b []byte) (p packet, ok bool) {
	pos := 0
	if len(b) > 0 && b[0]&0x80 != 0 {
		pos = 1 + int(b[0]&0x0F)
	}
	if pos+2 > len(b) {
		return p, false
	}
	flags, props := b[pos], b[pos+1]
	pos += 2 + lengthOf(flags, 5) + lengthOf(flags, 1) + lengthOf(flags, 3)
	if pos+6 > len(b) {
		return p, false
	}
	p.send, p.dur = int64(binary.LittleEndian.Uint32(b[pos:])), int64(binary.LittleEndian.Uint16(b[pos+4:]))
	pos += 6
	count, sizeType := 1, -1
	if flags&1 != 0 {
		if pos >= len(b) {
			return p, false
		}
		count, sizeType = int(b[pos]&0x3F), int(b[pos]>>6)
		pos++
	}
	// The stream number, then the media object number, offset and replicated data length.
	widths := [4]int{1, lengthOf(props, 4), lengthOf(props, 2), lengthOf(props, 0)}
	for range count {
		var field [4]uint32
		for i, w := range widths {
			if pos+w > len(b) {
				return p, false
			}
			for j := range w {
				field[i] |= uint32(b[pos+j]) << (8 * j)
			}
			pos += w
		}
		stream, offset, rep := byte(field[0]&0x7F), field[2], int64(field[3])
		if rep > int64(len(b)-pos) {
			return p, false
		}
		switch {
		case rep == 1:
			p.payloads = append(p.payloads, payload{stream, int64(offset)})
		case rep >= 8:
			p.payloads = append(p.payloads, payload{stream, int64(binary.LittleEndian.Uint32(b[pos+4:]))})
		}
		pos += int(rep)
		if sizeType < 0 {
			break // one payload, running to the padding
		}
		w := [4]int{0, 1, 2, 4}[sizeType]
		if pos+w > len(b) {
			return p, false
		}
		var n int64
		for j := range w {
			n |= int64(b[pos+j]) << (8 * j)
		}
		pos += w
		if n > int64(len(b)-pos) {
			return p, false
		}
		pos += int(n)
	}
	return p, true
}

// packetEnd is when the audio of stream in last, the last whole packet holding some, ends in
// presentation time. Where last is sent as its first payload of any stream presents, within 1 ms
// (ffmpeg's muxer, and Windows Media Foundation's for VBR audio), it is the end of last's duration;
// where a payload of another stream closes last, its last audio payload's time instead, as ffmpeg's
// muxer states a packet's duration to its last payload's time and ffmpeg decodes a cut to its last
// audio payload's. Else, sent ahead (Windows Media Foundation sends CBR audio at the peak rate), it
// is that last audio payload's time plus the step from the audio payload before it, in last or in
// prev, the packet before, or plus last's duration where none precedes it. A payload continuing a
// media object shares its time, so the step is from the last earlier time.
func packetEnd(last packet, prev *packet, stream byte, preroll int64) int64 {
	ts := last.times(stream)
	end := ts[len(ts)-1]
	if d := last.send - (last.payloads[0].at - preroll); d >= -1 && d <= 1 {
		if last.payloads[len(last.payloads)-1].stream != stream {
			return end
		}
		return last.payloads[0].at + last.dur
	}
	if prev != nil {
		ts = append(prev.times(stream), ts...)
	}
	for _, t := range slices.Backward(ts) {
		if t < end {
			return 2*end - t
		}
	}
	return end + last.dur
}

// maxStep bounds the whole packets read at either end of a cut file for one holding audio.
const maxStep = 256

// packetSpan is how long, in milliseconds, the audio of stream in the whole packets of size bytes
// each in [start, end) plays: from the first one holding audio's first payload of it to
// [packetEnd] of the last one holding audio. Packets of other streams alone, as a video's, are
// passed over, up to maxStep at each end; where none of those maxStep holds audio, that end is the
// first packet's send time or the last one's send time plus its duration. ok is false where the
// packet size varies (size 0) or a packet read cannot be parsed, and the span then unknown; no
// whole packet plays 0. Reads are as [bits.ReadWithin] makes them: at most maxStep packets at
// each end and the one before the last holding audio.
func packetSpan(src core.ReaderAtSized, start, end, size int64, stream byte, preroll, limit int64) (int64, bool, error) {
	if size <= 0 {
		return 0, false, nil
	}
	n := (end - start) / size
	if n == 0 {
		return 0, true, nil
	}
	read := func(k int64) (packet, bool, error) {
		b, err := bits.ReadWithin(src, start+k*size, size, limit)
		if err != nil || b == nil {
			return packet{}, false, err
		}
		p, ok := readPacket(b)
		return p, ok, nil
	}
	var from, to int64
	for k := range min(n, maxStep) {
		p, ok, err := read(k)
		if err != nil || !ok {
			return 0, false, err
		}
		if k == 0 {
			from = p.send + preroll
		}
		if t, ok := p.first(stream); ok {
			from = t
			break
		}
	}
	for k := n - 1; k >= max(0, n-maxStep); k-- {
		p, ok, err := read(k)
		if err != nil || !ok {
			return 0, false, err
		}
		if k == n-1 {
			to = p.send + p.dur + preroll
		}
		if _, ok := p.first(stream); !ok {
			continue
		}
		var prev *packet
		if k > 0 {
			q, ok, err := read(k - 1)
			if err != nil {
				return 0, false, err
			}
			if ok {
				prev = &q
			}
		}
		to = packetEnd(p, prev, stream, preroll)
		break
	}
	if to < from {
		return 0, false, nil
	}
	return to - from, true, nil
}

// frameLen is the samples in each frame WMA v1 or v2 decodes at rate, 0 for any other codec.
func frameLen(formatTag uint16, rate int) int {
	switch {
	case formatTag != 0x0160 && formatTag != 0x0161:
		return 0
	case rate <= 16000:
		return 512
	case rate <= 22050 || formatTag == 0x0160 && rate <= 32000:
		return 1024
	}
	return 2048
}

// cutSpan sets the length of a cut file from its packets' span of ms milliseconds: for WMA v1 and
// v2, the whole frames nearest it.
func (d *doc) cutSpan(ms int64) {
	d.duration = time.Duration(ms) * time.Millisecond
	frame := frameLen(d.formatTag, d.sampleRate)
	if frame == 0 {
		return
	}
	frames := math.Round(float64(ms) * float64(d.sampleRate) / 1000 / float64(frame))
	if samples := frames * float64(frame); samples < math.MaxInt64 {
		d.samples = uint64(samples)
		d.duration = core.SamplesToDuration(d.samples, d.sampleRate)
	}
}

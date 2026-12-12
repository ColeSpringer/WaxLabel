package asf

import (
	"bytes"
	"encoding/binary"
	"slices"
	"time"

	"github.com/colespringer/waxlabel/internal/bits"
	"github.com/colespringer/waxlabel/internal/core"
)

// packet is what a data packet says of its timing, its send time and duration in milliseconds, and
// the payloads that carry a presentation time.
type packet struct {
	send, dur int64
	payloads  []payload
}

// payload is one payload of a data packet: its stream number, the presentation time in milliseconds
// of the media object it carries part of, and that part, n bytes from off of an object of size bytes,
// the first of them head. A compressed payload carries count objects whole instead, the first
// presented at, the low four bits of their first bytes summing to frames.
type payload struct {
	stream     byte
	at         int64
	off, size  uint32
	n          int
	head       byte
	compressed bool
	count      int
	frames     int64
}

// ends reports that q carries the last of its media object's bytes.
func (q payload) ends() bool { return int64(q.off)+int64(q.n) == int64(q.size) }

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

// le is the little-endian number in b, of up to four bytes.
func le(b []byte) uint32 {
	var v uint32
	for i, c := range b {
		v |= uint32(c) << (8 * i)
	}
	return v
}

// readPacket reads the data packet of size bytes b holds, whole or, where the file ends inside it, in
// part: past its error correction data, the length type and property flags, the packet length,
// sequence and padding length, the send time and duration, then each payload b holds whole, one
// alone running to the padding. A payload's replicated data states its media object's size and
// presentation time; a compressed payload carries whole objects, each behind a byte of its length,
// the first presented at its offset field, which it counts rather than lists, however many a crafted
// packet holds. ok is false where the packet's header runs past b, a payload past a whole packet, or
// the lengths a payload states leave it no room.
func readPacket(b []byte, size int64) (p packet, ok bool) {
	pos := 0
	if len(b) > 0 && b[0]&0x80 != 0 {
		pos = 1 + int(b[0]&0x0F)
	}
	if pos+2 > len(b) {
		return p, false
	}
	flags, props := b[pos], b[pos+1]
	pos += 2
	var field [3]int64 // the packet length, sequence and padding length
	for i, w := range [3]int{lengthOf(flags, 5), lengthOf(flags, 1), lengthOf(flags, 3)} {
		if pos+w > len(b) {
			return p, false
		}
		field[i] = int64(le(b[pos : pos+w]))
		pos += w
	}
	if pos+6 > len(b) {
		return p, false
	}
	p.send, p.dur = int64(binary.LittleEndian.Uint32(b[pos:])), int64(binary.LittleEndian.Uint16(b[pos+4:]))
	pos += 6
	length, padding, cut := size, field[2], int64(len(b)) < size
	if lengthOf(flags, 5) > 0 {
		length = field[0]
	}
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
				return p, cut
			}
			field[i] = le(b[pos : pos+w])
			pos += w
		}
		q, rep := payload{stream: byte(field[0] & 0x7F), off: field[2]}, int64(field[3])
		if rep > int64(len(b)-pos) {
			return p, cut
		}
		switch {
		case rep == 1:
			q.at, q.off, q.compressed = int64(q.off), 0, true
		case rep >= 8:
			q.size, q.at = binary.LittleEndian.Uint32(b[pos:]), int64(binary.LittleEndian.Uint32(b[pos+4:]))
		}
		pos += int(rep)
		n := length - padding - int64(pos) // one payload alone
		if sizeType >= 0 {
			w := [4]int{0, 1, 2, 4}[sizeType]
			if pos+w > len(b) {
				return p, cut
			}
			n = int64(le(b[pos : pos+w]))
			pos += w
		}
		if n < 0 {
			return p, false
		}
		if n > int64(len(b)-pos) {
			return p, cut
		}
		data := b[pos : pos+int(n)]
		pos += int(n)
		switch {
		case rep == 1:
			for len(data) > 0 {
				m := int(data[0])
				if m >= len(data) {
					return p, false
				}
				if q.count++; m > 0 {
					q.frames += int64(data[1] & 0x0F)
				}
				data = data[1+m:]
			}
			p.payloads = append(p.payloads, q)
		case rep >= 8:
			if q.n = int(n); n > 0 {
				q.head = data[0]
			}
			p.payloads = append(p.payloads, q)
		}
		if sizeType < 0 {
			break
		}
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

// maxStep bounds the whole packets [packetSpan] reads at either end for one holding audio, and the
// packet boundaries [unsizedEnd] looks at for a Simple Index Object.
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
		p, ok := readPacket(b, size)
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

// endOfStream opens the 12-byte chunk ffmpeg's muxer closes a file it cannot seek back in with: "$E"
// and the chunk's length, 8, then a sequence number, two bytes of flags and the length again.
var endOfStream = []byte("$E\x08\x00")

const endOfStreamLen = 12

// unsizedEnd is where a Data Object that states no size ends, its packets size bytes each from start:
// at the end of the file, less the end-of-stream chunk ffmpeg's muxer closes one it writes to a pipe
// with, or, in a file with a video stream, at the Simple Index Object the muxer writes after the
// packets, looked for at the last maxStep packet boundaries. cut reports a last packet the file holds
// in part.
func unsizedEnd(src core.ReaderAtSized, start, size int64, video bool, limit int64) (end int64, cut bool, err error) {
	end = src.Size()
	if video {
		n := (end - start) / size
		for k := n; k >= max(0, n-maxStep); k-- {
			b, err := bits.ReadWithin(src, start+k*size, 16, limit)
			if err != nil {
				return 0, false, err
			}
			if b != nil && guid(b) == guidSimpleIndex {
				return start + k*size, false, nil
			}
		}
	}
	if end-start >= endOfStreamLen {
		b, err := bits.ReadWithin(src, end-endOfStreamLen, int64(len(endOfStream)), limit)
		if err != nil {
			return 0, false, err
		}
		if bytes.Equal(b, endOfStream) {
			end -= endOfStreamLen
		}
	}
	return end, (end-start)%size != 0, nil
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

// packetLength sets the length of a file its packets measure, one cut short or whose Data Object's
// size is unset: for WMA v1 and v2 the frames ffmpeg decodes from them ([decodedFrames]), for the
// other codecs, and a copy-protected stream, whose superframes are ciphertext, the span of the whole
// packets ([packetSpan]). The length stays where neither is known.
func (d *doc) packetLength(src core.ReaderAtSized, limit int64) error {
	if frame := frameLen(d.formatTag, d.sampleRate); frame > 0 && !d.encrypted {
		frames, ok, err := decodedFrames(src, d.dataStart, d.dataEnd, d.packetSize(), d.stream, d.reservoir, limit)
		if ok {
			d.samples = uint64(frames) * uint64(frame)
			d.duration = core.SamplesToDuration(d.samples, d.sampleRate)
		}
		return err
	}
	span, ok, err := packetSpan(src, d.dataStart, d.dataEnd, d.packetSize(), d.stream, int64(d.preroll/time.Millisecond), limit)
	if ok {
		d.duration = time.Duration(span) * time.Millisecond
	}
	return err
}

// decodedFrames is how many frames ffmpeg's WMA v1 or v2 decoder makes of the audio of stream in the
// packets of size bytes each from start to end, the last cut short where end falls inside it. Each
// media object the packets hold whole is a superframe, as every encoder writes them: of one frame,
// or, with the bit reservoir, of the frames that start in it, which the low four bits of its first
// byte count, the last of them finishing in the next superframe, so that the last superframe's never
// does. The decoder skips the first two frames and flushes one more at the end. ok is false where the
// packet size varies (size 0) or a whole packet cannot be read.
func decodedFrames(src core.ReaderAtSized, start, end, size int64, stream byte, reservoir bool, limit int64) (frames int64, ok bool, err error) {
	if size <= 0 {
		return 0, false, nil
	}
	n := min(size, max(0, end-start))
	if err := bits.CheckAlloc(n, limit); err != nil {
		return 0, false, err
	}
	buf := make([]byte, n)
	var superframes, counted int64
	var head byte // the first byte of the superframe the packets are carrying
	for at := start; at < end; at += size {
		b := buf[:min(size, end-at)]
		if ok, err := bits.FillWithin(src, b, at); !ok {
			return 0, false, err
		}
		p, ok := readPacket(b, size)
		if !ok {
			if int64(len(b)) < size {
				break // the end of the file falls in the header
			}
			return 0, false, nil
		}
		for _, q := range p.payloads {
			switch {
			case q.stream != stream:
			case q.compressed:
				superframes += int64(q.count)
				counted += q.frames
			default:
				if q.off == 0 {
					head = q.head
				}
				if q.ends() {
					superframes++
					counted += int64(head & 0x0F)
				}
			}
		}
	}
	out := superframes
	if reservoir {
		out = max(0, counted-1)
	}
	return max(0, out-1), true, nil
}

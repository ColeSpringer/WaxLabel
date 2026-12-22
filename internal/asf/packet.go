package asf

import (
	"bytes"
	"encoding/binary"
	"math"
	"slices"
	"time"

	"github.com/colespringer/waxlabel/internal/bits"
	"github.com/colespringer/waxlabel/internal/core"
	"github.com/colespringer/waxlabel/internal/frames"
)

// packet is what a data packet says of its timing, its send time and duration in milliseconds, and
// the payloads that carry a presentation time.
type packet struct {
	send, dur int64
	payloads  []payload
}

// payload is one payload of a data packet: its stream number, the presentation time in milliseconds
// of the media object it carries part of, and that part, data, from off of an object of size bytes. A
// compressed payload carries objects whole instead, each behind a byte of its length, the first
// presented at at.
type payload struct {
	stream     byte
	at         int64
	off, size  uint32
	data       []byte
	compressed bool
}

// ends reports that q carries the last of its media object's bytes.
func (q payload) ends() bool { return int64(q.off)+int64(len(q.data)) == int64(q.size) }

// objects yields the media objects a compressed payload carries.
func (q payload) objects(yield func([]byte) bool) {
	for b := q.data; len(b) > 0; {
		end := 1 + int(b[0])
		if !yield(b[1:end]) {
			return
		}
		b = b[end:]
	}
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
// presentation time; a compressed payload's first object is presented at its offset field. ok is
// false where the packet's header runs past b, a payload past a whole packet, or the lengths a
// payload states leave it no room. The payloads' data are b's.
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
		q.data = b[pos : pos+int(n)]
		pos += int(n)
		if q.compressed {
			for left := q.data; len(left) > 0; left = left[1+int(left[0]):] {
				if int(left[0]) >= len(left) {
					return p, false
				}
			}
		}
		if rep == 1 || rep >= 8 {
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

// packetLength sets the length of a file its packets measure, one cut short, whose Data Object's size
// is unset or that states another length than it plays: the samples a decoder makes of the frames they
// hold ([doc.counter]), or, where those cannot be counted, the span of the whole packets
// ([packetSpan]), of a cut WMA Lossless one the frames it holds whole ([doc.cutLossless]). The length
// stays where neither is known.
func (d *doc) packetLength(src core.ReaderAtSized, cut bool, limit int64) error {
	if n := d.counter(); n != nil {
		ok, err := wholeObjects(src, d.dataStart, d.dataEnd, d.packetSize(), d.stream, n.Reads(), limit, n.Packet)
		if ok {
			d.setSamples(n.Samples())
		}
		return err
	}
	span, ok, err := packetSpan(src, d.dataStart, d.dataEnd, d.packetSize(), d.stream, int64(d.preroll/time.Millisecond), limit)
	switch {
	case !ok:
	case cut && d.formatTag == waveFormatWMALossless && !d.encrypted:
		d.setSamples(d.cutLossless(span))
	default:
		d.duration = time.Duration(span) * time.Millisecond
	}
	return err
}

// format is the audio stream's format as its frames are counted by.
func (d *doc) format() frames.WMAFormat {
	return frames.WMAFormat{Tag: d.formatTag, Rate: d.sampleRate, Channels: d.channels, Align: d.blockAlign, Extra: d.extra}
}

// counter returns the counter of the audio stream, nil where its frames cannot be told from its
// packets ([frames.WMAFormat.Counter]), a copy-protected one's, which are ciphertext, among them.
func (d *doc) counter() frames.WMA {
	if d.encrypted {
		return nil
	}
	return d.format().Counter()
}

// cutLossless is how many samples of a cut WMA Lossless stream, whose packets span ms milliseconds,
// a decoder that plays whole frames makes. No length is stated ahead of a frame, but the packets'
// times count the frames each begins; the last begun runs on past the cut. Windows decodes that many;
// ffmpeg plays the last from the part the file holds too.
func (d *doc) cutLossless(ms int64) int64 {
	frame := float64(d.format().FrameLen())
	begun := math.Round(float64(ms) * float64(d.sampleRate) / (1000 * frame))
	return int64(max(0, begun-1) * frame)
}

// setSamples sets the length to n samples.
func (d *doc) setSamples(n int64) {
	d.samples = uint64(n)
	d.duration = core.SamplesToDuration(d.samples, d.sampleRate)
}

// wholeObjects hands take each media object of stream that the packets of size bytes each from start
// to end hold whole, in order, the last packet cut short where end falls inside it: those a
// compressed payload carries, and those the others do, put together where fragments of one follow on
// from each other. It hands on up to keep bytes of each, valid until take returns. ok is false where
// the packet size varies (size 0) or a whole packet cannot be read. A packet, or an object put
// together, over limit is refused.
func wholeObjects(src core.ReaderAtSized, start, end, size int64, stream byte, keep int, limit int64, take func([]byte)) (ok bool, err error) {
	if size <= 0 {
		return false, nil
	}
	n := min(size, max(0, end-start))
	if err := bits.CheckAlloc(n, limit); err != nil {
		return false, err
	}
	buf := make([]byte, n)
	var object []byte // what is kept of the one the packets are carrying
	held := int64(-1) // how much of it they have held, -1 for none
	for at := start; at < end; at += size {
		b := buf[:min(size, end-at)]
		if ok, err := bits.FillWithin(src, b, at); !ok {
			return false, err
		}
		p, ok := readPacket(b, size)
		if !ok {
			// The end of the file may fall in the header.
			return int64(len(b)) < size, nil
		}
		for _, q := range p.payloads {
			if q.stream != stream {
				continue
			}
			if q.compressed {
				for o := range q.objects {
					take(o[:min(len(o), keep)])
				}
				continue
			}
			if q.off == 0 {
				object, held = object[:0], 0
			}
			if held != int64(q.off) {
				held = -1 // a fragment is missing
				continue
			}
			held += int64(len(q.data))
			if kept := min(len(q.data), keep-len(object)); kept > 0 {
				if err := bits.CheckAlloc(int64(len(object)+kept), limit); err != nil {
					return false, err
				}
				object = append(object, q.data[:kept]...)
			}
			if q.ends() {
				take(object)
				held = -1
			}
		}
	}
	return true, nil
}

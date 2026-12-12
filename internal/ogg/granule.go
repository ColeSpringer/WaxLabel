package ogg

import (
	"fmt"

	"github.com/colespringer/waxlabel/internal/bits"
	"github.com/colespringer/waxlabel/internal/core"
	"github.com/colespringer/waxlabel/internal/flac"
	"github.com/colespringer/waxlabel/internal/frames"
	"github.com/colespringer/waxlabel/internal/vorbis"
)

// A granule position counts the samples up to the end of the last packet that ends on its page,
// and a page no packet ends on states none, whatever its field holds (-1 by the spec). So the
// position of the first audio page a packet ends on, less the samples of its packets, is where
// the stream starts: 0 for a stream encoded from its first sample, more for one cut from a longer
// stream. The length of a stream is its last position less that start (RFC 7845 section 4,
// libvorbisfile).

// maxStartPages bounds the audio pages read for the start: the first position is on the first
// page a packet ends on, and a packet runs over few pages.
const maxStartPages = 8

// headLen is how much of a packet the measuring takes: the longest FLAC frame header.
const headLen = 16

// packetSamples returns the function that gives the samples each audio packet of a stream adds to
// the granule position, from the packet's first bytes, in stream order, given its kind and its
// identification and Vorbis setup headers; nil when its packets cannot be measured. ok is false for
// a packet that leaves the count unknown; one a decoder skips adds 0.
func packetSamples(k kind, id, setup []byte) func(head []byte) (n uint64, ok bool) {
	switch k {
	case kindOpus:
		return func(head []byte) (uint64, bool) {
			n, _ := frames.Opus(head)
			return uint64(n), true
		}
	case kindFLAC:
		si, err := vorbis.ParseStreamInfo(streamInfo(k, id))
		if err != nil {
			return nil
		}
		// A packet is a frame, and its header states its block size.
		return func(head []byte) (uint64, bool) {
			n, ok := flac.FrameSamples(head, si)
			return uint64(n), ok
		}
	case kindVorbis:
		v, ok := frames.NewVorbis(id, setup)
		if !ok {
			return nil
		}
		return func(head []byte) (uint64, bool) { return v.Next(head), true }
	}
	return nil
}

// startScan adds up the packets of the first audio pages, up to the first page a packet ends on,
// to find the granule position the stream starts at. It reads the first bytes of each packet.
type startScan struct {
	src     core.ReaderAtSized
	samples func(head []byte) (uint64, bool)
	pages   int
	total   uint64        // samples of the packets that ended so far
	buf     [headLen]byte // first bytes of the packet being read
	head    []byte        // nil for a packet whose start or end is gone
	inside  bool          // a packet is being read
	done    bool
}

// add takes the next audio page of the stream and returns the start once the page's granule
// position gives it; 0 until then, and for good once a packet cannot be measured.
func (s *startScan) add(p rawPage) (uint64, error) {
	s.pages++
	if continued := p.flags&flagContinued != 0; continued != s.inside {
		// The page does not go on from the one before it: the packet is missing its start or
		// its end, and decoders drop it.
		s.inside, s.head = continued, nil
	}
	at := p.bodyOff()
	for _, lacing := range p.segs {
		if !s.inside {
			s.inside = true
			s.head = s.buf[:min(int(lacing), len(s.buf))]
			if _, err := bits.FillWithin(s.src, s.head, at); err != nil {
				return 0, fmt.Errorf("read Ogg page at %d: %w", p.off, err)
			}
		}
		at += int64(lacing)
		if lacing == maxSegments {
			continue
		}
		s.inside = false
		if s.head == nil {
			continue
		}
		n, ok := s.samples(s.head)
		if !ok {
			s.done = true
			return 0, nil
		}
		s.total += n
	}
	if !endsPacket(p.segs) {
		s.done = s.pages >= maxStartPages
		return 0, nil
	}
	s.done = true
	// A position short of the packets is an end trim, or damage: the stream starts at 0.
	if p.granule < s.total {
		return 0, nil
	}
	return p.granule - s.total, nil
}

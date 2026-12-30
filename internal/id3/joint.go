package id3

import (
	"errors"

	"github.com/colespringer/waxlabel/internal/bits"
	"github.com/colespringer/waxlabel/internal/core"
	"github.com/colespringer/waxlabel/waxerr"
)

// jointTag is an ID3 tag between joined streams, as [readJointTag] reads it.
type jointTag struct {
	// To is where the size its header declares ends it.
	To int64
	// Short is where its frames, the zero padding behind them and a footer end ([ContentEnd]), where
	// that is short of To: by the one reading of their sizes, or by the first of two that nothing ties
	// ([core.ContentReading.Tied]), as ContentEnd orders them, or, where the other reading alone
	// reaches To, by the likelier ([jointTag.Behind]). It is To where the likelier reading reaches To,
	// where the readings tie and neither reaches To, and where the frames cannot be stepped over
	// unread, as an ID3v1 tag's cannot, or within the limits.
	Short int64
	// From is where a search for the stream goes on where To lands nowhere: where the frames end,
	// where the readings tie the earlier of their ends, and where the frames cannot be read where the
	// tag opens.
	From int64
	// Behind reports a tag whose sizes reach To by the reading behind the likelier alone, Short and
	// From where the likelier ends: as a leading tag, it is as long as it declares only where another
	// tag, a frame of the stream or the joint's end opens at To, the other reading reaching To through
	// the stream's own zeros otherwise ([PassJoint]).
	Behind bool
}

// readJointTag reads the tag that opens at off in src as a file joined there opens with one
// ([JoinedTagSize]): head holds its first bytes, 128 of them or as many as end leaves, or more. ok
// is false where none opens there. Its frames are read from the bytes of src short of end alone,
// none past To, and more of them than limits.MaxElements, or a window over limits.MaxAllocBytes,
// leave them unread. They are read from head, with no read, where it holds them up to To, or up to
// end where that comes first, and as many bytes past them as a sniff takes ([core.SniffWindow]), as
// the order of two readings of their sizes looks there ([ContentEnd]); or where the tag lies inside
// 128 bytes, too short for a frame whose size reads two ways. A read that fails is an error.
func readJointTag(src core.ReaderAtSized, off, end int64, head []byte, limits bits.Limits) (jointTag, bool, error) {
	n, ok := JoinedTagSize(head)
	if !ok {
		return jointTag{}, false, nil
	}
	t := jointTag{To: off + n, Short: off + n, From: off}
	if _, v2 := TagSize(head); !v2 {
		return t, true, nil
	}
	in, base := core.ReaderAtSized(upTo{src, end}), int64(0)
	if held := int64(len(head)); held >= min(t.To, end)-off && (held >= min(t.To+core.SniffWindow, end)-off || n <= 128) {
		in, base = upTo{core.BytesSource(head), end - off}, off
	}
	readings, err := ContentEnd(in, off-base, min(t.To, end)-base, limits)
	reaches := func(i int) bool { return base+readings[i].End >= t.To }
	switch {
	case errors.Is(err, waxerr.ErrSizeTooLarge) || err == nil && len(readings) == 0:
		return t, true, nil
	case err != nil:
		return jointTag{}, false, err
	case len(readings) > 1 && !reaches(0) && reaches(1):
		t.Short, t.From, t.Behind = base+readings[0].End, base+readings[0].End, true
	case reaches(0):
		t.From = t.To
	case readings[0].Tied:
		t.From = base + min(readings[0].End, readings[1].End)
	default:
		t.Short, t.From = base+readings[0].End, base+readings[0].End
	}
	return t, true, nil
}

// upTo is src cut short at end.
type upTo struct {
	core.ReaderAtSized
	end int64
}

func (s upTo) Size() int64 { return min(s.end, s.ReaderAtSized.Size()) }

// JointStream is the stream that goes on past ID3 tags between joined streams, as [PassJoint] asks
// of it. Opens reports whether a frame of it opens at at that the bytes behind it bear out, and
// whether that frame opens a stream of its own, as one holding a VBR header does. Runs reports
// whether frames of it run on one behind another from at to exactly to.
type JointStream interface {
	Opens(at int64) (frame, header bool, err error)
	Runs(at, to int64) (bool, error)
}

// JointPass is what [PassJoint] finds past the ID3 tags between joined streams: At, where the tags
// it passed end, and Tags, how many it passed; On, whether the stream goes on at At; Stopped,
// whether a tag that it did not pass opens there; and From, where a search for the stream goes on
// where it does not go on: where the frames of the last tag read end, or where that tag opens where
// they cannot be read, else where the tags were looked for.
type JointPass struct {
	At, From    int64
	Tags        int
	On, Stopped bool
}

// PassJoint passes the ID3 tags that open at off, short of end, as a file joined there opens with
// its ID3v2 tags, perhaps behind an ID3v1 tag the file before it ends with: at most
// [core.MaxLeadingTags] of them, and reports whether s goes on past them. A block with the magic
// of an ID3v1 tag alone ([BareV1]) is one where another tag, a frame of s or end stands behind it.
// A tag is as long as it declares where its frames and padding reach that far ([ContentEnd]) by the
// likelier reading of their sizes, or by the other where another tag, a frame of s or end opens
// there; where its frame sizes read two ways that nothing tells apart; and where its frames cannot
// be stepped over unread, an ID3v1 tag's among them, or within limits. Otherwise it ends where its
// frames end, short of its size, when s opens a header frame there, whatever the size lands on, or
// when frames of s run on from there to where the size lands: on another tag, on a frame of s or on
// end. s goes on there. Otherwise the tag is as long as it declares, and one that runs past end
// stops the pass. s goes on where the tags end when a frame of it opens there short of end. The tag
// headers are read as [bits.ReadWithin] reads: one past the end of the file is no tag, and a failed
// read or one over limits.MaxAllocBytes is an error.
func PassJoint(src core.ReaderAtSized, off, end int64, limits bits.Limits, s JointStream) (JointPass, error) {
	r := passing{src: src, end: end, limits: limits, s: s}
	p := JointPass{At: off, From: off}
	head, err := r.head(off)
	for ; err == nil; head, err = r.head(p.At) {
		_, tag := JoinedTagSize(head)
		if !tag {
			if !BareV1(head) {
				break
			}
			if lands, lerr := r.lands(p.At + v1Size); lerr != nil {
				return JointPass{}, lerr
			} else if !lands {
				break
			}
		}
		if p.Tags == core.MaxLeadingTags {
			p.Stopped = true
			return p, nil
		}
		if !tag {
			p.At, p.Tags = p.At+v1Size, p.Tags+1
			continue
		}
		t, _, terr := readJointTag(src, p.At, end, head, limits)
		if terr != nil {
			return JointPass{}, terr
		}
		if t.Behind {
			lands, lerr := r.lands(t.To)
			if lerr != nil {
				return JointPass{}, lerr
			}
			if lands {
				t.Short, t.From = t.To, t.To
			}
		}
		p.From = t.From
		if t.Short < t.To {
			on, serr := r.endsShort(t)
			if serr != nil {
				return JointPass{}, serr
			}
			if on {
				return JointPass{At: t.Short, From: t.From, Tags: p.Tags + 1, On: true}, nil
			}
		}
		if t.To > end {
			p.Stopped = true
			return p, nil
		}
		p.At, p.Tags = t.To, p.Tags+1
	}
	if err == nil && p.At < end {
		p.On, _, err = s.Opens(p.At)
	}
	if err != nil {
		return JointPass{}, err
	}
	return p, nil
}

// passing is a pass of [PassJoint], with the tag header it read last, at, kept.
type passing struct {
	src    core.ReaderAtSized
	end    int64
	limits bits.Limits
	s      JointStream
	at     int64
	last   []byte
	read   bool
}

// head reads the bytes a tag between joined streams opens with at at, short of end: 128, or as
// many as end leaves. None past the end of the file.
func (r *passing) head(at int64) ([]byte, error) {
	if r.read && at == r.at {
		return r.last, nil
	}
	b, err := bits.ReadWithin(r.src, at, max(min(r.end-at, 128), 0), r.limits.MaxAllocBytes)
	r.at, r.last, r.read = at, b, err == nil
	return b, err
}

// endsShort reports whether t ends where its frames end, short of its size, by [PassJoint]'s rule.
func (r *passing) endsShort(t jointTag) (bool, error) {
	if frame, header, err := r.s.Opens(t.Short); err != nil || frame && header {
		return frame && header, err
	}
	if lands, err := r.lands(t.To); err != nil || !lands {
		return false, err
	}
	return r.s.Runs(t.Short, t.To)
}

// lands reports whether a tag whose size ends it at to lands on another tag, on a frame of the stream
// or on end.
func (r *passing) lands(to int64) (bool, error) {
	if to >= r.end {
		return to == r.end, nil
	}
	head, err := r.head(to)
	if err != nil {
		return false, err
	}
	if _, ok := JoinedTagSize(head); ok {
		return true, nil
	}
	frame, _, err := r.s.Opens(to)
	return frame, err
}

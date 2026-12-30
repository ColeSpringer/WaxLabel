package id3

import (
	"bytes"
	"errors"
	"slices"
	"syscall"
	"testing"

	"github.com/colespringer/waxlabel/internal/bits"
	"github.com/colespringer/waxlabel/internal/core"
	"github.com/colespringer/waxlabel/internal/testfile"
	"github.com/colespringer/waxlabel/waxerr"
)

// units is a stream of n 8-byte units, each a frame, the first a header frame where headed.
func units(n int, headed bool) []byte {
	b := bytes.Repeat([]byte{0xFF, 1, 0, 0, 0, 0, 0, 0}, n)
	if headed && n > 0 {
		b[1] = 2
	}
	return b
}

// unitStream is the stream [units] builds, in data short of end: a unit opens a frame where the
// unit behind it does too or end follows it.
type unitStream struct {
	data []byte
	end  int64
}

func (s unitStream) unit(at int64) bool {
	return at >= 0 && at+8 <= s.end && s.data[at] == 0xFF && (s.data[at+1] == 1 || s.data[at+1] == 2)
}

func (s unitStream) Opens(at int64) (frame, header bool, err error) {
	return s.unit(at) && (at+8 == s.end || s.unit(at+8)), s.unit(at) && s.data[at+1] == 2, nil
}

func (s unitStream) Runs(at, to int64) (bool, error) {
	for ; at < to; at += 8 {
		if !s.unit(at) {
			return false, nil
		}
	}
	return at == to, nil
}

// overstating is an ID3v2.4 tag of a title and zero padding whose header declares n bytes more
// than it holds.
func overstating(n int) []byte {
	tg := testfile.ID3v2(4, testfile.TextFrame(4, "TIT2", "Title"), make([]byte, 20))
	copy(tg[6:10], testfile.Syncsafe(len(tg)-10+n))
	return tg
}

// A tag between joined streams is as long as it declares where its frames and padding reach that
// far, where nothing of the tag tells two readings of their sizes apart, and where they cannot be
// stepped over unread: an ID3v1 tag, or more frames than the limits allow. Otherwise where they end
// short of it, which is where a search for the stream goes on; where they tie, it goes on from the
// earlier end. Nothing past the end given is read.
func TestReadJointTag(t *testing.T) {
	v1 := testfile.ID3v1("T", "", "", "", "", 255)
	v2 := testfile.ID3v2(4, testfile.TextFrame(4, "TIT2", "x"))
	short := overstating(200)
	tied := testfile.ID3v2(4, testfile.TextFrame(4, "TIT2", "Title"), testfile.ID3Frame(4, "COMM", make([]byte, 200)))
	stale := bytes.Repeat([]byte("stale tag bytes "), 20)
	copy(tied[6:10], testfile.Syncsafe(len(tied)-10+len(stale)))
	var many [][]byte
	for range 50 {
		many = append(many, testfile.TextFrame(4, "TXXX", "x"))
	}
	crowded := testfile.ID3v2(4, many...)
	copy(crowded[6:10], testfile.Syncsafe(len(crowded)-10+100))
	marker := []byte("MARK\x00\x00\x00\x04\x00\x00data") // a stream a codec sniffs
	for _, c := range []struct {
		name            string
		data            []byte
		end             int64 // where the bytes the tag sits among end, the data's length for 0
		limits          bits.Limits
		to, short, from int64
		ok              bool
	}{
		{"an ID3v1 tag", slices.Concat(v1, units(4, false)), 0, bits.DefaultLimits, 128, 128, 0, true},
		{"a tag whose frames reach its size", slices.Concat(v2, units(4, false)), 0, bits.DefaultLimits, int64(len(v2)), int64(len(v2)), int64(len(v2)), true},
		{"a tag whose frames end short of it", slices.Concat(short, units(30, false)), 0, bits.DefaultLimits, int64(len(short) + 200), int64(len(short)), int64(len(short)), true},
		{"a tag declaring more than the bytes hold", slices.Concat(short, units(4, false)), 0, bits.DefaultLimits, int64(len(short) + 200), int64(len(short)), int64(len(short)), true},
		{"a tag whose frame sizes read two ways nothing tells apart", slices.Concat(tied, stale, units(4, false)), 0, bits.DefaultLimits,
			int64(len(tied) + len(stale)), int64(len(tied) + len(stale)), int64(len(tied)), true},
		{"more frames than the limits allow", slices.Concat(crowded, units(30, false)), 0, bits.Limits{MaxAllocBytes: 1 << 20, MaxElements: 20},
			int64(len(crowded) + 100), int64(len(crowded) + 100), 0, true},
		{"padding running on to the end given, short of the size", slices.Concat(overstating(100), make([]byte, 50), marker), int64(len(overstating(100)) + 50), bits.DefaultLimits,
			int64(len(overstating(100)) + 100), int64(len(overstating(100)) + 50), int64(len(overstating(100)) + 50), true},
		{"no tag", units(4, false), 0, bits.DefaultLimits, 0, 0, 0, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			end := c.end
			if end == 0 {
				end = int64(len(c.data))
			}
			src := core.BytesSource(c.data)
			got, ok, err := readJointTag(src, 0, end, c.data[:min(128, end)], c.limits)
			if err != nil || ok != c.ok || ok && got != (jointTag{To: c.to, Short: c.short, From: c.from}) {
				t.Errorf("ReadJointTag = %+v, %v, %v; want to %d, short %d, from %d, %v", got, ok, err, c.to, c.short, c.from, c.ok)
			}
		})
	}
	// Bytes held up to where the tag declares it ends, a stream sniffed two bytes short of that: the
	// plain reading of a comment's size ends where the stream begins, which puts it first, though the
	// bytes held show only the stream's first two.
	title := testfile.TextFrame(4, "TIT2", "Title")
	comm := slices.Concat([]byte("COMM"), testfile.Syncsafe(305), []byte{0, 0}, []byte("\x00eng\x00"), bytes.Repeat([]byte("c"), 561-5))
	tg := testfile.ID3v2(4, title, comm)
	copy(tg[6:10], testfile.Syncsafe(len(tg)-10+2))
	sniffed := slices.Concat(tg, marker)
	for name, head := range map[string][]byte{"held up to its size": sniffed[:len(tg)+2], "128 bytes": sniffed[:128]} {
		if got, _, err := readJointTag(core.BytesSource(sniffed), 0, int64(len(sniffed)), head, bits.DefaultLimits); err != nil ||
			got != (jointTag{To: int64(len(tg) + 2), Short: int64(len(tg)), From: int64(len(tg))}) {
			t.Errorf("a stream past the bytes held, %s: %+v, %v; want the tag to end where the stream begins, %d", name, got, err, len(tg))
		}
	}
	// A read that fails is the reader's error.
	data := slices.Concat(overstating(100000), units(20, false))
	src := &testfile.Faulty{Src: core.BytesSource(data), Fails: testfile.From(20)}
	if _, _, err := readJointTag(src, 0, int64(len(data)), data[:128], bits.DefaultLimits); !errors.Is(err, syscall.EIO) {
		t.Errorf("a failing read: err = %v, want the read's own failure", err)
	}
}

// The tags between joined streams are passed, at most core.MaxLeadingTags of them, and counted, and
// the stream goes on where they end when a frame of it opens there. A tag ends where its frames and
// padding end short of its size where a header frame opens there, whatever the size lands on, or
// where frames of the stream run on from there to where the size lands: on another tag, a frame or
// the end. Otherwise it is as long as it declares; one that runs past the end stops the pass, and
// where it lands on no frame the stream does not go on, the search for it going on where the tag's
// frames end. A block that opens as an ID3v1 tag and holds text no such tag does is one where a tag, a
// frame or the end stands behind it. A read over the limit is refused, and one that fails inside the
// file is an error.
func TestPassJoint(t *testing.T) {
	v1 := testfile.ID3v1("T", "", "", "", "", 255)
	bare := testfile.ID3v1("\x13;020 1", "", "", "90s", "", 255)
	if LooksLikeID3v1(bare) || !BareV1(bare) || !OpensJoint(bare) || OpensJoint(bare[:127]) {
		t.Fatal("setup: the block should open a joint and pass for no ID3v1 tag on its own")
	}
	v2 := testfile.ID3v2(4, testfile.TextFrame(4, "TIT2", "x"))
	ov := func(n int) []byte { return overstating(n) }
	tied := testfile.ID3v2(4, testfile.TextFrame(4, "TIT2", "Title"), testfile.ID3Frame(4, "COMM", make([]byte, 200)))
	stale := bytes.Repeat([]byte("stale tag bytes "), 20)
	copy(tied[6:10], testfile.Syncsafe(len(tied)-10+len(stale)+24))
	junk := bytes.Repeat([]byte{0xA5}, 40)
	n := func(b ...[]byte) int64 { return int64(len(slices.Concat(b...))) }
	for _, c := range []struct {
		name        string
		data        []byte
		at, from    int64
		tags        int
		on, stopped bool
	}{
		{"an ID3v1 tag and two ID3v2 tags", slices.Concat(v1, v2, v2, units(4, false)), n(v1, v2, v2), n(v1, v2, v2), 3, true, false},
		{"a bare block ahead of an ID3v2 tag", slices.Concat(bare, v2, units(4, false)), n(bare, v2), n(bare, v2), 2, true, false},
		{"a bare block ahead of a frame", slices.Concat(bare, units(4, false)), n(bare), 0, 1, true, false},
		{"a bare block behind a tag", slices.Concat(v2, bare, units(4, true)), n(v2, bare), n(v2), 2, true, false},
		{"a bare block at the end", bare, n(bare), 0, 1, false, false},
		{"a bare block ahead of junk", slices.Concat(bare, junk, units(4, false)), 0, 0, 0, false, false},
		{"a bare block cut by the end", bare[:120], 0, 0, 0, false, false},
		{"a bare block past the bound", slices.Concat(bytes.Repeat(v2, core.MaxLeadingTags), bare, units(4, false)), int64(core.MaxLeadingTags * len(v2)),
			int64(core.MaxLeadingTags * len(v2)), core.MaxLeadingTags, false, true},
		{"no tag", units(4, false), 0, 0, 0, true, false},
		{"no tag, no frame", junk, 0, 0, 0, false, false},
		{"tags running to the end", slices.Concat(v1, v2), n(v1, v2), n(v1, v2), 2, false, false},
		{"a tag running past the end", slices.Concat(v1, v2[:len(v2)-1]), n(v1), n(v1) + 10, 1, false, true},
		{"more tags than the bound", slices.Concat(bytes.Repeat(v2, core.MaxLeadingTags+1), units(4, false)), int64(core.MaxLeadingTags * len(v2)),
			int64(core.MaxLeadingTags * len(v2)), core.MaxLeadingTags, false, true},
		{"a header frame where the frames end", slices.Concat(v2, ov(40), units(10, true)), n(v2, ov(40)), n(v2, ov(40)), 2, true, false},
		{"a header frame where the frames end, the size landing nowhere", slices.Concat(ov(44), units(10, true)), n(ov(44)), n(ov(44)), 1, true, false},
		{"a header frame where the frames end, the size past the end", slices.Concat(ov(400), units(10, true)), n(ov(400)), n(ov(400)), 1, true, false},
		{"frames running to where the size lands on a frame", slices.Concat(ov(24), units(10, false)), n(ov(24)), n(ov(24)), 1, true, false},
		{"frames running to where the size lands on a tag", slices.Concat(ov(24), units(3, false), v2, units(4, false)), n(ov(24)), n(ov(24)), 1, true, false},
		{"frames running to the end", slices.Concat(ov(24), units(3, false)), n(ov(24)), n(ov(24)), 1, true, false},
		{"frames that do not meet where the size lands on a frame", slices.Concat(ov(20), units(2, false), junk[:4], units(10, false)), n(ov(20)) + 20, n(ov(20)), 1, true, false},
		{"frames of no stream where the frames end", slices.Concat(ov(40), junk, units(10, false)), n(ov(40)) + 40, n(ov(40)), 1, true, false},
		{"a size landing nowhere", slices.Concat(ov(44), units(10, false)), n(ov(44)) + 44, n(ov(44)), 1, false, false},
		{"a size past the end", slices.Concat(ov(400), units(10, false)), 0, n(ov(400)), 0, false, true},
		{"frame sizes read two ways nothing tells apart", slices.Concat(tied, stale, units(10, true)), n(tied, stale) + 24, n(tied), 1, true, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := unitStream{data: c.data, end: int64(len(c.data))}
			p, err := PassJoint(core.BytesSource(c.data), 0, int64(len(c.data)), bits.DefaultLimits, s)
			if want := (JointPass{At: c.at, From: c.from, Tags: c.tags, On: c.on, Stopped: c.stopped}); err != nil || p != want {
				t.Errorf("PassJoint = %+v, %v; want %+v", p, err, want)
			}
		})
	}
	data := slices.Concat(v1, v2, units(4, false))
	s := unitStream{data: data, end: int64(len(data))}
	if _, err := PassJoint(core.BytesSource(data), 0, int64(len(data)), bits.Limits{MaxAllocBytes: 64}, s); !errors.Is(err, waxerr.ErrSizeTooLarge) {
		t.Errorf("a header read over the limit: err = %v, want declared size too large", err)
	}
	// The headers lie inside the file, so a read of one that fails is an error; one past the end of
	// the file is no tag.
	if _, err := PassJoint(&testfile.Faulty{Src: core.BytesSource(data), Fails: testfile.From(int64(len(v1)))}, 0, int64(len(data)), bits.DefaultLimits, s); !errors.Is(err, syscall.EIO) {
		t.Errorf("a header read failing inside the file: err = %v, want the read's own failure", err)
	}
	if p, err := PassJoint(core.BytesSource(v1[:100]), 0, 200, bits.DefaultLimits, unitStream{data: v1[:100], end: 100}); err != nil || p != (JointPass{}) {
		t.Errorf("a header past the end of the file: %+v, %v; want no tag", p, err)
	}
}

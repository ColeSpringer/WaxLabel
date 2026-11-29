package id3

import (
	"bytes"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/colespringer/waxlabel/internal/bits"
	"github.com/colespringer/waxlabel/internal/core"
	"github.com/colespringer/waxlabel/internal/testfile"
	"github.com/colespringer/waxlabel/waxerr"
)

// readingEnds are the ends of readings by sync-safe and by plain frame sizes, the one end both
// where the sizes read one way, and -1 for none.
func readingEnds(readings []core.ContentReading) (safe, plain int64) {
	safe, plain = -1, -1
	for _, r := range readings {
		if r.Alt {
			plain = r.End
		} else {
			safe = r.End
		}
	}
	if plain < 0 {
		plain = safe
	}
	return safe, plain
}

// readCounter counts the bytes read from a source.
type readCounter struct {
	core.ReaderAtSized
	n int
}

func (r *readCounter) ReadAt(p []byte, off int64) (int, error) {
	r.n += len(p)
	return r.ReaderAtSized.ReadAt(p, off)
}

// ContentEnd steps a tag's frames by their headers, as its version and flags lay them out, to where
// they and the zeros behind them end: at another tag, at a stream a registered codec sniffs (the
// marker codec's "MARK", a valid frame ID), at a header that is no frame's, at a frame or header the
// bound cuts. A v2.4 tag gives the end by sync-safe sizes and the end by plain ones. A tag whose
// frames cannot be stepped unread gives none (-1). The tag is then read up to either end by the
// frames the walk stepped over, with nothing left unread.
func TestContentEnd(t *testing.T) {
	stream := []byte("MARK\x00\x00\x00\x04\x00\x00data and more of the stream")
	title := func(v byte) []byte { return testfile.TextFrame(v, "TIT2", "Title") }
	tag22 := func(flags byte, frames ...[]byte) []byte {
		t := testfile.ID3v2(2, frames...)
		t[5] = flags
		return t
	}
	title22 := []byte("TT2\x00\x00\x06\x00Title")
	flagged := func(v, flags byte, body ...[]byte) []byte {
		t := testfile.ID3v2(v, body...)
		t[5] = flags
		return t
	}
	long := strings.Repeat("c", 300) // 305 bytes of frame: [0 0 2 49] sync-safe, [0 0 1 49] plain
	comment := func(size []byte) []byte {
		return slices.Concat([]byte("COMM"), size, []byte{0, 0}, []byte("\x00eng\x00"), []byte(long))
	}
	safe4 := testfile.ID3v2(4, title(4), comment(testfile.Syncsafe(305)))
	plain4 := testfile.ID3v2(4, title(4), comment(testfile.BE32(305)))
	commAt := 10 + len(title(4))
	footer := []byte{'3', 'D', 'I', 4, 0, hdrFooter, 0, 0, 0, 0}
	t3 := testfile.ID3v2(3, title(3))
	n3 := len(t3)
	cut := slices.Concat(t3, []byte("TALB"), testfile.BE32(100), []byte{0, 0}, []byte("short"))
	three := testfile.ID3v2(3, title(3), title(3), title(3))
	two := testfile.ID3v2(3, title(3), title(3))
	for _, c := range []struct {
		name        string
		data        []byte
		bound       int // 0: the end of data
		limits      bits.Limits
		safe, plain int
		err         error
	}{
		{"ID3v2.2", slices.Concat(tag22(0, title22), stream), 0, bits.Limits{}, 10 + len(title22), 10 + len(title22), nil},
		{"ID3v2.3", slices.Concat(t3, stream), 0, bits.Limits{}, n3, n3, nil},
		{"ID3v2.4, sizes that read one way", slices.Concat(testfile.ID3v2(4, title(4)), stream), 0, bits.Limits{}, n3, n3, nil},
		{"ID3v2.4 sync-safe sizes", slices.Concat(safe4, stream), 0, bits.Limits{}, len(safe4), commAt, nil},
		{"ID3v2.4 plain sizes", slices.Concat(plain4, stream), 0, bits.Limits{}, commAt + 10 + 177, len(plain4), nil},
		{"ID3v2.4 unsynchronised frames", slices.Concat(flagged(4, hdrUnsync, title(4)), stream), 0, bits.Limits{}, n3, n3, nil},

		{"padding, then a stream", slices.Concat(t3, make([]byte, 50), stream), 0, bits.Limits{}, n3 + 50, n3 + 50, nil},
		{"padding to the bound", slices.Concat(t3, make([]byte, 50)), 0, bits.Limits{}, n3 + 50, n3 + 50, nil},
		{"padding past the bound", slices.Concat(t3, make([]byte, 50)), n3 + 20, bits.Limits{}, n3 + 20, n3 + 20, nil},
		{"another tag", slices.Concat(t3, t3, stream), 0, bits.Limits{}, n3, n3, nil},
		// "ID3" is a valid v2.2 frame ID, and the header's next three bytes a size of 128 KiB.
		{"another tag, behind an ID3v2.2 one", slices.Concat(tag22(0, title22), tag22(0), make([]byte, 140<<10)), 0, bits.Limits{}, 10 + len(title22), 10 + len(title22), nil},
		{"the stream's marker, which reads as a frame", slices.Concat(t3, stream), 0, bits.Limits{}, n3, n3, nil},
		{"an ID outside printable ASCII", slices.Concat(t3, []byte{0xFF, 0xFB, 0x90, 0x00, 1, 2, 3, 4, 5, 6, 7}), 0, bits.Limits{}, n3, n3, nil},
		{"a frame the bound cuts", cut, 0, bits.Limits{}, n3, n3, nil},
		{"a frame that fits the file, not the bound", slices.Concat(two, stream), len(two) - 4, bits.Limits{}, n3, n3, nil},
		{"a header the bound cuts", slices.Concat(t3, []byte("TAL")), 0, bits.Limits{}, n3, n3, nil},

		{"ID3v2.3 extended header", slices.Concat(flagged(3, hdrExtHeader, testfile.BE32(6), make([]byte, 6), title(3)), stream), 0, bits.Limits{}, n3 + 10, n3 + 10, nil},
		{"ID3v2.4 extended header", slices.Concat(flagged(4, hdrExtHeader, testfile.Syncsafe(6), []byte{1, 0}, title(4)), stream), 0, bits.Limits{}, n3 + 6, n3 + 6, nil},
		// The frames are walked from the extended header's own bytes, as ParseTag walks them: one zero.
		{"an extended header past the bound", slices.Concat(flagged(3, hdrExtHeader, testfile.BE32(1<<20), title(3)), stream), 0, bits.Limits{}, 11, 11, nil},
		{"a footer", slices.Concat(flagged(4, hdrFooter, title(4)), footer, stream), 0, bits.Limits{}, n3 + 10, n3 + 10, nil},
		{"a footer behind padding", slices.Concat(flagged(4, hdrFooter, title(4)), make([]byte, 30), footer, stream), 0, bits.Limits{}, n3 + 40, n3 + 40, nil},
		{"a footer flagged, none there", slices.Concat(flagged(4, hdrFooter, title(4)), stream), 0, bits.Limits{}, n3, n3, nil},
		{"a footer there, none flagged", slices.Concat(testfile.ID3v2(4, title(4)), footer, stream), 0, bits.Limits{}, n3, n3, nil},
		{"a footer of a version that has none", slices.Concat(flagged(3, hdrFooter, title(3)), footer, stream), 0, bits.Limits{}, n3, n3, nil},
		// The frames end where the header places the footer, as ParseTag ends them.
		{"a frame running into the footer's place", slices.Concat(flagged(4, hdrFooter, title(4), []byte("PRIV"), testfile.Syncsafe(25), make([]byte, 22)), stream), 0, bits.Limits{}, n3, n3, nil},
		{"a footer of another version behind padding", slices.Concat(flagged(4, hdrFooter, title(4)), make([]byte, 30), []byte("3DIA\x00\x10\x00\x00\x00\x00"), stream), 0, bits.Limits{}, n3 + 30, n3 + 30, nil},

		{"a major version no specification defines", slices.Concat(testfile.ID3v2(5, title(4)), stream), 0, bits.Limits{}, -1, -1, nil},
		{"the ID3v2.2 compression flag", slices.Concat(tag22(hdrCompression, title22), stream), 0, bits.Limits{}, -1, -1, nil},
		{"whole-tag unsynchronisation", slices.Concat(flagged(3, hdrUnsync, title(3)), stream), 0, bits.Limits{}, -1, -1, nil},
		{"no tag", stream, 0, bits.Limits{}, -1, -1, nil},

		{"as many frames as the limit", slices.Concat(two, stream), 0, bits.Limits{MaxElements: 2}, len(two), len(two), nil},
		{"a frame over the limit", slices.Concat(three, stream), 0, bits.Limits{MaxElements: 2}, -1, -1, waxerr.ErrSizeTooLarge},
		{"a window within the allocation limit", slices.Concat(three, make([]byte, 3000), stream), 0, bits.Limits{MaxAllocBytes: 1024}, len(three) + 3000, len(three) + 3000, nil},
		{"a window over the allocation limit", slices.Concat(t3, make([]byte, 3000), stream), 0, bits.Limits{MaxAllocBytes: 16}, -1, -1, waxerr.ErrSizeTooLarge},
	} {
		t.Run(c.name, func(t *testing.T) {
			bound := len(c.data)
			if c.bound > 0 {
				bound = c.bound
			}
			readings, err := ContentEnd(core.BytesSource(c.data), 0, int64(bound), c.limits)
			if !errors.Is(err, c.err) {
				t.Fatalf("err = %v, want %v", err, c.err)
			}
			if safe, plain := readingEnds(readings); safe != int64(c.safe) || plain != int64(c.plain) {
				t.Fatalf("ends %d (sync-safe) and %d (plain), want %d and %d", safe, plain, c.safe, c.plain)
			}
			for _, r := range readings {
				tg, err := parseClipped(c.data[:r.End], r.Alt, c.limits.MaxElements)
				if err != nil {
					t.Fatalf("the tag read up to %d: %v", r.End, err)
				}
				if id, n := tg.MalformedTail(); id != "" {
					t.Errorf("the tag read up to %d leaves %d byte(s) from %q unread", r.End, n, id)
				}
			}
		})
	}
}

// A v2.4 tag's two readings come likelier first: one whose walk ends where a stream begins ahead of
// one whose walk ends on bytes no frame holds, then the one stepping over more frames of a known
// ID, then the sync-safe one. Each reading's last frame is the one its walk ended with.
func TestContentEndOrdersItsReadings(t *testing.T) {
	title := testfile.TextFrame(4, "TIT2", "Title")
	long := strings.Repeat("c", 300)
	comment := func(size []byte) []byte {
		return slices.Concat([]byte("COMM"), size, []byte{0, 0}, []byte("\x00eng\x00"), []byte(long))
	}
	album := testfile.TextFrame(4, "TALB", "Album")
	stream, junk := []byte("MARK\x00\x00\x00\x04\x00\x00data"), []byte("\x01stale bytes no frame holds")
	// Read plain, a sync-safe 305 is 561 bytes, past what the source holds: that walk ends at TIT2.
	titleAt, commAt, albumAt := int64(10), int64(10+len(title)), int64(10+len(title)+10+305)
	for _, c := range []struct {
		name       string
		data       []byte
		plainFirst bool
		safeLast   int64
		plainLast  int64
	}{
		{"sync-safe sizes, the stream behind", slices.Concat(testfile.ID3v2(4, title, comment(testfile.Syncsafe(305))), stream), false, commAt, titleAt},
		{"sync-safe sizes, stale bytes behind", slices.Concat(testfile.ID3v2(4, title, comment(testfile.Syncsafe(305))), junk, stream), false, commAt, titleAt},
		{"plain sizes, the stream behind", slices.Concat(testfile.ID3v2(4, title, comment(testfile.BE32(305))), stream), true, commAt, commAt},
		// 200 sync-safe bytes read plain are 328: both walks step over both frames and end on stale bytes.
		{"sync-safe sizes both walks step over, stale bytes behind", slices.Concat(testfile.ID3v2(4, title, testfile.ID3Frame(4, "COMM", make([]byte, 200))),
			bytes.Repeat([]byte("stale tag bytes "), 20), stream), false, commAt, commAt},
		{"plain sizes, a frame more, stale bytes behind", slices.Concat(testfile.ID3v2(4, title, comment(testfile.BE32(305)), album), junk, stream), true, commAt, albumAt},
		{"sync-safe sizes, a frame more, stale bytes behind", slices.Concat(testfile.ID3v2(4, title, comment(testfile.Syncsafe(305)), album), junk, stream), false, albumAt, titleAt},
	} {
		t.Run(c.name, func(t *testing.T) {
			data := slices.Clone(c.data)
			copy(data[6:10], testfile.Syncsafe(1<<20))
			readings, err := ContentEnd(core.BytesSource(data), 0, int64(len(data)), bits.DefaultLimits)
			if err != nil || len(readings) != 2 || readings[0].Alt != c.plainFirst || readings[0].Alt == readings[1].Alt {
				t.Fatalf("readings %+v, %v; want two, the plain one first: %v", readings, err, c.plainFirst)
			}
			for _, r := range readings {
				if want := map[bool]int64{false: c.safeLast, true: c.plainLast}[r.Alt]; r.Last != want {
					t.Errorf("reading %+v ends with the frame at %d, want %d", r, r.Last, want)
				}
			}
		})
	}
}

// A cover is stepped over by its header: the walk reads a window where each header sits, not the
// body between them, and finds the stream behind a frame longer than any window.
func TestContentEndReadsNoFrameBody(t *testing.T) {
	cover := testfile.FrontCover("image/png", append(testfile.PNG(), make([]byte, 1<<20)...))
	tagBytes := testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "Title"), cover, testfile.TextFrame(3, "TALB", "Album"))
	src := &readCounter{ReaderAtSized: core.BytesSource(slices.Concat(tagBytes, []byte("MARK and its stream")))}
	readings, err := ContentEnd(src, 0, src.Size(), bits.DefaultLimits)
	if safe, plain := readingEnds(readings); err != nil || safe != int64(len(tagBytes)) || plain != safe {
		t.Fatalf("readings %+v, %v; want one ending at %d", readings, err, len(tagBytes))
	}
	if src.n > 2*contentWindow {
		t.Errorf("read %d bytes of a %d-byte tag, want two windows at most", src.n, len(tagBytes))
	}
	// Past the bound it reads no further than a sniff looks.
	small := testfile.ID3v2(3, testfile.TextFrame(3, "TIT2", "Title"))
	src = &readCounter{ReaderAtSized: core.BytesSource(slices.Concat(small, make([]byte, 4*contentWindow)))}
	readings, err = ContentEnd(src, 0, int64(len(small)), bits.DefaultLimits)
	if safe, _ := readingEnds(readings); err != nil || safe != int64(len(small)) || src.n > len(small)+core.SniffWindow {
		t.Errorf("end %d, %v, %d bytes read; want %d and no more than a sniff window past it", safe, err, src.n, len(small))
	}
}

// The clipped read of a tag takes its footer where the walk found it, behind the frames and their
// padding, and reads its sizes as it is told: the frames of a plain-size tag are not read by a size
// that happens to land on a known frame ID.
func TestParseClipped(t *testing.T) {
	title := testfile.TextFrame(4, "TIT2", "Title")
	footer := []byte{'3', 'D', 'I', 4, 0, hdrFooter, 0, 0, 0, 0}
	footed := slices.Concat(testfile.ID3v2(4, title), make([]byte, 30), footer)
	footed[5] = hdrFooter
	copy(footed[6:10], testfile.Syncsafe(1<<20))
	tg, err := parseClipped(footed, false, 0)
	if err != nil {
		t.Fatal(err)
	}
	if id, n := tg.MalformedTail(); id != "" || len(tg.Frames()) != 1 || tg.Padding() != 30 {
		t.Errorf("%d frame(s), padding %d, %d byte(s) unread from %q; want one frame, 30 bytes of padding and the footer", len(tg.Frames()), tg.Padding(), n, id)
	}
	// A region ParseTag is handed cut short, as a WAV chunk hands it, reads its footer the same way,
	// also where the header places the footer only 1 to 10 bytes on, as a size counting the footer
	// does.
	if tg, err = ParseTag(footed, 0); err != nil || tg.Padding() != 30 {
		t.Errorf("ParseTag of the cut region: %v, padding %d; want 30", err, tg.Padding())
	}
	for _, over := range []int{1, 5, 10} {
		short := slices.Clone(footed)
		copy(short[6:10], testfile.Syncsafe(len(title)+30+over))
		if tg, err = ParseTag(short, 0); err != nil || tg.Padding() != 30 {
			_, n := tg.MalformedTail()
			t.Errorf("ParseTag of a region the footer sits %d byte(s) short in: %v, padding %d, %d unread; want 30 and the footer", over, err, tg.Padding(), n)
		}
	}
	// Bytes the walk cannot read ahead of a footer stay unread, the footer with them.
	junk := slices.Concat(footed[:len(footed)-40], []byte("\x01junk"), footer)
	if tg, err = ParseTag(junk, 0); err != nil {
		t.Fatal(err)
	}
	if _, n := tg.MalformedTail(); n != 15 || tg.Padding() != 0 {
		t.Errorf("unread bytes ahead of a footer: %d unread, padding %d; want 15 unread", n, tg.Padding())
	}

	// 0x00000131 plain is 305 bytes, which end on a frame of no known ID; sync-safe it is 177, which
	// end on the "TALB" inside the body.
	body := slices.Concat(make([]byte, 177), []byte("TALB"), testfile.Syncsafe(118), []byte{0, 0}, make([]byte, 118))
	plain := testfile.ID3v2(4, slices.Concat([]byte("PRIV"), testfile.BE32(305), []byte{0, 0}, body), testfile.ID3Frame(4, "XABC", []byte("x")))
	copy(plain[6:10], testfile.Syncsafe(1<<20))
	tg, err = parseClipped(plain, true, 0)
	if err != nil {
		t.Fatal(err)
	}
	if fs := tg.Frames(); len(fs) != 2 || fs[0].ID != "PRIV" || len(fs[0].Body) != 305 || fs[1].ID != "XABC" {
		t.Errorf("frames %+v, want the 305-byte frame and the one behind it", fs)
	}
}

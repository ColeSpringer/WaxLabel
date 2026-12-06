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

// A v2.4 tag's two readings come likelier first. A size byte of 0x80 or more in a frame both walks
// step over ahead of where they part, which no sync-safe writer writes, puts the plain one first,
// though the sync-safe walk ends where a stream is sniffed. Else one whose walk ends where a stream
// begins comes ahead of one whose walk ends on bytes no frame holds, unless the frame where the walks
// part speaks for the other: a picture's image ending at its end, a character the sync-safe reading
// cuts, remains of an older tag in the bytes the plain reading alone takes, as stale bytes exactly as
// long as the readings differ, ending where the stream begins, may hold. Then the one stepping over
// more frames of a known ID. Where they tie, the frame where the walks part settles it, by the first
// of these that speaks: a data-length indicator, a picture's image ending at one reading's end, a
// character the sync-safe reading cuts, zero padding behind the sync-safe end, remains of an older
// tag behind a text frame. What none settles stays tied, the sync-safe reading first. Each
// reading's last frame is the one its walk ended with.
func TestContentEndOrdersItsReadings(t *testing.T) {
	title := testfile.TextFrame(4, "TIT2", "Title")
	long := strings.Repeat("c", 300)
	comment := func(size []byte) []byte {
		return slices.Concat([]byte("COMM"), size, []byte{0, 0}, []byte("\x00eng\x00"), []byte(long))
	}
	album := testfile.TextFrame(4, "TALB", "Album")
	stream, junk := []byte("MARK\x00\x00\x00\x04\x00\x00data"), []byte("\x01stale bytes no frame holds")
	stale := bytes.Repeat([]byte("stale tag bytes "), 20)
	// The frames below part the walks: 300 bytes read plain are 172 sync-safe, 205 sync-safe are 333
	// plain, 128 more either way.
	plainFrame := func(id string, flags byte, body []byte) []byte {
		return slices.Concat([]byte(id), testfile.BE32(len(body)), []byte{0, flags}, body)
	}
	safeFrame := func(id string, flags byte, body []byte) []byte {
		return testfile.ID3FrameFlags(4, id, [2]byte{0, flags}, body)
	}
	cs := func(n int) []byte { return bytes.Repeat([]byte("c"), n) }
	latin1 := func(n int) []byte { return slices.Concat([]byte("\x00eng\x00"), cs(n-5)) }
	// withDLI is a Latin-1 comment of n bytes in all behind a data-length indicator stating dli.
	withDLI := func(dli, n int) []byte {
		return slices.Concat(testfile.Syncsafe(dli), []byte("\x00eng\x00"), cs(n-9))
	}
	euro := "\xe2\x82\xac"
	utf8Comment := func(text string) []byte { return slices.Concat([]byte("\x03eng\x00"), []byte(text)) }
	// cover is a picture frame body of n bytes whose image, of the given head and tail, ends with it;
	// zeros at image offset zeroAt for ten bytes, none with zeroAt 0.
	cover := func(n int, mime string, head, tail []byte, zeroAt int) []byte {
		pre := slices.Concat([]byte{0}, []byte(mime), []byte{0, 3, 0})
		fill := bytes.Repeat([]byte{0xAB}, n-len(pre)-len(head)-len(tail))
		img := slices.Concat(head, fill, tail)
		if zeroAt > 0 {
			copy(img[zeroAt:], make([]byte, 10))
		}
		return slices.Concat(pre, img)
	}
	pngEnd := []byte("\x00\x00\x00\x00IEND\xae\x42\x60\x82")
	jpegEnd := []byte{0xFF, 0xD9}
	remains := slices.Concat(testfile.TextFrame(4, "TPE1", "OldArtist"), testfile.TextFrame(4, "TALB", "OldAlbum"))
	// A cover written plain whose body, where its size read sync-safe ends it, holds the stream's
	// marker.
	png := cover(300, "image/png", testfile.PNG(), pngEnd, 0)
	sniffed := slices.Concat(png[:172], stream, png[172+len(stream):])
	// A UTF-16 comment whose sync-safe end falls between the halves of a surrogate pair, and whose
	// plain end follows a character of one unit.
	pairs := slices.Concat([]byte("\x01eng\xff\xfe\x00\x00\xff\xfe"), bytes.Repeat([]byte("\x3d\xd8\x00\xde"), 41), bytes.Repeat([]byte("A\x00"), 63))
	// The same behind a description with no byte-order mark: the text's own gives the order.
	bareDesc := slices.Concat([]byte("\x01eng\x00\x00\xff\xfeB\x00"), bytes.Repeat([]byte("\x3d\xd8\x00\xde"), 41), bytes.Repeat([]byte("A\x00"), 63))
	// Read plain, a sync-safe 305 is 561 bytes, past what the source holds: that walk ends with the
	// COMM, whose ID bears out the TIT2 ahead of it.
	commAt, albumAt := int64(10+len(title)), int64(10+len(title)+10+305)
	for _, c := range []struct {
		name       string
		data       []byte
		plainFirst bool
		tied       bool
		safeLast   int64
		plainLast  int64
	}{
		{"sync-safe sizes, the stream behind", slices.Concat(testfile.ID3v2(4, title, comment(testfile.Syncsafe(305))), stream), false, false, commAt, commAt},
		{"sync-safe sizes, stale bytes behind", slices.Concat(testfile.ID3v2(4, title, comment(testfile.Syncsafe(305))), junk, stream), false, false, commAt, commAt},
		{"plain sizes, the stream behind", slices.Concat(testfile.ID3v2(4, title, comment(testfile.BE32(305))), stream), true, false, commAt, commAt},
		// 200 sync-safe bytes read plain are 328: both walks step over both frames and end on stale bytes.
		{"sync-safe sizes both walks step over, stale bytes behind", slices.Concat(testfile.ID3v2(4, title, testfile.ID3Frame(4, "COMM", make([]byte, 200))),
			bytes.Repeat([]byte("stale tag bytes "), 20), stream), false, true, commAt, commAt},
		{"plain sizes, a frame more, stale bytes behind", slices.Concat(testfile.ID3v2(4, title, comment(testfile.BE32(305)), album), junk, stream), true, false, commAt, albumAt},
		{"sync-safe sizes, a frame more, stale bytes behind", slices.Concat(testfile.ID3v2(4, title, comment(testfile.Syncsafe(305)), album), junk, stream), false, false, albumAt, commAt},
		{"plain sizes, stale bytes behind", slices.Concat(testfile.ID3v2(4, title, comment(testfile.BE32(305))), junk, stream), false, true, commAt, commAt},

		{"a data-length indicator, plain", slices.Concat(testfile.ID3v2(4, title, plainFrame("COMM", 0x01, withDLI(296, 300))), junk, stream), true, false, commAt, commAt},
		{"a data-length indicator, sync-safe", slices.Concat(testfile.ID3v2(4, title, safeFrame("COMM", 0x01, withDLI(201, 205))), stale, stream), false, false, commAt, commAt},
		{"a data-length indicator beside the unsynchronisation flag", slices.Concat(testfile.ID3v2(4, title, safeFrame("COMM", 0x03, withDLI(201, 205))), stale, stream), false, true, commAt, commAt},
		{"a data-length indicator of a compressed frame", slices.Concat(testfile.ID3v2(4, title, safeFrame("COMM", 0x09, withDLI(201, 205))), stale, stream), false, true, commAt, commAt},
		{"a PNG ending with the plain reading", slices.Concat(testfile.ID3v2(4, title, plainFrame("APIC", 0, cover(300, "image/png", testfile.PNG(), pngEnd, 0))), junk, stream), true, false, commAt, commAt},
		{"a JPEG ending with the sync-safe reading", slices.Concat(testfile.ID3v2(4, title, safeFrame("APIC", 0, cover(205, "image/jpeg", testfile.JPEG(), jpegEnd, 0))), stale, stream), false, false, commAt, commAt},
		{"a character the sync-safe reading cuts", slices.Concat(testfile.ID3v2(4, title, plainFrame("COMM", 0, utf8Comment(strings.Repeat(euro, 98)))), junk, stream), true, false, commAt, commAt},
		{"a surrogate pair the sync-safe reading cuts", slices.Concat(testfile.ID3v2(4, title, plainFrame("COMM", 0, pairs)), junk, stream), true, false, commAt, commAt},
		{"a surrogate pair cut behind a description with no byte-order mark", slices.Concat(testfile.ID3v2(4, title, plainFrame("COMM", 0, bareDesc)), junk, stream), true, false, commAt, commAt},
		{"a character the plain reading cuts too", slices.Concat(testfile.ID3v2(4, title, plainFrame("COMM", 0, utf8Comment(strings.Repeat(euro, 98)+euro[:1]))), junk, stream), false, true, commAt, commAt},
		{"whole characters written sync-safe", slices.Concat(testfile.ID3v2(4, title, safeFrame("COMM", 0, utf8Comment(strings.Repeat(euro, 66)+"cc"))), stale, stream), false, true, commAt, commAt},
		{"zero padding past the plain end, the stream behind", slices.Concat(testfile.ID3v2(4, title, safeFrame("COMM", 0, latin1(205))), make([]byte, 300), stream), false, false, commAt, commAt},
		{"ten zeros behind the sync-safe end, stale bytes behind the plain one", slices.Concat(testfile.ID3v2(4, title, safeFrame("COMM", 0, latin1(205))), make([]byte, 40), stale, stream), false, false, commAt, commAt},
		{"remains of a tag behind a text frame", slices.Concat(testfile.ID3v2(4, title, safeFrame("COMM", 0, latin1(205))), []byte{1, 2}, remains, stale, stream), false, false, commAt, commAt},
		{"a size byte of 0x80 or more ahead of the frame where the walks part", slices.Concat(testfile.ID3v2(4, title, plainFrame("COMM", 0, latin1(200)),
			plainFrame("COMM", 0, latin1(300))), junk, stream), true, false, commAt + 210, commAt + 210},
		{"a size byte of 0x80 or more outranks a stream sniffed where the sync-safe walk ends", slices.Concat(testfile.ID3v2(4, title,
			plainFrame("COMM", 0, latin1(200)), plainFrame("APIC", 0, slices.Concat(cover(300, "image/png", testfile.PNG(), pngEnd, 0)[:172], stream,
				cover(300, "image/png", testfile.PNG(), pngEnd, 0)[172+len(stream):]))), junk, stream), true, false, commAt + 210, commAt + 210},
		{"remains of a tag behind a binary frame", slices.Concat(testfile.ID3v2(4, title, safeFrame("PRIV", 0, cs(205))), []byte{1, 2}, remains, stale, stream), false, true, commAt, commAt},

		// 128 stale bytes behind a frame written sync-safe end where its size read plain ends it, on the
		// stream.
		{"text the plain reading takes up to where the stream begins", slices.Concat(testfile.ID3v2(4, title, safeFrame("COMM", 0, latin1(205))), stale[:128], stream), true, false, commAt, commAt},
		{"a JPEG ending with the sync-safe reading, the plain one ending where the stream begins", slices.Concat(testfile.ID3v2(4, title,
			safeFrame("APIC", 0, cover(205, "image/jpeg", testfile.JPEG(), jpegEnd, 0))), stale[:128], stream), false, false, commAt, commAt},
		{"remains of a tag in the bytes the plain reading takes up to where the stream begins", slices.Concat(testfile.ID3v2(4, title,
			safeFrame("COMM", 0, latin1(205))), []byte{1, 2}, remains, stale[:128-2-len(remains)], stream), false, false, commAt, commAt},
		{"a PNG ending with the plain reading, the sync-safe one ending where a stream is sniffed", slices.Concat(testfile.ID3v2(4, title, plainFrame("APIC", 0, sniffed)), junk, stream), true, false, commAt, commAt},

		// A higher sign outranks a lower one that points the other way.
		{"a data-length indicator outranks zero padding", slices.Concat(testfile.ID3v2(4, title, plainFrame("COMM", 0x01, slices.Concat(withDLI(296, 172), make([]byte, 128)))), junk, stream), true, false, commAt, commAt},
		{"a picture outranks zero padding", slices.Concat(testfile.ID3v2(4, title, plainFrame("APIC", 0, cover(300, "image/png", testfile.PNG(), pngEnd, 172-13))), junk, stream), true, false, commAt, commAt},
		{"a cut character outranks remains of a tag", slices.Concat(testfile.ID3v2(4, title, plainFrame("COMM", 0, utf8Comment(strings.Repeat(euro, 56)+string(remains)+strings.Repeat("c", 87)))), junk, stream), true, false, commAt, commAt},
	} {
		t.Run(c.name, func(t *testing.T) {
			data := slices.Clone(c.data)
			copy(data[6:10], testfile.Syncsafe(1<<20))
			readings, err := ContentEnd(core.BytesSource(data), 0, int64(len(data)), bits.DefaultLimits)
			if err != nil || len(readings) != 2 || readings[0].Alt != c.plainFirst || readings[0].Alt == readings[1].Alt {
				t.Fatalf("readings %+v, %v; want two, the plain one first: %v", readings, err, c.plainFirst)
			}
			if readings[0].Tied != c.tied || readings[1].Tied {
				t.Errorf("readings %+v; want the first tied: %v", readings, c.tied)
			}
			for _, r := range readings {
				if want := map[bool]int64{false: c.safeLast, true: c.plainLast}[r.Alt]; r.Last != want {
					t.Errorf("reading %+v ends with the frame at %d, want %d", r, r.Last, want)
				}
			}
		})
	}
}

// Each reading's last frame is the first whose size nothing bears out: a frame of a known ID bears
// out the one ahead of it though its own size runs past what the tag holds, and the IDs of v2.2 are
// known. Where that frame ends is given for a frame of a known ID, whether a frame lies ahead of it,
// where the readings part where the sizes read two ways, and whether a reading ends where a stream
// begins.
func TestContentEndBearsOutTheFramesAheadOfTheLast(t *testing.T) {
	stream := []byte("MARK\x00\x00\x00\x04\x00\x00data and more of the stream")
	title := func(v byte) []byte { return testfile.TextFrame(v, "TIT2", "Title") }
	// runsOn is a frame of id whose size runs 100 bytes past the 10 its body holds.
	runsOn := func(v byte, id string) []byte {
		size := testfile.BE32(110)
		if v == 4 {
			size = testfile.Syncsafe(110)
		}
		return slices.Concat([]byte(id), size, []byte{0, 0}, []byte("\x00Tag Album"))
	}
	runsOn22 := []byte("TAL\x00\x00\x6e\x00Tag Album")
	tag22 := slices.Concat(testfile.ID3v2(2, []byte("TT2\x00\x00\x06\x00Title"), runsOn22), stream)
	extended := testfile.ID3v2(3, testfile.BE32(6), make([]byte, 6), runsOn(3, "TALB"))
	extended[5] = hdrExtHeader
	// A PRIV written with a plain size of 300, which reads 172 sync-safe, where its body holds a TALB
	// header running on to where it ends: both readings step on to the TPE1 behind it, which runs on.
	parted := slices.Concat(bytes.Repeat([]byte{0xAB}, 172), []byte("TALB"), testfile.Syncsafe(118), []byte{0, 0}, bytes.Repeat([]byte{0xAB}, 118))
	partedAt := int64(10 + len(title(4)) + 10 + len(parted))
	long := slices.Concat([]byte("\x00eng\x00"), bytes.Repeat([]byte("c"), 300))
	titled := int64(10 + len(title(3)))
	type reading struct {
		last, lastEnd int64
		borne         bool
		part          int64
		landed        bool
	}
	for _, c := range []struct {
		name        string
		data        []byte
		safe, plain reading // plain is safe's where the sizes read one way
	}{
		{"a frame running on behind one of a known ID", slices.Concat(testfile.ID3v2(3, title(3), runsOn(3, "TALB")), stream),
			reading{titled, titled + 120, true, 0, false}, reading{titled, titled + 120, true, 0, false}},
		{"ID3v2.2 frames, one running on", tag22, reading{22, 22 + 6 + 110, true, 0, false}, reading{22, 22 + 6 + 110, true, 0, false}},
		{"a frame of an unknown ID behind a known one", slices.Concat(testfile.ID3v2(3, title(3), testfile.ID3Frame(3, "ZZZZ", []byte("body")), testfile.TextFrame(3, "TALB", "Album")), stream),
			reading{10, titled, false, 0, true}, reading{10, titled, false, 0, true}},
		{"a last frame of an unknown ID behind one of a known ID", slices.Concat(testfile.ID3v2(3, title(3), testfile.TextFrame(3, "TALB", "Album"), testfile.ID3Frame(3, "ZZZZ", []byte("body"))), stream),
			reading{titled, titled + 16, true, 0, true}, reading{titled, titled + 16, true, 0, true}},
		{"a lone frame of an unknown ID", slices.Concat(testfile.ID3v2(3, testfile.ID3Frame(3, "ZZZZ", []byte("body"))), stream), reading{10, 0, false, 0, true}, reading{10, 0, false, 0, true}},
		{"a first frame running on", slices.Concat(testfile.ID3v2(3, runsOn(3, "TALB")), stream), reading{10, 130, false, 0, false}, reading{10, 130, false, 0, false}},
		{"an extended header, then a first frame running on", slices.Concat(extended, stream), reading{20, 140, false, 0, false}, reading{20, 140, false, 0, false}},
		{"readings that part ahead of a frame running on", slices.Concat(testfile.ID3v2(4, title(4), slices.Concat([]byte("PRIV"), testfile.BE32(300), []byte{0, 0}, parted), runsOn(4, "TPE1")), stream),
			reading{partedAt, partedAt + 120, true, titled, false}, reading{partedAt, partedAt + 120, true, titled, false}},
		{"readings that part at the last frame", slices.Concat(testfile.ID3v2(4, title(4), testfile.ID3Frame(4, "COMM", long)), stream),
			reading{titled, titled + 10 + 305, true, titled, true}, reading{titled, titled + 10 + 561, true, titled, false}},
	} {
		t.Run(c.name, func(t *testing.T) {
			data := slices.Clone(c.data)
			copy(data[6:10], testfile.Syncsafe(1<<20))
			readings, err := ContentEnd(core.BytesSource(data), 0, int64(len(data)), bits.DefaultLimits)
			if err != nil || len(readings) == 0 {
				t.Fatalf("readings %+v, %v", readings, err)
			}
			for _, r := range readings {
				want := c.safe
				if r.Alt {
					want = c.plain
				}
				if got := (reading{r.Last, r.LastEnd, r.Borne, r.Part, r.Landed}); got != want {
					t.Errorf("reading %+v: last frame at %d ending at %d, a frame ahead %v, readings parting at %d, ending where a stream begins %v; want %+v",
						r, got.last, got.lastEnd, got.borne, got.part, got.landed, want)
				}
			}
		})
	}
}

// A first reading that leads on hard evidence is marked so: a size byte of 0x80 or more in a frame
// ahead of where the readings part, which no sync-safe writer writes, or the parting frame's own
// bytes, a cover's image ending where one reading ends the frame, a data-length indicator stating
// one reading's size or a character the other reading cuts; and one that leads though the other's
// walk ends where a stream begins, on a cover's image or remains of an older tag in the bytes only
// that other reading takes. One that leads on where its walk ends, or on zero padding behind the
// sync-safe end, is not.
func TestContentEndMarksHardEvidence(t *testing.T) {
	title := testfile.TextFrame(4, "TIT2", "Title")
	plainFrame := func(id string, n int) []byte {
		return slices.Concat([]byte(id), testfile.BE32(n), []byte{0, 0}, []byte("\x00eng\x00"), bytes.Repeat([]byte("c"), n-5))
	}
	pngEnd := []byte("\x00\x00\x00\x00IEND\xae\x42\x60\x82")
	cover := slices.Concat([]byte("\x00image/png\x00\x03\x00"), testfile.PNG())
	cover = slices.Concat(cover, bytes.Repeat([]byte{0xAB}, 300-len(cover)-len(pngEnd)), pngEnd)
	dli := testfile.ID3FrameFlags(4, "COMM", [2]byte{0, 0x01}, slices.Concat(testfile.Syncsafe(201), []byte("\x00eng\x00"), bytes.Repeat([]byte("c"), 196)))
	comment := testfile.ID3Frame(4, "COMM", slices.Concat([]byte("\x00eng\x00"), bytes.Repeat([]byte("c"), 200)))
	euros := slices.Concat([]byte("COMM\x00\x00\x01\x2b\x00\x00\x03eng\x00"), bytes.Repeat([]byte("\xe2\x82\xac"), 98)) // 299 bytes, plain
	stream, junk := []byte("MARK\x00\x00\x00\x04\x00\x00data"), []byte("\x01stale bytes no frame holds")
	stale := bytes.Repeat([]byte("stale tag bytes "), 20)
	// 205 sync-safe bytes are 333 plain: 128 stale bytes behind such a frame end where the plain
	// reading ends it.
	jpeg := slices.Concat([]byte("\x00image/jpeg\x00\x03\x00"), testfile.JPEG())
	jpeg = slices.Concat(jpeg, bytes.Repeat([]byte{0xAB}, 205-len(jpeg)-2), []byte{0xFF, 0xD9})
	remains := slices.Concat([]byte{1, 2}, testfile.TextFrame(4, "TPE1", "OldArtist"), testfile.TextFrame(4, "TALB", "OldAlbum"))
	sniffed := slices.Concat(cover[:172], stream, cover[172+len(stream):])
	for _, c := range []struct {
		name             string
		data             []byte
		plainFirst, hard bool
	}{
		{"a size byte of 0x80 or more ahead of where they part", slices.Concat(testfile.ID3v2(4, title, plainFrame("USLT", 200), plainFrame("COMM", 300)), junk, stream), true, true},
		{"a cover's image ending where the plain reading ends it", slices.Concat(testfile.ID3v2(4, title, slices.Concat([]byte("APIC"), testfile.BE32(300), []byte{0, 0}, cover)), junk, stream), true, true},
		{"a cover's image ending where the sync-safe reading ends it, the plain one where the stream begins", slices.Concat(testfile.ID3v2(4, title,
			testfile.ID3Frame(4, "APIC", jpeg)), stale[:128], stream), false, true},
		{"remains of a tag in the bytes the plain reading takes up to where the stream begins", slices.Concat(testfile.ID3v2(4, title, comment),
			remains, stale[:128-len(remains)], stream), false, true},
		{"a cover's image ending where the plain reading ends it, the sync-safe one where a stream is sniffed", slices.Concat(testfile.ID3v2(4, title,
			slices.Concat([]byte("APIC"), testfile.BE32(300), []byte{0, 0}, sniffed)), junk, stream), true, true},
		{"a data-length indicator stating the sync-safe size", slices.Concat(testfile.ID3v2(4, title, dli), stale, stream), false, true},
		{"a character the sync-safe reading cuts", slices.Concat(testfile.ID3v2(4, title, euros), junk, stream), true, true},
		{"plain sizes that end where the stream begins", slices.Concat(testfile.ID3v2(4, title, plainFrame("COMM", 305)), stream), true, false},
		{"zero padding behind the sync-safe end", slices.Concat(testfile.ID3v2(4, title, comment), make([]byte, 300), stream), false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			data := slices.Clone(c.data)
			copy(data[6:10], testfile.Syncsafe(1<<20))
			readings, err := ContentEnd(core.BytesSource(data), 0, int64(len(data)), bits.DefaultLimits)
			if err != nil || len(readings) != 2 || readings[0].Alt != c.plainFirst || readings[0].Hard != c.hard || readings[1].Hard {
				t.Errorf("readings %+v, %v; want the plain one first %v, hard evidence %v", readings, err, c.plainFirst, c.hard)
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

// A tie is settled in reads of the order of the tag's bytes, though every 10 bytes the plain reading
// alone takes open a frame of a known ID whose size, landing far past them on no frame, is looked
// at.
func TestContentEndSettlesATieInLinearReads(t *testing.T) {
	comment := slices.Concat([]byte("COMM\x00\x00\x40\x00\x00\x00\x00eng\x00"), bytes.Repeat([]byte("c"), 8192-5)) // 8192 sync-safe, 16384 plain
	far := slices.Concat([]byte("TALB"), testfile.Syncsafe(70000), []byte{0, 0})
	data := slices.Concat(testfile.ID3v2(4, testfile.TextFrame(4, "TIT2", "Title"), comment), []byte{1}, bytes.Repeat(far, 900),
		bytes.Repeat([]byte("x"), 80000), []byte("MARK\x00\x00\x00\x04\x00\x00data"))
	copy(data[6:10], testfile.Syncsafe(1<<20))
	src := &readCounter{ReaderAtSized: core.BytesSource(data)}
	readings, err := ContentEnd(src, 0, src.Size(), bits.DefaultLimits)
	if err != nil || len(readings) != 2 || !readings[0].Tied {
		t.Fatalf("readings %+v, %v; want two, tied", readings, err)
	}
	if src.n > 4*len(data) {
		t.Errorf("read %d bytes of a %d-byte source, want at most four times it", src.n, len(data))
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

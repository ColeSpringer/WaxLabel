package waxlabel_test

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	wl "github.com/colespringer/waxlabel"
	"github.com/colespringer/waxlabel/internal/testfile"
	"github.com/colespringer/waxlabel/tag"
	"github.com/colespringer/waxlabel/waxerr"
)

// A write whose output a 32-bit size or offset field cannot hold is a write the file cannot take,
// refused as content too large, not as a size the file declares past the read limit, and it stays
// refused under both drop options. The files are sparse: their audio is zeros no test holds. A
// moov past its size field is pinned in internal/mp4, since a parse hashes all of a moov that large.
func TestWritesPastA32BitFieldAreContentTooLarge(t *testing.T) {
	be32 := func(n uint32) []byte { return binary.BigEndian.AppendUint32(nil, n) }
	le32 := func(n uint32) []byte { return binary.LittleEndian.AppendUint32(nil, n) }
	udta := testfile.MP4Atom("udta", testfile.MP4Meta(testfile.MP4HdlrMdir(), testfile.MP4Ilst(testfile.MP4Text("\xa9nam", "T"))))
	// Each leaves 0x100 bytes or fewer of its field's range, less than the title below takes.
	const near = 0xFFFFFF00
	wav := func() sparse {
		head := slices.Concat([]byte("RIFF"), le32(4+24+8+near), []byte("WAVE"), testfile.WAVFmtPCM(), []byte("data"), le32(near))
		return sparse{size: int64(len(head)) + near, pieces: map[int64][]byte{0: head}}
	}
	aiff := func() sparse {
		comm := testfile.COMM(2, (near-8)/4, 16, 44100)
		head := slices.Concat([]byte("FORM"), be32(uint32(4+len(comm)+8)+near), []byte("AIFF"), comm, []byte("SSND"), be32(near))
		return sparse{size: int64(len(head)) + near, pieces: map[int64][]byte{0: head}}
	}
	// The chunks sit at the start of an mdat behind the moov and at near.
	offset := func() sparse {
		lead := func(first uint32) []byte {
			stco := testfile.MP4Atom("stco", slices.Concat(make([]byte, 4), be32(2), be32(first), be32(near)))
			trak := testfile.MP4Trak("soun", 1, slices.Concat(testfile.MP4StsdAudio(), stco))
			return slices.Concat(testfile.MP4Ftyp(), testfile.MP4Atom("moov", slices.Concat(trak, udta)))
		}
		const mdat = near + 0x80
		head := lead(uint32(len(lead(0)) + 8))
		return sparse{size: int64(len(head)) + mdat, pieces: map[int64][]byte{0: slices.Concat(head, be32(mdat), []byte("mdat"))}}
	}
	for _, c := range []struct {
		name string
		src  sparse
	}{
		{"a WAV file past the RIFF size", wav()},
		{"an AIFF file past the FORM size", aiff()},
		{"an MP4 chunk offset past its table's width", offset()},
	} {
		t.Run(c.name, func(t *testing.T) {
			doc, err := wl.Parse(context.Background(), c.src)
			if err != nil {
				t.Fatal(err)
			}
			for _, opts := range [][]wl.WriteOption{nil, {wl.WithAllowUnwritableDrop(), wl.WithAllowUnsupportedDrop()}} {
				_, err := doc.Edit().Set(tag.Title, strings.Repeat("t", 1000)).Prepare(opts...)
				if !errors.Is(err, waxerr.ErrContentTooLarge) || errors.Is(err, waxerr.ErrSizeTooLarge) || !strings.Contains(fmt.Sprint(err), "4 GiB") {
					t.Errorf("%d option(s): %v, want content too large past 4 GiB", len(opts), err)
				}
			}
		})
	}
}

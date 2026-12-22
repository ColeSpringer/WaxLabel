package wavpack

import (
	"context"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"

	"github.com/colespringer/waxlabel/internal/core"
	"github.com/colespringer/waxlabel/internal/tail"
	"github.com/colespringer/waxlabel/internal/testfile"
	"github.com/colespringer/waxlabel/waxerr"
)

// The 40-bit total is stored as the reference's encoder stores it, a low word and a high byte holding
// total + total/0xFFFFFFFF so the low word never takes the all-ones escape, and decodes as
// low + high<<32 - high.
func TestBlockHeaderTotalSamples(t *testing.T) {
	header := func(high byte, low uint32) []byte {
		b := make([]byte, blockHeaderLen)
		copy(b, blockMagic)
		binary.LittleEndian.PutUint32(b[4:8], blockHeaderLen-8)
		binary.LittleEndian.PutUint16(b[8:10], maxVersion)
		b[11] = high
		binary.LittleEndian.PutUint32(b[12:16], low)
		return b
	}
	for _, total := range []uint64{1, 66150, 0xFFFFFFFE, 0xFFFFFFFF, 1 << 32, 0x12_3456_789A} {
		stored := total + total/0xFFFFFFFF
		h, err := parseBlockHeader(header(byte(stored>>32), uint32(stored)), 0)
		if err != nil {
			t.Fatal(err)
		}
		if h.totalSamples != total || !h.statesTotal() {
			t.Errorf("total %#x stored as %#x: read %#x (stated %v)", total, stored, h.totalSamples, h.statesTotal())
		}
	}
	// The all-ones low word is the encoder never learning the length; ffmpeg writing to a pipe
	// leaves 0. Neither states a total.
	for _, low := range []uint32{0xFFFFFFFF, 0} {
		h, err := parseBlockHeader(header(0, low), 0)
		if err != nil {
			t.Fatal(err)
		}
		if h.statesTotal() {
			t.Errorf("a low word of %#x states a total of %d", low, h.totalSamples)
		}
	}
}

// wvBlock is a mono WavPack block of samples at index, the first and final of its sample group,
// stating total for the stream, followed by body.
func wvBlock(index uint64, samples uint32, total uint64, body []byte) []byte {
	b := make([]byte, blockHeaderLen)
	copy(b, blockMagic)
	binary.LittleEndian.PutUint32(b[4:8], uint32(blockHeaderLen-8+len(body)))
	binary.LittleEndian.PutUint16(b[8:10], maxVersion)
	stored := total + total/0xFFFFFFFF
	b[11] = byte(stored >> 32)
	binary.LittleEndian.PutUint32(b[12:16], uint32(stored))
	binary.LittleEndian.PutUint32(b[16:20], uint32(index))
	binary.LittleEndian.PutUint32(b[20:24], samples)
	binary.LittleEndian.PutUint32(b[24:28], flagMono|flagInitialBlock|flagFinalBlock)
	return append(b, body...)
}

// head is the header of the whole block data opens with, the first block as the parse reads it.
func head(t *testing.T, data []byte) blockHeader {
	t.Helper()
	h, err := parseBlockHeader(data, 0)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// The block walk reads only inside the file, so a block header read that fails is an error, not an
// unknown end; a header past the end of the file, where a boundary beyond it puts the walk, leaves
// the end unknown with no error.
func TestBlockChainEndFailedRead(t *testing.T) {
	stream := slices.Concat(wvBlock(0, 100, 300, make([]byte, 64)), wvBlock(100, 100, 300, make([]byte, 64)),
		wvBlock(200, 100, 300, make([]byte, 64)))
	second := blockHeaderLen + 64
	c, err := blockChainEnd(context.Background(), &testfile.Faulty{Src: core.BytesSource(stream), Fails: testfile.From(int64(second + 4))}, 0, head(t, stream), int64(len(stream)), 1<<20, 0)
	if !errors.Is(err, syscall.EIO) || errors.Is(err, waxerr.ErrInvalidData) {
		t.Errorf("a failing header read: %+v, %v; want the read's own failure", c, err)
	}
	if c, err := blockChainEnd(context.Background(), core.BytesSource(stream[:second+10]), 0, head(t, stream), int64(len(stream)), 1<<20, 0); err != nil || c.end != -1 {
		t.Errorf("a header past the end of the file: %+v, %v; want an unknown end and no error", c, err)
	}
	if c, err := blockChainEnd(context.Background(), core.BytesSource(stream), 0, head(t, stream), int64(len(stream)), 1<<20, 0); err != nil || c.end != int64(len(stream)) {
		t.Errorf("the whole stream: %+v, %v; want its end", c, err)
	}
}

// wvGroup is a stereo sample group at index split in two mono blocks, the first initial and the
// second final, both stating total.
func wvGroup(index uint64, samples uint32, total uint64) []byte {
	a, b := wvBlock(index, samples, total, make([]byte, 64)), wvBlock(index, samples, total, make([]byte, 64))
	binary.LittleEndian.PutUint32(a[24:28], flagMono|flagInitialBlock)
	binary.LittleEndian.PutUint32(b[24:28], flagMono|flagFinalBlock)
	return slices.Concat(a, b)
}

// wvStream is n mono blocks of 100 samples each, the stream's total stated by every block.
func wvStream(n int) []byte { return wvRun(n, 100) }

// wvRun is n mono blocks of 100 samples, the last holding last samples, the total stated by every block.
func wvRun(n int, last uint32) []byte {
	total := uint64(n-1)*100 + uint64(last)
	var out []byte
	for i := range n {
		samples := uint32(100)
		if i == n-1 {
			samples = last
		}
		out = append(out, wvBlock(uint64(i)*100, samples, total, make([]byte, 64))...)
	}
	return out
}

// reads counts the bytes a source serves.
type reads struct {
	core.ReaderAtSized
	n int64
}

func (r *reads) ReadAt(p []byte, off int64) (int, error) {
	n, err := r.ReaderAtSized.ReadAt(p, off)
	r.n += int64(n)
	return n, err
}

// A block whose marker and size are damaged is one ahead of a stream's block by the rest of its
// header: that block's version, the flags every block of the stream shares, whatever the others
// hold, and samples that lead into that block, of the sample group that ends where its group begins
// or of its own group, the damaged block not the group's final one nor the whole one its initial.
// One whose header could not fit ahead of the block behind, which may be damaged too, is none. A
// whole block is one ahead of a whole block across bytes damaged past their header fields: of its
// version and flags, holding samples that end ahead of that block's and short of a total it states
// at index 0, and shorter than the gap. One whose samples lead into the block, which a walk reaches
// by its size, is none.
func TestBlockAheadIsKnownPastItsMarkerAndSize(t *testing.T) {
	next := wvBlock(100, 100, 300, nil)
	damaged := func(index uint64, samples uint32, flags uint32, version uint16) []byte {
		b := wvBlock(index, samples, 300, nil)
		copy(b, "xxxxxxxx")
		binary.LittleEndian.PutUint32(b[24:28], binary.LittleEndian.Uint32(b[24:28])^flags)
		binary.LittleEndian.PutUint16(b[8:10], version)
		return b
	}
	whole := func(index uint64, samples uint32, flags uint32, version uint16) []byte {
		b := wvBlock(index, samples, 300, nil)
		binary.LittleEndian.PutUint32(b[24:28], binary.LittleEndian.Uint32(b[24:28])^flags)
		binary.LittleEndian.PutUint16(b[8:10], version)
		return b
	}
	// A group of two blocks: the first damaged, the final one whole.
	groupFirst, groupFinal := damaged(100, 100, flagFinalBlock, maxVersion), slices.Clone(next)
	binary.LittleEndian.PutUint32(groupFinal[24:28], flagMono|flagFinalBlock)
	for _, c := range []struct {
		name    string
		b, head []byte
		gap     int
		want    bool
	}{
		{"the group before", damaged(0, 100, 0, maxVersion), next, 400, true},
		{"the same group, its first block", groupFirst, groupFinal, 400, true},
		{"the same group again", damaged(100, 100, 0, maxVersion), next, 400, false},
		{"the same group, its final block", damaged(100, 100, 0, maxVersion), groupFinal, 400, false},
		{"a group two before", damaged(0, 50, 0, maxVersion), next, 400, false},
		{"the group after", damaged(200, 100, 0, maxVersion), next, 400, false},
		{"no samples", damaged(100, 0, 0, maxVersion), next, 400, false},
		{"another version", damaged(0, 100, 0, minVersion), next, 400, false},
		{"a header cut short", damaged(0, 100, 0, maxVersion)[:blockHeaderLen-1], next, 400, false},
		{"a whole block leading into it", wvBlock(0, 100, 300, nil), next, 400, false},
		{"a whole block of a group before the one before", wvBlock(0, 50, 300, nil), next, 400, true},
		{"a whole block running on to it", wvBlock(0, 50, 300, make([]byte, 400-blockHeaderLen)), next, 400, false},
		{"a whole block of no samples", wvBlock(0, 0, 300, nil), next, 400, false},
		{"a whole block ahead of a group's final one", wvBlock(0, 50, 300, nil), groupFinal, 400, true},
		{"a whole block past the total it states", wvBlock(0, 50, 100, nil), next, 400, false},
		{"a whole block ahead of a damaged one", wvBlock(0, 50, 300, nil), damaged(100, 100, 0, maxVersion), 400, false},
		{"a whole block of another version", whole(0, 50, 0, minVersion), next, 400, false},
		{"a header that does not fit ahead", damaged(0, 100, 0, maxVersion), next, blockHeaderLen - 1, false},
		{"a damaged block behind", damaged(0, 100, 0, maxVersion), damaged(100, 100, 0, maxVersion), 400, true},
	} {
		if got := (Codec{}).DamagedAhead(c.b, c.head, c.gap); got != c.want {
			t.Errorf("%s: DamagedAhead = %v, want %v", c.name, got, c.want)
		}
	}
	for _, bit := range []uint32{1, 2, flagHybrid, flagFloat, 1 << flagRateIndexShift, 8 << flagRateIndexShift, flagDSD} {
		if (Codec{}).DamagedAhead(damaged(0, 100, bit, maxVersion), next, 400) {
			t.Errorf("flag %#x changed: a block of another stream is ahead", bit)
		}
		if (Codec{}).DamagedAhead(whole(0, 50, bit, maxVersion), next, 400) {
			t.Errorf("flag %#x changed: a whole block of another stream is ahead", bit)
		}
	}
	for _, bit := range []uint32{flagMono, 0x10, 0x20, 0x100, flagInitialBlock, flagFinalBlock, 1 << flagShiftShift, 1 << 18, 1 << 30} {
		if !(Codec{}).DamagedAhead(damaged(0, 100, bit, maxVersion), next, 400) {
			t.Errorf("flag %#x changed: the block ahead is not", bit)
		}
	}
}

// A block whose marker is damaged reaches the block it leads into: where its stated size lands, or,
// its size damaged too, the first block behind it that it leads into, read in windows the limit
// allows. A whole block it does not lead into, which a damaged size can leave in its body, ends the
// stream behind another block; as the stream's first block it reaches past it. Where the block
// ahead leads into it, it may run to the end of the stream instead: its stated size landing there,
// or, that damaged too, no block marker lying between.
func TestDamagedBlockReachesTheBlockItLeadsInto(t *testing.T) {
	body := make([]byte, 70000)
	copy(body[1000:], wvBlock(900, 100, 300, nil)) // a whole block of another index in its body
	damaged := wvBlock(0, 100, 300, body)
	copy(damaged, "xxxx")
	sized := slices.Clone(damaged)
	copy(sized[4:], "xxxx")
	data := func(first []byte) []byte { return slices.Concat(first, wvBlock(100, 100, 300, make([]byte, 64))) }
	prev, err := parseBlockHeader(wvBlock(0, 0, 300, nil), 0) // a metadata block ahead, leading into nothing
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name  string
		first []byte
		prev  *blockHeader
		limit int64
		want  bool
	}{
		{"its stated size", damaged, nil, 1 << 20, true},
		{"its stated size, behind a block", damaged, &prev, 1 << 20, true},
		{"its size damaged, the stream's first block", sized, nil, 1 << 20, true},
		{"its size damaged, under a small limit", sized, nil, 4 << 10, true},
		{"its size damaged, behind a block", sized, &prev, 1 << 20, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := data(c.first)
			h, ok, err := damagedBlock(core.BytesSource(d), 0, int64(len(d)), d, c.prev, c.limit)
			if err != nil || ok != c.want || ok && h.totalLen() != int64(len(damaged)) {
				t.Errorf("damagedBlock = %d bytes, %v, %v; want %d bytes, %v", h.totalLen(), ok, err, len(damaged), c.want)
			}
		})
	}
	other := data(damaged)
	binary.LittleEndian.PutUint32(other[len(damaged)+16:], 500) // the block behind is of another group
	if _, ok, err := damagedBlock(core.BytesSource(other), 0, int64(len(other)), other, nil, 1<<20); ok || err != nil {
		t.Errorf("a block leading into no block behind it reads as one: %v, %v", ok, err)
	}
	ahead, err := parseBlockHeader(wvBlock(0, 100, 300, nil), 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []int{4, 8} {
		last := wvBlock(100, 100, 300, make([]byte, 64))
		copy(last, "xxxxxxxx"[:n])
		for _, p := range []*blockHeader{&ahead, nil} {
			h, ok, err := damagedBlock(core.BytesSource(last), 0, int64(len(last)), last, p, 1<<20)
			if want := p != nil; ok != want || err != nil || ok && h.totalLen() != int64(len(last)) {
				t.Errorf("%d bytes damaged, behind %v: a last block reads as %d bytes, %v, %v; want %v", n, p, h.totalLen(), ok, err, want)
			}
		}
	}
}

// A walk past blocks whose marker and size are damaged, or every other block's whole header, reads
// a few times the bytes they hold, however far ahead it could look for the block each leads into or
// the next whole block in sequence: 2000 blocks of 64 bytes.
func TestDamagedBlocksCostTheirBytes(t *testing.T) {
	for _, c := range []struct {
		name    string
		damaged func(i int) bool
		with    []byte
		want    int
	}{
		{"markers and sizes", func(i int) bool { return i > 0 }, []byte("xxxxxxxx"), 1999},
		{"every other header", func(i int) bool { return i > 0 && i%2 == 0 }, make([]byte, blockHeaderLen), 999},
	} {
		t.Run(c.name, func(t *testing.T) {
			var data []byte
			for i := range 2000 {
				b := wvBlock(uint64(i)*10, 10, 0, make([]byte, 32))
				if c.damaged(i) {
					copy(b, c.with)
				}
				data = append(data, b...)
			}
			src := &reads{ReaderAtSized: core.BytesSource(data)}
			got, err := blockChainEnd(context.Background(), src, 0, head(t, data), int64(len(data)), 1<<20, 0)
			if err != nil || got.end != int64(len(data)) || got.damaged.n != c.want {
				t.Fatalf("blockChainEnd = %+v, %v; want end %d, %d damaged blocks", got, err, len(data), c.want)
			}
			if limit := 4 * int64(len(data)); src.n > limit {
				t.Errorf("read %d bytes of %d, want at most %d", src.n, len(data), limit)
			}
		})
	}
}

// A stream settled from the tail reads its block headers and the window, never the blocks' bodies,
// whether or not a block ahead of the window is damaged.
func TestSettledStreamReadsBlockHeaders(t *testing.T) {
	for _, damaged := range []bool{false, true} {
		data := wvStream(5000)
		if damaged {
			copy(data[100*96:], "xxxx")
		}
		src := &reads{ReaderAtSized: core.BytesSource(data)}
		got, err := blockChainEnd(context.Background(), src, 0, head(t, data), int64(len(data)), 1<<20, 0)
		if err != nil || got.end != int64(len(data)) {
			t.Fatalf("damaged %v: blockChainEnd = %+v, %v; want the end %d", damaged, got, err, len(data))
		}
		if bound := int64(5001*blockHeaderLen + tailWindow); src.n > bound {
			t.Errorf("damaged %v: read %d bytes of %d, want at most %d", damaged, src.n, len(data), bound)
		}
	}
}

// A stream whose every block states its total ends at the tags when the blocks in the window before
// them run there and the last sample group among them reaches the total, metadata blocks of no
// samples after it: the end is settled from the tail, and the block headers are walked only to name
// a damaged block ahead of the window. Every other shape is walked, block by block, and ends where
// the walk says: a break with a block out of sequence behind it, a restart, a block of another
// version or another stream's total in the window, blocks stating no total, a stream that opens in
// it past the first, a block with samples behind the window's leading metadata blocks, or a first
// block of no samples. A block whose marker is damaged is walked past where it leads into the next
// whole block, and, behind a block that leads into it, ends the stream at the tags where its stated
// size lands there or no block marker lies between; its samples count by index and it is reported.
// So is one that leads into a damaged block behind it, and a whole one whose size runs past the
// block it leads into, on into that block, to within a header's length of the tags or past them, or
// to the tags over the stream's last block, or falls short of the block it leads into, the next of
// its own group or the one whose index continues its own: bytes no block holds between two blocks
// in sequence are the first one's. Ahead of a second stream, or of a block out of sequence, it ends
// the stream. A block damaged past its header fields, or bytes where a block was dropped, is passed
// over to the next whole block where that is in sequence, of the stream's version and flags,
// holding samples past the last group's end and short of a stated total, though it opens inside a
// group: the bytes up to there, a block whose marker is damaged or a marker that opens no header
// among them, are one damaged block, its samples counted by index, named ahead of the window too.
// With no such block behind it, the next whole one going back, at the stated total, of another
// stream or version, or holding no samples, it ends the stream.
func TestBlockChainEnd(t *testing.T) {
	long := wvStream(5000)
	tail := wvBlock(500000, 0, 500000, make([]byte, 24)) // a metadata block after the audio
	var groups []byte
	for i := range 2000 {
		groups = append(groups, wvGroup(uint64(i)*100, 100, 200000)...)
	}
	restart := slices.Concat(wvStream(3000), wvStream(200)) // a second stream joined in the window
	var past []byte                                         // a group past the total after the one reaching it
	for i := range 3001 {
		past = append(past, wvBlock(uint64(i)*100, 100, 300000, make([]byte, 64))...)
	}
	cut := wvStream(3000)
	binary.LittleEndian.PutUint32(cut[12:16], 300100) // states a group more than it holds
	broken := wvStream(3000)
	broken = slices.Concat(broken[:len(broken)-960], make([]byte, 50), broken[len(broken)-960:])
	versioned := wvStream(3000)
	binary.LittleEndian.PutUint16(versioned[len(versioned)-96+8:], maxVersion-1)
	var big []byte // blocks longer than the window, then a short stream of the same total behind junk
	for i := range 3 {
		big = append(big, wvBlock(uint64(i)*100, 100, 300, make([]byte, 70000))...)
	}
	opens := slices.Concat(big, make([]byte, 100), wvStream(3))
	// A second stream opening on the window's first header, stating another total there and none after.
	second := slices.Concat(big, wvBlock(0, 100, 350, make([]byte, 64)), wvBlock(100, 100, 0, make([]byte, 64)),
		wvBlock(200, 150, 0, make([]byte, 64)))
	var two []byte // then another stream's block on the window's first header, and one of the first's
	for i := range 2 {
		two = append(two, wvBlock(uint64(i)*100, 100, 300, make([]byte, 70000))...)
	}
	stray := slices.Concat(two, wvBlock(0, 100, 350, make([]byte, 64)), wvBlock(200, 100, 300, make([]byte, 64)))
	md5 := wvBlock(300000, 0, 300000, make([]byte, 24))
	behind := slices.Concat(wvStream(3000), md5, wvStream(3000)[2318*96:]) // a join behind the metadata block
	empty := wvBlock(0, 0, 300050, nil)                                    // its samples start at 50, past the empty first block
	for i := range 3000 {
		empty = append(empty, wvBlock(50+uint64(i)*100, 100, 300050, make([]byte, 64))...)
	}
	unstated := wvStream(3000) // as ffmpeg writes it: the total stated by the first block alone
	for off := 96; off < len(unstated); off += 96 {
		unstated[off+11] = 0
		binary.LittleEndian.PutUint32(unstated[off+12:], 0)
	}
	// Blocks stating no total, one marker damaged mid-stream, and the same ahead of a second stream.
	unknown := slices.Clone(unstated)
	binary.LittleEndian.PutUint32(unknown[12:], 0)
	mid := slices.Clone(unknown)
	copy(mid[1000*96:], "xxxx")
	join := slices.Concat(unknown, wvStream(200))
	copy(join[2999*96:], "xxxx")
	last := slices.Clone(unstated) // the last block's marker damaged
	copy(last[len(last)-96:], "xxxx")
	lastSized := slices.Clone(unstated) // the last block's marker and size damaged
	copy(lastSized[len(lastSized)-96:], "xxxxxxxx")
	run := slices.Clone(unknown) // two markers in a row damaged, the second block's size too
	copy(run[1000*96:], "xxxx")
	copy(run[1001*96:], "xxxxxxxx")
	sizedLong := func(k int, by uint32) []byte { // block k's size, its marker whole, by bytes too long
		b := slices.Clone(unknown)
		binary.LittleEndian.PutUint32(b[k*96+4:], binary.LittleEndian.Uint32(b[k*96+4:])+by)
		return b
	}
	sizedShort := func(k int, by uint32) []byte { // block k's size, its marker whole, by bytes too short
		b := slices.Clone(unknown)
		binary.LittleEndian.PutUint32(b[k*96+4:], binary.LittleEndian.Uint32(b[k*96+4:])-by)
		return b
	}
	sizedTo := func(b []byte, k, end int) []byte { // block k's size, its marker whole, running on to end
		b = slices.Clone(b)
		binary.LittleEndian.PutUint32(b[k*96+4:], uint32(end-k*96-8))
		return b
	}
	var pairs []byte // two-block groups stating no total, the first block of the 500th's size short
	for i := range 2000 {
		pair := wvGroup(uint64(i)*100, 100, 0)
		binary.LittleEndian.PutUint32(pair[12:], 0)
		binary.LittleEndian.PutUint32(pair[96+12:], 0)
		pairs = append(pairs, pair...)
	}
	binary.LittleEndian.PutUint32(pairs[1000*96+4:], binary.LittleEndian.Uint32(pairs[1000*96+4:])-40)
	ahead := wvStream(5000) // every block stating the total, one ahead of the window damaged
	copy(ahead[100*96:], "xxxx")
	skipped := wvStream(3000) // a break where a block was dropped
	skipped = slices.Concat(skipped[:len(skipped)-1056], make([]byte, 50), skipped[len(skipped)-960:])
	repeated := wvStream(3000) // a break with a block out of sequence behind it, the block ahead of it repeated
	repeated = slices.Concat(repeated[:len(repeated)-960], make([]byte, 50), repeated[len(repeated)-1056:])
	headers := func(b []byte, ks ...int) []byte { // blocks ks damaged past their headers, every header byte
		b = slices.Clone(b)
		for _, k := range ks {
			copy(b[k*96:], make([]byte, blockHeaderLen))
		}
		return b
	}
	backward := headers(unknown, 1000) // the block behind the damaged one going back
	binary.LittleEndian.PutUint32(backward[1001*96+16:], 50000)
	beyond := headers(unstated, 2998) // the block behind the damaged one at the stated total
	binary.LittleEndian.PutUint32(beyond[2999*96+16:], 300000)
	other := headers(unknown, 1000) // the block behind the damaged one of another stream's flags
	binary.LittleEndian.PutUint32(other[1001*96+24:], flagMono|flagInitialBlock|flagFinalBlock|1)
	version := headers(unknown, 1000) // the block behind the damaged one of another version
	binary.LittleEndian.PutUint16(version[1001*96+8:], maxVersion-1)
	marked := headers(unknown, 1000) // the block behind the damaged one with its marker damaged
	copy(marked[1001*96:], "xxxx")
	none := headers(unknown, 1000) // the block behind the damaged one holding no samples
	binary.LittleEndian.PutUint32(none[1001*96+20:], 0)
	bare := headers(unknown, 1000) // a marker opening no header among the damaged bytes
	copy(bare[1000*96+40:], blockMagic)
	sizes := slices.Clone(unknown) // two markers and sizes in a row damaged
	copy(sizes[1000*96:], "xxxxxxxx")
	copy(sizes[1001*96:], "xxxxxxxx")
	for _, c := range []struct {
		name    string
		data    []byte
		end     int64
		settled bool   // the end is settled from the tail ([finalBlock])
		samples uint64 // the samples its blocks hold, where asked
		damaged int    // blocks whose marker or size is damaged
	}{
		{"a long stream", long, int64(len(long)), true, 0, 0},
		{"a metadata block after the audio", slices.Concat(long, tail), int64(len(long) + len(tail)), true, 0, 0},
		{"stereo groups of two blocks", groups, int64(len(groups)), true, 0, 0},
		{"junk after the stream", slices.Concat(long, make([]byte, 100)), int64(len(long)), false, 0, 0},
		{"a stream joined in the window", restart, int64(len(restart) - 200*96), false, 0, 0},
		{"a group past the total", past, int64(len(past) - 96), false, 0, 0},
		{"a stream short of its total", cut, int64(len(cut)), false, 0, 0},
		{"a break in the window", broken, int64(len(broken)), false, 300000, 1},
		{"a break where a block was dropped", skipped, int64(len(skipped)), false, 300000, 1},
		{"a break with a block out of sequence behind it", repeated, int64(len(repeated) - 50 - 1056), false, 0, 0},
		{"a block of another version in the window", versioned, int64(len(versioned)), false, 0, 0},
		{"a stream of nearly the same length joined behind the window", slices.Concat(wvStream(3000), wvRun(3000, 150)), 3000 * 96, false, 0, 0},
		{"a stream that opens in the window past the first", opens, int64(len(big)), false, 0, 0},
		{"a stream that opens on the window's first header", second, int64(len(big)), false, 0, 0},
		{"later blocks stating no total", unstated, int64(len(unstated)), false, 0, 0},
		{"an equal stream joined behind, its later blocks stating no total", slices.Concat(unstated, unstated), int64(len(unstated)), false, 0, 0},
		{"another stream's block on the window's first header", stray, int64(len(two)), false, 0, 0},
		{"a block with samples behind the window's leading metadata block", behind, 3000*96 + int64(len(md5)), false, 0, 0},
		{"a first block of no samples", empty, int64(len(empty)), false, 0, 0},
		{"a damaged block mid-stream", mid, int64(len(mid)), false, 300000, 1},
		{"a stream joined behind a damaged block", join, 2999 * 96, false, 299900, 0},
		{"a damaged last block whose size lands on the tags", last, int64(len(last)), false, 300000, 1},
		{"a damaged last block whose size is damaged too", lastSized, int64(len(lastSized)), false, 300000, 1},
		{"two damaged blocks in a row", run, int64(len(run)), false, 300000, 2},
		{"two damaged blocks in a row, their sizes damaged", sizes, int64(len(sizes)), false, 300000, 2},
		{"a block whose size runs into the next", sizedLong(1000, 40), 3000 * 96, false, 300000, 1},
		{"the first block's size running into the next", sizedLong(0, 40), 3000 * 96, false, 300000, 1},
		{"a block whose size runs past the tags", sizedLong(1000, 1<<20), 3000 * 96, false, 300000, 1},
		{"a block whose size falls short", sizedShort(1000, 40), 3000 * 96, false, 300000, 1},
		{"the first block's size falling short", sizedShort(0, 40), 3000 * 96, false, 300000, 1},
		{"a damaged block ahead of the window", ahead, int64(len(ahead)), true, 500000, 1},
		{"a block whose size runs on to 8 bytes short of the tags", sizedTo(unknown, 2998, 3000*96-8), 3000 * 96, false, 300000, 1},
		{"a block whose size runs on to the tags", sizedTo(unknown, 2998, 3000*96), 3000 * 96, false, 300000, 1},
		{"a block whose size runs on to the tags, the total stated", sizedTo(unstated, 2998, 3000*96), 3000 * 96, false, 300000, 1},
		{"a group's first block whose size falls short", pairs, int64(len(pairs)), false, 200000, 1},
		{"a block damaged past its header mid-stream", headers(unknown, 1000), 3000 * 96, false, 300000, 1},
		{"a block damaged past its header mid-stream, the total stated", headers(unstated, 1000), 3000 * 96, false, 300000, 1},
		{"two blocks in a row damaged past their headers", headers(unknown, 1000, 1001), 3000 * 96, false, 300000, 1},
		{"a block damaged past its header, the next one's marker damaged", marked, 3000 * 96, false, 300000, 1},
		{"a block damaged past its header holding a marker that opens no header", bare, 3000 * 96, false, 300000, 1},
		{"a group damaged past its headers", headers(pairs, 1500, 1501), int64(len(pairs)), false, 200000, 2},
		{"blocks damaged past their headers from inside a group into another", headers(pairs, 1501, 1502, 1503, 1504), int64(len(pairs)), false, 200000, 2},
		{"a block damaged past its header ahead of the window", headers(wvStream(5000), 100), 5000 * 96, true, 500000, 1},
		{"a last block damaged past its header", headers(unknown, 2999), 2999 * 96, false, 299900, 0},
		{"a block damaged past its header, the block behind going back", backward, 1000 * 96, false, 100000, 0},
		{"a block damaged past its header, the block behind at the stated total", beyond, 2998 * 96, false, 299800, 0},
		{"a block damaged past its header, the block behind of another stream", other, 1000 * 96, false, 100000, 0},
		{"a block damaged past its header, the block behind of another version", version, 1000 * 96, false, 100000, 0},
		{"a block damaged past its header, the block behind holding no samples", none, 1000 * 96, false, 100000, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, err := blockChainEnd(context.Background(), core.BytesSource(c.data), 0, head(t, c.data), int64(len(c.data)), 1<<20, 0)
			if err != nil || got.end != c.end || !got.audio || c.samples > 0 && got.samples != c.samples || got.damaged.n != c.damaged {
				t.Fatalf("blockChainEnd = %+v, %v; want end %d with audio, %d samples, %d damaged blocks", got, err, c.end, c.samples, c.damaged)
			}
			if _, settled, err := finalBlock(core.BytesSource(c.data), 0, head(t, c.data), int64(len(c.data)), 1<<20, tailWindow, false); err != nil || settled != c.settled {
				t.Errorf("settled from the tail %v, %v; want %v", settled, err, c.settled)
			}
			walk, err := walkBlocks(context.Background(), core.BytesSource(c.data), 0, head(t, c.data), int64(len(c.data)), 1<<20, 0)
			if err != nil || walk != got {
				t.Errorf("the walk finds %+v, %v; want it to agree with %+v", walk, err, got)
			}
		})
	}
}

// Bytes between two blocks in sequence too few to hold a block, fewer than a header's 32, are no
// damaged block: the walk goes on past them, counting them, and the samples the index passes over
// there, as bytes between blocks. So do 31 bytes where a block was dropped and 10 behind a block that
// the next continues; 32 bytes where a block was dropped are a damaged block.
func TestGapTooSmallForABlockIsNoDamagedBlock(t *testing.T) {
	s := wvStream(3000)
	for _, c := range []struct {
		name    string
		data    []byte
		damaged int
		gap     gaps
	}{
		{"5 bytes where a block was dropped", slices.Concat(s[:1000*96], make([]byte, 5), s[1001*96:]), 0, gaps{bytes: 5, samples: 100}},
		{"31 bytes where a block was dropped", slices.Concat(s[:1000*96], make([]byte, 31), s[1001*96:]), 0, gaps{bytes: 31, samples: 100}},
		{"10 bytes between blocks in sequence", slices.Concat(s[:1000*96], make([]byte, 10), s[1000*96:]), 0, gaps{bytes: 10}},
		{"32 bytes where a block was dropped", slices.Concat(s[:1000*96], make([]byte, 32), s[1001*96:]), 1, gaps{}},
	} {
		t.Run(c.name, func(t *testing.T) {
			unstated := slices.Clone(c.data) // the walk, not the tail, settles the end
			binary.LittleEndian.PutUint32(unstated[12:], 0)
			got, err := blockChainEnd(context.Background(), core.BytesSource(unstated), 0, head(t, unstated), int64(len(unstated)), 1<<20, 0)
			if err != nil || got.end != int64(len(unstated)) || got.samples != 300000 || got.damaged.n != c.damaged || got.gaps != c.gap {
				t.Errorf("blockChainEnd = %+v, %v; want the end %d, 300000 samples, %d damaged blocks, gaps %+v", got, err, len(unstated), c.damaged, c.gap)
			}
		})
	}
}

// Every fixture's stream ends where a walk of its blocks ends it, the tags at the end of the file
// peeled. The ffmpeg-written fixtures state their total in the first block only and are walked;
// sine-s16.wv, from the reference encoder, states it in every block and is settled from the tail.
func TestBlockChainEndFixtures(t *testing.T) {
	paths, err := filepath.Glob("../../testdata/*.wv")
	if err != nil || len(paths) == 0 {
		t.Fatalf("fixtures %v, %v", paths, err)
	}
	for _, path := range append(paths, "testdata/sine-s16.wv") {
		t.Run(filepath.Base(path), func(t *testing.T) {
			if settled := agreesWithWalk(t, path); settled != (filepath.Base(path) == "sine-s16.wv") {
				t.Errorf("settled from the tail %v, want it only for the reference encoder's file", settled)
			}
		})
	}
}

// agreesWithWalk checks that blockChainEnd and a walk of the blocks end the stream of the file at
// path alike, before the tags its tail scan peels, and reports whether the tail settled it.
func agreesWithWalk(t *testing.T, path string) bool {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	src := core.BytesSource(data)
	boundary := int64(-1)
	if _, err := tail.Scan(src, src.Size(), 0, blockHeaderLen, 1<<30, 0, func(_ core.ReaderAtSized, b int64) (int64, error) {
		boundary = b
		return -1, nil
	}); err != nil || boundary < 0 {
		t.Fatalf("boundary %d, %v", boundary, err)
	}
	got, err := blockChainEnd(context.Background(), src, 0, head(t, data), boundary, 1<<30, 0)
	walk, werr := walkBlocks(context.Background(), src, 0, head(t, data), boundary, 1<<30, 0)
	if err != nil || werr != nil || got != walk || got.end < 0 {
		t.Errorf("end %+v, %v; the walk's %+v, %v", got, err, walk, werr)
	}
	_, settled, err := finalBlock(src, 0, head(t, data), boundary, 1<<30, tailWindow, false)
	if err != nil {
		t.Fatal(err)
	}
	return settled
}

// The window is read only within the allocation limit; under a smaller one the blocks are walked.
func TestBlockChainEndUnderASmallLimit(t *testing.T) {
	stream := wvStream(5000)
	if got, err := blockChainEnd(context.Background(), core.BytesSource(stream), 0, head(t, stream), int64(len(stream)), 16<<10, 0); err != nil || got.end != int64(len(stream)) {
		t.Errorf("blockChainEnd = %+v, %v; want end %d", got, err, len(stream))
	}
}

// Two copies of a stream longer than the window, back to back, read as one: the window shows only
// the second's last blocks, stating the first's total, so nothing there marks the join a walk sees.
// A break before the window's first block header goes unseen alike.
func TestBlockChainEndTakesTwoLongCopiesForOne(t *testing.T) {
	one := wvStream(3000)
	two := slices.Concat(one, one)
	got, err := blockChainEnd(context.Background(), core.BytesSource(two), 0, head(t, two), int64(len(two)), 1<<20, 0)
	walk, werr := walkBlocks(context.Background(), core.BytesSource(two), 0, head(t, two), int64(len(two)), 1<<20, 0)
	if err != nil || werr != nil || got.end != int64(len(two)) || walk.end != int64(len(one)) {
		t.Errorf("end %+v, %v, the walk's %+v, %v; want %d, and %d walked", got, err, walk, werr, len(two), len(one))
	}
}

// A break just before the window's first block header, after the block the window opens inside and
// ahead of that block repeated, out of sequence, goes unseen there: the stream ends at the tags,
// where a walk ends it at the break.
func TestBlockChainEndMissesABreakBeforeTheWindowsFirstHeader(t *testing.T) {
	s := wvStream(3000)
	at := 2319 * 96 // the end of the block the window opens inside, which is repeated behind the break
	broken := slices.Concat(s[:at], make([]byte, 50), s[at-96:])
	if lo := len(broken) - tailWindow; lo <= at-96 || lo >= at {
		t.Fatalf("setup: the window opens at %d, not inside the block before %d", lo, at)
	}
	got, err := blockChainEnd(context.Background(), core.BytesSource(broken), 0, head(t, broken), int64(len(broken)), 1<<20, 0)
	walk, werr := walkBlocks(context.Background(), core.BytesSource(broken), 0, head(t, broken), int64(len(broken)), 1<<20, 0)
	if err != nil || werr != nil || got.end != int64(len(broken)) || walk.end != int64(at) {
		t.Errorf("end %+v, %v, the walk's %+v, %v; want %d, and %d walked", got, err, walk, werr, len(broken), at)
	}
}

// A join on the window's first block header goes unseen too: a copy of a stream's last block
// appended, when that copy is the window's first header, reads as the stream's end.
func TestBlockChainEndTakesAJoinOnTheWindowsFirstHeader(t *testing.T) {
	var s []byte
	for i := range 3 {
		s = append(s, wvBlock(uint64(i)*100, 100, 300, make([]byte, 40000))...)
	}
	last := s[2*40032:]
	joined := slices.Concat(s, last)
	if lo := len(joined) - tailWindow; lo <= 2*40032 || lo >= len(s) {
		t.Fatalf("setup: the window opens at %d, not inside the last block", lo)
	}
	got, err := blockChainEnd(context.Background(), core.BytesSource(joined), 0, head(t, joined), int64(len(joined)), 1<<20, 0)
	walk, werr := walkBlocks(context.Background(), core.BytesSource(joined), 0, head(t, joined), int64(len(joined)), 1<<20, 0)
	if err != nil || werr != nil || got.end != int64(len(joined)) || walk.end != int64(len(s)) {
		t.Errorf("end %+v, %v, the walk's %+v, %v; want %d, and %d walked", got, err, walk, werr, len(joined), len(s))
	}
}

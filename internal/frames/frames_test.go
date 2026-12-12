package frames

import (
	"slices"
	"testing"

	"github.com/colespringer/waxlabel/internal/testfile"
)

// TestOpus: a packet's length in 48 kHz samples follows its TOC byte: the frame size
// of its configuration times its frame count.
func TestOpus(t *testing.T) {
	toc := func(config, code int, rest ...byte) []byte { return append([]byte{byte(config<<3 | code)}, rest...) }
	for _, c := range []struct {
		name string
		pkt  []byte
		want int
		ok   bool
	}{
		{"SILK 10 ms", toc(0, 0), 480, true},
		{"SILK 20 ms", toc(1, 0), 960, true},
		{"SILK 40 ms", toc(6, 0), 1920, true},
		{"SILK 60 ms", toc(11, 0), 2880, true},
		{"hybrid 10 ms", toc(12, 0), 480, true},
		{"hybrid 20 ms", toc(15, 0), 960, true},
		{"CELT 2.5 ms", toc(16, 0), 120, true},
		{"CELT 5 ms", toc(21, 0), 240, true},
		{"CELT 10 ms", toc(26, 0), 480, true},
		{"CELT 20 ms", toc(31, 0), 960, true},
		{"two equal frames", toc(31, 1), 1920, true},
		{"two frames of different sizes", toc(31, 2), 1920, true},
		{"a counted run of frames", toc(31, 3, 6), 5760, true},
		{"a count under padding and VBR flags", toc(16, 3, 0xC0|48), 5760, true},
		{"a counted run with no count byte", toc(31, 3), 0, false},
		{"a count of no frames", toc(31, 3, 0), 0, false},
		{"over 120 ms", toc(11, 3, 3), 0, false},
		{"an empty packet", nil, 0, false},
	} {
		if got, ok := Opus(c.pkt); got != c.want || ok != c.ok {
			t.Errorf("%s: Opus = %d, %v, want %d, %v", c.name, got, ok, c.want, c.ok)
		}
	}
}

// TestVorbisModeBlockFlags: the mode table that closes the setup header gives each mode's block
// flag, wherever its bits fall in their bytes.
func TestVorbisModeBlockFlags(t *testing.T) {
	for _, flags := range [][]bool{{false}, {false, true}, {true, false, true}, {false, true, true, false}} {
		for lead := 60; lead < 68; lead++ {
			got, ok := VorbisModeBlockFlags(testfile.VorbisSetup(lead, flags...))
			if !ok || !slices.Equal(got, flags) {
				t.Errorf("flags %v behind %d bits: got %v, %v", flags, lead, got, ok)
			}
		}
	}
	// The packet may be padded with zeros behind the framing bit.
	padded := append(testfile.VorbisSetup(64, false, true), make([]byte, 1<<20)...)
	if got, ok := VorbisModeBlockFlags(padded); !ok || !slices.Equal(got, []bool{false, true}) {
		t.Errorf("a padded header: got %v, %v", got, ok)
	}
	for name, setup := range map[string][]byte{
		"an empty packet":    nil,
		"no framing bit":     append([]byte("\x05vorbis"), make([]byte, 40)...),
		"no mode table":      append([]byte("\x05vorbis"), 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0x01),
		"not a setup header": testfile.VorbisSetup(64, false, true)[1:],
	} {
		if got, ok := VorbisModeBlockFlags(setup); ok {
			t.Errorf("%s: got %v, want none", name, got)
		}
	}
}

// TestVorbisNext: a packet adds a quarter of its block and the one before it, the first nothing; a
// header packet, odd in its first bit, adds nothing and leaves the block before it standing.
func TestVorbisNext(t *testing.T) {
	id := make([]byte, 30)
	id[28] = 0xB8 // short blocks of 256, long of 2048
	v, ok := NewVorbis(id, testfile.VorbisSetup(64, false, true))
	if !ok {
		t.Fatal("NewVorbis refused the headers")
	}
	const short, long = 0 << 1, 1 << 1 // the mode number sits above the packet-type bit
	for i, c := range []struct {
		head byte
		want uint64
	}{{short, 0}, {long, (256 + 2048) / 4}, {long, 2048 / 2}, {1, 0}, {short, (2048 + 256) / 4}} {
		if got := v.Next([]byte{c.head}); got != c.want {
			t.Errorf("packet %d: %d samples, want %d", i, got, c.want)
		}
	}
	if _, ok := NewVorbis(id[:28], testfile.VorbisSetup(64, false)); ok {
		t.Error("an identification header short of its block sizes was taken")
	}
}

// TestEAC3: a block's samples are 256 for each audio block of the independent syncframe it opens
// with; a dependent substream or no syncframe does not measure.
func TestEAC3(t *testing.T) {
	// sync, stream type and frame size, fscod and numblkscod, bsid
	frame := func(strmtyp, fscod, numblkscod, bsid byte) []byte {
		return []byte{0x0B, 0x77, strmtyp << 6, 0xFF, fscod<<6 | numblkscod<<4 | 0x04, bsid << 3}
	}
	for _, c := range []struct {
		name string
		head []byte
		want int
		ok   bool
	}{
		{"one block", frame(0, 0, 0, 16), 256, true},
		{"two blocks", frame(0, 0, 1, 16), 512, true},
		{"three blocks", frame(0, 1, 2, 16), 768, true},
		{"six blocks", frame(0, 0, 3, 16), 1536, true},
		{"fscod 3 codes six blocks", frame(0, 3, 0, 16), 1536, true},
		{"converted from AC-3", frame(2, 0, 3, 16), 1536, true},
		{"an AC-3 syncframe, as Blu-ray carries ahead of a dependent substream", frame(0, 0, 0, 8), 1536, true},
		{"a dependent substream first", frame(1, 0, 3, 16), 0, false},
		{"a reserved stream type", frame(3, 0, 3, 16), 0, false},
		{"a bsid past E-AC-3", frame(0, 0, 3, 17), 0, false},
		{"no syncframe", []byte{0x0B, 0x78, 0, 0, 0x34, 0x80}, 0, false},
		{"a short head", frame(0, 0, 3, 16)[:5], 0, false},
	} {
		if got, ok := EAC3(c.head); got != c.want || ok != c.ok {
			t.Errorf("%s: EAC3 = %d, %v, want %d, %v", c.name, got, ok, c.want, c.ok)
		}
	}
}

// TestDTS: a frame's samples are 32 for each PCM block its core header states, where the core's
// rate is the track's.
func TestDTS(t *testing.T) {
	// core sync, then FTYPE, SHORT, CPF, NBLKS, FSIZE, AMODE and SFREQ packed from bit 32
	core := func(nblks, sfreq uint64) []byte {
		v := uint64(1)<<63 | uint64(31)<<58 | nblks<<50 | uint64(1000)<<36 | uint64(9)<<30 | sfreq<<26
		h := []byte{0x7F, 0xFE, 0x80, 0x01, 0, 0, 0, 0, 0}
		for i := range 5 {
			h[4+i] = byte(v >> (56 - 8*i))
		}
		return h
	}
	for _, c := range []struct {
		name string
		head []byte
		rate int
		want int
		ok   bool
	}{
		{"NBLKS 15 at 48 kHz", core(15, 13), 48000, 512, true},
		{"NBLKS 15 at 44.1 kHz", core(15, 8), 44100, 512, true},
		{"NBLKS 7", core(7, 13), 48000, 256, true},
		{"a core rate unlike the track's", core(15, 13), 96000, 0, false},
		{"a reserved core rate", core(15, 4), 48000, 0, false},
		{"fewer PCM blocks than a decoder takes", core(4, 13), 48000, 0, false},
		{"no core, as DTS Express", []byte{0x64, 0x58, 0x20, 0x25, 0, 0, 0, 0, 0}, 48000, 0, false},
		{"a short head", core(15, 13)[:8], 48000, 0, false},
	} {
		if got, ok := DTS(c.head, c.rate); got != c.want || ok != c.ok {
			t.Errorf("%s: DTS = %d, %v, want %d, %v", c.name, got, ok, c.want, c.ok)
		}
	}
}

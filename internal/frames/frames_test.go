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
		size int64
		rate int
		want int
		ok   bool
	}{
		{"NBLKS 15 at 48 kHz", core(15, 13), 1001, 48000, 512, true},
		{"NBLKS 15 at 44.1 kHz", core(15, 8), 1001, 44100, 512, true},
		{"NBLKS 7", core(7, 13), 1001, 48000, 256, true},
		{"an extension behind the core", core(15, 13), 5000, 48000, 512, true},
		{"cut short of its core's end", core(15, 13), 1000, 48000, 0, false},
		{"a core rate unlike the track's", core(15, 13), 1001, 96000, 0, false},
		{"a reserved core rate", core(15, 4), 1001, 48000, 0, false},
		{"fewer PCM blocks than a decoder takes", core(4, 13), 1001, 48000, 0, false},
		{"no core, as DTS Express", []byte{0x64, 0x58, 0x20, 0x25, 0, 0, 0, 0, 0}, 1001, 48000, 0, false},
		{"a short head", core(15, 13)[:8], 1001, 48000, 0, false},
	} {
		if got, ok := DTS(c.head, c.size, c.rate); got != c.want || ok != c.ok {
			t.Errorf("%s: DTS = %d, %v, want %d, %v", c.name, got, ok, c.want, c.ok)
		}
	}
}

// mlpUnit is an access unit of MLP or TrueHD whose substreams hold data, each list ending where the
// next begins: behind a major sync where sync is its last byte, of rate, the 4 bits that state it.
func mlpUnit(sync, rate byte, extra bool, data ...[]byte) []byte {
	var dir, body []byte
	for _, d := range data {
		body = append(body, d...)
		word := 1<<13 | len(body)/2 // check words end each substream
		if extra {
			dir = append(dir, byte(word>>8)|0x80, byte(word), 0, 0)
		} else {
			dir = append(dir, byte(word>>8), byte(word))
		}
	}
	head := make([]byte, 4)
	if sync != 0 {
		major := make([]byte, 28)
		copy(major, []byte{0xF8, 0x72, 0x6F, sync})
		if major[4] = rate << 4; sync == 0xBB {
			major[4], major[5] = 0x22, rate<<4
		}
		major[16] = byte(len(data) << 4)
		if extra { // two words of extensions behind it
			major[25], major[26] = 1, 1<<4
			major = append(major, 0, 0, 0, 0)
		}
		head = append(head, major...)
	}
	unit := slices.Concat(head, dir, body)
	unit[0], unit[1] = byte(len(unit)/2>>8), byte(len(unit)/2)
	return unit
}

// An access unit of TrueHD or MLP plays 40, 80 or 160 samples, as the major sync ahead of it says, and
// none ahead of the first. The last one of a TrueHD stream ends short by what the marker behind a
// substream's data says, one ahead of it only by what all of its substreams' do; MLP's marker says
// nothing of it.
func TestMLP(t *testing.T) {
	plain := make([]byte, 60)
	ends := func(short uint16) []byte { // the marker, then the check word
		return append(make([]byte, 54), 0xD2, 0x34, byte(short>>8), byte(short), 0x78, 0x90)
	}
	for _, c := range []struct {
		name    string
		sync    byte
		rate    byte
		extra   bool
		last    [][]byte
		samples int
		short   int
		midway  int // where the unit is not the last
	}{
		{"TrueHD at 48 kHz", 0xBA, 0, false, [][]byte{plain}, 40, 0, 0},
		{"TrueHD at 44.1 kHz, ending 10 short", 0xBA, 8, false, [][]byte{ends(0xE00A)}, 40, 10, 10},
		{"TrueHD at 96 kHz, three substreams", 0xBA, 1, false, [][]byte{plain, plain, ends(0x2000 | 47)}, 80, 47, 0},
		{"TrueHD at 96 kHz, three substreams agreeing", 0xBA, 1, false, [][]byte{ends(0xE02F), ends(0xE02F), ends(0xE02F)}, 80, 47, 47},
		{"TrueHD, two substreams at odds", 0xBA, 0, false, [][]byte{ends(0xE00A), ends(0xE00B)}, 40, 10, 0},
		{"TrueHD at 192 kHz, extensions and extra words", 0xBA, 2, true, [][]byte{ends(0xE000 | 159), plain}, 160, 159, 0},
		{"TrueHD ending on a whole unit", 0xBA, 0, false, [][]byte{ends(0xD234)}, 40, 0, 0},
		{"TrueHD said to end shorter than a unit", 0xBA, 0, false, [][]byte{ends(0xFFFF)}, 40, 40, 0},
		{"MLP at 88.2 kHz", 0xBB, 9, false, [][]byte{ends(0xD234)}, 80, 0, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			var m MLP
			parts := make([][]byte, len(c.last))
			for i := range parts {
				parts[i] = plain
			}
			first, last := mlpUnit(c.sync, c.rate, c.extra, parts...), mlpUnit(0, 0, c.extra, c.last...)
			for i, u := range []struct {
				unit []byte
				want int
			}{{last, 0}, {first, c.samples}, {last, c.samples}} { // the first ahead of any major sync
				size, samples := m.Unit(u.unit[:min(MLPHead, len(u.unit))])
				if size != len(u.unit) || samples != u.want {
					t.Errorf("unit %d: %d bytes, %d samples; want %d, %d", i, size, samples, len(u.unit), u.want)
				}
			}
			for name, unit := range map[string][]byte{"alone": last, "with a major sync": mlpUnit(c.sync, c.rate, c.extra, c.last...)} {
				if got, midway := m.Short(unit, true), m.Short(unit, false); got != c.short || midway != c.midway {
					t.Errorf("%s: ends %d samples short, %d ahead of the last; want %d, %d", name, got, midway, c.short, c.midway)
				}
			}
			for n := range len(last) { // cut anywhere, it is read no further
				m.Short(last[:n], true)
			}
		})
	}
	for name, head := range map[string][]byte{
		"no bytes": nil, "a length of no unit": {0xF0, 0x01, 0, 0}, "a rate of none": mlpUnit(0xBA, 5, false, plain)[:MLPHead],
	} {
		if size, samples := new(MLP).Unit(head); size != 0 || samples != 0 {
			t.Errorf("%s: %d bytes, %d samples; want no unit", name, size, samples)
		}
	}
}

// An ALAC packet plays its stream's frame, or the count its first element states, as the last packet
// of an encode does: here ffmpeg's, of 24-bit stereo, 2742 samples.
func TestALAC(t *testing.T) {
	for _, c := range []struct {
		name string
		pkt  []byte
		want int
		ok   bool
	}{
		{"a whole frame", []byte{0x20, 0x00, 0x04, 0x02, 0x02, 0x11, 0x0C}, 4096, true},
		{"a frame in few bytes", []byte{0x00, 0x00, 0x00}, 4096, true},
		{"its own count", []byte{0x20, 0x00, 0x14, 0x00, 0x00, 0x15, 0x6C}, 2742, true},
		{"its own count, cut", []byte{0x20, 0x00, 0x14, 0x00}, 0, false},
		{"a count past the frame", []byte{0x20, 0x00, 0x14, 0x00, 0x10, 0x15, 0x6C}, 0, false},
		{"no element of channels", []byte{0xE0, 0x00, 0x00}, 0, false},
		{"nothing", nil, 0, false},
	} {
		if got, ok := ALAC(c.pkt, 4096); got != c.want || ok != c.ok {
			t.Errorf("%s: %d, %v; want %d, %v", c.name, got, ok, c.want, c.ok)
		}
	}
}

// A WavPack block as Matroska stores it opens with its count of samples.
func TestWavPack(t *testing.T) {
	for _, c := range []struct {
		name string
		pkt  []byte
		want int
		ok   bool
	}{
		{"22050", []byte{0x22, 0x56, 0, 0, 0x33, 0x19}, 22050, true},
		{"none, as a block of metadata alone", []byte{0, 0, 0, 0}, 0, true},
		{"more than a block holds", []byte{0, 0, 0, 1}, 0, false},
		{"cut", []byte{0x22, 0x56, 0}, 0, false},
	} {
		if got, ok := WavPack(c.pkt); got != c.want || ok != c.ok {
			t.Errorf("%s: %d, %v; want %d, %v", c.name, got, ok, c.want, c.ok)
		}
	}
}

package mp3

import (
	"bytes"
	"encoding/binary"
	"os"
	"slices"
	"testing"
)

// Resync confirms an MPEG frame only by a second header at the computed frame length, inside the
// window, agreeing on version, layer and sample rate; a free-format frame's length is the one the
// headers of its stream in the window show, three at least. A lone header, two free-format ones or
// a next frame past the window confirm nothing, though the parser's scan accepts them. Nor do
// free-format headers of Layer I or II, which UTF-16 strings led by a byte-order mark and a
// replacement character ahead of Latin text spell, or Layer III frames too short to hold their
// side information or whose side information breaks a limit the standard sets: big_values over
// 288, a window-switching granule of block type 0, part2_3_length past the frame and the bytes
// main_data_begin reaches back.
func TestResyncNeedsAnAgreeingSecondFrame(t *testing.T) {
	frame := func(header ...byte) []byte {
		b := make([]byte, 417) // MPEG-1 Layer 3, 128 kbps, 44.1 kHz, no padding
		copy(b, header)
		return b
	}
	l3 := frame(0xFF, 0xFB, 0x90, 0x00)
	at48k := frame(0xFF, 0xFB, 0x94, 0x00)
	free := frame(0xFF, 0xFB, 0x00, 0x00) // bitrate index 0
	freePadded := append(frame(0xFF, 0xFB, 0x02, 0x00), 0)
	free48k := frame(0xFF, 0xFB, 0x04, 0x00)
	// Strings in UTF-16: little-endian behind a byte-order mark and a newline, and big-endian behind
	// a replacement character.
	utf16 := func(s string, big bool) []byte {
		var b []byte
		for _, c := range s {
			if big {
				b = append(b, 0, byte(c))
			} else {
				b = append(b, byte(c), 0)
			}
		}
		return b
	}
	bom := slices.Concat([]byte{0xFF, 0xFE}, utf16("\nTwinkle, twinkle, little star", false))
	replacement := slices.Concat([]byte{0xFF, 0xFD}, utf16("a, twinkle, twinkle, little sta", true))
	// side is four free-format MPEG-1 Layer III frames of 417 bytes, mono, whose side information
	// sets main_data_begin to begin and, in the second granule, part2_3_length to n, big_values to
	// values and window switching with a block type (none where negative), and the next header.
	side := func(begin, n, values, block int) []byte {
		f := make([]byte, 417)
		copy(f, []byte{0xFF, 0xFB, 0x00, 0xC0})
		at := 32
		put := func(v, width int) {
			for i := width - 1; i >= 0; i-- {
				f[at/8] |= byte(v>>i&1) << (7 - at%8)
				at++
			}
		}
		put(begin, 9)
		at += 5 + 4 + 59 // private bits, scfsi, the first granule
		put(n, 12)
		put(values, 9)
		at += 8 + 4
		if block >= 0 {
			put(1, 1)
			put(block, 2)
		}
		return slices.Concat(f, f, f, f, f[:4])
	}
	short := bytes.Repeat(slices.Concat([]byte{0xFF, 0xFB, 0x00, 0x00}, make([]byte, 31)), 4) // 35 bytes, 36 hold the side information
	for _, c := range []struct {
		name    string
		window  []byte
		off     int
		ok      bool
		scanned bool // what the parser's lenient scan makes of the window
	}{
		{"two agreeing frames", slices.Concat([]byte{1, 2, 3}, l3, l3[:4]), 3, true, true},
		{"lone header", slices.Concat([]byte{1, 2, 3}, l3), 0, false, true},
		{"next frame past the window", slices.Concat(l3, l3[:3]), 0, false, true},
		{"next frame at another rate", slices.Concat(l3, at48k[:4]), 0, false, true},
		{"free format, two headers", slices.Concat(free, free[:4]), 0, false, true},
		{"free format, three headers", slices.Concat([]byte{1, 2, 3}, free, free, free[:4]), 3, true, true},
		{"free format, padded", slices.Concat([]byte{1, 2, 3}, free, freePadded, free[:4]), 3, true, true},
		{"free format, the third header past the window", slices.Concat(free, free, free[:3]), 0, false, true},
		{"free format, the third header at another rate", slices.Concat(free, free, free48k[:4]), 0, false, true},
		{"free format, the third header two bytes on", slices.Concat(free, free, []byte{0, 0}, free[:4]), 0, false, true},
		{"free format behind a frame of another rate", slices.Concat(at48k, free, free, free[:4]), 417, true, true},
		{"UTF-16 strings led by a byte-order mark and a newline", slices.Concat(bom, bom, bom, bom), 0, false, true},
		{"a replacement character ahead of Latin text in UTF-16", slices.Concat(replacement, replacement, replacement, replacement), 0, false, true},
		{"free format, too short for the side information", short, 0, false, true},
		{"free format, side information at its limits", side(0, 8*(417-21), 288, 2), 0, true, true},
		{"free format, big_values over 288", side(0, 0, 289, -1), 0, false, true},
		{"free format, a window-switching granule of block type 0", side(0, 0, 0, 0), 0, false, true},
		{"free format, part2_3_length up to the bytes main_data_begin reaches back", side(10, 8*(10+417-21), 0, -1), 0, true, true},
		{"free format, part2_3_length a bit past them", side(10, 8*(10+417-21)+1, 0, -1), 0, false, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			if off, ok := (Codec{}).Resync(c.window); off != c.off || ok != c.ok {
				t.Errorf("Resync = %d, %v; want %d, %v", off, ok, c.off, c.ok)
			}
			if _, _, ok := parseMPEG(c.window, false); ok != c.scanned {
				t.Errorf("parseMPEG ok = %v, want %v", ok, c.scanned)
			}
		})
	}
}

// A free-format frame that states a CRC confirms a stream only where the CRC checks: LAME 3.100's
// protected free-format frames do, and with the first one's CRC damaged the second confirms.
func TestResyncChecksAProtectedFreeFormatFramesCRC(t *testing.T) {
	data, err := os.ReadFile("../../testdata/freeformat-crc.mp3")
	if err != nil {
		t.Fatal(err)
	}
	h, _ := decodeHeader(data)
	if !h.protected() || h.frameBitrate != 0 {
		t.Fatalf("setup: the fixture opens with %x, want a protected free-format header", data[:4])
	}
	for i := 0; i+6+32 <= len(data); i += 653 + int(data[i+2]>>1&1) {
		if got, want := crc16(crc16(0xFFFF, data[i+2:i+4]), data[i+6:i+6+32]), binary.BigEndian.Uint16(data[i+4:]); got != want {
			t.Fatalf("frame at %d: CRC %#04x, the frame states %#04x", i, got, want)
		}
	}
	if off, ok := (Codec{}).Resync(data); off != 0 || !ok {
		t.Errorf("Resync = %d, %v; want 0, true", off, ok)
	}
	damaged := slices.Clone(data)
	damaged[5] ^= 1
	if off, ok := (Codec{}).Resync(damaged); off != 653 || !ok {
		t.Errorf("the first CRC damaged: Resync = %d, %v; want the second frame at 653", off, ok)
	}
}

// Every frame of the free-format files LAME 3.100 wrote can open a stream: Layer III, its side
// information within the standard's limits, its CRC checking where it states one.
func TestLAMEFreeFormatFramesEachOpenAStream(t *testing.T) {
	for _, path := range []string{"../../testdata/freeformat.mp3", "../../testdata/freeformat22.mp3", "../../testdata/freeformat-crc.mp3"} {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		_, info, ok := parseMPEG(data, true)
		if !ok || info.freeLen == 0 {
			t.Fatalf("%s: no free-format length read", path)
		}
		n := 0
		for i := 0; i+4 <= len(data); n++ {
			h, ok := info.frame(data[i:])
			if !ok || !opensWith(data[i:], h, info.freeLen) {
				t.Errorf("%s: the frame at %d opens no stream", path, i)
				break
			}
			i += frameLength(h)
		}
		if n < 41 {
			t.Errorf("%s: %d frames", path, n)
		}
	}
}

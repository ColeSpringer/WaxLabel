package waxlabel_test

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/colespringer/waxlabel/internal/testfile"
)

// mp4SMPB is an iTunSMPB value as iTunes and fdkaac write it, of the delay, padding and original
// length, in hex.
func mp4SMPB(delay, padding, length uint64) string {
	return fmt.Sprintf(" 00000000 %08X %08X %016X 00000000 00000000 00000000 00000000 00000000 00000000 00000000 00000000",
		delay, padding, length)
}

// mp4SMPBFile is mono AAC-LC at 44.1 kHz of 46 frames of 1024, 47104 samples, moov first, its udta
// holding the items, with the edit list when given. chunkAt is where the samples start.
func mp4SMPBFile(entry, mdhd, edts []byte, frames, frame int, items ...[]byte) (data []byte, chunkAt int, sizes []int) {
	sizes = mp4Sizes(frames)
	udta := testfile.MP4Atom("udta", testfile.MP4Meta(testfile.MP4HdlrMdir(), testfile.MP4Ilst(items...)))
	trak := func(at int) []byte {
		chunkAt = at
		return testfile.MP4SoundTrack(entry, mdhd, edts, [][2]int{{frames, frame}}, at, sizes)
	}
	return testfile.MP4MoovFirst(44100, trak, udta, make([]byte, mp4Sum(sizes))), chunkAt, sizes
}

// mp4SMPBItem is the com.apple.iTunes iTunSMPB freeform item of the value.
func mp4SMPBItem(value string) []byte { return mp4Freeform("com.apple.iTunes", "iTunSMPB", value) }

// TestMP4ITunSMPBTrimsWhereNoEditPlaysMedia: with no edit list that plays media, the first iTunSMPB
// item takes its delay off the samples held and caps them at its original length, as fdkaac, qaac
// and iTunes state gapless trims; its padding is not read. An edit list rules where it has one. A
// download cut inside the audio loses the delay alone; one cut inside the delay plays nothing.
func TestMP4ITunSMPBTrimsWhereNoEditPlaysMedia(t *testing.T) {
	aac := func(edts []byte, items ...[]byte) []byte {
		data, _, _ := mp4SMPBFile(mp4AACEntry(), testfile.MP4MdhdOf(0, 44100, 47104), edts, 46, 1024, items...)
		return data
	}
	whole, chunkAt, sizes := mp4SMPBFile(mp4AACEntry(), testfile.MP4MdhdOf(0, 44100, 47104), nil, 46, 1024,
		mp4SMPBItem(mp4SMPB(2112, 892, 44100)))
	for _, c := range []struct {
		name    string
		data    []byte
		samples uint64
	}{
		{"no edit list", whole, 44100},
		{"padding 0 beside the original length", aac(nil, mp4SMPBItem(mp4SMPB(2112, 0, 44100))), 44100},
		{"an edit list rules", aac(testfile.MP4Edts([2]int64{44000, 2112}), mp4SMPBItem(mp4SMPB(2112, 892, 44100))), 44000},
		{"cut inside the mdat loses the delay alone", whole[:chunkAt+mp4Sum(sizes[:27])+5], 27*1024 - 2112},
		{"cut inside the delay plays nothing", whole[:chunkAt+mp4Sum(sizes[:2])+5], 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			if tr := mustParseBytes(t, c.data).Properties().First(); tr.TotalSamples != c.samples {
				t.Errorf("%d samples, %v; want %d", tr.TotalSamples, tr.Duration, c.samples)
			}
		})
	}
}

// mp4RenameEdts renames the file's one edts free, the same size, so no offset moves.
func mp4RenameEdts(t *testing.T, data []byte) []byte {
	t.Helper()
	if bytes.Count(data, []byte("edts")) != 1 {
		t.Fatalf("%d edts atoms", bytes.Count(data, []byte("edts")))
	}
	return bytes.Replace(data, []byte("edts"), []byte("free"), 1)
}

// The HE-AAC fixtures, whose explicit SBR configs play at twice the media timescale's rate where
// they are not downsampled, state iTunSMPB figures at the played rate with a padding of 0; with
// their edit lists renamed they read the lengths those edit lists give. An odd original length
// reads exactly.
func TestMP4ITunSMPBHEAACFixtures(t *testing.T) {
	for _, c := range []struct {
		name, file string
		samples    uint64
		odd        bool
	}{
		{"v1", "heaac_v1.m4a", 132300, false},
		{"v2", "heaac_v2.m4a", 144000, false},
		{"downsampled", "heaac_ds.m4a", 144000, false},
		{"v1 of an odd length", "heaac_v1.m4a", 132299, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			data, err := os.ReadFile(filepath.Join("..", "testdata", c.file))
			if err != nil {
				t.Fatal(err)
			}
			data = mp4RenameEdts(t, data)
			if c.odd {
				data = bytes.Replace(data, []byte(" 00000000000204CC "), []byte(" 00000000000204CB "), 1)
			}
			tr := mustParseBytes(t, data).Properties().First()
			if tr.TotalSamples != c.samples || tr.Duration != mp4SamplesDuration(c.samples, tr.SampleRate) {
				t.Errorf("%d samples, %v at %d Hz; want %d", tr.TotalSamples, tr.Duration, tr.SampleRate, c.samples)
			}
		})
	}
}

// mp4SamplesDuration is n samples at rate, rounded to the nanosecond.
func mp4SamplesDuration(n uint64, rate int) time.Duration {
	return time.Duration(float64(n)/float64(rate)*float64(time.Second) + 0.5)
}

// mp4InsertItem appends an item to the file's moov.udta.meta.ilst, growing each of the four, and
// moves the stco offsets behind it by its size.
func mp4InsertItem(t *testing.T, data, item []byte) []byte {
	t.Helper()
	path := []string{"moov", "udta", "meta", "ilst"}
	var sizes []int
	start, end := 0, len(data)
	for i, name := range path {
		found := false
		for off := start; off+8 <= end; {
			size := int(binary.BigEndian.Uint32(data[off:]))
			if size < 8 || off+size > end {
				t.Fatalf("%s: atom at %d of size %d", name, off, size)
			}
			if string(data[off+4:off+8]) == name {
				sizes = append(sizes, off)
				start, end, found = off+8, off+size, true
				if name == "meta" {
					start += 4
				}
				break
			}
			off += size
		}
		if !found {
			t.Fatalf("no %s in %v", name, path[:i])
		}
	}
	out := slices.Concat(data[:end], item, data[end:])
	for _, off := range sizes {
		binary.BigEndian.PutUint32(out[off:], binary.BigEndian.Uint32(out[off:])+uint32(len(item)))
	}
	moov := sizes[0]
	moovEnd := moov + int(binary.BigEndian.Uint32(out[moov:]))
	for at := moov; ; {
		i := bytes.Index(out[at:moovEnd], []byte("stco"))
		if i < 0 {
			break
		}
		p := at + i + 4
		n := int(binary.BigEndian.Uint32(out[p+4:]))
		for k := range n {
			e := p + 8 + 4*k
			binary.BigEndian.PutUint32(out[e:], binary.BigEndian.Uint32(out[e:])+uint32(len(item)))
		}
		at = p
	}
	return out
}

// ffmpeg's +faststart AAC with its edit list renamed free and an iTunSMPB item added as an encoder
// states one: its delay the edit list's media time, its original length the source's 44100 samples
// and its padding the rest of the frames. ffmpeg takes the delay alone off and decodes the frames
// whole, so the file reads ffmpeg's count less the padding; cut inside its mdat it reads ffmpeg's
// count exactly, the samples held less the delay.
func TestDifferentialMP4ITunSMPB(t *testing.T) {
	requireTool(t, "ffmpeg")
	dir := t.TempDir()
	src := ffmpegEncode(t, filepath.Join(dir, "fs.m4a"), "-f", "lavfi", "-i", "sine=frequency=440:duration=1:sample_rate=44100",
		"-c:a", "aac", "-b:a", "64k", "-movflags", "+faststart")
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	media, first, base := ffprobeMediaTiming(t, src)
	if base != 44100 || first >= 0 {
		t.Fatalf("time base 1/%d, first packet at %d", base, first)
	}
	delay := uint64(-first)
	frames := (uint64(media) + 1023) / 1024 * 1024
	padding := frames - delay - 44100
	data = mp4InsertItem(t, mp4RenameEdts(t, data), mp4SMPBItem(mp4SMPB(delay, padding, 44100)))
	whole := filepath.Join(dir, "smpb.m4a")
	if err := os.WriteFile(whole, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if got, ff := mustParseFile(t, whole).Properties().First().TotalSamples, ffmpegDecodedSamples(t, whole, 1); got != 44100 || uint64(ff)-padding != 44100 {
		t.Errorf("TotalSamples %d, ffmpeg %d less the padding %d; want 44100 both", got, ff, padding)
	}
	mdat := mp4TopLevel(t, data, "mdat")[0]
	for _, at := range []int{mdat + (len(data)-mdat)/4, mdat + (len(data)-mdat)*6/10} {
		cut := filepath.Join(dir, fmt.Sprintf("cut%d.m4a", at))
		if err := os.WriteFile(cut, data[:at], 0o644); err != nil {
			t.Fatal(err)
		}
		if got, want := mustParseFile(t, cut).Properties().First().TotalSamples, ffmpegDecodedSamples(t, cut, 1); got != uint64(want) {
			t.Errorf("cut at %d: TotalSamples %d, ffmpeg %d", at, got, want)
		}
	}
}

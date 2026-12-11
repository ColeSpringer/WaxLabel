package testfile

import (
	"bytes"
	"encoding/binary"
	"slices"
)

// MP4MdhdOf is a media header of the given version (0 or 1), timescale and duration.
func MP4MdhdOf(version byte, timescale uint32, duration uint64) []byte {
	if version == 1 {
		p := make([]byte, 32)
		p[0] = 1
		binary.BigEndian.PutUint32(p[20:], timescale)
		binary.BigEndian.PutUint64(p[24:], duration)
		return MP4Atom("mdhd", p)
	}
	return MP4Atom("mdhd", slices.Concat([]byte{0, 0, 0, 0}, make([]byte, 8), BE32(int(timescale)), BE32(int(duration)), make([]byte, 4)))
}

// MP4Stts is a time-to-sample table of (sample count, duration) entries.
func MP4Stts(entries ...[2]int) []byte {
	p := slices.Concat([]byte{0, 0, 0, 0}, BE32(len(entries)))
	for _, e := range entries {
		p = slices.Concat(p, BE32(e[0]), BE32(e[1]))
	}
	return MP4Atom("stts", p)
}

// MP4DOps is an Opus specific box: version 0, the channel count, the pre-skip and the input rate,
// no gain and channel mapping family 0.
func MP4DOps(channels, preSkip, rate int) []byte {
	return MP4Atom("dOps", slices.Concat([]byte{0, byte(channels)}, BE16(preSkip), BE32(rate), []byte{0, 0, 0}))
}

// MP4SoundTrack is track 1, a sound trak: its tkhd, edts when given, the media header and an stbl of
// stsd, an stts of the entries and one chunk at chunkAt of samples of the sizes. With no sizes the
// tables are the empty ones an empty_moov file carries.
func MP4SoundTrack(stsd, mdhd, edts []byte, stts [][2]int, chunkAt int, sizes []int) []byte {
	var stsc, stsz, stco []byte
	chunks := 0
	if len(sizes) > 0 {
		stsc = slices.Concat(BE32(1), BE32(len(sizes)), BE32(1))
		for _, s := range sizes {
			stsz = append(stsz, BE32(s)...)
		}
		stco, chunks = BE32(chunkAt), 1
	}
	stbl := MP4Atom("stbl", slices.Concat(stsd, MP4Stts(stts...),
		MP4Atom("stsc", slices.Concat([]byte{0, 0, 0, 0}, BE32(chunks), stsc)),
		MP4Atom("stsz", slices.Concat([]byte{0, 0, 0, 0}, BE32(0), BE32(len(sizes)), stsz)),
		MP4Atom("stco", slices.Concat([]byte{0, 0, 0, 0}, BE32(chunks), stco))))
	mdia := MP4Atom("mdia", slices.Concat(mdhd, MP4HdlrSoun(), MP4Atom("minf", stbl)))
	return MP4Atom("trak", slices.Concat(mp4Tkhd(1), edts, mdia))
}

// MP4Mvex is an mvex whose trex gives track 1 a default sample duration and size.
func MP4Mvex(defaultDuration, defaultSize int) []byte {
	return MP4Atom("mvex", MP4Atom("trex", slices.Concat([]byte{0, 0, 0, 0}, BE32(1), BE32(1),
		BE32(defaultDuration), BE32(defaultSize), BE32(0))))
}

// MP4Run is a trun as a builder writes it: its flags and the durations and sizes of its samples,
// each written per sample where the flags say so. Count is the sample count where neither is.
type MP4Run struct {
	Flags     uint32
	Count     int
	Durations []int
	Sizes     []int
}

// samples is how many samples the run holds.
func (r MP4Run) samples() int { return max(r.Count, len(r.Durations), len(r.Sizes)) }

// Trun flags, for MP4Run.
const (
	TrunDataOffset = 0x1
	TrunDuration   = 0x100
	TrunSize       = 0x200
)

// Tfhd flags, for MP4Fragment.
const (
	TfhdBaseDataOffset    = 0x1
	TfhdDuration          = 0x8
	TfhdSize              = 0x10
	TfhdSampleFlags       = 0x20
	TfhdDefaultBaseIsMoof = 0x20000
)

// MP4Tfdt is a version 1 track fragment decode time box.
func MP4Tfdt(decodeTime uint64) []byte {
	return MP4Atom("tfdt", binary.BigEndian.AppendUint64([]byte{1, 0, 0, 0}, decodeTime))
}

// MP4Fragment is a moof placed at at, of an mfhd and one traf for track 1, and the mdat holding its
// runs' samples. The tfhd carries tfhdFlags and the default duration and size those flags call for,
// and tfdt, unless it is nil, follows it; its base-data-offset, where set, is at, the moof's start,
// and a run that carries a data offset points at its samples from there, as ffmpeg's muxer writes
// them. A sample with no size of its own is defaultSize bytes, which the tfhd states, or with no
// size flag a trex must.
func MP4Fragment(at int, tfhdFlags uint32, defaultDuration, defaultSize int, tfdt []byte, runs ...MP4Run) []byte {
	tfhd := slices.Concat(BE32(int(tfhdFlags)), BE32(1))
	if tfhdFlags&TfhdBaseDataOffset != 0 {
		tfhd = binary.BigEndian.AppendUint64(tfhd, uint64(at))
	}
	if tfhdFlags&TfhdDuration != 0 {
		tfhd = append(tfhd, BE32(defaultDuration)...)
	}
	if tfhdFlags&TfhdSize != 0 {
		tfhd = append(tfhd, BE32(defaultSize)...)
	}
	if tfhdFlags&TfhdSampleFlags != 0 {
		tfhd = append(tfhd, BE32(0x02000000)...)
	}
	build := func(moofLen int) (moof, mdat []byte) {
		traf := slices.Concat(MP4Atom("tfhd", tfhd), tfdt)
		for _, r := range runs {
			p := slices.Concat(BE32(int(r.Flags)), BE32(r.samples()))
			if r.Flags&TrunDataOffset != 0 {
				p = append(p, BE32(moofLen+8+len(mdat))...)
			}
			for i := range r.samples() {
				size := defaultSize
				if r.Flags&TrunDuration != 0 {
					p = append(p, BE32(r.Durations[i])...)
				}
				if r.Flags&TrunSize != 0 {
					size = r.Sizes[i]
					p = append(p, BE32(size)...)
				}
				mdat = append(mdat, bytes.Repeat([]byte{0xA5}, size)...)
			}
			traf = append(traf, MP4Atom("trun", p)...)
		}
		mfhd := MP4Atom("mfhd", slices.Concat([]byte{0, 0, 0, 0}, BE32(1)))
		return MP4Atom("moof", slices.Concat(mfhd, MP4Atom("traf", traf))), MP4Atom("mdat", mdat)
	}
	moof, _ := build(0)
	moof, mdat := build(len(moof))
	return slices.Concat(moof, mdat)
}

// MP4MoovFirst is ftyp, a moov of an mvhd of the movie timescale, the trak and mvex, an mdat of
// payload unless it is nil, and then each fragment, built at its offset. trak is told where the
// payload starts.
func MP4MoovFirst(movieTimescale uint32, trak func(chunkAt int) []byte, mvex, payload []byte, frags ...func(at int) []byte) []byte {
	build := func(chunkAt int) []byte {
		out := slices.Concat(MP4Ftyp(), MP4Atom("moov", slices.Concat(MP4Mvhd(movieTimescale, 0), trak(chunkAt), mvex)))
		if payload != nil {
			out = append(out, MP4Atom("mdat", payload)...)
		}
		return out
	}
	out := build(0)
	out = build(len(out) - len(payload))
	for _, f := range frags {
		out = append(out, f(len(out))...)
	}
	return out
}

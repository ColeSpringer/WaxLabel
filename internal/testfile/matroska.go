package testfile

import (
	"encoding/binary"
	"math"
	"slices"
)

const (
	idEBML        = 0x1A45DFA3
	idDocType     = 0x4282
	IDSegment     = 0x18538067
	IDInfo        = 0x1549A966
	IDDuration    = 0x4489
	IDSegTitle    = 0x7BA9
	IDTracks      = 0x1654AE6B
	IDTrackEntry  = 0xAE
	IDTrackType   = 0x83
	IDCodecID     = 0x86
	IDCluster     = 0x1F43B675
	IDTimestamp   = 0xE7
	IDSimpleBlock = 0xA3
	IDCues        = 0x1C53BB6B
	IDCuePoint    = 0xBB
	idCueTime     = 0xB3
	IDCueTrackPos = 0xB7
	idCueTrack    = 0xF7
	IDTags        = 0x1254C367
	IDTag         = 0x7373
	IDTargets     = 0x63C0
	IDTgtTypeVal  = 0x68CA
	IDTagTrackUID = 0x63C5
	IDSimpleTag   = 0x67C8
	IDTagName     = 0x45A3
	IDTagString   = 0x4487

	IDTimestampScale   = 0x2AD7B1
	IDTrackNumber      = 0xD7
	IDCodecPrivate     = 0x63A2
	IDCodecDelay       = 0x56AA
	IDDefaultDuration  = 0x23E383
	IDAudio            = 0xE1
	IDSampFreq         = 0xB5
	IDOutSampFreq      = 0x78B5
	IDChannels         = 0x9F
	IDBitDepth         = 0x6264
	IDContentEncodings = 0x6D80
	idContentEncoding  = 0x6240
	idContentEncType   = 0x5033
	idContentComp      = 0x5034
	idContentCompAlgo  = 0x4254
	idContentCompSet   = 0x4255
	idContentEncrypt   = 0x5035
	idCueClusterPos    = 0xF1
	idCueRelativePos   = 0xF0
	idCueDuration      = 0xB2
	IDBlockGroup       = 0xA0
	IDBlock            = 0xA1
	IDBlockDuration    = 0x9B
	IDDiscardPadding   = 0x75A2
)

// Track types.
const (
	TrackVideo = 1
	TrackAudio = 2
)

// IDBytes is an element ID's bytes; the ID carries its own length marker.
func IDBytes(id uint64) []byte {
	b := binary.BigEndian.AppendUint32(nil, uint32(id))
	for len(b) > 1 && b[0] == 0 {
		b = b[1:]
	}
	return b
}

// El is an EBML element with a full-width (8-byte) size, valid whatever the payload's length.
func El(id uint64, payload ...[]byte) []byte {
	p := slices.Concat(payload...)
	return slices.Concat(IDBytes(id), fullSize(len(p)), p)
}

// Uint is an unsigned-integer element with an 8-byte value.
func Uint(id, v uint64) []byte { return El(id, binary.BigEndian.AppendUint64(nil, v)) }

func SimpleTag(name, value string) []byte {
	return El(IDSimpleTag, El(IDTagName, []byte(name)), El(IDTagString, []byte(value)))
}

// TagGroup is a Tag group at album level, scoped to a track when trackUID is not zero.
func TagGroup(trackUID uint64, simples ...[]byte) []byte {
	targets := Uint(IDTgtTypeVal, 50)
	if trackUID != 0 {
		targets = slices.Concat(targets, Uint(IDTagTrackUID, trackUID))
	}
	return El(IDTag, El(IDTargets, targets), slices.Concat(simples...))
}

func EBMLHeader(docType string) []byte { return El(idEBML, El(idDocType, []byte(docType))) }

// AudioCluster is a Cluster at timestamp ts holding one frame of track 1. Without one a file has
// no audio, and the editor refuses to write it.
func AudioCluster(ts uint64) []byte {
	return El(IDCluster, Uint(IDTimestamp, ts), El(IDSimpleBlock, []byte{0x81, 0, 0, 0, 0xAA, 0xBB}))
}

// Matroska is a docType file: an EBML header and a Segment holding an Info with title (none when
// title is empty), AudioCluster(0) and elements.
func Matroska(docType, title string, elements ...[]byte) []byte {
	var info []byte
	if title != "" {
		info = El(IDInfo, El(IDSegTitle, []byte(title)))
	}
	return slices.Concat(EBMLHeader(docType), El(IDSegment, info, AudioCluster(0), slices.Concat(elements...)))
}

// MultiCluster is a three-cluster Matroska whose Cues point at each cluster through a 2-byte
// position, before the clusters when frontCues is set. minimalSegment gives the Segment the
// shortest size VINT, so an edit that grows it widens the VINT.
func MultiCluster(frontCues, minimalSegment bool) []byte {
	info := El(IDInfo, El(IDSegTitle, []byte("x")))
	tracks := El(IDTracks, El(IDTrackEntry, Uint(IDTrackType, 2), El(IDCodecID, []byte("A_PCM/INT/LIT"))))
	clusters := [][]byte{AudioCluster(0), AudioCluster(1), AudioCluster(2)}
	cues := func(first int) []byte {
		var points []byte
		for i, off := 0, first; i < len(clusters); off, i = off+len(clusters[i]), i+1 {
			pos := []byte{0xF1, 0x82, byte(off >> 8), byte(off)} // CueClusterPosition, 2-byte value
			points = append(points, El(IDCuePoint, Uint(idCueTime, uint64(i)),
				El(IDCueTrackPos, Uint(idCueTrack, 1), pos))...)
		}
		return El(IDCues, points)
	}
	pre := len(info) + len(tracks)
	body := slices.Concat(info, tracks, slices.Concat(clusters...), cues(pre))
	if frontCues {
		body = slices.Concat(info, tracks, cues(pre+len(cues(0))), slices.Concat(clusters...))
	}
	segment := El(IDSegment, body)
	if minimalSegment {
		segment = MinWidthSegment(body)
	}
	return slices.Concat(EBMLHeader("matroska"), segment)
}

// ManyCues is a three-cluster Matroska titled "x" whose Cues, behind the clusters, hold n cue points
// as mkvmerge writes one for each line of subtitles, the i-th at cluster i%3 through a 2-byte
// position. tail ends the Segment.
func ManyCues(n int, tail ...[]byte) []byte {
	pre := slices.Concat(El(IDInfo, El(IDSegTitle, []byte("x"))),
		El(IDTracks, El(IDTrackEntry, Uint(IDTrackType, 2), El(IDCodecID, []byte("A_PCM/INT/LIT")))))
	cluster := AudioCluster(0)
	var points []byte
	for i := range n {
		points = append(points, minWidthEl(IDCuePoint, minWidthEl(idCueTime, BE32(i)),
			minWidthEl(IDCueTrackPos, minWidthEl(idCueTrack, []byte{1}), minWidthEl(idCueClusterPos, BE16(len(pre)+i%3*len(cluster))),
				minWidthEl(idCueRelativePos, []byte{17}), minWidthEl(idCueDuration, BE16(2000))))...)
	}
	return slices.Concat(EBMLHeader("matroska"),
		El(IDSegment, pre, cluster, cluster, cluster, El(IDCues, points), slices.Concat(tail...)))
}

func minWidthEl(id uint64, payload ...[]byte) []byte {
	p := slices.Concat(payload...)
	return slices.Concat(IDBytes(id), minWidthSize(len(p)), p)
}

// MinWidthSegment is a Segment whose size VINT has the shortest valid width.
func MinWidthSegment(body []byte) []byte { return minWidthEl(IDSegment, body) }

func fullSize(n int) []byte {
	b := binary.BigEndian.AppendUint64(nil, uint64(n))
	b[0] = 0x01
	return b
}

func minWidthSize(n int) []byte {
	v := uint64(n)
	for w := 1; w < 8; w++ {
		if v < uint64(1)<<(7*w)-1 {
			b := make([]byte, w)
			for i := w - 1; i >= 0; i-- {
				b[i] = byte(v)
				v >>= 8
			}
			b[0] |= 0x80 >> (w - 1)
			return b
		}
	}
	return fullSize(n)
}

// Float is a float element with an 8-byte value.
func Float(id uint64, v float64) []byte {
	return El(id, binary.BigEndian.AppendUint64(nil, math.Float64bits(v)))
}

// Int is a signed-integer element with an 8-byte value.
func Int(id uint64, v int64) []byte { return Uint(id, uint64(v)) }

// AudioTrack is a TrackEntry of an audio track: its number, CodecID, Audio element (rate and
// channels, the bit depth where not 0) and children.
func AudioTrack(number uint64, codec string, rate float64, channels, depth uint64, children ...[]byte) []byte {
	audio := slices.Concat(Float(IDSampFreq, rate), Uint(IDChannels, channels))
	if depth != 0 {
		audio = slices.Concat(audio, Uint(IDBitDepth, depth))
	}
	return El(IDTrackEntry, Uint(IDTrackNumber, number), Uint(IDTrackType, TrackAudio), El(IDCodecID, []byte(codec)),
		El(IDAudio, audio), slices.Concat(children...))
}

// HeaderRemoval is the ContentEncodings of a track whose frames lost the stripped bytes from their
// head, as older mkvmerge wrote MP3, AC-3 and DTS by default.
func HeaderRemoval(stripped []byte) []byte {
	return El(IDContentEncodings, El(idContentEncoding,
		El(idContentComp, Uint(idContentCompAlgo, 3), El(idContentCompSet, stripped))))
}

// ZlibFrames is the ContentEncodings of a track whose frames are zlib-compressed (algorithm 0).
func ZlibFrames() []byte {
	return El(IDContentEncodings, El(idContentEncoding, El(idContentComp, Uint(idContentCompAlgo, 0))))
}

// EncryptedFrames is the ContentEncodings of a track whose frames are encrypted.
func EncryptedFrames() []byte {
	return El(IDContentEncodings, El(idContentEncoding, Uint(idContentEncType, 1), El(idContentEncrypt)))
}

// Lacing is how a block packs more than one frame: the bits it sets in the block's flags.
type Lacing byte

const (
	NoLacing    Lacing = 0
	XiphLacing  Lacing = 0x02
	FixedLacing Lacing = 0x04
	EBMLLacing  Lacing = 0x06
)

// BlockBody is the body of a SimpleBlock or a Block: the track number, the timecode relative to the
// cluster's, the flags, and frames laced as lacing says (one frame, unlaced, by NoLacing).
func BlockBody(track uint64, timecode int16, lacing Lacing, frames ...[]byte) []byte {
	b := slices.Concat(minWidthSize(int(track)), binary.BigEndian.AppendUint16(nil, uint16(timecode)), []byte{0x80 | byte(lacing)})
	if lacing == NoLacing {
		return slices.Concat(b, slices.Concat(frames...))
	}
	b = append(b, byte(len(frames)-1))
	last := len(frames) - 1
	switch lacing {
	case XiphLacing:
		for _, f := range frames[:last] {
			n := len(f)
			for ; n >= 255; n -= 255 {
				b = append(b, 255)
			}
			b = append(b, byte(n))
		}
	case EBMLLacing:
		b = append(b, minWidthSize(len(frames[0]))...)
		for i := 1; i < last; i++ {
			b = append(b, signedVINT(len(frames[i])-len(frames[i-1]))...)
		}
	}
	return slices.Concat(b, slices.Concat(frames...))
}

// signedVINT is an EBML lacing size difference: v biased by half its width's range, in two bytes.
func signedVINT(v int) []byte {
	u := uint16(v + (1<<13 - 1))
	return []byte{0x40 | byte(u>>8), byte(u)}
}

// SimpleBlock is a keyframe SimpleBlock of BlockBody's.
func SimpleBlock(track uint64, timecode int16, lacing Lacing, frames ...[]byte) []byte {
	return El(IDSimpleBlock, BlockBody(track, timecode, lacing, frames...))
}

// BlockGroup is a BlockGroup holding a Block of body and children, such as a BlockDuration or a
// DiscardPadding.
func BlockGroup(body []byte, children ...[]byte) []byte {
	return El(IDBlockGroup, El(IDBlock, body), slices.Concat(children...))
}

// Cluster is a Cluster at timestamp ts holding the blocks.
func Cluster(ts uint64, blocks ...[]byte) []byte {
	return El(IDCluster, Uint(IDTimestamp, ts), slices.Concat(blocks...))
}

// AudioFile is a Matroska file: an EBML header and a Segment holding an Info of the timestamp scale
// in nanoseconds (1 ms where 0) and the Duration in its units (none where 0), the tracks, and the
// clusters.
func AudioFile(scale uint64, duration float64, tracks [][]byte, clusters ...[]byte) []byte {
	if scale == 0 {
		scale = 1000000
	}
	info := Uint(IDTimestampScale, scale)
	if duration != 0 {
		info = slices.Concat(info, Float(IDDuration, duration))
	}
	return slices.Concat(EBMLHeader("matroska"), El(IDSegment, El(IDInfo, info), El(IDTracks, slices.Concat(tracks...)), slices.Concat(clusters...)))
}

// XiphPrivate is a CodecPrivate of packets in Xiph lacing, as Matroska stores the Vorbis headers.
func XiphPrivate(packets ...[]byte) []byte {
	b := []byte{byte(len(packets) - 1)}
	for _, p := range packets[:len(packets)-1] {
		n := len(p)
		for ; n >= 255; n -= 255 {
			b = append(b, 255)
		}
		b = append(b, byte(n))
	}
	return slices.Concat(b, slices.Concat(packets...))
}

// VorbisID is a Vorbis identification header: 2 channels at 44100 Hz, and the block sizes'
// exponents, the short one in the low nibble.
func VorbisID(blockSizes byte) []byte {
	return slices.Concat([]byte("\x01vorbis"), LE32(0), []byte{2}, LE32(44100), make([]byte, 12), []byte{blockSizes, 1})
}

// VorbisSetup is the end of a Vorbis setup header: lead bits standing for what precedes the mode
// table, then the table, a mode a flag, and the framing bit, packed low bit first as Vorbis packs
// them.
func VorbisSetup(lead int, flags ...bool) []byte {
	var bitsOut []byte
	put := func(v uint64, n int) {
		for i := range n {
			bitsOut = append(bitsOut, byte(v>>i&1))
		}
	}
	for i := range lead {
		put(uint64(i%3&1), 1)
	}
	put(uint64(len(flags)-1), 6)
	for i, f := range flags {
		var flag uint64
		if f {
			flag = 1
		}
		put(flag, 1)
		put(0, 32)        // window and transform type
		put(uint64(i), 8) // mapping
	}
	put(1, 1) // framing
	out := []byte("\x05vorbis")
	for i, b := range bitsOut {
		if i%8 == 0 {
			out = append(out, 0)
		}
		out[len(out)-1] |= b << (i % 8)
	}
	return out
}

// FLACPrivate is a FLAC CodecPrivate as ffmpeg writes it: "fLaC" and the STREAMINFO block (44100
// Hz, 2 channels, 16-bit, 4096-sample blocks).
func FLACPrivate() []byte { return slices.Concat([]byte("fLaC"), FLACBlock(0x80, streamInfo())) }

// FLACFrame is the header of frame num of FLACPrivate's stream coding block samples, then 8 bytes
// standing for its subframes.
func FLACFrame(num, block int) []byte {
	h := []byte{0xFF, 0xF8, 12<<4 | 9, 1<<4 | 4<<1, byte(num)}
	if block != 4096 {
		h[2] = 7<<4 | 9
		h = append(h, byte((block-1)>>8), byte(block-1))
	}
	var crc byte
	for _, b := range h {
		crc ^= b
		for range 8 {
			if crc&0x80 != 0 {
				crc = crc<<1 ^ 0x07
			} else {
				crc <<= 1
			}
		}
	}
	return slices.Concat(h, []byte{crc}, make([]byte, 8))
}

// OpusHead is an Opus identification header for 2 channels at 48000 Hz with the pre-skip given.
func OpusHead(preSkip int) []byte {
	return slices.Concat([]byte("OpusHead\x01\x02"), LE16(preSkip), LE32(48000), make([]byte, 3))
}

// ElUnknown is an EBML element of unknown size, as a muxer writing to a pipe or a live stream
// leaves a Segment and its Clusters.
func ElUnknown(id uint64, payload ...[]byte) []byte {
	return slices.Concat(IDBytes(id), []byte{0x01, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF}, slices.Concat(payload...))
}

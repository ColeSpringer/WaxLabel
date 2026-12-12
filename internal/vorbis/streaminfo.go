package vorbis

import (
	"encoding/binary"
	"fmt"

	"github.com/colespringer/waxlabel/internal/bits"
	"github.com/colespringer/waxlabel/internal/core"
	"github.com/colespringer/waxlabel/waxerr"
)

// StreamInfoLen is the byte length of a FLAC STREAMINFO block body.
const StreamInfoLen = 34

// ParseStreamInfo decodes the 34-byte STREAMINFO body into an AudioTrack. The
// bit-packed region holds a 20-bit sample rate, 3-bit channel count (less
// one), 5-bit bits-per-sample (less one), and 36-bit total sample count.
//
// It lives here because the native .flac stream and the Ogg FLAC mapping (whose
// identification packet ends with the same STREAMINFO block) both need it.
func ParseStreamInfo(body []byte) (core.AudioTrack, error) {
	if len(body) < StreamInfoLen {
		return core.AudioTrack{}, fmt.Errorf("%w: STREAMINFO is %d bytes, need %d", waxerr.ErrInvalidData, len(body), StreamInfoLen)
	}
	t := core.AudioTrack{Codec: "flac"}
	t.MinBlockSize = int(binary.BigEndian.Uint16(body[0:2]))
	t.MaxBlockSize = int(binary.BigEndian.Uint16(body[2:4]))

	t.SampleRate = int(body[10])<<12 | int(body[11])<<4 | int(body[12])>>4
	t.Channels = int(body[12]>>1&0x07) + 1
	t.BitsPerSample = int((body[12]&0x01)<<4|body[13]>>4) + 1
	t.TotalSamples = uint64(body[13]&0x0F)<<32 | uint64(body[14])<<24 |
		uint64(body[15])<<16 | uint64(body[16])<<8 | uint64(body[17])
	copy(t.MD5[:], body[18:34])

	if t.SampleRate == 0 {
		return t, fmt.Errorf("%w: STREAMINFO sample rate is zero", waxerr.ErrInvalidData)
	}
	t.Duration = core.SamplesToDuration(t.TotalSamples, t.SampleRate)
	return t, nil
}

// PlaceholderTotal reports a STREAMINFO body whose total is a piped WAV's placeholder: in a header its
// encoder never finished (an all-zero MD5 and a minimum frame size of 0), a total whose bytes, at
// channels x ceil(bits/8) a sample frame, lie below 2^31 or 2^32 by at most 4096 plus one sample
// frame, the data sizes ffmpeg, lame, sox and arecord write to a pipe. Such a total states nothing.
func PlaceholderTotal(body []byte) bool {
	if len(body) < StreamInfoLen || body[4]|body[5]|body[6] != 0 || [16]byte(body[18:34]) != [16]byte{} {
		return false
	}
	frame := uint64(body[12]>>1&0x07+1) * uint64(((body[12]&0x01)<<4|body[13]>>4)/8+1)
	n := (uint64(body[13]&0x0F)<<32 | uint64(binary.BigEndian.Uint32(body[14:18]))) * frame
	for _, limit := range []uint64{1 << 31, 1 << 32} {
		if n < limit && limit-n <= 4096+frame {
			return true
		}
	}
	return false
}

// FLAC metadata block type codes, shared by the native stream and the Ogg mapping
// (where each header packet carries one block).
const (
	BlockStreamInfo    = 0
	BlockPadding       = 1
	BlockApplication   = 2
	BlockSeekTable     = 3
	BlockVorbisComment = 4
	BlockCueSheet      = 5
	BlockPicture       = 6
	BlockInvalid       = 127

	// MaxBlockBody is the largest body a block's 24-bit length field can describe.
	MaxBlockBody = 1<<24 - 1
)

// BlockName is the specification's name for a metadata block type, for diagnostics and
// the native view.
func BlockName(code byte) string {
	switch code {
	case BlockStreamInfo:
		return "STREAMINFO"
	case BlockPadding:
		return "PADDING"
	case BlockApplication:
		return "APPLICATION"
	case BlockSeekTable:
		return "SEEKTABLE"
	case BlockVorbisComment:
		return "VORBIS_COMMENT"
	case BlockCueSheet:
		return "CUESHEET"
	case BlockPicture:
		return "PICTURE"
	default:
		return "UNKNOWN"
	}
}

// CheckBlockSize refuses a block body of n bytes that the 24-bit length field cannot describe,
// which would otherwise be written truncated into a corrupt file: ErrPictureTooLarge for a
// picture, ErrContentTooLarge for any other block.
func CheckBlockSize(code byte, n int) error {
	if n <= MaxBlockBody {
		return nil
	}
	got, max := bits.SizeOverLimit(int64(n), MaxBlockBody)
	if code == BlockPicture {
		return fmt.Errorf("%w: picture block is %s, max %s", waxerr.ErrPictureTooLarge, got, max)
	}
	return fmt.Errorf("%w: %s block is %s, over the 24-bit limit of %s", waxerr.ErrContentTooLarge, BlockName(code), got, max)
}

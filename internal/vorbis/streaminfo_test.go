package vorbis

import "testing"

// streamInfoBody builds a 44.1 kHz STREAMINFO body holding total, its MD5 all zeros and its minimum
// frame size 0, as an encoder writing to a pipe leaves it.
func streamInfoBody(channels, bitsPerSample int, total uint64) []byte {
	b := make([]byte, StreamInfoLen)
	b[10], b[11] = 44100>>12, 44100>>4&0xFF
	b[12] = 44100&0x0F<<4 | byte(channels-1)<<1 | byte(bitsPerSample-1)>>4
	b[13] = byte(bitsPerSample-1)<<4 | byte(total>>32&0x0F)
	b[14], b[15], b[16], b[17] = byte(total>>24), byte(total>>16), byte(total>>8), byte(total)
	return b
}

// A total is a piped WAV's placeholder only in a header its encoder never finished, and only where
// its bytes, total x channels x ceil(bits/8), lie below 2^31 or 2^32 by at most 4096 plus one sample
// frame: the data sizes ffmpeg, lame, sox and arecord write to a pipe.
func TestPlaceholderTotal(t *testing.T) {
	if tr, err := ParseStreamInfo(streamInfoBody(2, 24, 357913258)); err != nil || tr.SampleRate != 44100 || tr.Channels != 2 || tr.BitsPerSample != 24 || tr.TotalSamples != 357913258 {
		t.Fatalf("setup: body reads %+v, %v", tr, err)
	}
	withMD5 := streamInfoBody(2, 16, 0x3FFFFFFF)
	withMD5[18] = 1
	withMinFrame := streamInfoBody(2, 16, 0x3FFFFFFF)
	withMinFrame[6] = 14
	for _, tc := range []struct {
		name string
		body []byte
		want bool
	}{
		{"stereo 16-bit 0x3FFFFFFF", streamInfoBody(2, 16, 0x3FFFFFFF), true},
		{"stereo 16-bit 0x1FFFFFFF", streamInfoBody(2, 16, 0x1FFFFFFF), true},
		{"stereo 16-bit 0x1FFFFC00", streamInfoBody(2, 16, 0x1FFFFC00), true},
		{"stereo 16-bit 4100 bytes below 2^31", streamInfoBody(2, 16, 0x1FFFFBFF), true},
		{"stereo 16-bit one sample frame past the window below 2^31", streamInfoBody(2, 16, 0x1FFFFBFE), false},
		{"stereo 16-bit at 2^31", streamInfoBody(2, 16, 0x20000000), false},
		{"stereo 16-bit 4100 bytes below 2^32", streamInfoBody(2, 16, 0x3FFFFBFF), true},
		{"stereo 16-bit one sample frame past the window below 2^32", streamInfoBody(2, 16, 0x3FFFFBFE), false},
		{"stereo 16-bit at 2^32", streamInfoBody(2, 16, 0x40000000), false},
		{"stereo 24-bit 357913258", streamInfoBody(2, 24, 357913258), true},
		{"stereo 24-bit one sample frame past the window", streamInfoBody(2, 24, 357913257), false},
		{"mono 16-bit 0x7FFFFFFF", streamInfoBody(1, 16, 0x7FFFFFFF), true},
		{"mono 16-bit 4098 bytes below 2^32", streamInfoBody(1, 16, 0x7FFFF7FF), true},
		{"mono 16-bit one sample frame past the window", streamInfoBody(1, 16, 0x7FFFF7FE), false},
		{"MD5 set", withMD5, false},
		{"minimum frame size set", withMinFrame, false},
		{"44100", streamInfoBody(2, 16, 44100), false},
		{"0", streamInfoBody(2, 16, 0), false},
		{"short body", streamInfoBody(2, 16, 0x3FFFFFFF)[:StreamInfoLen-1], false},
	} {
		if got := PlaceholderTotal(tc.body); got != tc.want {
			t.Errorf("%s: PlaceholderTotal = %v, want %v", tc.name, got, tc.want)
		}
	}
}

package waxlabel_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	wl "github.com/colespringer/waxlabel"
	"github.com/colespringer/waxlabel/internal/testfile"
	"github.com/colespringer/waxlabel/tag"
	"github.com/colespringer/waxlabel/waxerr"
)

// MP3 selected by a leading ID3v2 tag but carrying non-MPEG bytes refuses hashing and writes. The
// parser reports WarnNoAudioFrames over a non-empty essence range; HashAudioEssence, verify, and
// Editor.Prepare all fail with ErrInvalidData instead of treating those bytes as audio.
func TestNoAudioMP3RefusesHashAndWrite(t *testing.T) {
	ctx := context.Background()
	data := append(testfile.ID3v2(4, testfile.TextFrame(4, "TIT2", "x")), []byte("this is not audio, just plain text\n")...)
	path := writeTempFile(t, "notaudio.mp3", data)
	doc, err := wl.ParseFile(ctx, path)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if !hasWarning(doc, wl.WarnNoAudioFrames) {
		t.Fatal("expected a no-audio warning on a text .mp3")
	}
	// HashAudioEssence refuses (the verify command inherits this).
	if _, err := doc.HashAudioEssence(ctx); !errors.Is(err, waxerr.ErrInvalidData) {
		t.Errorf("HashAudioEssence err = %v, want ErrInvalidData", err)
	}
	// Editor.Prepare refuses; set/plan and a copy's destination editor funnel through it.
	if _, err := doc.Edit().Set(tag.Title, "Y").Prepare(); !errors.Is(err, waxerr.ErrInvalidData) {
		t.Errorf("Prepare err = %v, want ErrInvalidData", err)
	}
}

// AAC file selected by a valid ADTS header but containing no whole frame is treated like the MP3
// no-audio case. The parser reports WarnNoAudioFrames and hashing, verify, and writes fail with
// ErrInvalidData instead of digesting non-audio bytes.
func TestNoAudioAACRefusesHashAndWrite(t *testing.T) {
	ctx := context.Background()

	// adtsHeaderOnly builds one 7-byte ADTS fixed header (no CRC) at 44.1 kHz stereo, so the bytes
	// sniff as AAC, declaring a frameLen-byte frame. With no payload the frame runs past EOF, the
	// walk counts zero whole frames, and TotalSamples stays zero.
	adtsHeaderOnly := func(frameLen int) []byte {
		b := make([]byte, 7)
		b[0] = 0xFF                                // syncword high
		b[1] = 0xF1                                // sync low | MPEG-4 | layer 00 | no CRC
		b[2] = 0x50                                // profile=LC(1), sfIndex=4 (44100), chan hi=0
		b[3] = byte(2<<6) | byte((frameLen>>11)&3) // chanConfig=2 | frame_length hi
		b[4] = byte((frameLen >> 3) & 0xFF)        // frame_length mid
		b[5] = byte((frameLen & 7) << 5)           // frame_length lo | buffer fullness
		return b                                   // b[6] stays zero
	}

	cases := []struct {
		name string
		data []byte
	}{
		{"valid-header-zero-frames", adtsHeaderOnly(2000)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := writeTempFile(t, "g.aac", tc.data)
			doc, err := wl.ParseFile(ctx, path)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			if doc.Format() != wl.FormatAAC {
				t.Fatalf("format = %v, want AAC (the ADTS header must self-detect)", doc.Format())
			}
			if !hasWarning(doc, wl.WarnNoAudioFrames) {
				t.Fatal("expected a no-audio warning on a frameless .aac")
			}
			// verify inherits this: HashAudioEssence refuses rather than digesting bytes.
			if _, err := doc.HashAudioEssence(ctx); !errors.Is(err, waxerr.ErrInvalidData) {
				t.Errorf("HashAudioEssence err = %v, want ErrInvalidData", err)
			}
			// set/plan and a copy's destination funnel through Prepare, which refuses too.
			if _, err := doc.Edit().Set(tag.Title, "Y").Prepare(); !errors.Is(err, waxerr.ErrInvalidData) {
				t.Errorf("Prepare err = %v, want ErrInvalidData", err)
			}
		})
	}
}

// An Ogg stream whose audio pages hold no byte holds no audio, as one of header pages alone does:
// its digest would hash the page headers, which a rewrite renumbers. Hashing and writes fail with
// ErrInvalidData.
func TestNoAudioOggRefusesHashAndWrite(t *testing.T) {
	ctx := context.Background()
	const serial = 0x4f707573
	head := slices.Concat([]byte("OpusHead\x01\x02"), testfile.LE16(312), testfile.LE32(48000), make([]byte, 3))
	tags := slices.Concat([]byte("OpusTags"), testfile.LE32(4), []byte("test"), testfile.LE32(0))
	headers := slices.Concat(testfile.OggPage(0x02, 0, serial, 0, head), testfile.OggPage(0, 0, serial, 1, tags))
	// A page of no segment at all, which a page of one empty packet is not.
	bare := testfile.OggPage(0x04, 960, serial, 2, nil)
	bare = bare[:len(bare)-1]
	bare[26] = 0
	testfile.OggSealPage(bare)
	for name, data := range map[string][]byte{
		"header pages alone": headers,
		"empty audio pages": slices.Concat(headers, testfile.OggPage(0, 960, serial, 2, nil),
			testfile.OggPage(0x04, 1920, serial, 3, nil)),
		"an audio page of no segment": slices.Concat(headers, bare),
	} {
		t.Run(name, func(t *testing.T) {
			doc, err := wl.Parse(ctx, wl.BytesSource(data))
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			if !hasWarning(doc, wl.WarnNoAudioFrames) {
				t.Errorf("warnings %v, want no-audio", doc.Warnings())
			}
			if _, err := doc.HashAudioEssence(ctx); !errors.Is(err, waxerr.ErrInvalidData) {
				t.Errorf("HashAudioEssence err = %v, want ErrInvalidData", err)
			}
			if _, err := doc.Edit().Set(tag.Title, "Y").Prepare(); !errors.Is(err, waxerr.ErrInvalidData) || !strings.Contains(err.Error(), "no-audio file") {
				t.Errorf("Prepare err = %v, want the no-audio refusal", err)
			}
		})
	}
}

package waxlabel_test

import (
	"bytes"
	"os"
	"slices"
	"testing"

	wl "github.com/colespringer/waxlabel"
	"github.com/colespringer/waxlabel/internal/testfile"
	"github.com/colespringer/waxlabel/tag"
)

// USLT frames as mutagen and mid3v2 write them end the text in a terminator. The lyrics read
// without it, lint clean, copy to FLAC whole, and an unrelated edit keeps the frame's bytes.
func TestUSLTTrailingTerminatorIsNotLyricsText(t *testing.T) {
	const lyrics = "la la\nline two"
	utf16le := func(s string) []byte {
		out := []byte{0xFF, 0xFE}
		for _, r := range s {
			out = append(out, byte(r), byte(r>>8))
		}
		return out
	}
	flacBytes, err := os.ReadFile("../testdata/notags.flac")
	if err != nil {
		t.Fatal(err)
	}
	rows := []struct {
		name    string
		version byte
		body    []byte
		want    string
	}{
		{"mutagen v2.4 utf8", 4, slices.Concat([]byte{3}, []byte("eng\x00"), []byte(lyrics), []byte{0}), lyrics},
		{"mutagen v2.4 latin1", 4, slices.Concat([]byte{0}, []byte("eng\x00"), []byte(lyrics), []byte{0}), lyrics},
		{"mutagen v2.3 utf16", 3, slices.Concat([]byte{1}, []byte("eng"), utf16le(""), []byte{0, 0}, utf16le(lyrics), []byte{0, 0}), lyrics},
		{"mid3v2 v2.4 utf8", 4, slices.Concat([]byte{3}, []byte("eng\x00"), []byte("la la"), []byte{0}), "la la"},
		{"v2.2 ULT latin1", 2, slices.Concat([]byte{0}, []byte("eng\x00"), []byte(lyrics), []byte{0}), lyrics},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			var frame []byte
			if r.version == 2 {
				frame = frame22("ULT", r.body)
			} else {
				frame = testfile.ID3Frame(r.version, "USLT", r.body)
			}
			data := append(testfile.ID3v2(r.version, frame), mp3Audio(t)...)
			doc := mustParseBytes(t, data)
			if v, _ := doc.Get(tag.Lyrics); !slices.Equal(v, []string{r.want}) {
				t.Errorf("LYRICS = %q, want [%q]", v, r.want)
			}
			for _, f := range doc.Lint() {
				if f.Code == "invalid-text" {
					t.Errorf("lint: %v", f)
				}
			}

			plan, _, err := doc.PrepareTransfer(mustParseBytes(t, flacBytes))
			if err != nil {
				t.Fatalf("PrepareTransfer: %v", err)
			}
			if v, _ := mustParseBytes(t, applyToBytes(t, flacBytes, plan)).Get(tag.Lyrics); !slices.Equal(v, []string{r.want}) {
				t.Errorf("FLAC copy LYRICS = %q, want [%q]", v, r.want)
			}

			out, edited := prepareAndReparse(t, data, func(e *wl.Editor) { e.Set(tag.Title, "T") })
			if r.version != 2 && !bytes.Contains(out, frame) { // a v2.2 tag is rewritten as v2.3
				t.Error("an unrelated edit rewrote the USLT frame")
			}
			if v, _ := edited.Get(tag.Lyrics); !slices.Equal(v, []string{r.want}) {
				t.Errorf("edited LYRICS = %q, want [%q]", v, r.want)
			}
		})
	}
}

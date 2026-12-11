package main

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/colespringer/waxlabel/internal/testfile"
)

// strayTag is the tag mid3v2 writes ahead of a file holding title and artist: ID3v2.4 UTF-8
// frames, padded to a 1076-byte body.
func strayTag(title, artist string) []byte {
	frames := slices.Concat(
		testfile.ID3Frame(4, "TIT2", slices.Concat([]byte{3}, []byte(title), []byte{0})),
		testfile.ID3Frame(4, "TPE1", slices.Concat([]byte{3}, []byte(artist), []byte{0})))
	return testfile.ID3v2(4, frames, make([]byte, 1076-len(frames)))
}

// lint reports the stray tag ahead of a WAV whose LIST/INFO holds its values, and lint --fix
// removes it alone, writing the clean file back byte for byte.
func TestLintFixRemovesARedundantStrayTagAheadOfWAV(t *testing.T) {
	t.Parallel()
	clean := testfile.WAV(testfile.WAVFmtPCM(), testfile.WAVInfo([2]string{"INAM", "Title"}, [2]string{"IART", "Artist"}), testfile.WAVData(4000))
	path := filepath.Join(t.TempDir(), "tagged.wav")
	if err := os.WriteFile(path, slices.Concat(strayTag("Title", "Artist"), clean), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, _, code := runCLI(t, "lint", path); code != 1 || !strings.Contains(out, "stray-leading-id3") {
		t.Fatalf("lint exit = %d, want 1 reporting the stray tag:\n%s", code, out)
	}
	if out, errOut, code := runCLI(t, "lint", "--fix", path); code != 0 {
		t.Fatalf("lint --fix exit = %d, want 0:\n%s\n%s", code, out, errOut)
	}
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, clean) {
		t.Errorf("lint --fix wrote %d bytes (%v), want the clean file's %d byte for byte", len(got), err, len(clean))
	}
}

// A copy onto a WMA behind a stray tag is refused as onto any WMA: the fields are graded dropped, the
// destination read-only, and the copy exits 3, the file untouched.
func TestCopyOntoAWMABehindAStrayTagExits3(t *testing.T) {
	t.Parallel()
	wma, err := os.ReadFile(td("sample.wma"))
	if err != nil {
		t.Fatal(err)
	}
	src := slices.Concat(strayTag("Title", "Artist"), wma)
	dst := filepath.Join(t.TempDir(), "tagged.wma")
	if err := os.WriteFile(dst, src, 0o644); err != nil {
		t.Fatal(err)
	}
	if out, errOut, code := runCLI(t, "copy", td("sample.flac"), dst); code != 3 || !strings.Contains(out, "destination is read-only") {
		t.Fatalf("copy exit = %d, want 3 with each field dropped as the destination is read-only:\n%s\n%s", code, out, errOut)
	}
	if got, err := os.ReadFile(dst); err != nil || !bytes.Equal(got, src) {
		t.Error("the refused copy modified the destination")
	}
}

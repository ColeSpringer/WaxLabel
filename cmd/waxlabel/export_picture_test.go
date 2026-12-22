package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	wl "github.com/colespringer/waxlabel"
	"github.com/colespringer/waxlabel/internal/atomicfile"
	"github.com/colespringer/waxlabel/internal/testfile"
	"github.com/spf13/cobra"
)

// TestExportPictureRoundTrip: exported bytes match source image; JSON reports picture metadata.
func TestExportPictureRoundTrip(t *testing.T) {
	t.Parallel()
	cover := writeTempImage(t, "cover.png", testfile.PNG())
	f := copyFixture(t, notagsFLAC)
	if _, errb, code := runCLI(t, "set", f, "--add-cover", cover); code != 0 {
		t.Fatalf("authoring the cover exit %d: %s", code, errb)
	}

	outPath := filepath.Join(t.TempDir(), "extracted.png")
	out, errb, code := runCLI(t, "--json", "export-picture", f, "-o", outPath)
	if code != 0 {
		t.Fatalf("export-picture exit %d: %s", code, errb)
	}
	got, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("read exported file: %v", err)
	}
	if !bytes.Equal(got, testfile.PNG()) {
		t.Errorf("exported bytes are not byte-identical to the source image (got %d bytes, want %d)", len(got), len(testfile.PNG()))
	}
	var jp jsonExportPicture // export-picture emits a single object, not the array plan/set do
	if err := json.Unmarshal([]byte(out), &jp); err != nil {
		t.Fatalf("export JSON: %v\n%s", err, out)
	}
	if jp.Picture.MIME != "image/png" || jp.Picture.Bytes != len(testfile.PNG()) || jp.Output != outPath {
		t.Errorf("export JSON = %+v, want image/png / %d bytes / output %q", jp, len(testfile.PNG()), outPath)
	}
}

// TestExportPictureSelectorErrors: exactly-one resolver errors (no match, ambiguous, bad index,
// no pictures, no default front cover).
func TestExportPictureSelectorErrors(t *testing.T) {
	t.Parallel()
	pngA := writeTempImage(t, "a.png", testfile.PNG())
	pngB := writeTempImage(t, "b.png", append(testfile.PNG(), 0x00)) // distinct bytes, same role
	f := copyFixture(t, notagsFLAC)
	// Two front covers: role selector ambiguous; default cannot pick.
	if _, errb, code := runCLI(t, "set", f, "--add-picture", "front-cover="+pngA, "--add-picture", "front-cover="+pngB); code != 0 {
		t.Fatalf("authoring two covers exit %d: %s", code, errb)
	}
	out := filepath.Join(t.TempDir(), "out.png")

	cases := []struct {
		name string
		args []string
	}{
		{"unknown role", []string{"--picture", "back-cover"}},
		{"ambiguous role", []string{"--picture", "front-cover"}},
		{"out-of-range index", []string{"--picture", "9"}},
		{"no single front cover default", nil},
	}
	for _, c := range cases {
		args := append([]string{"export-picture", f, "-o", out}, c.args...)
		if _, _, code := runCLI(t, args...); code != 2 {
			t.Errorf("%s: exit = %d, want 2 (usage error)", c.name, code)
		}
		if _, err := os.Stat(out); err == nil {
			t.Errorf("%s: wrote an output file despite the selector error", c.name)
			_ = os.Remove(out)
		}
	}

	// Explicit index picks one cover.
	if _, errb, code := runCLI(t, "export-picture", f, "--picture", "2", "-o", out); code != 0 {
		t.Fatalf("index selector exit %d: %s", code, errb)
	}
	got, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, append(testfile.PNG(), 0x00)) {
		t.Errorf("--picture 2 exported the wrong cover")
	}

	// No pictures: usage error, not empty output file.
	none := copyFixture(t, notagsFLAC)
	if _, _, code := runCLI(t, "export-picture", none, "-o", filepath.Join(t.TempDir(), "none.png")); code != 2 {
		t.Errorf("no-pictures export exit = %d, want 2", code)
	}
}

// TestExportPictureRefusesInputAsOutput: -o same as input (path/symlink) refused; audio never
// clobbered. Unlike set, even --overwrite cannot extract in place.
func TestExportPictureRefusesInputAsOutput(t *testing.T) {
	t.Parallel()
	f := copyFixture(t, sampleMKA) // carries a cover
	orig, err := os.ReadFile(f)
	if err != nil {
		t.Fatal(err)
	}
	intact := func(when string) {
		t.Helper()
		got, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("%s: %v", when, err)
		}
		if !bytes.Equal(got, orig) {
			t.Fatalf("%s: the input audio was modified (%d bytes, want the original %d)", when, len(got), len(orig))
		}
	}

	// -o == input refused with or without --overwrite.
	if _, _, code := runCLI(t, "export-picture", f, "-o", f); code != 2 {
		t.Errorf("-o == input exit = %d, want 2 (refused)", code)
	}
	intact("after -o == input")
	if _, _, code := runCLI(t, "export-picture", f, "-o", f, "--overwrite"); code != 2 {
		t.Errorf("-o == input with --overwrite exit = %d, want 2 (in-place extraction is never valid)", code)
	}
	intact("after -o == input --overwrite")

	// Symlink to input resolves same file; refused.
	link := filepath.Join(t.TempDir(), "link.mka")
	if err := os.Symlink(f, link); err != nil {
		t.Skipf("symlink unsupported here: %v", err)
	}
	if _, _, code := runCLI(t, "export-picture", f, "-o", link); code != 2 {
		t.Errorf("-o symlink-to-input exit = %d, want 2 (refused)", code)
	}
	intact("after -o symlink-to-input")
}

// TestExportPictureOverwriteGate: existing -o refused unless --overwrite.
func TestExportPictureOverwriteGate(t *testing.T) {
	t.Parallel()
	cover := writeTempImage(t, "cover.png", testfile.PNG())
	f := copyFixture(t, notagsFLAC)
	if _, errb, code := runCLI(t, "set", f, "--add-cover", cover); code != 0 {
		t.Fatalf("authoring exit %d: %s", code, errb)
	}
	out := filepath.Join(t.TempDir(), "cover-out.png")
	if err := os.WriteFile(out, []byte("pre-existing"), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, _, code := runCLI(t, "export-picture", f, "-o", out); code != 2 {
		t.Errorf("export over an existing file should refuse (exit 2), got %d", code)
	}
	if got, _ := os.ReadFile(out); string(got) != "pre-existing" {
		t.Errorf("the existing file was modified without --overwrite")
	}
	if _, _, code := runCLI(t, "export-picture", f, "-o", out, "--overwrite"); code != 0 {
		t.Errorf("--overwrite should replace the existing file, got exit %d", code)
	}
	if got, _ := os.ReadFile(out); !bytes.Equal(got, testfile.PNG()) {
		t.Errorf("--overwrite did not write the cover bytes")
	}
}

// coveredFLAC is a FLAC fixture carrying testfile.PNG as its front cover.
func coveredFLAC(t *testing.T) string {
	t.Helper()
	f := copyFixture(t, notagsFLAC)
	if _, errb, code := runCLI(t, "set", f, "--add-cover", writeTempImage(t, "cover.png", testfile.PNG())); code != 0 {
		t.Fatalf("authoring exit %d: %s", code, errb)
	}
	return f
}

// TestExportPictureReplacesAtomically: --overwrite replaces the target's directory entry, so a
// hard link to the old file keeps its bytes, a read-only target is replaced with its mode kept,
// and no temp is left behind.
func TestExportPictureReplacesAtomically(t *testing.T) {
	t.Parallel()
	f := coveredFLAC(t)
	dir := t.TempDir()

	alias := filepath.Join(dir, "alias.png")
	if err := os.WriteFile(alias, []byte("alias"), 0o644); err != nil {
		t.Fatal(err)
	}
	linked := filepath.Join(dir, "linked.png")
	if err := os.Link(alias, linked); err != nil {
		t.Skipf("hard links unavailable: %v", err)
	}
	if _, errb, code := runCLI(t, "export-picture", f, "-o", linked, "--overwrite"); code != 0 {
		t.Fatalf("export over a hard link exit %d: %s", code, errb)
	}
	if got, _ := os.ReadFile(linked); !bytes.Equal(got, testfile.PNG()) {
		t.Error("the export did not write the cover bytes")
	}
	if got, _ := os.ReadFile(alias); string(got) != "alias" {
		t.Errorf("the hard link alias changed to %q", got)
	}

	ro := filepath.Join(dir, "ro.png")
	if err := os.WriteFile(ro, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(ro, 0o444); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(ro, 0o666) })
	if _, errb, code := runCLI(t, "export-picture", f, "-o", ro, "--overwrite"); code != 0 {
		t.Fatalf("export over a read-only file exit %d: %s", code, errb)
	}
	if got, _ := os.ReadFile(ro); !bytes.Equal(got, testfile.PNG()) {
		t.Error("the read-only target was not replaced")
	}
	if info, err := os.Stat(ro); err != nil || info.Mode().Perm() != 0o444 {
		t.Errorf("read-only target mode = %v (%v), want 0444", info.Mode().Perm(), err)
	}
	assertNoTempsIn(t, dir)
}

// TestExportPictureCommittedThenStepFailed: an export whose file is in place but whose directory
// fsync failed is a written export with a warning, as set reports it, not a failed one.
func TestExportPictureCommittedThenStepFailed(t *testing.T) {
	f := coveredFLAC(t)
	stepErr := errors.New("directory fsync: input/output error")
	writeAtomic = func(path string, write func(*os.File) error, o atomicfile.Options) (bool, os.FileInfo, error) {
		committed, info, err := atomicfile.Write(path, write, o)
		if err != nil {
			return committed, info, err
		}
		return true, info, stepErr
	}
	t.Cleanup(func() { writeAtomic = atomicfile.Write })

	out := filepath.Join(t.TempDir(), "cover.png")
	_, errb, code := runCLI(t, "export-picture", f, "-o", out)
	if code != 0 || !strings.Contains(errb, "written, but a step after the write failed") {
		t.Errorf("exit = %d, stderr = %q; want 0 and the post-write warning", code, errb)
	}
	if got, _ := os.ReadFile(out); !bytes.Equal(got, testfile.PNG()) {
		t.Error("the cover is not at the output")
	}
	jsonOut, _, code := runCLI(t, "--json", "export-picture", f, "-o", out, "--overwrite")
	var jp jsonExportPicture
	if err := json.Unmarshal([]byte(jsonOut), &jp); err != nil || code != 0 || jp.PostWriteWarning == "" {
		t.Errorf("--json: exit %d, postWriteWarning %q (%v); want 0 and the warning", code, jp.PostWriteWarning, err)
	}
}

func assertNoTempsIn(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if wl.IsTempFileName(e.Name()) {
			t.Errorf("temp left behind: %s", e.Name())
		}
	}
}

// mp3JunkCover: hand-built APIC with image/png label over undecodable bytes (not CLI-authored).
func mp3JunkCover(t *testing.T) []byte {
	t.Helper()
	audio, err := os.ReadFile(notagsMP3)
	if err != nil {
		t.Fatalf("read the audio fixture: %v", err)
	}
	// APIC: Latin-1 MIME, type front, PNG body with signature stripped.
	body := []byte{0x00}
	body = append(body, "image/png"...)
	body = append(body, 0x00, 0x03, 0x00)
	body = append(body, testfile.PNG()[8:]...)
	return append(testfile.ID3v2(4, testfile.ID3Frame(4, "APIC", body)), audio...)
}

// TestExportPictureJunkReportsUnrecognized: junk APIC exports as octet-stream, not declared png.
func TestExportPictureJunkReportsUnrecognized(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	in := filepath.Join(dir, "lying.mp3")
	if err := os.WriteFile(in, mp3JunkCover(t), 0o644); err != nil {
		t.Fatal(err)
	}
	out, _, code := runCLI(t, "export-picture", in, "-o", filepath.Join(dir, "cover.bin"))
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	if !strings.Contains(out, "application/octet-stream") || strings.Contains(out, "image/png") {
		t.Errorf("export should report the unrecognized MIME:\n%s", out)
	}
}

// parseOperands hands its parse options on to every operand: export-picture reads no audio for a
// length it has no use for.
func TestParseOperandsTakesParseOptions(t *testing.T) {
	t.Parallel()
	same := func(p string) string { return p }
	for _, unmeasured := range []bool{false, true} {
		var opts []wl.ParseOption
		if unmeasured {
			opts = append(opts, wl.WithUnmeasuredAudio())
		}
		docs, err := parseOperands(&cobra.Command{}, context.Background(), same, nil, opts, sampleFLAC, sampleMP3)
		if err != nil {
			t.Fatal(err)
		}
		for i, d := range docs {
			if d.Unmeasured() != unmeasured {
				t.Errorf("operand %d: Unmeasured() = %v, want %v", i, d.Unmeasured(), unmeasured)
			}
		}
	}
}

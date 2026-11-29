package main

import (
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/colespringer/waxlabel/internal/testfile"
)

// TestOversizedPictureIsAWriteRefusal: oversized cover is exit 3 picture-too-large, not exit 4.
// Threshold pinned in review_test.go; 16 MiB is FLAC 24-bit picture body limit.
func TestOversizedPictureIsAWriteRefusal(t *testing.T) {
	t.Parallel()
	big := make([]byte, 16<<20)
	copy(big, testfile.PNG()) // a valid header, so the image-recognition gate is not what rejects it
	cover := writeTempImage(t, "huge.png", big)

	stdout, stderr, code := runCLI(t, "set", "--json", copyFixture(t, sampleFLAC), "--add-cover", cover)
	if code != 3 {
		t.Fatalf("exit = %d, want 3 (a write refusal, not a corrupt file)\n%s\n%s", code, stdout, stderr)
	}
	if got := decodeJSONOne[jsonErrorEntry](t, stdout).Error.Code; got != "picture-too-large" {
		t.Errorf("machine code = %q, want %q", got, "picture-too-large")
	}
}

// TestAPETagLimitsAreWriteRefusals: what an APE tag has no room for is exit 3, by what is too
// large: a cover past the tag's size is picture-too-large, a value past it and more items than a
// reader takes are content-too-large. None is a corrupt file (exit 4).
func TestAPETagLimitsAreWriteRefusals(t *testing.T) {
	t.Parallel()
	notagsWV := filepath.Join("..", "..", "testdata", "notags.wv")
	big := make([]byte, 16<<20+1)
	copy(big, testfile.PNG())
	items := make([]string, 0, 2*(1<<16+1))
	for i := range 1<<16 + 1 {
		items = append(items, "--set", "K"+strconv.Itoa(i)+"=v")
	}
	for _, c := range []struct {
		name, code string
		args       []string
	}{
		{"a cover past the tag's size", "picture-too-large", []string{"--add-cover", writeTempImage(t, "huge.png", big)}},
		{"a value past the tag's size", "content-too-large", []string{"--set", "ARTIST=" + strings.Repeat("a", 16<<20+1)}},
		{"more items than a reader takes", "content-too-large", items},
	} {
		stdout, stderr, code := runCLI(t, append([]string{"set", "--json", copyFixture(t, notagsWV)}, c.args...)...)
		if code != 3 {
			t.Errorf("%s: exit = %d, want 3 (a write refusal, not a corrupt file)\n%.300s\n%.300s", c.name, code, stdout, stderr)
			continue
		}
		if got := decodeJSONOne[jsonErrorEntry](t, stdout).Error.Code; got != c.code {
			t.Errorf("%s: machine code = %q, want %q", c.name, got, c.code)
		}
	}
}

// TestTooManyCommentsIsAWriteRefusal: more comments than a reader takes is exit 3 content-too-large.
func TestTooManyCommentsIsAWriteRefusal(t *testing.T) {
	t.Parallel()
	args := []string{"set", "--json", copyFixture(t, sampleFLAC)}
	for i := range 100001 {
		args = append(args, "--add", "COMMENT="+strconv.Itoa(i))
	}
	stdout, stderr, code := runCLI(t, args...)
	if code != 3 {
		t.Fatalf("exit = %d, want 3\n%s\n%s", code, stdout, stderr)
	}
	if got := decodeJSONOne[jsonErrorEntry](t, stdout).Error.Code; got != "content-too-large" {
		t.Errorf("machine code = %q, want %q", got, "content-too-large")
	}
}

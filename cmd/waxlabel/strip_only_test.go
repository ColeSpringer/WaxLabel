package main

import (
	"bytes"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/colespringer/waxlabel/internal/testfile"
)

// A FLAC behind a stray leading tag whose size runs past the end of the file, its v2.4 frame sizes
// reading two ways that both end short of the stream, takes only a write that strips the tag: the
// size a rewrite writes could cut one reading's frames short. caps says so in place of read-only,
// in text and JSON, an edit is refused naming the strip, and an edit with --legacy strip writes.
func TestCapsNamesAWriteOnlyAStripMakes(t *testing.T) {
	const reason = "read two ways"
	flac, err := os.ReadFile(notagsFLAC)
	if err != nil {
		t.Fatal(err)
	}
	long := strings.Repeat("c", 300)
	tg := testfile.ID3v2(4, testfile.TextFrame(4, "TIT2", "Tag Title"),
		slices.Concat([]byte("COMM"), testfile.BE32(5+len(long)), []byte{0, 0}, []byte("\x00eng\x00"), []byte(long)))
	copy(tg[6:10], testfile.Syncsafe(len(tg)-10+len(flac)+1000))
	stale := bytes.Repeat([]byte("stale tag bytes "), 30)
	path := writeTempFile(t, "stripped.flac", slices.Concat(tg, stale, flac))

	out, _, code := runCLI(t, "caps", path)
	if code != 0 || strings.Contains(out, "read-only") || !strings.Contains(out, "--legacy strip") || !strings.Contains(out, reason) {
		t.Errorf("caps: exit %d, output:\n%s", code, out)
	}
	out, _, _ = runCLI(t, "--json", "caps", path)
	var items []jsonCaps
	if err := json.Unmarshal([]byte(out), &items); err != nil || len(items) != 1 {
		t.Fatalf("--json caps: %v\n%s", err, out)
	}
	if items[0].ReadOnly || !strings.Contains(items[0].StripOnlyReason, reason) || len(items[0].Keys) == 0 {
		t.Errorf("readOnly %v, stripOnlyReason %q, %d keys; want the strip-only reason and the writable keys",
			items[0].ReadOnly, items[0].StripOnlyReason, len(items[0].Keys))
	}

	if _, errOut, code := runCLI(t, "set", path, "--set", "ALBUM=Edited"); code != 4 || !strings.Contains(errOut, "legacy strip") {
		t.Errorf("set: exit %d, stderr %q; want 4 naming the strip", code, errOut)
	}
	stripped := writeTempFile(t, "out.flac", nil)
	if _, errOut, code := runCLI(t, "set", path, "--legacy", "strip", "--set", "ALBUM=Edited", "-o", stripped, "--overwrite"); code != 0 {
		t.Fatalf("set --legacy strip: exit %d, stderr %q", code, errOut)
	}
	if out, _, _ := runCLI(t, "dump", stripped); !strings.Contains(out, "ALBUM") || strings.Contains(out, "stray-leading-id3") {
		t.Errorf("the stripped file reads:\n%s", out)
	}
}

// An Opus file whose bytes among its header pages are shaped as a page of the stream that the read
// passed over, which a rebuild of the header pages could complete, takes a change of its output
// gain, which rebuilds none, and refuses one of its tags. caps says its tags are read-only, in text
// and JSON, the file not read-only and its output gain written; plan and set refuse a tag edit and
// write a gain change; lint marks no stamp fixable.
func TestCapsTellsATagEditFromAnOutputGainChange(t *testing.T) {
	const reason = "that the read passed over"
	opus, err := os.ReadFile(td("sample.opus"))
	if err != nil {
		t.Fatal(err)
	}
	first := 27 + int(opus[26])
	for _, n := range opus[27 : 27+int(opus[26])] {
		first += int(n)
	}
	page := slices.Concat([]byte("OggS\x00\x00"), make([]byte, 8), opus[14:18], testfile.LE32(1), make([]byte, 4), []byte{255}, bytes.Repeat([]byte{255}, 255))
	path := writeTempFile(t, "gap.opus", slices.Concat(opus[:first], page, opus[first:]))

	out, _, code := runCLI(t, "caps", path)
	if code != 0 || strings.Contains(out, "(read-only") || !strings.Contains(out, "(tags read-only: ") || !strings.Contains(out, reason) {
		t.Errorf("caps: exit %d, output:\n%s", code, out)
	}
	out, _, _ = runCLI(t, "--json", "caps", path)
	var items []jsonCaps
	if err := json.Unmarshal([]byte(out), &items); err != nil || len(items) != 1 {
		t.Fatalf("--json caps: %v\n%s", err, out)
	}
	if c := items[0]; c.ReadOnly || !strings.Contains(c.TagsReadOnlyReason, reason) || c.OutputGain != "full" || len(c.Keys) != 0 {
		t.Errorf("readOnly %v, tagsReadOnlyReason %q, outputGain %q, %d keys; want only the tags read-only and no key editable",
			c.ReadOnly, c.TagsReadOnlyReason, c.OutputGain, len(c.Keys))
	}

	for _, cmd := range []string{"plan", "set"} {
		if _, errOut, code := runCLI(t, cmd, path, "--set", "ALBUM=Edited"); code != 4 || !strings.Contains(errOut, reason) {
			t.Errorf("%s --set: exit %d, stderr %q; want 4 and the reason", cmd, code, errOut)
		}
	}
	if out, errOut, code := runCLI(t, "plan", path, "--output-gain", "-3.5"); code != 0 || !strings.Contains(out, "-3.50 dB") {
		t.Errorf("plan --output-gain: exit %d, stderr %q, output:\n%s", code, errOut, out)
	}
	gained := writeTempFile(t, "out.opus", nil)
	if _, errOut, code := runCLI(t, "set", path, "--output-gain", "-3.5", "-o", gained, "--overwrite"); code != 0 {
		t.Fatalf("set --output-gain: exit %d, stderr %q", code, errOut)
	}
	if out, _, _ := runCLI(t, "dump", gained); !strings.Contains(out, "gain -3.50 dB") {
		t.Errorf("the written file reads:\n%s", out)
	}
	out, _, _ = runCLI(t, "--json", "lint", path)
	if strings.Contains(out, `"fixable": true`) {
		t.Errorf("lint marks a finding fixable:\n%s", out)
	}
}

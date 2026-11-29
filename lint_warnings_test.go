package waxlabel

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/colespringer/waxlabel/internal/core"
	"github.com/colespringer/waxlabel/tag"
)

// TestLintWarningsPassThroughLayoutCodes: preserved-but-unread regions surface as lint
// warnings, as does text shown with a substitution; a multiplexed stream is legitimate, only
// unwritable, so it is info.
func TestLintWarningsPassThroughLayoutCodes(t *testing.T) {
	for code, want := range map[core.WarningCode]LintSeverity{
		core.WarnInvalidText:       LintWarning,
		core.WarnTrailingLyrics3:   LintWarning,
		core.WarnLeadingBytes:      LintWarning,
		core.WarnPageGap:           LintWarning,
		core.WarnMultiplexedStream: LintInfo,
	} {
		fs := lintWarnings([]core.Warning{{Code: code, Message: "m"}})
		if len(fs) != 1 {
			t.Errorf("%v: %d findings, want 1", code, len(fs))
			continue
		}
		if fs[0].Code != code.String() || fs[0].Severity != want || fs[0].Message != "m" {
			t.Errorf("%v: finding = %+v, want code %q at %v", code, fs[0], code.String(), want)
		}
	}
}

// A finding names the native fields its warning does, in a new slice each time.
func TestLintWarningsCarryNativeNames(t *testing.T) {
	ws := []core.Warning{{Code: core.WarnInvalidTagKey, Message: "m", NativeNames: []string{"MOOD~X"}}}
	fs := lintWarnings(ws)
	if len(fs) != 1 || !slices.Equal(fs[0].NativeNames.Names(), []string{"MOOD~X"}) {
		t.Fatalf("findings = %+v, want one naming MOOD~X", fs)
	}
	fs[0].NativeNames.Names()[0] = "changed"
	ws[0].NativeNames[0] = "changed too"
	if got := fs[0].NativeNames.Names(); !slices.Equal(got, []string{"MOOD~X"}) {
		t.Errorf("a write to a returned slice or to the warning reached the finding: %q", got)
	}
}

// Findings compare with ==: equal names make equal findings, names a separator would run together
// stay apart, a finding with none compares as one built without them, and one with names as a
// literal holding NewNameList of them.
func TestFindingsStayComparable(t *testing.T) {
	finding := func(names ...string) Finding {
		return lintWarnings([]core.Warning{{Code: core.WarnInvalidTagKey, Message: "m", NativeNames: names}})[0]
	}
	names := []string{"", "a\x00b", "\xff"}
	if a, b := finding(names...), finding(names...); a != b || !slices.Equal(a.NativeNames.Names(), names) {
		t.Errorf("findings %+v and %+v, names %q, want equal findings naming %q", a, b, a.NativeNames.Names(), names)
	}
	for _, pair := range [][2][]string{{{"ab", "c"}, {"a", "bc"}}, {{""}, nil}, {{"", ""}, {""}}} {
		if finding(pair[0]...) == finding(pair[1]...) {
			t.Errorf("names %q and %q make equal findings", pair[0], pair[1])
		}
	}
	plain := Finding{Severity: LintWarning, Code: core.WarnInvalidTagKey.String(), Message: "m"}
	if got := finding(); got != plain || got.NativeNames.Names() != nil {
		t.Errorf("a finding naming nothing = %+v, names %q; want %+v", got, got.NativeNames.Names(), plain)
	}
	plain.NativeNames = NewNameList(names...)
	if got := finding(names...); got != plain {
		t.Errorf("a finding naming %q = %+v, want %+v", names, got, plain)
	}
	if NewNameList() != "" {
		t.Errorf("NewNameList() = %q, want the zero value", NewNameList())
	}
}

// A NameList NewNameList did not build reads as far as it decodes, without a panic: a length that
// runs past the end, one cut short, and one past 64 bits each end the list.
func TestNameListOfForeignBytes(t *testing.T) {
	for _, c := range []struct {
		l    NameList
		want []string
	}{
		{"MOOD", nil},
		{"\x01ab", []string{"a"}},
		{NewNameList("x") + "\x80", []string{"x"}},
		{NameList(strings.Repeat("\xff", 9) + "\x02x"), nil},
	} {
		if got := c.l.Names(); !slices.Equal(got, c.want) {
			t.Errorf("NameList(%q).Names() = %q, want %q", string(c.l), got, c.want)
		}
	}
}

// A finding raised from a warning about one key is about that field; one about several keys, or
// none, names no key.
func TestLintWarningsKeyFromOneKey(t *testing.T) {
	fs := lintWarnings([]core.Warning{
		{Code: core.WarnInvalidText, Message: "m", Keys: []tag.Key{tag.Title}},
		{Code: core.WarnMalformedTagEntry, Message: "m", Keys: []tag.Key{tag.Title, tag.Album}},
		{Code: core.WarnTrailingBytes, Message: "m"},
	})
	if len(fs) != 3 || fs[0].Key != tag.Title || fs[1].Key != "" || fs[2].Key != "" {
		t.Errorf("findings = %+v, want TITLE on the first only", fs)
	}
}

// A NameList prints as its names, each quoted, held to the length a key is shown at and escaped,
// never as the bytes that hold them.
func TestNameListPrintsItsNames(t *testing.T) {
	long := strings.Repeat("Z", 300)
	l := NewNameList("MOOD~X", "a\x01b", long)
	got := fmt.Sprint(l)
	if !strings.HasPrefix(got, `"MOOD~X", "a\x01b", "ZZZ`) || strings.Contains(got, long) || got != l.String() || fmt.Sprintf("%v", l) != got {
		t.Errorf("fmt.Sprint(%q) = %q, want the names quoted, escaped and elided", l.Names(), got)
	}
	if s := NewNameList().String(); s != "" {
		t.Errorf("an empty list prints as %q, want nothing", s)
	}
}

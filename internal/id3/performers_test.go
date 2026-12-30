package id3

import (
	"bytes"
	"slices"
	"strings"
	"testing"

	"github.com/colespringer/waxlabel/internal/core"
	"github.com/colespringer/waxlabel/tag"
)

// people is an involved-people frame id holding function/name pairs.
func people(id string, pairs ...string) Frame {
	return Frame{ID: id, Body: encodeTextFrame(encLatin1, pairs)}
}

// Who played what sits in TMCL in ID3v2.4, and in ID3v2.3 in the one list there is, IPLS, beside the
// production credits; mutagen carries that list into TIPL whole. Each such pair reads as a
// PERFORMER value, the bare name where it names no instrument or, as Picard has it, "performer",
// and no pair as anything else. A credit both lists hold, as Picard leaves a v2.3 tag it saves as
// v2.4, reads once.
func TestPerformersRead(t *testing.T) {
	unread := people("TMCL", "guitar", "Ann")
	unread.Flags, unread.Opaque = [2]byte{0, 0x08}, true // compressed
	for _, c := range []struct {
		name       string
		version    byte
		frames     []Frame
		performers []string
		producers  []string
	}{
		{"TMCL beside TIPL", 4, []Frame{people("TIPL", "producer", "P"), people("TMCL", "guitar", "Ann", "drums", "Bob")},
			[]string{"Ann (guitar)", "Bob (drums)"}, []string{"P"}},
		{"IPLS with both", 3, []Frame{people("IPLS", "producer", "P", "guitar", "Ann", "", "Zed")},
			[]string{"Ann (guitar)", "Zed"}, []string{"P"}},
		{"TIPL with both", 4, []Frame{people("TIPL", "guitar", "Ann", "Producer", "P")},
			[]string{"Ann (guitar)"}, []string{"P"}},
		{"pairs over two frames", 4, []Frame{people("TIPL", "guitar", "Ann"), people("TMCL", "drums", "Bob", "bass", "Cy")},
			[]string{"Ann (guitar)", "Bob (drums)", "Cy (bass)"}, nil},
		{"a production role in TMCL", 4, []Frame{people("TMCL", "producer", "P")}, []string{"P (producer)"}, nil},
		{"nameless pairs", 4, []Frame{people("TMCL", "guitar", "", "drums", "Bob", "bass")}, []string{"Bob (drums)"}, nil},
		{"an instrument with parentheses", 4, []Frame{people("TMCL", "guitar (solo)", "Ann")}, []string{"Ann (guitar (solo))"}, nil},
		{"Picard's performer without a role", 4, []Frame{people("TMCL", "performer", "Zed", "guitar", "Ann")}, []string{"Zed", "Ann (guitar)"}, nil},
		{"one in v2.3", 3, []Frame{people("IPLS", "Performer", "Zed", "producer", "P")}, []string{"Zed"}, []string{"P"}},
		{"one list left in TIPL", 4, []Frame{people("TIPL", "guitar", "Ann", "drums", "Bob"), people("TMCL", "guitar", "Ann", "drums", "Bob", "bass", "Cy")},
			[]string{"Ann (guitar)", "Bob (drums)", "Cy (bass)"}, nil},
		{"a TMCL that cannot be read beside TIPL", 4, []Frame{unread, people("TIPL", "guitar", "Ann")}, []string{"Ann (guitar)"}, nil},
		{"one list left behind TMCL", 4, []Frame{people("TMCL", "guitar", "Ann", "guitar", "Ann"), people("TIPL", "guitar", "Ann", "mastering", "Di")},
			[]string{"Ann (guitar)", "Ann (guitar)", "Di (mastering)"}, nil},
	} {
		p := Project(buildTag(t, c.version, c.frames))
		if got, _ := p.Tags.Get(tag.Performer); !slices.Equal(got, c.performers) {
			t.Errorf("%s: PERFORMER = %q, want %q", c.name, got, c.performers)
		}
		if got, _ := p.Tags.Get(tag.Producer); !slices.Equal(got, c.producers) {
			t.Errorf("%s: PRODUCER = %q, want %q", c.name, got, c.producers)
		}
		if got, ok := p.Tags.Get("TMCL"); ok {
			t.Errorf("%s: custom key TMCL = %q", c.name, got)
		}
		for _, f := range p.Families {
			if !f.Selected {
				t.Errorf("%s: %s %q reads as a conflict", c.name, f.Key, f.Values)
			}
		}
	}
}

// An edit of PERFORMER writes its values as pairs, in the order given: to TMCL in ID3v2.4, taking
// with them the ones a TIPL or IPLS frame held, and behind the production credits of IPLS in
// ID3v2.3, but for performers one of whom IPLS would read as a production credit. A bare name is
// the performer Picard writes, as TagLib drops a TMCL whose pair names no instrument. A
// TXXX:PERFORMER frame, as earlier versions of this package write, goes with it. An edit of
// another credit leaves the musicians where they are.
func TestPerformersWrite(t *testing.T) {
	userText := func(version byte, vals ...string) Frame {
		return Frame{ID: "TXXX", Body: encodeUserText(version, "PERFORMER", vals)}
	}
	txxx := userText(4, "Ann (guitar)")
	unread := people("TIPL", "guitar", "Ann") // compressed, say
	unread.Opaque = true
	for _, c := range []struct {
		name    string
		version byte
		frames  []Frame
		edit    func(*tag.TagSet)
		want    []Frame
	}{
		{"new in v2.4", 4, nil, func(ts *tag.TagSet) { ts.Set(tag.Performer, "Ann (guitar)", "Bob") },
			[]Frame{people("TMCL", "guitar", "Ann", "performer", "Bob")}},
		{"new in v2.3", 3, nil, func(ts *tag.TagSet) { ts.Set(tag.Performer, "Ann (guitar)", "Bob") },
			[]Frame{people("IPLS", "guitar", "Ann", "performer", "Bob")}},
		{"new beside credits in v2.3", 3, nil, func(ts *tag.TagSet) {
			ts.Set(tag.Performer, "Ann (guitar)")
			ts.Set(tag.Producer, "P")
		}, []Frame{people("IPLS", "producer", "P", "guitar", "Ann")}},
		{"one added", 4, []Frame{people("TIPL", "producer", "P"), people("TMCL", "guitar", "Ann")},
			func(ts *tag.TagSet) { ts.Add(tag.Performer, "Bob (drums)") },
			[]Frame{people("TIPL", "producer", "P"), people("TMCL", "guitar", "Ann", "drums", "Bob")}},
		{"reordered out of TIPL", 4, []Frame{people("TIPL", "producer", "P", "guitar", "Ann"), people("TMCL", "drums", "Bob")},
			func(ts *tag.TagSet) { ts.Set(tag.Performer, "Bob (drums)", "Ann (guitar)") },
			[]Frame{people("TIPL", "producer", "P"), people("TMCL", "drums", "Bob", "guitar", "Ann")}},
		{"out of a TIPL of musicians alone", 4, []Frame{people("TIPL", "guitar", "Ann")},
			func(ts *tag.TagSet) { ts.Set(tag.Performer, "Ann (bass)") }, []Frame{people("TMCL", "bass", "Ann")}},
		{"out of an IPLS in a v2.4 tag", 4, []Frame{people("IPLS", "producer", "P", "guitar", "Ann")},
			func(ts *tag.TagSet) { ts.Set(tag.Performer, "Ann (bass)") },
			[]Frame{people("TIPL", "producer", "P"), people("TMCL", "bass", "Ann")}},
		{"reordered in v2.3", 3, []Frame{people("IPLS", "guitar", "Ann", "producer", "P", "drums", "Bob")},
			func(ts *tag.TagSet) { ts.Set(tag.Performer, "Bob (drums)", "Ann (guitar)") },
			[]Frame{people("IPLS", "producer", "P", "drums", "Bob", "guitar", "Ann")}},
		{"into v2.3's IPLS from a TMCL there", 3, []Frame{people("TMCL", "guitar", "Ann")},
			func(ts *tag.TagSet) { ts.Add(tag.Performer, "Bob") }, []Frame{people("IPLS", "guitar", "Ann", "performer", "Bob")}},
		{"cleared in v2.4", 4, []Frame{people("TIPL", "producer", "P", "guitar", "Ann"), people("TMCL", "drums", "Bob")},
			func(ts *tag.TagSet) { ts.Delete(tag.Performer) }, []Frame{people("TIPL", "producer", "P")}},
		{"cleared in v2.3", 3, []Frame{people("IPLS", "producer", "P", "guitar", "Ann")},
			func(ts *tag.TagSet) { ts.Delete(tag.Performer) }, []Frame{people("IPLS", "producer", "P")}},
		{"a producer edit in v2.4", 4, []Frame{people("TIPL", "producer", "P", "guitar", "Ann", "guitar", "Ann"), people("TMCL", "drums", "Bob")},
			func(ts *tag.TagSet) { ts.Set(tag.Producer, "Q") },
			[]Frame{people("TIPL", "producer", "Q", "guitar", "Ann", "guitar", "Ann"), people("TMCL", "drums", "Bob")}},
		{"a producer edit in v2.3", 3, []Frame{people("IPLS", "guitar", "Ann", "producer", "P")},
			func(ts *tag.TagSet) { ts.Set(tag.Producer, "Q") }, []Frame{people("IPLS", "producer", "Q", "guitar", "Ann")}},
		{"both", 4, []Frame{people("TIPL", "producer", "P", "guitar", "Ann")}, func(ts *tag.TagSet) {
			ts.Set(tag.Producer, "Q")
			ts.Set(tag.Performer, "Bob")
		}, []Frame{people("TIPL", "producer", "Q"), people("TMCL", "performer", "Bob")}},
		{"a user text frame, edited", 4, []Frame{txxx}, func(ts *tag.TagSet) { ts.Add(tag.Performer, "Bob") },
			[]Frame{people("TMCL", "guitar", "Ann", "performer", "Bob")}},
		{"a user text frame, another edit", 4, []Frame{txxx}, func(ts *tag.TagSet) { ts.Set(tag.Producer, "P") },
			[]Frame{txxx, people("TIPL", "producer", "P")}},
		{"an instrument with parentheses", 4, []Frame{people("TMCL", "guitar (solo)", "Ann")},
			func(ts *tag.TagSet) { ts.Add(tag.Performer, "Bob") }, []Frame{people("TMCL", "guitar (solo)", "Ann", "performer", "Bob")}},
		{"spaces a pair does not keep", 4, nil, func(ts *tag.TagSet) { ts.Set(tag.Performer, " Ann  (guitar) ") },
			[]Frame{people("TMCL", "guitar", "Ann")}},
		{"a name with parentheses", 4, nil, func(ts *tag.TagSet) { ts.Set(tag.Performer, "f(x)") },
			[]Frame{people("TMCL", "performer", "f(x)")}},
		{"a pair of no function, another edit", 3, []Frame{people("IPLS", "", "Bob")}, func(ts *tag.TagSet) { ts.Set(tag.Producer, "P") },
			[]Frame{people("IPLS", "producer", "P", "", "Bob")}},
		{"an engineer among the performers in v2.4", 4, nil, func(ts *tag.TagSet) { ts.Set(tag.Performer, "Rudy (engineer)") },
			[]Frame{people("TMCL", "engineer", "Rudy")}},
		{"one in v2.3", 3, nil, func(ts *tag.TagSet) { ts.Set(tag.Performer, "Rudy (Engineer)") },
			[]Frame{userText(3, "Rudy (Engineer)")}},
		{"one beside the producer in v2.3", 3, []Frame{people("IPLS", "Producer", "P", "guitar", "Ann")},
			func(ts *tag.TagSet) { ts.Set(tag.Performer, "Rudy (engineer)") },
			[]Frame{people("IPLS", "producer", "P"), userText(3, "Rudy (engineer)")}},
		{"one beside the producer alone in v2.3", 3, []Frame{people("IPLS", "Producer", "P")},
			func(ts *tag.TagSet) { ts.Set(tag.Performer, "Rudy (engineer)") },
			[]Frame{people("IPLS", "Producer", "P"), userText(3, "Rudy (engineer)")}},
		{"one gone again in v2.3", 3, []Frame{people("IPLS", "producer", "P"), userText(3, "Rudy (engineer)")},
			func(ts *tag.TagSet) { ts.Set(tag.Performer, "Ann (guitar)") },
			[]Frame{people("IPLS", "producer", "P", "guitar", "Ann")}},
		{"a producer edit beside musicians both lists hold", 4, []Frame{people("TIPL", "guitar", "Ann"), people("TMCL", "guitar", "Ann")},
			func(ts *tag.TagSet) { ts.Set(tag.Producer, "P") },
			[]Frame{people("TIPL", "producer", "P", "guitar", "Ann"), people("TMCL", "guitar", "Ann")}},
		{"a producer edit beside a TIPL that cannot be read", 4, []Frame{unread}, func(ts *tag.TagSet) { ts.Set(tag.Producer, "P") },
			[]Frame{unread, people("TIPL", "producer", "P")}},
		{"one beside a user text frame that repeats a pair", 4, []Frame{people("TIPL", "guitar", "Ann"), txxx},
			func(ts *tag.TagSet) { ts.Set(tag.Producer, "P") },
			[]Frame{people("TIPL", "producer", "P", "guitar", "Ann"), txxx}},
	} {
		base := Project(buildTag(t, c.version, c.frames)).Tags
		edited := base.Clone()
		c.edit(&edited)
		out, info := RebuildFrames(c.frames, base, edited, c.version, StructuredEdit{}, WriteOpts{})
		byID := func(a, b Frame) int { return bytes.Compare([]byte(a.ID), []byte(b.ID)) }
		slices.SortStableFunc(out, byID)
		want := slices.Clone(c.want)
		slices.SortStableFunc(want, byID)
		if !slices.EqualFunc(out, want, func(a, b Frame) bool { return a.ID == b.ID && bytes.Equal(a.Body, b.Body) }) {
			t.Errorf("%s: wrote %+v, want %+v", c.name, out, want)
		}
		if info.UsedV23Multi || len(info.DroppedInvolvedEmpties) > 0 {
			t.Errorf("%s: v2.3 multi-value %v, empties %v; want neither", c.name, info.UsedV23Multi, info.DroppedInvolvedEmpties)
		}
	}
}

// A PERFORMER value with no name makes no pair, and is reported once, as a role's is.
func TestPerformersEmptyValueDropped(t *testing.T) {
	for _, vals := range [][]string{{""}, {"Ann", "", "Bob"}, {"Ann", ""}, {"  ", "Ann"}, {"Rudy (engineer)", ""}} {
		for _, version := range []byte{3, 4} {
			edited, named := tag.NewTagSet(), tag.NewTagSet()
			edited.Set(tag.Performer, vals...)
			for _, v := range vals {
				if strings.TrimSpace(v) != "" {
					named.Add(tag.Performer, v)
				}
			}
			out, info := RebuildFrames(nil, tag.NewTagSet(), edited, version, StructuredEdit{}, WriteOpts{})
			want, _ := RebuildFrames(nil, tag.NewTagSet(), named, version, StructuredEdit{}, WriteOpts{})
			if len(info.DroppedInvolvedEmpties) > 0 && !slices.EqualFunc(out, want, func(a, b Frame) bool { return a.ID == b.ID && bytes.Equal(a.Body, b.Body) }) {
				t.Errorf("v2.%d %q: wrote %+v, want what the named ones write, %+v", version, vals, out, want)
			}
			ws := AppendRebuildWarnings(nil, info, tag.NewTagSet())
			if n := len(core.WarningsWithCode(ws, core.WarnValueDropped)); n != 1 || !slices.Equal(slices.Concat(info.DroppedInvolvedEmpties, info.DroppedTrailingValues), []tag.Key{tag.Performer}) {
				t.Errorf("v2.%d %q: %d value-dropped warnings (%+v), want one for PERFORMER", version, vals, n, ws)
			}
		}
	}
}

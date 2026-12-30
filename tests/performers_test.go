package waxlabel_test

import (
	"bytes"
	"slices"
	"strings"
	"testing"

	wl "github.com/colespringer/waxlabel"
	"github.com/colespringer/waxlabel/internal/testfile"
	"github.com/colespringer/waxlabel/tag"
)

// peopleFrame is an involved-people frame of function/name pairs.
func peopleFrame(version byte, id string, pairs ...string) []byte {
	return testfile.ID3Frame(version, id, []byte("\x00"+strings.Join(pairs, "\x00")))
}

// The musicians Picard writes read as PERFORMER credits whatever version its tag is: from TMCL in
// ID3v2.4, and in v2.3 and v2.2 from the one list that holds the production credits too. An edit of
// them reads back as given, and one of the producer keeps them and, in v2.4, their frame's bytes.
func TestID3MusiciansArePerformers(t *testing.T) {
	ann, bob := tag.PerformerCredit{Name: "Ann", Role: "guitar"}, tag.PerformerCredit{Name: "Bob", Role: "drums"}
	tmcl := peopleFrame(4, "TMCL", "guitar", "Ann", "drums", "Bob")
	for _, c := range []struct {
		name string
		tag  []byte
		kept []byte // what an edit of the producer keeps as it is
	}{
		{"v2.4", testfile.ID3v2(4, peopleFrame(4, "TIPL", "producer", "P"), tmcl), tmcl},
		{"v2.3", testfile.ID3v2(3, peopleFrame(3, "IPLS", "producer", "P", "guitar", "Ann", "drums", "Bob")), []byte("\x00guitar\x00Ann\x00drums\x00Bob")},
		{"v2.3 rewritten as v2.4", testfile.ID3v2(4, peopleFrame(4, "TIPL", "producer", "P", "guitar", "Ann", "drums", "Bob")), []byte("\x00guitar\x00Ann\x00drums\x00Bob")},
		{"v2.2", testfile.ID3v2(2, frame22("IPL", []byte("\x00producer\x00P\x00guitar\x00Ann\x00drums\x00Bob"))), []byte("\x00guitar\x00Ann\x00drums\x00Bob")},
	} {
		src := slices.Concat(c.tag, mp3Audio(t))
		doc := mustParseBytes(t, src)
		if got := doc.Fields(); !slices.Equal(got.Performers, []tag.PerformerCredit{ann, bob}) || !slices.Equal(got.Producers, []string{"P"}) {
			t.Errorf("%s: performers %v, producers %v", c.name, got.Performers, got.Producers)
		}
		if codes := findingCodes(doc.Lint()); codes["conflicting-families"] {
			t.Errorf("%s: lints conflicting-families", c.name)
		}
		edit := func(e *wl.Editor) ([]byte, *wl.Document) {
			plan, err := e.Prepare()
			if err != nil {
				t.Fatalf("%s: %v", c.name, err)
			}
			out := applyToBytes(t, src, plan)
			return out, mustParseBytes(t, out)
		}
		out, re := edit(doc.Edit().Set(tag.Performer, "Bob (drums)", "Cy", "Ann (guitar)"))
		if got, want := re.Fields().Performers, []tag.PerformerCredit{bob, {Name: "Cy"}, ann}; !slices.Equal(got, want) {
			t.Errorf("%s: after an edit performers %v, want %v", c.name, got, want)
		}
		if bytes.Contains(out, []byte("PERFORMER")) || re.Fields().Producers[0] != "P" {
			t.Errorf("%s: a performers' edit left a TXXX:PERFORMER frame or the producer changed", c.name)
		}
		out, re = edit(doc.Edit().Set(tag.Producer, "Q"))
		if got := re.Fields().Performers; !slices.Equal(got, []tag.PerformerCredit{ann, bob}) || !bytes.Contains(out, c.kept) {
			t.Errorf("%s: after a producer edit performers %v, stored as they were %v", c.name, got, bytes.Contains(out, c.kept))
		}
		if _, re = edit(doc.Edit().Clear(tag.Performer)); len(re.Fields().Performers) != 0 || len(re.Fields().Producers) != 1 {
			t.Errorf("%s: after a clear performers %v, producers %v", c.name, re.Fields().Performers, re.Fields().Producers)
		}
	}
}

// PERFORMER in a user text frame, as earlier versions wrote it, still reads; an edit of it moves it
// into the musicians' frame, and one of another key does not.
func TestID3PerformerUserTextFrame(t *testing.T) {
	for version, id := range map[byte]string{3: "IPLS", 4: "TMCL"} {
		src := slices.Concat(testfile.ID3v2(version, txxxFrame(version, "PERFORMER", "Ann (guitar)")), mp3Audio(t))
		doc := mustParseBytes(t, src)
		if got, _ := doc.Get(tag.Performer); !slices.Equal(got, []string{"Ann (guitar)"}) {
			t.Fatalf("v2.%d: PERFORMER = %q", version, got)
		}
		for _, c := range []struct {
			edit  *wl.Editor
			want  []string
			moved bool
		}{
			{doc.Edit().Set(tag.Album, "A"), []string{"Ann (guitar)"}, false},
			{doc.Edit().Add(tag.Performer, "Bob"), []string{"Ann (guitar)", "Bob"}, true},
		} {
			plan, err := c.edit.Prepare()
			if err != nil {
				t.Fatal(err)
			}
			out := applyToBytes(t, src, plan)
			if got, _ := mustParseBytes(t, out).Get(tag.Performer); !slices.Equal(got, c.want) {
				t.Errorf("v2.%d: PERFORMER = %q, want %q", version, got, c.want)
			}
			if user, own := bytes.Contains(out, []byte("PERFORMER")), bytes.Contains(out, []byte(id)); user == c.moved || own != c.moved {
				t.Errorf("v2.%d: TXXX:PERFORMER kept %v, %s written %v; want moved %v", version, user, id, own, c.moved)
			}
		}
	}
}

// A copy of a FLAC's performers onto an MP3 is lossless: they land in the musicians' frame and read
// back equal, and a legacy APE tag that repeats them agrees.
func TestPerformersCopyToID3(t *testing.T) {
	want := []string{"Ann (guitar)", "Bob (drums)", "Cy"}
	src := mustParseBytes(t, flacWithComments("PERFORMER="+want[0], "PERFORMER="+want[1], "PERFORMER="+want[2], "PRODUCER=P"))
	for version, id := range map[byte]string{3: "IPLS", 4: "TMCL"} {
		dst := slices.Concat(testfile.ID3v2(version, testfile.TextFrame(version, "TIT2", "T")), mp3Audio(t))
		plan, report, err := src.PrepareTransfer(mustParseBytes(t, dst))
		if err != nil {
			t.Fatal(err)
		}
		for _, it := range report.Items {
			if it.Key == tag.Performer && it.Disposition != wl.Carried {
				t.Errorf("v2.%d: PERFORMER %s: %s", version, it.Disposition, it.Reason)
			}
		}
		out := applyToBytes(t, dst, plan)
		if got, _ := mustParseBytes(t, out).Get(tag.Performer); !slices.Equal(got, want) || !bytes.Contains(out, []byte(id)) {
			t.Errorf("v2.%d: PERFORMER = %q, want %q in %s", version, got, want, id)
		}
	}
	data := slices.Concat(testfile.ID3v2(4, peopleFrame(4, "TMCL", "guitar", "Ann")), mp3Audio(t), apeTagText(map[string]string{"Performer": want[0]}))
	if findingCodes(mustParseBytes(t, data).Lint())["conflicting-families"] {
		t.Error("an APE Performer beside the same TMCL credit lints conflicting-families")
	}
}

// ID3v2.3 has one list for the musicians and the production credits, so performers one of whom is
// credited as an engineer stay out of it: they read back as given, and no edit or copy of them adds
// an ENGINEER or, made again, writes anything. In ID3v2.4 they are in the musicians' list as any.
func TestPerformerWithAProductionRole(t *testing.T) {
	want := []string{"Rudy (engineer)", "Ann (guitar)"}
	flac := mustParseBytes(t, flacWithComments("PERFORMER="+want[0], "PERFORMER="+want[1]))
	for _, version := range []byte{3, 4} {
		for what, prepare := range map[string]func(*wl.Document) (*wl.Plan, error){
			"an edit": func(d *wl.Document) (*wl.Plan, error) { return d.Edit().Set(tag.Performer, want...).Prepare() },
			"a copy": func(d *wl.Document) (*wl.Plan, error) {
				plan, report, err := flac.PrepareTransfer(d)
				for _, it := range report.Items {
					if it.Key == tag.Performer && it.Disposition != wl.Carried {
						t.Errorf("v2.%d: a copy grades PERFORMER %s: %s", version, it.Disposition, it.Reason)
					}
				}
				return plan, err
			},
		} {
			src := slices.Concat(testfile.ID3v2(version, testfile.TextFrame(version, "TIT2", "T")), mp3Audio(t))
			plan, err := prepare(mustParseBytes(t, src))
			if err != nil {
				t.Fatal(err)
			}
			doc := mustParseBytes(t, applyToBytes(t, src, plan))
			got, _ := doc.Get(tag.Performer)
			if engineer, ok := doc.Get(tag.Engineer); !slices.Equal(got, want) || ok {
				t.Errorf("v2.%d, %s: PERFORMER = %q, ENGINEER = %q; want %q and none", version, what, got, engineer, want)
			}
			if again, err := prepare(doc); err != nil || !again.IsNoOp() {
				t.Errorf("v2.%d, %s: made again it is not a no-op (err %v)", version, what, err)
			}
		}
	}
}

// The capability names the frame a performer's credit goes to.
func TestID3PerformerCapability(t *testing.T) {
	for version, id := range map[byte]string{3: "IPLS", 4: "TMCL"} {
		doc := mustParseBytes(t, slices.Concat(testfile.ID3v2(version, testfile.TextFrame(version, "TIT2", "T")), mp3Audio(t)))
		c := doc.Capabilities().Field(tag.Performer)
		if c.Representation != "ID3 "+id || c.Write != wl.AccessFull || strings.Contains(c.Fidelity, "TXXX:PERFORMER") != (version == 3) {
			t.Errorf("v2.%d: PERFORMER capability %+v, want full through ID3 %s, and v2.3's exception named there alone", version, c, id)
		}
	}
}

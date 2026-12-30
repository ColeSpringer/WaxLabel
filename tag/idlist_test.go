package tag

import (
	"slices"
	"strings"
	"testing"
)

const (
	idA = "b10bbbfc-cf9e-42e0-be17-e2c3e1d2600d"
	idB = "83D91898-7763-47D7-B03B-B92132375C47"
	idC = "0383dadf-2a4e-4d10-a46a-e9e041da8eb3"
)

// TestSplitIDList: ids joined in one text read apart where every part is an id; anything else, and
// any key that lists none, stays whole.
func TestSplitIDList(t *testing.T) {
	for _, c := range []struct {
		key  Key
		in   string
		want []string
	}{
		{MBArtistID, idA + "/" + idB, []string{idA, idB}},
		{MBArtistID, idA + ";" + idB, []string{idA, idB}},
		{MBArtistID, idA + "; " + idB, []string{idA, idB}},
		{MBArtistID, " " + idA + " / " + idB + " ", []string{idA, idB}},
		{MBAlbumArtistID, idA + "/" + idB + ";" + idC, []string{idA, idB, idC}},
		{MBWorkID, idA + "/" + idA, []string{idA, idA}},

		{MBArtistID, idA, nil},
		{MBArtistID, idA + strings.Repeat(" ", 2*len(idA)), nil},
		{MBArtistID, "", nil},
		{MBArtistID, idA + "/", nil},
		{MBArtistID, idA + "/" + idB + ";", nil},
		{MBArtistID, "/" + idA + "/" + idB, nil},
		{MBArtistID, idA + "/x", nil},
		{MBArtistID, idA + "," + idB, nil},
		{MBArtistID, idA + "/" + idB[1:], nil},
		{MBArtistID, idA + "/" + "z" + idB[1:], nil},
		{MBArtistID, idA + "/" + strings.ReplaceAll(idB, "-", "0"), nil},
		{MBRecordingID, idA + "/" + idB, nil},
		{Artist, idA + "/" + idB, nil},
		{"CUSTOM", idA + "/" + idB, nil},
	} {
		if got := SplitIDList(c.key, c.in); !slices.Equal(got, c.want) || (got == nil) != (c.want == nil) {
			t.Errorf("SplitIDList(%s, %q) = %q, want %q", c.key, c.in, got, c.want)
		}
	}
	// A frame of marks alone is no list, and takes no memory to tell.
	marks := strings.Repeat("/", 1<<20)
	if n := testing.AllocsPerRun(5, func() { SplitIDList(MBArtistID, marks) }); n > 0 {
		t.Errorf("a value of marks alone takes %v allocations, want none", n)
	}
}

// TestNormalizeIDLists: each value of a set's id keys is split on its own, beside the others, and a
// set with nothing joined is left as it is.
func TestNormalizeIDLists(t *testing.T) {
	ts := NewTagSet()
	ts.Set(Title, idA+"/"+idB)
	ts.Set(MBArtistID, idC, idA+";"+idB)
	ts.Set(MBAlbumArtistID, idA, idB)
	ts.Set(MBWorkID, idA+"/x")
	NormalizeIDLists(&ts)
	for k, want := range map[Key][]string{
		Title:           {idA + "/" + idB},
		MBArtistID:      {idC, idA, idB},
		MBAlbumArtistID: {idA, idB},
		MBWorkID:        {idA + "/x"},
	} {
		if got, _ := ts.Get(k); !slices.Equal(got, want) {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
	if want := []Key{Title, MBArtistID, MBAlbumArtistID, MBWorkID}; !slices.Equal(ts.Keys(), want) {
		t.Errorf("keys %v, want %v", ts.Keys(), want)
	}
}

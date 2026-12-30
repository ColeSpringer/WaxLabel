package mapping

import (
	"cmp"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/colespringer/waxlabel/internal/core"
	"github.com/colespringer/waxlabel/tag"
)

// readKeysOf turns a reader's lookup of a name, k and ok, into the keys a read gives it: none
// unless ok, else k, then k's total where a number holding one splits ([tag.NumberTotalSplit]).
func readKeysOf(k tag.Key, ok bool) []tag.Key {
	if !ok || k == "" {
		return nil
	}
	if _, total, split := tag.NumberTotalSplit(k, "3/12"); split && total != "" {
		return []tag.Key{k, tag.TotalKey(k)}
	}
	return []tag.Key{k}
}

// readers is, by family and store, the lookup the family's readers call for a name.
var readers = map[core.Family]map[string]func(name string) []tag.Key{
	core.FamilyMP4: {
		"atom": func(n string) []tag.Key {
			if keys, ok := MP4NumericKeys(n); ok {
				return keys
			}
			return readKeysOf(MP4TextKey(n))
		},
		"freeform": func(n string) []tag.Key { return readKeysOf(MP4FreeformKey(n)) },
		"keys": func(n string) []tag.Key {
			if n == MP4MdtaCoverName {
				return nil // cover art, which the reader looks for first
			}
			return readKeysOf(MP4MdtaKey(n))
		},
		"udta": func(n string) []tag.Key { return readKeysOf(MP4UdtaTextKey(n)) },
	},
	core.FamilyID3v2: {
		"frame": func(n string) []tag.Key {
			if keys, ok := ID3RuleFrameKeys(n); ok {
				return keys
			}
			return readKeysOf(ID3FrameKey(n))
		},
		"TXXX": func(n string) []tag.Key { return readKeysOf(ID3TXXXKey(n)) },
		"TIPL": func(n string) []tag.Key {
			if k, ok := ID3InvolvedRoleKey(n); ok {
				return readKeysOf(k, ok)
			}
			return []tag.Key{tag.Performer} // the function is a musician's part
		},
		"UFID": func(n string) []tag.Key { return readKeysOf(ID3UFIDKey(n)) },
	},
	core.FamilyAPEv2: {"item": func(n string) []tag.Key { return readKeysOf(CanonicalAPE(n)) }},
	core.FamilyASF:   {"descriptor": func(n string) []tag.Key { return readKeysOf(CanonicalASF(n)) }},
	core.FamilyVorbis: {"comment": func(n string) []tag.Key {
		if strings.EqualFold(n, VorbisSyncedLyricsName) || strings.EqualFold(n, VorbisPictureName) {
			return nil // what the reader keeps for synced lyrics and a picture, looked for first
		}
		k := CanonicalVorbis(n)
		return readKeysOf(k, k.Valid())
	}},
	core.FamilyRIFF: {"INFO": func(n string) []tag.Key { return readKeysOf(RIFFInfoKey(n)) }},
	core.FamilyAIFF: {"chunk": func(n string) []tag.Key { return readKeysOf(AIFFTextKey(n)) }},
	core.FamilyMatroska: {
		"track": func(n string) []tag.Key { return readKeysOf(MatroskaTagKey(n)) },
		"album": func(n string) []tag.Key {
			k, ok := MatroskaTagKey(n)
			return readKeysOf(MatroskaLevelKey(k, 50, true), ok)
		},
		"info": func(n string) []tag.Key { return readKeysOf(MatroskaInfoKey(n)) },
	},
}

func compareRows(a, b NameRow) int {
	return cmp.Or(cmp.Compare(a.Store, b.Store), cmp.Compare(a.Name, b.Name))
}

// Every row of a family's name table reads as its reader reads the name, through the lookup the
// reader calls, and the rows come sorted by store then name, each once. Where a codec reads names
// by a rule of its own (the numeric atoms, the rule frames, the UFID owners, the Segment Info
// elements) that lookup is the table itself; tests/names_test.go reads every row from a file.
func TestNamesReadAsTheirReadersReadThem(t *testing.T) {
	for i := range 1 << 8 {
		f := core.Family(i)
		rows := Names(f)
		stores, ok := readers[f]
		if ok != (len(rows) > 0) {
			t.Errorf("%s: %d names, reader known %v", f, len(rows), ok)
		}
		if !slices.IsSortedFunc(rows, compareRows) {
			t.Errorf("%s: rows are not sorted by store then name", f)
		}
		for j, r := range rows {
			if j > 0 && compareRows(rows[j-1], r) == 0 {
				t.Errorf("%s: %s %q listed twice", f, r.Store, r.Name)
			}
			read, ok := stores[r.Store]
			if !ok {
				t.Errorf("%s: store %q has no reader", f, r.Store)
				continue
			}
			if got := read(r.Name); !slices.Equal(got, r.Keys) {
				t.Errorf("%s %s %q: reads as %v, listed as %v", f, r.Store, r.Name, got, r.Keys)
			}
		}
	}
}

// A family's rows are the entries of the tables its readers look names up in, every one and
// nothing else.
func TestNamesListEveryTableEntry(t *testing.T) {
	tables := map[core.Family][]NameRow{}
	put := func(f core.Family, store string, names ...string) {
		for _, n := range names {
			tables[f] = append(tables[f], NameRow{Store: store, Name: n})
		}
	}
	put(core.FamilyMP4, "atom", slices.Collect(maps.Keys(mp4Text))...)
	put(core.FamilyMP4, "atom", slices.Collect(maps.Keys(mp4Numeric))...)
	put(core.FamilyMP4, "freeform", slices.Collect(maps.Keys(mp4Freeform))...)
	for _, k := range freeformExtras {
		put(core.FamilyMP4, "freeform", string(k))
	}
	put(core.FamilyMP4, "keys", slices.Collect(maps.Keys(mp4Mdta))...)
	put(core.FamilyMP4, "keys", slices.Collect(maps.Values(keyMP4Mdta))...)
	put(core.FamilyMP4, "keys", MP4MdtaCoverName)
	put(core.FamilyMP4, "udta", slices.Collect(maps.Keys(mp4Text))...)
	put(core.FamilyMP4, "udta", slices.Collect(maps.Keys(mp4UdtaText))...)
	put(core.FamilyID3v2, "frame", slices.Collect(maps.Keys(id3TextFrames))...)
	put(core.FamilyID3v2, "frame", slices.Collect(maps.Keys(id3RuleFrames))...)
	put(core.FamilyID3v2, "TXXX", slices.Collect(maps.Keys(txxxAliases))...)
	put(core.FamilyID3v2, "TIPL", slices.Collect(maps.Values(id3InvolvedRoles))...)
	put(core.FamilyID3v2, "TIPL", slices.Collect(maps.Keys(id3InvolvedReadAliases))...)
	put(core.FamilyID3v2, "TIPL", "")
	put(core.FamilyID3v2, "UFID", slices.Collect(maps.Keys(id3UFIDOwners))...)
	put(core.FamilyAPEv2, "item", slices.Collect(maps.Keys(apeKeys))...)
	put(core.FamilyASF, "descriptor", slices.Collect(maps.Keys(asfNames))...)
	put(core.FamilyVorbis, "comment", slices.Collect(maps.Values(writePreferred))...)
	put(core.FamilyVorbis, "comment", VorbisSyncedLyricsName, VorbisPictureName)
	put(core.FamilyRIFF, "INFO", slices.Collect(maps.Keys(riffInfoKeys))...)
	put(core.FamilyAIFF, "chunk", slices.Collect(maps.Keys(aiffTextKeys))...)
	put(core.FamilyMatroska, "track", slices.Collect(maps.Values(matroskaNames))...)
	put(core.FamilyMatroska, "track", slices.Collect(maps.Keys(technicalTags))...)
	for k := range matroskaAlbumLevel {
		put(core.FamilyMatroska, "album", MatroskaTagName(k))
	}
	put(core.FamilyMatroska, "info", slices.Collect(maps.Keys(matroskaInfo))...)

	place := func(r NameRow) string { return r.Store + " " + strconv.Quote(r.Name) }
	for i := range 1 << 8 {
		f := core.Family(i)
		want := map[string]bool{}
		for _, r := range tables[f] {
			want[place(r)] = true
		}
		got := map[string]bool{}
		for _, r := range Names(f) {
			got[place(r)] = true
		}
		for p := range want {
			if !got[p] {
				t.Errorf("%s: no row for the table entry %s", f, p)
			}
		}
		for p := range got {
			if !want[p] {
				t.Errorf("%s: row %s is in no table", f, p)
			}
		}
	}
}

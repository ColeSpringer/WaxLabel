package mapping

import (
	"cmp"
	"slices"

	"github.com/colespringer/waxlabel/internal/core"
	"github.com/colespringer/waxlabel/tag"
)

// NameRow is a row of a name table: a native field name in one store of a tag family, and the keys
// a read gives it.
type NameRow struct {
	Store, Name string
	Keys        []tag.Key
}

// Names returns family f's name table, sorted by store then name: a row for each name of its read
// tables, of keyMP4Mdta, matroskaNames and writePreferred (written spellings its readers read back),
// and for each name its readers keep for synced lyrics or a picture. Keys may be a table's own slice;
// do not mutate them.
func Names(f core.Family) []NameRow {
	var rows []NameRow
	add := func(store string, names map[string]tag.Key) {
		for name, k := range names {
			rows = append(rows, NameRow{store, name, readKeys(k)})
		}
	}
	written := func(store string, names map[tag.Key]string) {
		for k, name := range names {
			rows = append(rows, NameRow{store, name, readKeys(k)})
		}
	}
	decoded := func(store string, names map[string][]tag.Key) {
		for name, keys := range names {
			rows = append(rows, NameRow{store, name, keys})
		}
	}
	switch f {
	case core.FamilyMP4:
		add("atom", mp4Text)
		decoded("atom", mp4Numeric)
		add("freeform", mp4Freeform)
		for _, k := range freeformExtras {
			rows = append(rows, NameRow{"freeform", string(k), readKeys(k)})
		}
		add("keys", mp4Mdta)
		written("keys", keyMP4Mdta)
		rows = append(rows, NameRow{"keys", MP4MdtaCoverName, nil})
		add("udta", mp4Text)
		add("udta", mp4UdtaText)
	case core.FamilyID3v2:
		add("frame", id3TextFrames)
		decoded("frame", id3RuleFrames)
		add("TXXX", txxxAliases)
		written("TIPL", id3InvolvedRoles)
		add("TIPL", id3InvolvedReadAliases)
		rows = append(rows, NameRow{"TIPL", "", readKeys(tag.Performer)}) // any other function
		add("UFID", id3UFIDOwners)
	case core.FamilyAPEv2:
		add("item", apeKeys)
	case core.FamilyASF:
		add("descriptor", asfNames)
	case core.FamilyVorbis:
		written("comment", writePreferred)
		rows = append(rows, NameRow{"comment", VorbisSyncedLyricsName, nil}, NameRow{"comment", VorbisPictureName, nil})
	case core.FamilyRIFF:
		add("INFO", riffInfoKeys)
	case core.FamilyAIFF:
		add("chunk", aiffTextKeys)
	case core.FamilyMatroska:
		written("track", matroskaNames)
		for name := range technicalTags {
			rows = append(rows, NameRow{"track", name, nil})
		}
		for k, album := range matroskaAlbumLevel {
			rows = append(rows, NameRow{"album", MatroskaTagName(k), readKeys(album)})
		}
		add("info", matroskaInfo)
	}
	slices.SortFunc(rows, func(a, b NameRow) int {
		return cmp.Or(cmp.Compare(a.Store, b.Store), cmp.Compare(a.Name, b.Name))
	})
	// A name both a read and a write table list is one row; two rows of a name with different keys
	// stay, for the tests to catch.
	return slices.CompactFunc(rows, func(a, b NameRow) bool {
		return a.Store == b.Store && a.Name == b.Name && slices.Equal(a.Keys, b.Keys)
	})
}

// readKeys is the keys a name the readers look up as k gives: none for "" (a name left out), and
// a track or disc number's total after it, as every reader splits a number holding one
// ([tag.NumberTotalSplit]).
func readKeys(k tag.Key) []tag.Key {
	switch total := tag.TotalKey(k); {
	case k == "":
		return nil
	case total != k:
		return []tag.Key{k, total}
	default:
		return []tag.Key{k}
	}
}

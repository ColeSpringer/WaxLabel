package waxlabel

import (
	"slices"

	"github.com/colespringer/waxlabel/internal/mapping"
	"github.com/colespringer/waxlabel/tag"
)

// NameMapping is a row of a [NameTable]: a native field name and the canonical keys a read gives
// it.
type NameMapping struct {
	// Family is the tag family whose table lists the row.
	Family Family
	// Store is where in the family's tags the name sits; [NameTable] lists each family's stores.
	Store string
	// Name is spelled as the reader's table holds it, which in a store that matches names in any
	// case need not be how a file spells it.
	Name string
	// Keys are what the name reads as: none for a name read as no key (one the reader leaves out,
	// or keeps for synced lyrics or a picture), and a number's total after it where the number
	// reads with its total ("3/12").
	Keys []tag.Key
}

// NameTable returns the native field names the readers of family map onto canonical keys, sorted
// by store then name in byte order (capitals first). The result is a fresh copy the caller may
// modify. A family's stores:
//
//   - [FamilyMP4]: atom (an ilst item), freeform (the name of a "----" item of the mean
//     com.apple.iTunes), keys (a QuickTime keys entry; every row but covr also reads with
//     "com.apple.quicktime." in front), udta (a text atom directly under udta).
//   - [FamilyID3v2]: frame (a v2.3 or v2.4 frame ID, TDAT and TIME completing TYER's date; a
//     v2.2 frame reads as the ID it upgrades to), TXXX (a user text frame's description), TIPL (a
//     credit's function in TIPL, or in IPLS in v2.3; the row of no name stands for every function
//     no other row lists, a musician's part, which reads as the role of a PERFORMER credit, as
//     every function of TMCL does), UFID (a unique file identifier's owner).
//   - [FamilyAPEv2]: item. [FamilyASF]: descriptor, the five Content Description fields among
//     them. [FamilyVorbis]: comment. [FamilyRIFF]: INFO. [FamilyAIFF]: chunk.
//   - [FamilyMatroska]: track (a SimpleTag), album (in a file tagged by level, one holding a TITLE
//     at album level and another at level 40 or under, a SimpleTag at album level that reads as
//     TITLE or ARTIST in track is the album's; any other reads as in track), info (a Segment Info
//     element).
//
// A store of free names reads more than its rows: freeform, keys, TXXX, item, descriptor, comment
// and track also read the alias spellings ([tag.KeyAliases]) and any name that is itself a valid
// key, keys folds any other name to a custom key ([tag.FoldKey]), descriptor looks past the first
// "/" of a name it does not list ("WM/Mood" reads as MOOD), and frame reads a T frame it does not
// list, except TXXX and TIPL, as the key its ID spells. A name no row lists reads as no key where the
// reader keeps it for chapters or a picture, comment's CHAPTERnnn and CHAPTERnnnNAME and keys'
// com.apple.quicktime.artwork, or where it is a Matroska name beginning _STATISTICS. Names match
// in any case in TXXX, TIPL, item, descriptor, comment, track and album, as freeform's rows and the
// alias spellings do. ID3v1's fields are positional, so [FamilyID3v1] has no rows, nor has a family
// no reader maps.
func NameTable(family Family) []NameMapping {
	names := mapping.Names(family)
	if len(names) == 0 {
		return nil
	}
	rows := make([]NameMapping, len(names))
	for i, n := range names {
		rows[i] = NameMapping{Family: family, Store: n.Store, Name: n.Name, Keys: slices.Clone(n.Keys)}
	}
	return rows
}

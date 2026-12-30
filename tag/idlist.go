package tag

import "strings"

// SplitIDList splits v, a value of a key that lists MusicBrainz ids ([MBArtistID], [MBAlbumArtistID],
// [MBWorkID]), where it joins several in one text: Picard and beets join them with "/" in ID3v2.3,
// and ffmpeg joins repeated Vorbis comments with ";" in whatever it writes. Every part must be an
// id, the spaces around it aside; nil for any other value and any other key.
func SplitIDList(k Key, v string) []string {
	if k != MBArtistID && k != MBAlbumArtistID && k != MBWorkID {
		return nil
	}
	var ids []string
	for more := true; more; {
		id := v
		if i := strings.IndexAny(v, "/;"); i >= 0 {
			id, v = v[:i], v[i+1:]
		} else {
			more = false
		}
		if id = strings.TrimSpace(id); !isUUID(id) {
			return nil
		}
		ids = append(ids, id)
	}
	if len(ids) < 2 {
		return nil
	}
	return ids
}

// NormalizeIDLists splits the joined ids ([SplitIDList]) of a read projection into values of their
// own.
func NormalizeIDLists(ts *TagSet) {
	for _, k := range []Key{MBArtistID, MBAlbumArtistID, MBWorkID} {
		joined := func(v string) bool { return SplitIDList(k, v) != nil }
		if !ts.AnyValue(k, joined) {
			continue
		}
		var out []string
		vals, _ := ts.Get(k)
		for _, v := range vals {
			if ids := SplitIDList(k, v); ids != nil {
				out = append(out, ids...)
			} else {
				out = append(out, v)
			}
		}
		ts.Set(k, out...)
	}
}

// uuidLen is the length of a UUID in its text form, 8-4-4-4-12 hexadecimal digits.
const uuidLen = 36

func isUUID(s string) bool {
	if len(s) != uuidLen {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if c != '-' {
				return false
			}
		} else if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
			return false
		}
	}
	return true
}

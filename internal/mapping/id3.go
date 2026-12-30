package mapping

import (
	"strings"

	"github.com/colespringer/waxlabel/tag"
)

// ID3v2 <-> canonical mapping: the keys of text frames, of the frames internal/id3 decodes by a
// rule of their own, of TXXX descriptions, involved-people functions and UFID owners. Frame ids
// are v2.3/v2.4 four-char form.

// id3TextFrames maps text frame ids to canonical keys. Unlisted T frames pass through as custom keys.
var id3TextFrames = map[string]tag.Key{
	"TIT2": tag.Title,
	"TPE1": tag.Artist,
	"TALB": tag.Album,
	"TPE2": tag.AlbumArtist,
	"TCOM": tag.Composer,
	// TEXT is lyricist (v2.2 TXT upgraded). TEXT + TXXX:LYRICIST both project; LYRICIST is multivalued.
	"TEXT": tag.Lyricist,
	"TPE3": tag.Conductor,
	"TPE4": tag.Remixer,
	"TCOP": tag.Copyright,
	"TPUB": tag.Label,
	"TMED": tag.Media,
	"TIT1": tag.Grouping,
	"TSST": tag.DiscSubtitle,
	"TSRC": tag.ISRC,
	"TENC": tag.EncodedBy,
	"TSSE": tag.Encoder, // Lavf stamp
	"TSOT": tag.TitleSort,
	"TSOP": tag.ArtistSort,
	"TSOA": tag.AlbumSort,
	"TSO2": tag.AlbumArtistSort,
	"TSOC": tag.ComposerSort,
	"TCMP": tag.Compilation,
	"TBPM": tag.BPM,
	// Apple's movement name: a text frame, though not T-prefixed.
	"MVNM": tag.MovementName,
}

// id3KeyFrames is the inverse of id3TextFrames, built at init.
var id3KeyFrames = map[tag.Key]string{}

// id3RuleFrames maps the frames internal/id3 decodes by a rule of their own to the keys they read
// as: a number with its total, a genre list, a comment or lyrics, the musicians, a date. TDAT and
// TIME are parts of the date TYER holds.
var id3RuleFrames = map[string][]tag.Key{
	"TRCK": {tag.TrackNumber, tag.TrackTotal},
	"TPOS": {tag.DiscNumber, tag.DiscTotal},
	"MVIN": {tag.Movement, tag.MovementTotal},
	"TCON": {tag.Genre},
	"COMM": {tag.Comment},
	"USLT": {tag.Lyrics},
	"TMCL": {tag.Performer},
	"TYER": {tag.RecordingDate},
	"TDAT": {tag.RecordingDate},
	"TIME": {tag.RecordingDate},
	"TDRC": {tag.RecordingDate},
	"TDRL": {tag.ReleaseDate},
	"TORY": {tag.OriginalDate},
	"TDOR": {tag.OriginalDate},
}

// id3UFIDOwners maps a UFID owner to the key the frame's identifier reads as.
var id3UFIDOwners = map[string]tag.Key{
	"http://musicbrainz.org": tag.MBRecordingID,
}

// txxxAliases maps uppercased TXXX descriptions to canonical keys: the spellings [tag.AliasKey]
// lacks, which ID3TXXXKey consults next.
var txxxAliases = map[string]tag.Key{
	"MUSICBRAINZ ALBUM ID":         tag.MBReleaseID,
	"MUSICBRAINZ ARTIST ID":        tag.MBArtistID,
	"MUSICBRAINZ ALBUM ARTIST ID":  tag.MBAlbumArtistID,
	"MUSICBRAINZ RELEASE GROUP ID": tag.MBReleaseGroupID,
	"MUSICBRAINZ RELEASE TRACK ID": tag.MBReleaseTrackID,
	"MUSICBRAINZ WORK ID":          tag.MBWorkID,
	"MUSICBRAINZ DISC ID":          tag.MBDiscID,
	"ACOUSTID ID":                  tag.AcoustID,
	"ACOUSTID FINGERPRINT":         tag.AcoustIDFingerprint,
	"BARCODE":                      tag.Barcode,
	"CATALOGNUMBER":                tag.CatalogNumber,
	"REPLAYGAIN_TRACK_GAIN":        tag.ReplayGainTrackGain,
	"REPLAYGAIN_TRACK_PEAK":        tag.ReplayGainTrackPeak,
	"REPLAYGAIN_ALBUM_GAIN":        tag.ReplayGainAlbumGain,
	"REPLAYGAIN_ALBUM_PEAK":        tag.ReplayGainAlbumPeak,
	// Picard mixed-case names; bare canonical spellings use tag.ParseKey fallthrough.
	"MUSICBRAINZ ALBUM RELEASE COUNTRY": tag.ReleaseCountry,
	"MUSICBRAINZ ALBUM STATUS":          tag.ReleaseStatus,
	"MUSICBRAINZ ALBUM TYPE":            tag.ReleaseType,
	// ffmpeg TXXX:TCMP; write still uses TCMP frame. Both TCMP frame + TXXX:TCMP -> lint single-valued-multi.
	"TCMP": tag.Compilation,
}

// txxxDescForKey is preferred TXXX write description. Unlisted keys write string(key).
var txxxDescForKey = map[tag.Key]string{
	tag.MBReleaseID:         "MusicBrainz Album Id",
	tag.MBArtistID:          "MusicBrainz Artist Id",
	tag.MBAlbumArtistID:     "MusicBrainz Album Artist Id",
	tag.MBReleaseGroupID:    "MusicBrainz Release Group Id",
	tag.MBReleaseTrackID:    "MusicBrainz Release Track Id",
	tag.MBWorkID:            "MusicBrainz Work Id",
	tag.MBDiscID:            "MusicBrainz Disc Id",
	tag.AcoustID:            "Acoustid Id",
	tag.AcoustIDFingerprint: "Acoustid Fingerprint",
	tag.Writer:              "Writer",
	tag.ReleaseCountry:      "MusicBrainz Album Release Country",
	tag.ReleaseStatus:       "MusicBrainz Album Status",
	tag.ReleaseType:         "MusicBrainz Album Type",
}

// id3InvolvedRoles maps credit keys to Picard TIPL/IPLS strings. MIXER->"mix", DJMIXER->"DJ-mix".
// WRITER is TXXX:Writer, not involved-people.
var id3InvolvedRoles = map[tag.Key]string{
	tag.Producer: "producer",
	tag.Engineer: "engineer",
	tag.Mixer:    "mix",
	tag.Arranger: "arranger",
	tag.DJMixer:  "DJ-mix",
}

// id3InvolvedOrder is deterministic TIPL/IPLS emit order.
var id3InvolvedOrder = []tag.Key{tag.Producer, tag.Engineer, tag.Mixer, tag.Arranger, tag.DJMixer}

// id3InvolvedReadAliases: read-only spellings from Kid3/Mp3tag/foobar; write stays Picard form.
var id3InvolvedReadAliases = map[string]tag.Key{
	"mixer":    tag.Mixer,
	"djmixer":  tag.DJMixer,
	"dj-mixer": tag.DJMixer,
	"dj mix":   tag.DJMixer,
	"dj mixer": tag.DJMixer,
	"dj_mixer": tag.DJMixer,
}

// id3InvolvedByFunc maps case-folded involvement function to canonical key.
var id3InvolvedByFunc = map[string]tag.Key{}

func init() {
	for id, k := range id3TextFrames {
		id3KeyFrames[k] = id
	}
	for k, fn := range id3InvolvedRoles {
		id3InvolvedByFunc[strings.ToLower(fn)] = k
	}
	for fn, k := range id3InvolvedReadAliases {
		id3InvolvedByFunc[strings.ToLower(fn)] = k
	}
}

// ID3FrameKey returns the canonical key for a simple text frame.
func ID3FrameKey(id string) (tag.Key, bool) {
	k, ok := id3TextFrames[id]
	return k, ok
}

// ID3KeyFrame returns the text frame for a canonical key, if any.
func ID3KeyFrame(key tag.Key) (string, bool) {
	id, ok := id3KeyFrames[key]
	return id, ok
}

// ID3RuleFrameKeys returns the keys a frame decoded by a rule of its own reads as. Shared slice; do
// not mutate.
func ID3RuleFrameKeys(id string) ([]tag.Key, bool) {
	keys, ok := id3RuleFrames[id]
	return keys, ok
}

// ID3UFIDKey returns the key a UFID frame of owner holds the identifier of.
func ID3UFIDKey(owner string) (tag.Key, bool) {
	k, ok := id3UFIDOwners[owner]
	return k, ok
}

// ID3TXXXKey maps a TXXX description to its canonical key via txxxAliases, tag.AliasKey, then
// tag.ParseKey: every alias folds, as on the Vorbis and APE read paths, since ffmpeg passes a
// source's field names through as TXXX descriptions.
func ID3TXXXKey(desc string) (tag.Key, bool) {
	up := normalizeKey(desc)
	if k, ok := txxxAliases[up]; ok {
		return k, true
	}
	if k, ok := tag.AliasKey(up); ok {
		return k, true
	}
	k, err := tag.ParseKey(up)
	if err != nil {
		return "", false
	}
	return k, true
}

// ID3TXXXDesc returns the TXXX description to write for a canonical key.
func ID3TXXXDesc(key tag.Key) string {
	if d, ok := txxxDescForKey[key]; ok {
		return d
	}
	return string(key)
}

// ID3InvolvedFunction returns the TIPL/IPLS involvement string to write, if key is a credit role.
func ID3InvolvedFunction(key tag.Key) (string, bool) {
	fn, ok := id3InvolvedRoles[key]
	return fn, ok
}

// ID3InvolvedRoleKey maps an involvement function to its canonical key (Picard + read aliases).
func ID3InvolvedRoleKey(fn string) (tag.Key, bool) {
	k, ok := id3InvolvedByFunc[strings.ToLower(strings.TrimSpace(fn))]
	return k, ok
}

// technicalCommentDescs are machine COMM descriptions, not projected as COMMENT.
var technicalCommentDescs = map[string]bool{
	"ITUNNORM": true,
	"ITUNSMPB": true,
	"ITUNPGAP": true,
	"ITUNMOVI": true,
	"ITUNEXTC": true,
}

// technicalCommentPrefixes cover families with varying descriptions.
var technicalCommentPrefixes = []string{"ITUNES_CDDB", "REPLAYGAIN"}

// ID3TechnicalCommentDesc reports machine COMM frames. Shared by read filter and writer gate
// (same pattern as [MatroskaTechnicalName]). The list is not exhaustive.
func ID3TechnicalCommentDesc(desc string) bool {
	up := normalizeKey(desc)
	if technicalCommentDescs[up] {
		return true
	}
	for _, p := range technicalCommentPrefixes {
		if strings.HasPrefix(up, p) {
			return true
		}
	}
	return false
}

// ID3InvolvedKeys returns involved-people role keys in emit order. Shared slice; do not mutate.
func ID3InvolvedKeys() []tag.Key {
	return id3InvolvedOrder
}

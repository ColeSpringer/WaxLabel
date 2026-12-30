package asf

import (
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/colespringer/waxlabel/internal/bits"
	"github.com/colespringer/waxlabel/internal/core"
	"github.com/colespringer/waxlabel/internal/frames"
	"github.com/colespringer/waxlabel/internal/mapping"
	"github.com/colespringer/waxlabel/tag"
	"github.com/colespringer/waxlabel/waxerr"
)

// maxHeaderBytes bounds the leading read when the Header Object declares a bogus size.
const maxHeaderBytes = 64 << 20

// hundredNS is the ASF duration tick.
const hundredNS = 100 * time.Nanosecond

// parse reads WMA/ASF metadata from the Header Object into a Media.
// Read-only: document records what was found, no rewrite base. A file cut short, its Data Object
// running past the end, is as long as its packets measure ([doc.packetLength]), and so is one whose
// Data Object's size is unset ([doc.unsized]), which states no play duration either, and a whole one
// whose stated duration is not what it plays ([doc.statesLength]).
func parse(ctx context.Context, src core.ReaderAtSized, opts core.ParseOptions) (*core.Media, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	size := src.Size()
	limit := opts.Limits.MaxAllocBytes

	head, err := bits.ReadSlice(src, 0, min(size, objectHeaderLen), limit)
	if fatal := bits.Fatal(err); fatal != nil {
		return nil, fatal
	}
	if err != nil || len(head) < objectHeaderLen {
		return nil, fmt.Errorf("%w: ASF file shorter than an object header", waxerr.ErrInvalidData)
	}
	headerLen := int64(binary.LittleEndian.Uint64(head[16:24]))
	// Bogus header size: leave audio extent unknown (avoid fingerprinting whole file).
	if headerLen < 30 || headerLen > size {
		headerLen = 0
	}
	// A declared header is read whole or refused; a bogus one is read up to a fixed window.
	window := headerLen
	if window <= 0 {
		window = min(size, maxHeaderBytes)
	}
	buf, err := bits.ReadSlice(src, 0, window, limit)
	if err != nil {
		return nil, err
	}
	region, err := parseHeaderObject(buf)
	if err != nil {
		return nil, err
	}

	d := &doc{size: size, headerEnd: headerLen}
	r := &reading{seen: map[[2]string]bool{}, maxElements: opts.Limits.MaxElements,
		header: parent{name: "Header"}, extension: parent{name: "Header Extension"}}

	for o := range r.walkObjects(&r.header, region) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		switch o.id {
		case guidFileProps:
			d.readFileProperties(o.body)
		case guidStreamProps:
			d.readStreamProperties(o.body)
		case guidContentDesc:
			d.readContentDescription(o.body, r)
		case guidExtContentDesc:
			d.readExtendedContentDescription(o.body, r)
		case guidHeaderExt:
			d.readHeaderExtension(o.body, r)
		case guidMarker:
			d.readMarkers(o.body, r)
		case guidContentEncryption, guidExtContentEncryption:
			d.encrypted = true
		}
		d.objects = append(d.objects, objectSummary{id: o.id, size: len(o.body) + objectHeaderLen})
	}

	var cut bool
	if d.dataStart, d.dataEnd, cut, err = d.locateData(src, limit); err != nil {
		return nil, err
	}
	if !opts.Unmeasured && (cut || d.unsized() || !d.statesLength()) {
		if err := d.packetLength(src, cut, limit); err != nil {
			return nil, err
		}
	}

	ts := core.BuildTagSet(r.contribs)
	// WM/TrackNumber may be "3/12" or "3 of 12", and ids may be joined in one text; shared splits.
	tag.NormalizeNumberPairs(&ts)
	tag.NormalizeIDLists(&ts)

	media := &core.Media{
		Format:     core.FormatWMA,
		Native:     d,
		Tags:       ts,
		Families:   core.BuildFamilies(r.contribs, core.FamilyASF),
		Pictures:   d.pictures,
		Chapters:   d.chapters(),
		AudioStart: d.dataStart,
		AudioEnd:   d.dataEnd,
		Properties: core.Properties{Container: "ASF", Tracks: d.tracks()},
	}
	warnings := r.warnings
	if cut {
		warnings = core.WarnTruncated(warnings, d.cutPart())
	}
	for _, k := range []tag.Key{tag.Encoder, tag.EncodedBy} {
		if vals, ok := ts.Get(k); ok {
			for _, v := range vals {
				if core.IsTranscoderStamp(v) {
					warnings = core.WarnKeyed(warnings, core.WarnInheritedEncoder, "inherited encoder stamp: "+core.WarnSnippet(v), k)
				}
			}
		}
	}

	for _, name := range r.invalidKeys {
		warnings = core.WarnInvalidKey(warnings, name)
	}
	warnings = r.extension.warn(r.header.warn(warnings))
	media.Warnings = r.cuts.warnings(warnings)
	if err := core.SetIdentity(src, media); err != nil {
		return nil, err
	}
	core.SyncTextItems(media)
	return media, nil
}

// reading is what one parse gathers beside the document it fills: the tag values, the warnings, and
// what it keeps only to word them.
type reading struct {
	contribs    []core.Contribution
	seen        map[[2]string]bool // the values gathered, by key
	warnings    []core.Warning
	invalidKeys []string  // descriptors the canonical vocabulary cannot represent
	cuts        cutCounts // texts read up to a NUL that more than padding follows
	maxElements int

	header, extension parent // the objects whose children are walked
}

// emit gathers value for key, once: ffmpeg often writes the Content Description and repeats it as
// Extended Content Description, and an exact (key, value) duplicate folds. Different values still
// contribute.
func (r *reading) emit(key tag.Key, value, source string) {
	if key == "" || value == "" {
		return
	}
	if pair := [2]string{string(key), value}; !r.seen[pair] {
		r.seen[pair] = true
		r.contribs = append(r.contribs, core.Contribution{Key: key, Value: value, Source: source})
	}
}

// cutCounts is the texts cut at a NUL: descriptor names and values, with the keys that read them,
// and marker descriptions.
type cutCounts struct {
	descriptors int
	keys        []tag.Key // in the order met
	listed      map[tag.Key]bool
	markers     int
}

// note counts the cut texts of one descriptor, which key reads when it is not "".
func (c *cutCounts) note(key tag.Key, cut ...bool) {
	n := 0
	for _, b := range cut {
		if b {
			n++
		}
	}
	if c.descriptors += n; n == 0 || key == "" || c.listed[key] {
		return
	}
	if c.listed == nil {
		c.listed = map[tag.Key]bool{}
	}
	c.listed[key] = true
	c.keys = append(c.keys, key)
}

// warnings reports the cut texts ([core.WarnBehindNUL]).
func (c cutCounts) warnings(ws []core.Warning) []core.Warning {
	if c.descriptors > 0 {
		ws = core.WarnBehindNUL(ws, fmt.Sprintf("%d descriptor name(s) or value(s)", c.descriptors), c.keys...)
	}
	if c.markers > 0 {
		ws = core.WarnBehindNUL(ws, fmt.Sprintf("%d marker description(s)", c.markers))
	}
	return ws
}

// dataHeaderLen is the Data Object's object header and the File ID (16), packet count (8) and
// reserved bytes (2) its body opens with.
const dataHeaderLen = objectHeaderLen + 16 + 8 + 2

// locateData finds the Data Object after the Header and returns its packet extent.
// Bound at declared end so trailing Simple Index is not folded into the digest. One that runs past
// the end of the file is cut: its extent is the bytes the file holds. One whose size is unset
// ([doc.unsized]) runs to [unsizedEnd], cut where it holds its last packet in part.
// Unknown header length or missing Data Object yields a zero extent; a read that fails fatally
// ([bits.Fatal]) is the error.
func (d *doc) locateData(src core.ReaderAtSized, limit int64) (start, end int64, cut bool, err error) {
	headerEnd, size := d.headerEnd, d.size
	if headerEnd <= 0 || headerEnd+dataHeaderLen > size {
		return 0, 0, false, nil
	}
	head, err := bits.ReadSlice(src, headerEnd, objectHeaderLen, limit)
	if err != nil {
		return 0, 0, false, bits.Fatal(err)
	}
	var id guid
	copy(id[:], head[0:16])
	if id != guidData {
		return 0, 0, false, nil
	}
	start = headerEnd + dataHeaderLen
	if d.unsized() {
		if end, cut, err = unsizedEnd(src, start, d.packetSize(), d.video, limit); err != nil {
			return 0, 0, false, bits.Fatal(err)
		}
		return start, end, cut, nil
	}
	objLen := int64(binary.LittleEndian.Uint64(head[16:24]))
	if objLen < dataHeaderLen {
		return 0, 0, false, nil
	}
	// Checked by subtraction: headerEnd+objLen can overflow int64.
	if objLen > size-headerEnd {
		return start, size, true, nil
	}
	return start, headerEnd + objLen, false, nil
}

// unsized reports a Data Object whose size is unset: under the File Properties Broadcast flag the file
// was written as it was sent, as ffmpeg's muxer writes to a pipe, leaving the size at the object's
// 50-byte header, and ffmpeg's demuxer reads no size there. Its packets, of the one size File
// Properties states, run to [unsizedEnd].
func (d *doc) unsized() bool { return d.broadcast && d.packetSize() > 0 }

// statesLength reports whether a whole file plays its File Properties duration. It does where Windows'
// encoder wrote it for WMA v1 or v2, whose frames do not say how much of the last one plays, and is the
// best there is where no frames are counted. WMA Pro's is up to a frame more than any decoder plays, and
// Voice's cut to a millisecond. ffmpeg's muxer, which leaves the File ID zero, states the time the last
// packet ends at: up to 0.6 s off in a stream copy.
func (d *doc) statesLength() bool {
	if d.counter() == nil {
		return true
	}
	return !d.noFileID && (d.formatTag == waveFormatWMAv1 || d.formatTag == waveFormatWMAv2)
}

// cutPart names what the end of a cut file falls in, for its warning: the Data Object, or, where its
// size is unset, its last packet, by the bytes that packet lacks.
func (d *doc) cutPart() string {
	if !d.unsized() {
		return "the Data Object"
	}
	size := d.packetSize()
	return fmt.Sprintf("the last data packet, by %d byte(s),", size-(d.dataEnd-d.dataStart)%size)
}

// readFileProperties: File ID, play duration, preroll, data packet sizes, and the Broadcast flag, under
// which the file's size, packet count and durations are unset.
// Play duration includes preroll; player length is the difference.
func (d *doc) readFileProperties(b []byte) {
	if len(b) < 80 {
		return
	}
	d.noFileID = guid(b[:16]) == guid{}
	// Range-check before Duration conversion (overflow / negative duration).
	play, playOK := scaledDuration(binary.LittleEndian.Uint64(b[40:48]), hundredNS)
	preroll, prerollOK := scaledDuration(binary.LittleEndian.Uint64(b[56:64]), time.Millisecond)
	if prerollOK {
		d.preroll = preroll
	}
	if playOK && prerollOK && play > preroll {
		d.duration = play - preroll
	}
	d.broadcast = b[64]&1 != 0
	d.minPacket, d.maxPacket = binary.LittleEndian.Uint32(b[68:72]), binary.LittleEndian.Uint32(b[72:76])
	d.maxBitrate = binary.LittleEndian.Uint32(b[76:80])
}

// packetSize is the size of every data packet, 0 where File Properties lets it vary.
func (d *doc) packetSize() int64 {
	if d.minPacket != d.maxPacket {
		return 0
	}
	return int64(d.minPacket)
}

// scaledDuration converts ticks; ok=false when the product does not fit int64 ns.
func scaledDuration(ticks uint64, unit time.Duration) (time.Duration, bool) {
	if ticks > uint64(math.MaxInt64)/uint64(unit) {
		return 0, false
	}
	return time.Duration(ticks) * unit, true
}

// markerEntryLen is the fixed part of a marker entry.
const markerEntryLen = 30

// readMarkers decodes the Marker Object. Steps by description length (ignores
// entry length field, like ffmpeg). Times stored as-is; preroll applied in
// chapters(). Short lists and out-of-range times are warned.
func (d *doc) readMarkers(b []byte, r *reading) {
	warnings, maxElements := &r.warnings, r.maxElements
	if len(b) < 24 {
		return
	}
	count := binary.LittleEndian.Uint32(b[16:20])
	pos := 24 + int(binary.LittleEndian.Uint16(b[22:24]))
	short := func(read uint32) {
		*warnings = core.Warn(*warnings, core.WarnMalformedTagEntry,
			fmt.Sprintf("the Marker Object declares %d markers but ends after %d; the rest are not read", count, read))
	}
	for i := range count {
		if bits.CheckElementCap(int(i), maxElements, "ASF markers") != nil {
			*warnings = core.Warn(*warnings, core.WarnElementCap,
				"the Marker Object has more markers than the element limit allows; the rest are not read")
			return
		}
		if pos+markerEntryLen > len(b) {
			short(i)
			return
		}
		at, ok := scaledDuration(binary.LittleEndian.Uint64(b[pos+8:pos+16]), hundredNS)
		descLen := uint64(binary.LittleEndian.Uint32(b[pos+26:pos+30])) * 2
		pos += markerEntryLen
		desc := b[pos:]
		cut := descLen > uint64(len(desc))
		if !cut {
			desc = desc[:descLen]
		}
		pos += len(desc)
		if ok {
			// The string up to its NUL, or all of it where the terminator is left out.
			text, behindNUL := utf16String(desc)
			if behindNUL {
				r.cuts.markers++
			}
			d.markers = append(d.markers, marker{at: at, desc: text})
		} else {
			*warnings = core.Warn(*warnings, core.WarnMalformedTagEntry,
				fmt.Sprintf("marker %d has a presentation time past any duration; skipped", i+1))
		}
		if cut {
			if i+1 < count {
				short(i + 1)
			}
			return
		}
	}
}

// waveFormatWMALossless: depth lives in codec extra bytes, not fixed WAVEFORMATEX.
const (
	waveFormatWMAv1       = 0x0160
	waveFormatWMAv2       = 0x0161
	waveFormatWMALossless = 0x0163
)

// readStreamProperties decodes the first audio stream's number, WAVEFORMATEX and codec extra
// ([frames.ParseWaveFormat]), and notes a video stream. WMA Lossless reads its decode depth from the
// extra (16 or 24 only).
func (d *doc) readStreamProperties(b []byte) {
	if len(b) < 54 {
		return
	}
	var streamType guid
	copy(streamType[:], b[0:16])
	d.video = d.video || streamType == guidVideoMedia
	if streamType != guidAudioMedia || d.haveAudio {
		return
	}
	// Bounds-check by subtraction (uint32 near 2GiB overflows add-then-check on 32-bit).
	typeLen := int(binary.LittleEndian.Uint32(b[40:44]))
	if typeLen < 16 || typeLen > len(b)-54 {
		return
	}
	w := b[54 : 54+typeLen]
	d.haveAudio = true
	d.stream = b[48] & 0x7F
	copy(d.waveFormat[:], w[:16])
	f, _ := frames.ParseWaveFormat(w)
	d.formatTag, d.channels, d.sampleRate, d.blockAlign, d.extra = f.Tag, f.Channels, f.Rate, f.Align, slices.Clone(f.Extra)
	d.byteRate = int(binary.LittleEndian.Uint32(w[8:12]))
	d.bitsPerSample = int(binary.LittleEndian.Uint16(w[14:16]))
	if d.formatTag == waveFormatWMALossless && len(d.extra) >= 18 {
		if depth := int(binary.LittleEndian.Uint16(d.extra)); depth == 16 || depth == 24 {
			d.losslessDepth = depth
		}
	}
}

var contentDescriptionFields = [5]string{"Title", "Author", "Copyright", "Description", "Rating"}

// readContentDescription: five fixed fields. Rating is suppressed by the name
// table but still walked (length needed for later fields).
func (d *doc) readContentDescription(b []byte, r *reading) {
	if len(b) < 10 {
		return
	}
	pos := 10
	for i, name := range contentDescriptionFields {
		n := int(binary.LittleEndian.Uint16(b[i*2 : i*2+2]))
		if n < 0 || pos+n > len(b) {
			return
		}
		text, cut := utf16String(b[pos : pos+n])
		key, _ := mapping.CanonicalASF(name)
		r.emit(key, text, name)
		r.cuts.note(key, cut)
		pos += n
	}
}

// readExtendedContentDescription: open-ended "WM/*" descriptors (cover art included).
func (d *doc) readExtendedContentDescription(b []byte, r *reading) {
	if len(b) < 2 {
		return
	}
	count := int(binary.LittleEndian.Uint16(b[0:2]))
	pos := 2
	for i := range count {
		if bits.CheckElementCap(i, r.maxElements, "ASF descriptors") != nil {
			r.warnings = core.Warn(r.warnings, core.WarnElementCap,
				"the Extended Content Description Object has more descriptors than the element limit allows; the rest are not read")
			return
		}
		if pos+2 > len(b) {
			return
		}
		nameLen := int(binary.LittleEndian.Uint16(b[pos : pos+2]))
		pos += 2
		if nameLen < 0 || pos+nameLen+4 > len(b) {
			return
		}
		name, nameCut := utf16String(b[pos : pos+nameLen])
		pos += nameLen
		valueType := binary.LittleEndian.Uint16(b[pos : pos+2])
		valueLen := int(binary.LittleEndian.Uint16(b[pos+2 : pos+4]))
		pos += 4
		if valueLen < 0 || pos+valueLen > len(b) {
			return
		}
		key, valueCut := d.descriptor(name, valueType, b[pos:pos+valueLen], r)
		r.cuts.note(key, nameCut, valueCut)
		pos += valueLen
	}
}

// readHeaderExtension walks nested Metadata / Metadata Library objects to the end of the object.
// GUID(16) + reserved(2) + data size(4) precede them; like the Header's child count, the data size
// is not read, as ffmpeg does not read it. A body too short for those 22 bytes is damage.
func (d *doc) readHeaderExtension(b []byte, r *reading) {
	if len(b) < 22 {
		r.extension.unread += len(b)
		return
	}
	for o := range r.walkObjects(&r.extension, b[22:]) {
		switch o.id {
		case guidMetadata, guidMetadataLibrary:
			d.readMetadataRecords(o.id, o.body, r)
		}
	}
}

// readMetadataRecords: per-stream descriptors of the Metadata or Metadata Library object id;
// scoping not modeled (file-level set).
func (d *doc) readMetadataRecords(id guid, b []byte, r *reading) {
	if len(b) < 2 {
		return
	}
	count := int(binary.LittleEndian.Uint16(b[0:2]))
	pos := 2
	for i := range count {
		if bits.CheckElementCap(i, r.maxElements, "ASF metadata records") != nil {
			r.warnings = core.Warn(r.warnings, core.WarnElementCap,
				"the "+objectName(id)+" Object has more records than the element limit allows; the rest are not read")
			return
		}
		if pos+12 > len(b) {
			return
		}
		nameLen := int(binary.LittleEndian.Uint16(b[pos+4 : pos+6]))
		valueType := binary.LittleEndian.Uint16(b[pos+6 : pos+8])
		valueLen := int(binary.LittleEndian.Uint32(b[pos+8 : pos+12]))
		pos += 12
		// Value bound only after nameLen fits (nameLen is uint16, never negative).
		if valueLen < 0 || nameLen > len(b)-pos || valueLen > len(b)-pos-nameLen {
			return
		}
		name, nameCut := utf16String(b[pos : pos+nameLen])
		pos += nameLen
		key, valueCut := d.descriptor(name, valueType, b[pos:pos+valueLen], r)
		r.cuts.note(key, nameCut, valueCut)
		pos += valueLen
	}
}

// descriptor: pictures into the picture set; else name mapping. Non-picture
// byte arrays omitted (no hex blob). It returns the key the descriptor reads as, "" for none, and
// whether its text was cut at a NUL ([utf16String]).
func (d *doc) descriptor(name string, valueType uint16, value []byte, r *reading) (key tag.Key, cut bool) {
	if isPictureName(name) {
		p, err := decodePicture(value)
		if err != nil {
			r.warnings = core.WarnNamed(r.warnings, core.WarnInvalidPicture, err.Error(), []string{name})
			return "", false
		}
		d.pictures = append(d.pictures, p)
		return "", false
	}
	if valueType == valBytes {
		return "", false
	}
	text, cut, ok := descriptorText(valueType, value)
	if !ok {
		return "", false
	}
	key, ok = mapping.CanonicalASF(name)
	if !ok {
		if mapping.ASFUnrepresentable(name) {
			r.invalidKeys = append(r.invalidKeys, name)
		}
		return "", cut
	}
	r.emit(key, text, name)
	return key, cut
}

// tracks builds the audio track list from stream and file properties.
func (d *doc) tracks() []core.AudioTrack {
	if !d.haveAudio {
		return nil
	}
	// WMA Lossless: codec extra depth wins over fixed field.
	depth := d.bitsPerSample
	if d.losslessDepth > 0 {
		depth = d.losslessDepth
	}
	t := core.AudioTrack{
		Codec:         codecName(d.formatTag),
		SampleRate:    d.sampleRate,
		Channels:      d.channels,
		BitsPerSample: depth,
		Duration:      d.duration,
	}
	// WAVEFORMATEX byte rate is the stream average (shared clamp).
	switch {
	case d.byteRate > 0:
		t.Bitrate = core.AverageBitrate(int64(d.byteRate), 1)
	case d.maxBitrate > 0:
		t.Bitrate = core.AverageBitrate(int64(d.maxBitrate)/8, 1)
	}
	// Derive sample count from duration; bound the float conversion.
	if d.samples > 0 {
		t.TotalSamples = d.samples
	} else if samples := t.Duration.Seconds() * float64(t.SampleRate); samples > 0 && samples < math.MaxInt64 {
		t.TotalSamples = uint64(samples)
	}
	return []core.AudioTrack{t}
}

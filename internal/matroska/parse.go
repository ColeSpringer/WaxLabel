package matroska

import (
	"context"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/colespringer/waxlabel/internal/bits"
	"github.com/colespringer/waxlabel/internal/core"
	"github.com/colespringer/waxlabel/internal/frames"
	"github.com/colespringer/waxlabel/internal/mapping"
	"github.com/colespringer/waxlabel/internal/mpeg4audio"
	"github.com/colespringer/waxlabel/internal/vorbis"
	"github.com/colespringer/waxlabel/tag"
	"github.com/colespringer/waxlabel/waxerr"
)

// parse reads a Matroska/WebM file into a neutral Media: the scoped tag tree from
// Segment.Tags, the segment title from Segment.Info, cover art from
// Segment.Attachments, the audio geometry from Segment.Tracks, and each track's length from
// the blocks of the Clusters ([lengthWalk]).
func parse(ctx context.Context, src core.ReaderAtSized, opts core.ParseOptions) (*core.Media, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	size := src.Size()
	limit := opts.Limits.MaxAllocBytes
	// Element headers are read in windows of at most min(size, maxHeadLen) bytes, the first at offset
	// 0, so a limit that cannot hold that window refuses the file here.
	if err := bits.CheckAlloc(min(size, maxHeadLen), limit); err != nil {
		return nil, err
	}
	// The depth guard also carries the per-parse breadth budget: eachChild counts every
	// metadata element against MaxElements, so a flat run of empty EBML elements cannot
	// amplify into descriptors and OOM. Clusters, walked by walkSegment, and their blocks are
	// exempt, as are the Cues, which only a write walks; see eachChild and TestMatroska*Clusters.
	depth := bits.NewDepth(opts.Limits.MaxDepth).WithElementCap(opts.Limits.MaxElements, "Matroska metadata elements")

	d := &doc{}
	var pics []core.Picture
	var segStart, segEnd int64 = -1, -1
	wb := &writeBase{size: size}

	// Top level: the EBML header (for DocType) then the Segment.
	err := eachChild(src, 0, size, depth, limit, func(el element) error {
		var err error
		switch el.id {
		case idEBML:
			d.docType, err = readDocType(src, el, depth, limit)
		case idSegment:
			if segStart < 0 {
				segStart, segEnd = el.dataStart, el.dataEnd
				idn := int64(len(idBytes(el.id)))
				wb.segStart = el.start
				wb.segSizeOff = el.start + idn
				wb.segSizeLen = el.dataStart - (el.start + idn)
				wb.segUnknown = el.unknown
				wb.segDataStart = el.dataStart
				wb.segDataEnd = el.dataEnd
				wb.segClamped, wb.segDeclared = el.clamped, el.declared
			}
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	if segStart < 0 {
		return nil, fmt.Errorf("%w: no Matroska Segment", waxerr.ErrInvalidData)
	}

	var audioStart int64 = -1
	var audioEnd, durationNs int64
	var scale uint64 = 1000000 // no Info: the spec's default
	lengths := newLengthWalk(src, limit, opts.Unmeasured)
	var chapters []core.Chapter
	var tagsSeen bool // capture the Tags CRC framing from the first master only (later masters merge)
	var last element
	var junk, tailJunk int64 // bytes that are no element; those of them that end the Segment
	stop, err := walkSegment(src, segStart, segEnd, depth, limit, wb.segClamped || wb.segUnknown, func(el element) error {
		if el.id == 0 {
			wb.children = append(wb.children, l1elem{start: el.start, dataStart: el.start, dataEnd: el.dataEnd})
			junk += el.dataLen()
			if el.dataEnd == segEnd {
				tailJunk = el.dataLen()
			}
			return depth.Count()
		}
		last = el
		if el.id == idCluster {
			// Coalesce a contiguous run of Clusters into one descriptor.
			if n := len(wb.children); n > 0 && wb.children[n-1].id == idCluster {
				wb.children[n-1].dataEnd = el.dataEnd
			} else {
				wb.children = append(wb.children, l1elem{id: el.id, start: el.start, dataStart: el.dataStart, dataEnd: el.dataEnd})
			}
			if audioStart < 0 {
				audioStart = el.start
			}
			if el.dataEnd > audioEnd {
				audioEnd = el.dataEnd
			}
			return lengths.cluster(ctx, el)
		}
		// Charge every non-cluster level-1 child against the element budget.
		if err := depth.Count(); err != nil {
			return err
		}
		wb.children = append(wb.children, l1elem{id: el.id, start: el.start, dataStart: el.dataStart, dataEnd: el.dataEnd})
		var err error
		switch el.id {
		case idCRC32:
			// A CRC-32 directly under the Segment covers the whole segment body, so any edit
			// leaves it stale.
			var raw []byte
			if raw, err = captureRaw(src, el, limit); len(raw) > 0 {
				raw[0] = idVoid
				wb.segVoidFromCRC = raw
			}
		case idSeekHead:
			wb.seek, err = captureSeekHead(src, el, depth, limit)
		case idCues:
			// Only a write reads them, and unmeasured media is not written: they are no failed capture.
			if wb.cues = new(cuesIndex); !opts.Unmeasured {
				wb.cues, err = captureCues(src, el, opts.Limits.MaxDepth, limit)
			}
		case idInfo:
			if wb.info, err = captureInfo(src, el, depth, limit); err == nil {
				durationNs, scale, err = parseInfo(src, el, depth, limit, d)
			}
		case idTracks:
			if err = parseTracks(src, el, depth, limit, d, lengths); err == nil {
				err = lengths.tracksRead(ctx, clusterRuns(wb.children), depth)
			}
		case idTags:
			// The layout keeps the first Tags master and absorbs the rest, so capture the CRC
			// flag from the first only. Every master is still parsed so its groups merge.
			if !tagsSeen {
				if wb.tagsCRC, err = firstChildIsCRC(src, el, limit); err != nil {
					return err
				}
				tagsSeen = true
			}
			return parseTags(src, el, depth, limit, d)
		case idAttachments:
			// Keep the first Attachments master's framing (the one the layout preserves);
			// still parse every master so later files merge.
			if wb.attach == nil {
				hasCRC, err := firstChildIsCRC(src, el, limit)
				if err != nil {
					return err
				}
				wb.attach = &attachBlock{start: el.start, end: el.dataEnd, hasCRC: hasCRC}
			}
			ps, err := parseAttachments(src, el, depth, limit, d)
			if err != nil {
				return err
			}
			pics = append(pics, ps...)
		case idChapters:
			if d.chapters != nil {
				d.dupChapters++ // at most one Chapters element is valid: the first is the one read
				return nil
			}
			chs, err := parseChapters(src, el, depth, limit, d)
			if err != nil {
				return err
			}
			chapters = chs
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	if stop < segEnd {
		wb.unreadFrom = stop
	}
	if declaredEnd := segStart + int64(wb.segDeclared); wb.segClamped && last.clamped {
		wb.lastShort = min(last.dataStart+int64(last.declared), declaredEnd) - segEnd
	}
	wb.clusterStart = audioStart
	if wb.clusterStart < 0 {
		wb.clusterStart = wb.segDataEnd
	}
	d.wb = wb
	d.markOffAudio() // once the Tracks are read, wherever they stand

	if err := lengths.finish(d.tracks, durationNs, scale, wb.segClamped, d.sawNonAudio || len(d.tracks) > 1); err != nil {
		return nil, err
	}

	// Matroska carries no average-bitrate element. Skip multi-track or video-bearing
	// files, where the cluster bytes are shared across streams and would inflate an audio
	// figure.
	if !d.sawNonAudio && len(d.tracks) == 1 && audioStart >= 0 && audioEnd > audioStart {
		t := &d.tracks[0]
		t.Bitrate = core.AverageBitrate(audioEnd-audioStart, t.Duration.Seconds())
	}

	media := &core.Media{Format: core.FormatMatroska, Native: d}
	families, warnings := project(d, media)
	media.Pictures = pics
	media.Chapters = chapters
	media.Families = families
	media.Warnings = warnings
	media.Warnings = append(media.Warnings, invalidKeyWarnings(d)...)
	media.Warnings = append(media.Warnings, invalidTextWarnings(media.Substituted)...)
	media.Warnings = d.tagsDamage.warn(media.Warnings, "Tags")
	media.Warnings = d.chapDamage.warn(media.Warnings, "Chapters")
	media.Warnings = d.attachDamage.warn(media.Warnings, "Attachments")
	media.Warnings = d.infoDamage.warn(media.Warnings, "Info")
	media.Warnings = append(media.Warnings, cutWarnings(d)...)
	if d.dupChapters > 0 {
		media.Warnings = core.Warn(media.Warnings, core.WarnDuplicateTagBlock,
			"more than one Chapters element; the first is read and a chapter edit drops the rest")
	}
	if wb.segClamped {
		media.Warnings = core.Warn(media.Warnings, core.WarnTruncatedAudio, fmt.Sprintf(
			"the Segment declares %d more byte(s) than the file holds; file may be truncated", segStart+int64(wb.segDeclared)-segEnd))
		junk -= tailJunk // the head of an element the file ends in
	} else {
		media.Warnings = lengths.truncated(media.Warnings)
	}
	media.Warnings = core.WarnTrailing(media.Warnings, junk, "inside the Segment", "are no element")
	if wb.unreadFrom > 0 {
		media.Warnings = core.Warn(media.Warnings, core.WarnTrailingBytes, fmt.Sprintf(
			"more than %d bytes inside the Segment are no element: the read stops at offset %d, what follows is not read, and writing is refused",
			core.ResyncWindow, wb.unreadFrom))
	}
	media.Properties = core.Properties{Container: containerName(d.docType), Tracks: d.tracks}
	if audioStart >= 0 && audioEnd > audioStart {
		media.AudioStart = audioStart
		media.AudioEnd = audioEnd
		// Essence digests hash only Cluster byte runs. Non-cluster level-1 elements between
		// clusters are excluded so tag-only edits there do not change the audio digest.
		// AudioStart and AudioEnd remain for the save-back fingerprint.
		media.AudioRanges = clusterRuns(wb.children)
	}
	if err := core.SetIdentity(src, media); err != nil {
		return nil, err
	}
	return media, nil
}

// readDocType returns the EBML header's DocType ("matroska" or "webm"), or "" on a
// read error that is not fatal ([bits.Fatal]): it is only an informational container label.
func readDocType(src core.ReaderAtSized, ebml element, depth *bits.Depth, limit int64) (string, error) {
	var dt string
	err := eachChild(src, ebml.dataStart, ebml.dataEnd, depth, limit, func(c element) error {
		var err error
		if c.id == idDocType {
			dt, err = readLabel(src, c, limit)
		}
		return err
	})
	if err := bits.Fatal(err); err != nil {
		return "", err
	}
	return dt, nil
}

// parseInfo reads the timestamp scale, duration, and segment title. It returns
// the duration in nanoseconds (Duration is in TimestampScale units) and the scale. What of the Info
// is no whole element counts toward its damage: a title edit renders it again.
func parseInfo(src core.ReaderAtSized, info element, depth *bits.Depth, limit int64, d *doc) (int64, uint64, error) {
	var scale uint64 = 1000000 // spec default: 1 ms
	var duration float64
	stop, err := eachChildReport(src, info.dataStart, info.dataEnd, depth, limit, func(el element) error {
		if el.overruns() {
			d.infoDamage.unread += el.dataEnd - el.start
			return nil
		}
		switch el.id {
		case idTimestampScl:
			v, err := readUint(src, el, limit)
			if err != nil {
				return err
			}
			if v > 0 {
				scale = v
			}
		case idDuration:
			f, ok, err := readFloat(src, el, limit)
			if err != nil {
				return err
			}
			if ok {
				duration = f
			}
		case idSegTitle:
			title, cut, err := readString(src, el, limit)
			if err != nil {
				return err
			}
			d.segTitle, d.cuts.title = title, cut
			d.hasSegTitle = true // record presence so a "" title round-trips distinct from none
		}
		return nil
	})
	if err != nil {
		return 0, scale, err
	}
	d.infoDamage.unread += info.dataEnd - stop
	// Check NaN explicitly: comparisons against NaN are all false, and converting an
	// out-of-range or NaN float to int64 is implementation-defined in Go.
	ns := duration * float64(scale)
	if math.IsNaN(ns) || ns <= 0 || ns >= float64(1<<62) {
		return 0, scale, nil
	}
	return int64(ns), scale, nil
}

// parseTracks reads each TrackEntry, keeping the audio tracks, and hands each to the length walk.
// Only a fatal error ([bits.Fatal]) fails the parse.
func parseTracks(src core.ReaderAtSized, tracks element, depth *bits.Depth, limit int64, d *doc, lengths *lengthWalk) error {
	err := eachChild(src, tracks.dataStart, tracks.dataEnd, depth, limit, func(el element) error {
		if el.id == idTrackEntry {
			return parseTrackEntry(src, el, depth, limit, d, lengths)
		}
		return nil
	})
	return bits.Fatal(err)
}

// parseTrackEntry reads one track; non-audio tracks (video, subtitles) are
// skipped for the properties view. The first audio track also supplies the
// essence-digest config. Only a fatal error ([bits.Fatal]) fails the parse.
func parseTrackEntry(src core.ReaderAtSized, entry element, depth *bits.Depth, limit int64, d *doc, lengths *lengthWalk) error {
	var tt, uid, number, delay, perFrame uint64
	var codecID string
	var outputRate int
	var private element
	var t core.AudioTrack
	var stated audioFields
	var enc encodings
	err := eachChild(src, entry.dataStart, entry.dataEnd, depth, limit, func(el element) error {
		var err error
		switch el.id {
		case idTrackType:
			tt, err = readUint(src, el, limit)
		case idTrackUID:
			uid, err = readUint(src, el, limit)
		case idCodecID:
			codecID, err = readLabel(src, el, limit) // technical/display string
		case idTrackNumber:
			number, err = readUint(src, el, limit)
			t.Index = intVal(number)
		case idCodecDelay:
			delay, err = readUint(src, el, limit)
		case idDefaultDuration:
			perFrame, err = readUint(src, el, limit)
		case idContentEncs:
			enc, err = parseEncodings(src, el, depth, limit)
		case idAudio:
			// Only overwrite when this Audio child declared one, so a malformed second,
			// empty Audio child does not erase the first.
			var r int
			if r, err = parseAudio(src, el, depth, limit, &t, &stated); r > 0 {
				outputRate = r
			}
		case idCodecPrivate:
			private = el // read below, and only for the codec whose config this parser decodes
		}
		return err
	})
	if err := bits.Fatal(err); err != nil {
		return err
	}
	if uid != 0 {
		if d.trackAudio == nil {
			d.trackAudio = map[uint64]bool{}
		}
		d.trackAudio[uid] = tt == trackTypeAudio
	}
	if tt != trackTypeAudio {
		d.sawNonAudio = true
		return nil
	}
	t.Codec = codecName(codecID)
	// The digest salt is what the Audio element states, so copy it before the output rate or a
	// FLAC STREAMINFO replaces it.
	if len(d.tracks) == 0 {
		d.codecID = codecID
		d.sampleRate = t.SampleRate
		d.channels = t.Channels
		d.bitDepth = t.BitsPerSample
	}
	// OutputSamplingFrequency is what a player produces; SamplingFrequency is the core
	// coder's, half of it for an SBR stream.
	coreRate := t.SampleRate
	if outputRate > 0 {
		t.SampleRate = outputRate
	}
	var head []byte // the CodecPrivate's first bytes, where the length walk reads them
	switch codecID {
	case "A_FLAC":
		b, err := readBytesPrefix(src, private, flacPrivateLen, limit)
		if err := bits.Fatal(err); err != nil {
			return err
		}
		applyFLACCodecPrivate(&t, b)
	case "A_OPUS":
		b, err := readBytesPrefix(src, private, 12, limit) // OpusHead up to its pre-skip
		if err := bits.Fatal(err); err != nil {
			return err
		}
		head = b
	case "A_VORBIS":
		// The mode table closes the setup header, the last of the three the CodecPrivate holds.
		if n := private.dataLen(); n <= maxVorbisPrivate && n <= limit {
			b, err := readBytesPrefix(src, private, n, limit)
			if err := bits.Fatal(err); err != nil {
				return err
			}
			head = b
		}
	case "A_ALAC":
		b, err := readBytesPrefix(src, private, alacPrivateLen, limit)
		if err := bits.Fatal(err); err != nil {
			return err
		}
		head = b
	case "A_MS/ACM":
		b, err := readBytesPrefix(src, private, maxWaveFormat, limit)
		if err := bits.Fatal(err); err != nil {
			return err
		}
		if f, ok := frames.ParseWaveFormat(b); ok {
			t.Codec = core.WaveFormatCodec(f.Tag)
		}
		head = b
	}
	// An element a muxer leaves out holds the format's default.
	if !stated.rate && t.SampleRate == 0 {
		t.SampleRate = 8000
	}
	if !stated.channels && t.Channels == 0 {
		t.Channels = 1
	}
	var asc *mpeg4audio.Config
	if strings.HasPrefix(codecID, "A_AAC") {
		b, err := readBytesPrefix(src, private, maxAudioSpecificConfig, limit)
		if err := bits.Fatal(err); err != nil {
			return err
		}
		asc = applyAACCodecPrivate(&t, codecID, b, outputRate > 0)
	}
	lengths.addTrack(t, number, codecID, head, asc, coreRate, int64(min(delay, maxTicks)), int64(min(perFrame, maxTicks)), enc)
	d.tracks = append(d.tracks, t)
	return nil
}

// maxVorbisPrivate bounds the Vorbis CodecPrivate read for its setup header's mode table; libvorbis
// writes a few KiB.
const maxVorbisPrivate = 1 << 20

// flacPrivateLen is the head of a FLAC CodecPrivate: the "fLaC" marker, a metadata block header
// and the STREAMINFO block that comes first.
const flacPrivateLen = 4 + 4 + vorbis.StreamInfoLen

// alacPrivateLen is an ALAC CodecPrivate's config, which its channel layout may follow.
const alacPrivateLen = 24

// maxWaveFormat bounds the WAVEFORMATEX read of a CodecPrivate: WMA Voice's, the longest a count reads,
// takes 86 bytes in a WAVEFORMATEXTENSIBLE.
const maxWaveFormat = 256

// applyFLACCodecPrivate takes a FLAC track's geometry from the STREAMINFO its CodecPrivate holds,
// over what the Audio element states: a decoder plays the stream's own, not the muxer's copy. The
// STREAMINFO stands alone in 34 bytes, or follows four bytes and a block header naming it, the four
// unchecked for the "fLaC" marker as ffmpeg's demuxer leaves them; 34 bytes that open with the
// marker are the second form cut short.
func applyFLACCodecPrivate(t *core.AudioTrack, private []byte) {
	var body []byte
	switch {
	case len(private) == vorbis.StreamInfoLen && string(private[:4]) != "fLaC":
		body = private
	case len(private) >= flacPrivateLen && private[4]&0x7F == vorbis.BlockStreamInfo:
		body = private[8:flacPrivateLen]
	default:
		return
	}
	si, err := vorbis.ParseStreamInfo(body)
	if err != nil {
		return
	}
	t.SampleRate = si.SampleRate
	t.Channels = si.Channels
	t.BitsPerSample = si.BitsPerSample
	t.MinBlockSize = si.MinBlockSize
	t.MaxBlockSize = si.MaxBlockSize
	t.MD5 = si.MD5
}

// applyAACCodecPrivate names an AAC track's profile and takes the played rate and channels from
// the AudioSpecificConfig the CodecPrivate holds where it declares or denies SBR; where it is
// silent, the Audio element's stand until the frames say otherwise
// ([mpeg4audio.Implicit.Apply]). It returns that config, nil where none parses.
func applyAACCodecPrivate(t *core.AudioTrack, codecID string, private []byte, haveOutputRate bool) *mpeg4audio.Config {
	fromID := aacCodecIDProfile(codecID)
	asc, ok := mpeg4audio.ParseConfig(private)
	if !ok {
		t.Codec = fromID
		return nil
	}
	switch {
	case asc.SBRSignalled || asc.SBR:
		// The config addressed SBR, so it outranks a CodecID suffix the muxer may have left
		// stale.
		t.Codec = asc.ProfileName()
	case fromID != "AAC":
		// The config said nothing about SBR, so the suffix stands. Letting the config win
		// would turn A_AAC/MPEG4/LC/SBR into "AAC LC", while the same file with no
		// CodecPrivate reads HE-AAC.
		t.Codec = fromID
	default:
		t.Codec = asc.ProfileName()
	}
	if asc.SBRSignalled && !asc.SBR && asc.SampleRate > 0 {
		// A decoder plays a config that denies SBR at its core rate, whatever output rate the
		// container states: mkvmerge states twice it for an ffmpeg LC track at 22.05 kHz.
		t.SampleRate = asc.SampleRate
		return &asc
	}
	if !asc.SBR {
		return &asc
	}
	// A config that declares SBR is what a decoder plays, as MP4 reads it: mkvmerge states twice
	// the rate of a downsampled stream, and no channel count for parametric stereo.
	if r := asc.OutputSampleRate(); r > 0 && (asc.ExtensionRate > 0 || !haveOutputRate) {
		t.SampleRate = r
	}
	if ch := asc.OutputChannels(); ch > 0 && t.Channels == asc.Channels {
		t.Channels = ch
	}
	return &asc
}

// aacCodecIDProfile names an AAC profile from the CodecID suffix: A_AAC/MPEG4/LC/SBR and
// its MPEG2 sibling spell the object type where no CodecPrivate does.
func aacCodecIDProfile(codecID string) string {
	if strings.HasSuffix(codecID, "/SBR") {
		return "HE-AAC"
	}
	switch {
	case strings.HasSuffix(codecID, "/MAIN"):
		return "AAC Main"
	case strings.HasSuffix(codecID, "/LC"):
		return "AAC LC"
	case strings.HasSuffix(codecID, "/SSR"):
		return "AAC SSR"
	case strings.HasSuffix(codecID, "/LTP"):
		return "AAC LTP"
	}
	return "AAC"
}

// audioFields notes which of a track's sampling frequency and channel count an Audio element
// states, usable or not.
type audioFields struct{ rate, channels bool }

// parseAudio reads the Audio sub-element's sampling frequency, channel count, and bit
// depth onto t, returning OutputSamplingFrequency separately (0 when absent or
// unusable). Only a fatal error ([bits.Fatal]) fails the parse.
func parseAudio(src core.ReaderAtSized, audio element, depth *bits.Depth, limit int64, t *core.AudioTrack, stated *audioFields) (int, error) {
	// Guard NaN/Inf and absurd magnitudes: int(NaN)/int(+Inf) is implementation-defined,
	// and a wild rate poisons the essence config.
	rate := func(el element) (int, bool, error) {
		f, ok, err := readFloat(src, el, limit)
		if err != nil || !ok || !(f > 0) || f >= math.MaxInt32 {
			return 0, false, err
		}
		return int(f), true, nil
	}
	outputRate := 0
	err := eachChild(src, audio.dataStart, audio.dataEnd, depth, limit, func(el element) error {
		switch el.id {
		case idSampFreq:
			stated.rate = true
			r, ok, err := rate(el)
			if err != nil {
				return err
			}
			if ok {
				t.SampleRate = r
			}
		case idOutSampFreq:
			r, ok, err := rate(el)
			if err != nil {
				return err
			}
			if ok {
				outputRate = r
			}
		case idChannels:
			stated.channels = true
			v, err := readUint(src, el, limit)
			t.Channels = intVal(v)
			return err
		case idBitDepth:
			v, err := readUint(src, el, limit)
			t.BitsPerSample = intVal(v)
			return err
		}
		return nil
	})
	if err := bits.Fatal(err); err != nil {
		return 0, err
	}
	return outputRate, nil
}

// damage is what of a Tags, Chapters or Attachments element could not be read as elements. An
// element that overruns its parent, or holds bytes no header parses from, is not one a rewrite
// can place ahead of anything: a reader takes what follows for its own, or stops at it.
type damage struct {
	unread  int64 // bytes no element accounts for; a rewrite of the element drops them
	resized bool  // a child read to the end of its parent, short of the size it declares
}

// add counts a child's unread bytes and whether it was read short of its size.
func (dm *damage) add(unread int64, child element) {
	dm.unread += unread
	dm.resized = dm.resized || child.overruns()
}

// warn appends the read warning for the damage in the element called name.
func (dm damage) warn(ws []core.Warning, name string) []core.Warning {
	switch {
	case dm.unread > 0:
		return core.Warn(ws, core.WarnMalformedTagEntry, fmt.Sprintf(
			"%d byte(s) of the %s element could not be read as elements; a rewrite of the element drops them", dm.unread, name))
	case dm.resized:
		return core.Warn(ws, core.WarnMalformedTagEntry,
			"an element of the "+name+" element runs past its parent; a rewrite of the element gives it its size")
	}
	return ws
}

// warnDropped appends the write warning for a rewrite of the element called name.
func (dm damage) warnDropped(ws []core.Warning, name string) []core.Warning {
	if dm.unread == 0 {
		return ws
	}
	return core.Warn(ws, core.WarnMalformedTagEntryDropped, fmt.Sprintf(
		"the %d byte(s) of the %s element that could not be read are not carried into the rewritten element", dm.unread, name))
}

// parseTags reads every Tag (target group) into the native doc.
func parseTags(src core.ReaderAtSized, tags element, depth *bits.Depth, limit int64, d *doc) error {
	stop, err := eachChildReport(src, tags.dataStart, tags.dataEnd, depth, limit, func(el element) error {
		if el.id != idTag {
			if el.overruns() {
				d.tagsDamage.unread += el.dataEnd - el.start
			}
			return nil
		}
		g, unread, ok, err := parseTag(src, el, depth, limit)
		if err != nil {
			return err
		}
		d.tagsDamage.add(unread, el)
		if ok {
			d.groups = append(d.groups, g)
		}
		return nil
	})
	d.tagsDamage.unread += tags.dataEnd - stop
	return err
}

// parseTag reads one Tag: its Targets scope and its SimpleTags. unread counts the bytes of it
// that are no whole element, a SimpleTag holding such bytes among them. ok is false for a Tag
// whose Targets is one of them, or may be among them for none was seen, which leaves its scope
// unknown: nothing of it is read.
func parseTag(src core.ReaderAtSized, tagEl element, depth *bits.Depth, limit int64) (g tagGroup, unread int64, ok bool, err error) {
	if g.raw, err = captureRaw(src, tagEl, limit); err != nil {
		return g, 0, false, err
	}
	scoped, targeted := true, false
	stop, err := eachChildReport(src, tagEl.dataStart, tagEl.dataEnd, depth, limit, func(el element) error {
		if el.overruns() {
			scoped = scoped && el.id != idTargets
			unread += el.dataEnd - el.start
			return nil
		}
		var err error
		switch el.id {
		case idCRC32:
			g.hasCRC = true
		case idTargets:
			targeted = true
			if g.targetsRaw, err = captureRaw(src, el, limit); err == nil {
				var whole bool
				whole, err = parseTargets(src, el, depth, limit, &g)
				scoped = scoped && whole
			}
		case idSimpleTag:
			st, whole, err := parseSimpleTag(src, el, depth, limit)
			if err != nil {
				return err
			}
			if !whole {
				unread += el.dataEnd - el.start
				return nil
			}
			// Capture raw only for the top-level SimpleTag: its bytes span the whole nested
			// subtree, and the write path reads no nested tag's raw.
			if st.raw, err = captureRaw(src, el, limit); err != nil {
				return err
			}
			g.tags = append(g.tags, st)
		}
		return err
	})
	if err != nil {
		return g, 0, false, err
	}
	unread += tagEl.dataEnd - stop
	if !scoped || unread > 0 && !targeted {
		return tagGroup{}, tagEl.dataEnd - tagEl.start, false, nil
	}
	if g.malformed = tagEl.overruns() || unread > 0; g.malformed {
		g.raw = nil
	}
	for _, st := range g.tags {
		g.streamID = g.streamID || strings.EqualFold(st.name, "_STATISTICS_TAGS") && slices.Contains(strings.Fields(st.value), "SOURCE_ID")
	}
	g.scope = resolveScope(g)
	return g, unread, true, nil
}

// parseTargets reads a Targets element: the logical level (TargetTypeValue /
// TargetType) and whether the tag is narrowed to a track, edition, chapter, or attachment by a
// UID that is not 0. whole is false
// when part of it is no element or was not reached. Only a fatal error ([bits.Fatal]) fails the
// parse.
func parseTargets(src core.ReaderAtSized, targets element, depth *bits.Depth, limit int64, g *tagGroup) (whole bool, err error) {
	whole = true
	stop, err := eachChildReport(src, targets.dataStart, targets.dataEnd, depth, limit, func(el element) error {
		if el.overruns() {
			whole = false
			return nil
		}
		var err error
		switch el.id {
		case idTgtTypeVal:
			g.targetTypeValue, err = readUint(src, el, limit)
		case idTgtType:
			g.targetType, err = readLabel(src, el, limit) // scope keyword; numeric value is primary
		case idTagTrackUID, idTagEditUID, idTagChapUID, idTagAttachUID:
			// A UID of 0 names every track, edition, chapter or attachment: it narrows nothing.
			var uid uint64
			uid, err = readUint(src, el, limit)
			switch el.id {
			case idTagTrackUID:
				g.trackUID = g.trackUID || uid != 0
				g.trackUIDs = append(g.trackUIDs, uid)
			case idTagEditUID:
				g.editionUID = g.editionUID || uid != 0
			case idTagChapUID:
				g.chapterUID = g.chapterUID || uid != 0
			case idTagAttachUID:
				g.attachUID = g.attachUID || uid != 0
			}
		}
		return err
	})
	if err != nil {
		return false, bits.Fatal(err)
	}
	return whole && stop == targets.dataEnd, nil
}

// parseSimpleTag reads a SimpleTag (name/value/language) and recurses into any
// nested sub-tags. The walk's depth guard bounds the recursion. whole is false when part of it,
// at any depth, is no element.
func parseSimpleTag(src core.ReaderAtSized, st element, depth *bits.Depth, limit int64) (s simpleTag, whole bool, err error) {
	// raw stays nil here; parseTag sets it on the top-level tag only.
	whole = true
	stop, err := eachChildReport(src, st.dataStart, st.dataEnd, depth, limit, func(el element) error {
		if el.overruns() {
			whole = false
			return nil
		}
		switch el.id {
		case idTagName:
			name, cut, err := readString(src, el, limit)
			if err != nil {
				return err
			}
			s.name = name
			s.cut += btoi(cut)
		case idTagString:
			value, cut, err := readString(src, el, limit)
			if err != nil {
				return err
			}
			s.value = value
			s.cut += btoi(cut)
			s.hasValue = true // an empty TagString is a present empty value, distinct from none
		case idTagLang:
			lang, err := readLabel(src, el, limit) // informational
			if err != nil {
				return err
			}
			s.lang = lang
		case idTagLangBCP47:
			lang, err := readLabel(src, el, limit)
			if err != nil {
				return err
			}
			s.langBCP47 = lang
		case idTagDefault:
			v, err := readUint(src, el, limit)
			if err != nil {
				return err
			}
			s.nonDefault = v == 0 && el.dataLen() > 0 // an empty element holds the default, 1
		case idTagBinary:
			s.binary = int(min(el.dataLen(), maxElement))
		case idSimpleTag:
			sub, subWhole, err := parseSimpleTag(src, el, depth, limit)
			if err != nil {
				return err
			}
			whole = whole && subWhole
			s.sub = append(s.sub, sub)
		}
		return nil
	})
	return s, whole && stop == st.dataEnd, err
}

// parseAttachments reads each AttachedFile into the native doc and returns the
// pictures decoded from image attachments (cover art). An AttachedFile that overruns the element
// or holds bytes that are no element is not read.
func parseAttachments(src core.ReaderAtSized, att element, depth *bits.Depth, limit int64, d *doc) ([]core.Picture, error) {
	var pics []core.Picture
	stop, err := eachChildReport(src, att.dataStart, att.dataEnd, depth, limit, func(el element) error {
		if el.overruns() {
			d.attachDamage.unread += el.dataEnd - el.start
			return nil
		}
		if el.id != idAttached {
			return nil
		}
		a, pic, whole, err := parseAttached(src, el, depth, limit)
		if err != nil {
			return err
		}
		if !whole {
			d.attachDamage.unread += el.dataEnd - el.start
			return nil
		}
		if pic != nil {
			a.pic = d.pictures
			d.pictures++
			pics = append(pics, *pic)
		}
		d.attachments = append(d.attachments, a)
		return nil
	})
	d.attachDamage.unread += att.dataEnd - stop
	return pics, err
}

// parseAttached reads one AttachedFile, returning its summary and, when it is an image,
// a decoded Picture. whole is false, and nothing is returned, when part of it is no element.
func parseAttached(src core.ReaderAtSized, af element, depth *bits.Depth, limit int64) (a attachment, pic *core.Picture, whole bool, err error) {
	var dataEl element
	var haveData bool
	whole = true
	stop, err := eachChildReport(src, af.dataStart, af.dataEnd, depth, limit, func(el element) error {
		if el.overruns() {
			whole = false
			return nil
		}
		var err error
		var cut bool
		switch el.id {
		case idFileName:
			a.name, cut, err = readString(src, el, limit)
		case idFileMime:
			a.mime, cut, err = readString(src, el, limit)
		case idFileDesc:
			a.description, cut, err = readString(src, el, limit)
		case idFileData:
			dataEl, haveData = el, true
			a.size = int(min(el.dataLen(), maxElement))
		}
		a.cut += btoi(cut)
		return err
	})
	if err != nil {
		return attachment{}, nil, false, err
	}
	if !whole || stop != af.dataEnd {
		return attachment{}, nil, false, nil
	}
	if a.raw, err = captureRaw(src, af, limit); err != nil {
		return attachment{}, nil, false, err
	}
	// A cover is an image MIME, or a --force octet-stream stored under the cover-art
	// file name. The latter reprojects as an Unrecognized() picture (removable, rebuilt
	// on write) rather than accumulating a new cover_<n> attachment on every re-add.
	if !isCoverAttachment(a.mime, a.name) || !haveData {
		return a, nil, true, nil
	}
	data, err := readBytes(src, dataEl, limit)
	if err != nil {
		return attachment{}, nil, false, err
	}
	a.image = true
	p := core.Picture{
		Type: pictureType(a.name),
		MIME: a.mime,
		// Sanitize the description like the tag-value read path, so a transfer that re-adds
		// this cover passes the write-time UTF-8 check. The native attachment keeps the
		// raw description.
		Description: core.SanitizeUTF8(a.description),
		Data:        data,
	}
	// Recognizable bytes win over the declared MIME, as in the ID3/MP4 read paths, so a
	// mislabeled cover reads as its true type; an image type nothing here can verify stands.
	core.SniffStored(&p)
	return a, &p, true, nil
}

// resolveScope maps a tag group's targets to a canonical scope. Where a Targets names more than
// one kind of UID an attachment comes ahead of a chapter, as in ffmpeg, then an edition.
func resolveScope(g tagGroup) core.Scope {
	switch {
	case g.attachUID:
		return core.ScopeAttachment
	case g.chapterUID:
		return core.ScopeChapter
	case g.editionUID:
		return core.ScopeEdition
	}
	switch ttv := g.level(); {
	case ttv >= 60:
		return core.ScopeEdition
	case ttv >= 40:
		if g.trackUID {
			return core.ScopeTrack
		}
		return core.ScopeAlbum
	default:
		return core.ScopeTrack
	}
}

// fileLevel reports whether the group's tags are the file's own: not those of one attachment,
// chapter or edition, nor of tracks that hold no audio. Only a file-level group reaches the
// canonical tags and is touched by an edit of them; the rest are listed in the family view and
// carried as they are.
func (g tagGroup) fileLevel() bool {
	return !g.attachUID && !g.chapterUID && !g.editionUID && !g.offAudio
}

// markOffAudio flags the groups whose every TagTrackUID names a track of the file that is not
// audio. A UID of 0 names every track, and one no track carries is left read as before.
func (d *doc) markOffAudio() {
	for i := range d.groups {
		g := &d.groups[i]
		g.offAudio = len(g.trackUIDs) > 0 && !slices.ContainsFunc(g.trackUIDs, func(uid uint64) bool {
			audio, known := d.trackAudio[uid]
			return audio || !known
		})
	}
}

// titleLevels reports where the file-level TITLE SimpleTags that keep admits stand: at album
// level (upper) and at level 40 or under (lower).
func titleLevels(groups []tagGroup, keep func(gi, ti int) bool) (upper, lower bool) {
	for gi, g := range groups {
		if !g.fileLevel() {
			continue
		}
		for ti, st := range g.tags {
			if st.titled() && keep(gi, ti) {
				upper, lower = upper || g.albumTier(), lower || g.lowerLevel()
			}
		}
	}
	return upper, lower
}

// titleConvention reports whether a file is tagged by level, as the Matroska tagging guide has
// it: a file-level TITLE at album level beside one at level 40 or under. The album-level TITLE
// and ARTIST of such a file are the album's title and artist ([mapping.MatroskaLevelKey]). In
// any other file they are the file's own, as ffmpeg writes them. An Info.Title is no sign of
// levels: writers put a title there whatever their Tags mean. Nor is a TITLE above album level
// (a collection's), which is no album title.
func titleConvention(groups []tagGroup) bool {
	upper, lower := titleLevels(groups, func(int, int) bool { return true })
	return upper && lower
}

// albumTier reports the group whose TITLE and ARTIST are the album's in a file tagged by level:
// one at album scope and album level. lowerLevel reports one at level 40 or under.
func (g tagGroup) albumTier() bool {
	return g.scope == core.ScopeAlbum && mapping.MatroskaAlbumLevel(int(min(g.level(), 100)))
}
func (g tagGroup) lowerLevel() bool { return g.level() <= 40 }

// titled reports a SimpleTag named as a title that holds a value.
func (st simpleTag) titled() bool {
	k, ok := mapping.MatroskaTagKey(st.name)
	return ok && k == tag.Title && st.hasValue
}

// tagKey returns the canonical key a SimpleTag of group g reads as, where convention is the
// file's [titleConvention]: the album's title and artist for a TITLE and ARTIST of the album tier. A
// SOURCE_ID that g lists as a statistic is none.
func tagKey(st simpleTag, g tagGroup, convention bool) (tag.Key, bool) {
	key, ok := mapping.MatroskaTagKey(st.name)
	if key == tag.SourceID && g.streamID {
		return "", false
	}
	if ok && g.albumTier() {
		key = mapping.MatroskaLevelKey(key, int(g.level()), convention)
	}
	return key, ok
}

// level resolves a tag group's TargetTypeValue: the explicit numeric value, else the
// informational TargetType keyword (Picard and some hand-authored files set only the
// string), else the spec default of 50 (album/movie).
func (g tagGroup) level() uint64 {
	ttv := g.targetTypeValue
	if ttv == 0 {
		ttv = targetTypeLevel(g.targetType)
	}
	if ttv == 0 {
		ttv = 50
	}
	return ttv
}

// targetTypeLevel maps a Matroska TargetType keyword to its numeric level, or 0
// when unknown. The keywords are the spec's per-level synonyms.
func targetTypeLevel(s string) uint64 {
	switch strings.ToUpper(strings.TrimSpace(s)) {
	case "COLLECTION":
		return 70
	case "EDITION", "ISSUE", "VOLUME", "OPUS", "SEASON", "SEQUEL":
		return 60
	case "ALBUM", "OPERA", "CONCERT", "MOVIE", "EPISODE":
		return 50
	case "PART", "SESSION":
		return 40
	case "TRACK", "SONG", "CHAPTER":
		return 30
	case "SUBTRACK", "PART_BIS", "MOVEMENT", "SCENE":
		return 20
	case "SHOT":
		return 10
	default:
		return 0
	}
}

// scopedContribution is one canonical value with the scope it was tagged at and the modeled
// language of its SimpleTag ([tagLanguage]). targeted marks one of a group that is not the
// file's own ([tagGroup.fileLevel]): listed in the family view, never among the tags.
type scopedContribution struct {
	key      tag.Key
	value    string
	scope    core.Scope
	lang     string
	targeted bool
}

// language is the modeled language of a SimpleTag: its TagLanguage, which a TagLanguageBCP47
// beside it supersedes, leaving none the model holds.
func (st simpleTag) language() string {
	if st.langBCP47 != "" {
		return ""
	}
	return tagLanguage(st.lang)
}

// tagLanguage is the modeled form of a TagLanguage, read up to its first NUL and in lowercase:
// empty for none and for Matroska's "und".
func tagLanguage(lang string) string {
	lang, _, _ = strings.Cut(lang, "\x00")
	if !meaningfulLang(lang) {
		return ""
	}
	return core.LowerASCII(core.SanitizeUTF8(lang))
}

// infoTitleKey is the key the Info.Title reads as.
var infoTitleKey, _ = mapping.MatroskaInfoKey("Title")

// project fills m's tags and its comment and lyrics items, and returns the scope-aware family
// view and the warnings about them, from the parsed groups and the segment title. Only
// top-level SimpleTags of file-level groups project to the canonical set; nested sub-tags and
// unmapped names stay in the native tree, and a targeted group's values in the family view.
func project(d *doc, m *core.Media) ([]core.FamilyValue, []core.Warning) {
	// Matroska text is stored as raw bytes; a non-conformant file can hold invalid UTF-8
	// in a TagString or the Info.Title.
	var contribs []scopedContribution
	invalid := false
	if d.hasSegTitle {
		contribs = append(contribs, scopedContribution{key: infoTitleKey, value: core.SanitizeUTF8(d.segTitle), scope: core.ScopeAlbum})
		invalid = !utf8.ValidString(d.segTitle)
	}
	convention := titleConvention(d.groups)
	for _, g := range d.groups {
		for _, st := range g.tags {
			if !st.hasValue {
				continue // a binary- or nested-only SimpleTag has no string value to project
			}
			contribs = append(contribs, projectTag(st, g, convention)...)
			invalid = invalid || !utf8.ValidString(st.value)
		}
	}
	m.Tags, m.Comments, m.Lyrics = projectFlat(contribs)
	if invalid {
		m.Substituted = core.NewSubstitutedText(substitutedValues(d, convention), nil, nil)
	}
	core.SyncTextItems(m)
	fams := buildFamilies(contribs)
	return fams, mediaWarnings(contribs, fams)
}

// substitutedValues is the stored text of every value of each key one value of which is not
// valid UTF-8 and shows with U+FFFD: the Info.Title and the SimpleTags the tags are read from
// ([core.SubstitutedText]).
func substitutedValues(d *doc, convention bool) map[tag.Key][]string {
	type stored struct {
		key  tag.Key
		text string
	}
	var all []stored
	if d.hasSegTitle {
		all = append(all, stored{infoTitleKey, d.segTitle})
	}
	for _, g := range d.groups {
		for _, st := range g.tags {
			if !st.hasValue {
				continue
			}
			for _, c := range projectTag(st, g, convention) {
				if !c.targeted {
					all = append(all, stored{c.key, st.value})
				}
			}
		}
	}
	bad := map[tag.Key]bool{}
	for _, s := range all {
		bad[s.key] = bad[s.key] || !utf8.ValidString(s.text)
	}
	out := map[tag.Key][]string{}
	for _, s := range all {
		if bad[s.key] {
			out[s.key] = append(out[s.key], s.text)
		}
	}
	return out
}

// invalidTextWarnings reports each key s holds: read with U+FFFD in place of bytes that are
// not UTF-8.
func invalidTextWarnings(s *core.SubstitutedText) []core.Warning {
	if s == nil {
		return nil
	}
	var ws []core.Warning
	for _, k := range slices.Sorted(maps.Keys(s.Values)) {
		ws = core.WarnKeyed(ws, core.WarnInvalidText, string(k)+" is not valid UTF-8; its invalid bytes are shown as U+FFFD", k)
	}
	return ws
}

// projectFlat builds the flat TagSet from scoped Matroska contributions, and the comment and
// lyrics items of the COMMENT and LYRICS values it emits. For each key it picks a primary
// scope, preferring album scope when present, and emits that scope's values verbatim and in
// order.
func projectFlat(contribs []scopedContribution) (ts tag.TagSet, comments, lyrics []core.TextItem) {
	byKey := map[tag.Key][]scopedContribution{}
	var keyOrder []tag.Key
	for _, c := range contribs {
		if c.targeted {
			continue
		}
		if len(byKey[c.key]) == 0 {
			keyOrder = append(keyOrder, c.key)
		}
		byKey[c.key] = append(byKey[c.key], c)
	}
	ts = tag.NewTagSet()
	for _, key := range keyOrder {
		ck := byKey[key]
		for _, e := range projectionOrder(key, ck) {
			if !e.emitted {
				continue
			}
			c := ck[e.index]
			ts.Add(key, c.value)
			switch key {
			case tag.Comment:
				comments = append(comments, core.TextItem{Text: c.value, Language: c.lang})
			case tag.Lyrics:
				lyrics = append(lyrics, core.TextItem{Text: c.value, Language: c.lang})
			}
		}
	}
	return ts, comments, lyrics
}

// contributionEmit is one contribution's fate in the flat projection: its index in
// the key's contribution slice, and whether the projection emits it or suppresses
// it as a cross-scope echo.
type contributionEmit struct {
	index   int
	emitted bool
}

// projectionOrder resolves one canonical key's contributions (in the order the parse
// walk produced them) into the order the flat projection visits them, each flagged
// emitted or suppressed.
func projectionOrder(key tag.Key, contribs []scopedContribution) []contributionEmit {
	if len(contribs) == 0 {
		return nil
	}
	scopes, primary := scopesOf(key, contribs)
	present := map[string]bool{}
	out := make([]contributionEmit, 0, len(contribs))
	visit := func(scope core.Scope, dedup bool) {
		for i, c := range contribs {
			if c.scope != scope {
				continue
			}
			f := core.Fold(c.value)
			if dedup && (present[f] || scope != primary && stampEcho(key, c.value)) {
				out = append(out, contributionEmit{index: i})
				continue
			}
			present[f] = true
			out = append(out, contributionEmit{index: i, emitted: true})
		}
	}
	visit(primary, key == tag.Title) // primary scope verbatim (TITLE suppresses its own echo)
	for _, s := range scopes {
		if s != primary {
			visit(s, true) // other scopes: cross-scope echoes suppressed, distinct values kept
		}
	}
	return out
}

// scopesOf returns the scopes one key's contributions stand at, in first-seen order, and the
// primary one: album when present, else the first. For ENCODER it is the first, album preferred,
// that holds a value that is no transcoder stamp, where one does: ffmpeg's -c copy stamps its muxer
// at album scope and carries the source's encoder name at track scope.
func scopesOf(key tag.Key, contribs []scopedContribution) (scopes []core.Scope, primary core.Scope) {
	named := map[core.Scope]bool{}
	for _, c := range contribs {
		if !slices.Contains(scopes, c.scope) {
			scopes = append(scopes, c.scope)
		}
		named[c.scope] = named[c.scope] || key == tag.Encoder && !core.IsTranscoderStamp(c.value)
	}
	ordered := scopes
	if i := slices.Index(scopes, core.ScopeAlbum); i > 0 {
		ordered = slices.Concat([]core.Scope{core.ScopeAlbum}, scopes[:i], scopes[i+1:])
	}
	if i := slices.IndexFunc(ordered, func(s core.Scope) bool { return named[s] }); i >= 0 {
		return scopes, ordered[i]
	}
	return scopes, ordered[0]
}

// stampEcho reports whether value, a contribution of key at a scope other than the key's primary
// ([scopesOf]), is an ENCODER transcoder stamp: an echo of the primary's encoder, as ffmpeg writes
// its muxer at album scope beside its encoder at track scope. Such a value reads as a fold-equal
// echo does: kept in the file and in the family view, neither projected nor counted toward a
// conflict.
func stampEcho(key tag.Key, value string) bool {
	return key == tag.Encoder && core.IsTranscoderStamp(value)
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

// cuts counts the texts of a SimpleTag and of those nested in it that were read up to a NUL.
func (st simpleTag) cuts() int {
	n := st.cut
	for _, sub := range st.sub {
		n += sub.cuts()
	}
	return n
}

// cutWarnings reports the texts read up to a NUL that bytes other than padding follow. A rewrite
// of such a text writes what was read of it.
func cutWarnings(d *doc) []core.Warning {
	var ws []core.Warning
	if d.cuts.title {
		ws = core.WarnBehindNUL(ws, "the Info.Title", infoTitleKey)
	}
	var tags, files int
	var keys []tag.Key
	listed := map[tag.Key]bool{}
	convention := titleConvention(d.groups)
	for _, g := range d.groups {
		for _, st := range g.tags {
			tags += st.cuts()
			if k, ok := tagKey(st, g, convention); ok && g.fileLevel() && st.cut > 0 && !listed[k] {
				listed[k] = true
				keys = append(keys, k)
			}
		}
	}
	if tags > 0 {
		ws = core.WarnBehindNUL(ws, fmt.Sprintf("%d SimpleTag name(s) or value(s)", tags), keys...)
	}
	if d.cuts.chapters > 0 {
		ws = core.WarnBehindNUL(ws, fmt.Sprintf("%d chapter title(s)", d.cuts.chapters))
	}
	for _, a := range d.attachments {
		files += a.cut
	}
	if files > 0 {
		ws = core.WarnBehindNUL(ws, fmt.Sprintf("%d attachment name(s), type(s) or description(s)", files))
	}
	return ws
}

// invalidKeyWarnings reports the SimpleTag names of file-level groups the canonical vocabulary
// cannot represent: the native tree preserves their values but the tag set never sees them.
func invalidKeyWarnings(d *doc) []core.Warning {
	var ws []core.Warning
	seen := map[string]bool{}
	for _, g := range d.groups {
		if !g.fileLevel() {
			continue
		}
		for _, st := range g.tags {
			if !st.hasValue || seen[st.name] || !unprojectableTagName(st.name) {
				continue
			}
			seen[st.name] = true
			ws = core.WarnInvalidKey(ws, st.name)
		}
	}
	return ws
}

// unprojectableTagName reports whether a SimpleTag name is dropped because the
// canonical vocabulary cannot represent it, rather than because it is a reserved
// technical name.
func unprojectableTagName(name string) bool {
	if _, ok := mapping.MatroskaTagKey(name); ok {
		return false
	}
	return strings.TrimSpace(name) != "" && !mapping.MatroskaTechnicalName(name)
}

// projectTag maps one SimpleTag of group g to canonical contributions, splitting a track or
// disc number that holds its total ("n/total", "n of total") into its two canonical keys, and
// MusicBrainz ids joined in one text ([tag.SplitIDList]) into a contribution each. convention is
// the file's [titleConvention].
func projectTag(st simpleTag, g tagGroup, convention bool) []scopedContribution {
	key, ok := tagKey(st, g, convention)
	if !ok {
		return nil
	}
	// Sanitized as the canonical TagSet holds it.
	c := scopedContribution{key: key, value: core.SanitizeUTF8(st.value), scope: g.scope, lang: st.language(), targeted: !g.fileLevel()}
	var out []scopedContribution
	if ids := tag.SplitIDList(key, c.value); ids != nil {
		for _, c.value = range ids {
			out = append(out, c)
		}
		return out
	}
	// The shared helper keeps the exact substrings ("04/09" -> "04"/"09", "0/12" ->
	// "0"/"12") and leaves a malformed pair verbatim, so Matroska agrees with every
	// other read path.
	num, total, split := tag.NumberTotalSplit(key, c.value)
	if !split {
		return []scopedContribution{c}
	}
	if num != "" {
		c.value = num
		out = append(out, c)
	}
	if total != "" {
		c.key, c.value = tag.TotalKey(key), total
		out = append(out, c)
	}
	return out
}

// buildFamilies groups contributions into one entry per (key, scope), preserving
// first-seen order, the file's own apart from a targeted group's. An entry is unselected when
// the same key carries conflicting values across more than one scope of the file's own, a
// [stampEcho] counting toward none; a targeted value is its target's and conflicts with nothing.
func buildFamilies(contribs []scopedContribution) []core.FamilyValue {
	type fkey struct {
		key      tag.Key
		scope    core.Scope
		targeted bool
	}
	var order []fkey
	vals := map[fkey][]string{}
	own := map[tag.Key][]scopedContribution{}
	for _, c := range contribs {
		fk := fkey{c.key, c.scope, c.targeted}
		if _, ok := vals[fk]; !ok {
			order = append(order, fk)
		}
		vals[fk] = append(vals[fk], c.value)
		if !c.targeted {
			own[c.key] = append(own[c.key], c)
		}
	}
	conflict := map[tag.Key]bool{}
	for key, cs := range own {
		_, primary := scopesOf(key, cs)
		scopes, folds := map[core.Scope]bool{}, map[string]bool{}
		for _, c := range cs {
			if c.scope != primary && stampEcho(key, c.value) {
				continue
			}
			scopes[c.scope] = true
			folds[core.Fold(c.value)] = true
		}
		conflict[key] = len(scopes) > 1 && len(folds) > 1
	}
	var fams []core.FamilyValue
	for _, fk := range order {
		fams = append(fams, core.FamilyValue{
			Key: fk.key, Family: core.FamilyMatroska, Scope: fk.scope,
			Values: vals[fk], Selected: fk.targeted || !conflict[fk.key], Targeted: fk.targeted,
		})
	}
	return fams
}

// mediaWarnings reports each inherited transcoder stamp among the file's own ENCODER values
// (ffmpeg writes "Lavf..." at album scope and "Lavc... <codec>" at track scope), naming the
// scope of one the projection leaves out, and any cross-scope conflict.
func mediaWarnings(contribs []scopedContribution, fams []core.FamilyValue) []core.Warning {
	var ws []core.Warning
	var encoder []scopedContribution
	for _, c := range contribs {
		if c.key == tag.Encoder && !c.targeted {
			encoder = append(encoder, c)
		}
	}
	for _, e := range projectionOrder(tag.Encoder, encoder) {
		c := encoder[e.index]
		if !core.IsTranscoderStamp(c.value) {
			continue
		}
		msg := "inherited encoder stamp: "
		if !e.emitted {
			msg = "inherited encoder stamp in the " + c.scope.String() + " tag: "
		}
		ws = core.WarnKeyed(ws, core.WarnInheritedEncoder, msg+core.WarnSnippet(c.value), tag.Encoder)
	}
	seen := map[tag.Key]bool{}
	for _, f := range fams {
		if !f.Selected && !seen[f.Key] {
			seen[f.Key] = true
			// The message names the key as Finding.String renders lintFamilies' finding, so
			// dump and lint read identically.
			ws = core.WarnKeyed(ws, core.WarnConflictingFamilies, core.ConflictingFamiliesMessage()+" ("+string(f.Key)+")", f.Key)
		}
	}
	return ws
}

// pictureType maps an attachment file name to a picture role using the Matroska
// cover-art naming convention (matroska.org): the front cover is "cover.<ext>" and a
// small thumbnail is "small_cover.<ext>".
func pictureType(name string) core.PictureType {
	n := strings.ToLower(name)
	switch {
	case strings.HasPrefix(n, "small_cover"):
		return core.PicOther
	case strings.HasPrefix(n, "cover"):
		return core.PicFrontCover
	default:
		return core.PicOther
	}
}

// isImageMIME reports whether a MIME labels an image. isCoverAttachment, the shared
// cover-art gate, accepts it or a cover-named application/octet-stream (a --force cover).
func isImageMIME(mime string) bool {
	return strings.HasPrefix(strings.ToLower(mime), "image/")
}

// isCoverName reports whether an attachment file name follows the cover-art naming
// convention: a base name of "cover" or "small_cover", optionally with WaxLabel's
// numeric suffix ("cover_1", "small_cover_2"), and any or no extension.
func isCoverName(name string) bool {
	base := name
	if i := strings.LastIndexByte(base, '.'); i >= 0 {
		base = base[:i] // strip a single trailing extension
	}
	base = strings.ToLower(base)
	for _, stem := range []string{"small_cover", "cover"} {
		if base == stem {
			return true
		}
		// A numeric suffix is WaxLabel's uniquifier ("cover_1"); an empty or non-numeric one
		// (the "cover_letter" case) is not, so it stays a plain attachment.
		if suffix, ok := strings.CutPrefix(base, stem+"_"); ok && core.AllASCIIDigits(suffix) {
			return true
		}
	}
	return false
}

// isCoverAttachment reports whether an AttachedFile projects as a cover picture. The
// read gate, the write refusal and the result reprojection all use it.
func isCoverAttachment(mime, name string) bool {
	return isImageMIME(mime) || (mime == core.UnrecognizedMIME && isCoverName(name))
}

// codecName maps a Matroska CodecID to a short display codec name.
func codecName(id string) string {
	switch {
	case id == "A_FLAC":
		return "FLAC"
	case id == "A_OPUS":
		return "Opus"
	case id == "A_VORBIS":
		return "Vorbis"
	case strings.HasPrefix(id, "A_AAC"):
		// The object type, when the track carries one, comes from the CodecPrivate or the
		// CodecID suffix; this is the fallback for neither.
		return "AAC"
	case strings.HasPrefix(id, "A_MPEG/L3"):
		return "MP3"
	case strings.HasPrefix(id, "A_MPEG/L2"):
		return "MP2"
	case strings.HasPrefix(id, "A_AC3"):
		return "AC-3"
	case strings.HasPrefix(id, "A_PCM"):
		return "PCM"
	case id == "A_TRUEHD":
		return "TrueHD"
	case id == "A_DTS/EXPRESS":
		return "DTS Express"
	case id == "A_DTS/LOSSLESS":
		return "DTS-HD Master Audio"
	case strings.HasPrefix(id, "A_"):
		return id[2:]
	default:
		return id
	}
}

// containerName returns the Properties container label for an EBML DocType.
func containerName(docType string) string {
	if strings.EqualFold(docType, "webm") {
		return "WebM"
	}
	return "Matroska"
}

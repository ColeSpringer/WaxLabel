package ogg

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	mbits "math/bits"
	"slices"

	"github.com/colespringer/waxlabel/internal/bits"
	"github.com/colespringer/waxlabel/internal/core"
	"github.com/colespringer/waxlabel/internal/id3"
	"github.com/colespringer/waxlabel/internal/tail"
	"github.com/colespringer/waxlabel/internal/vorbis"
	"github.com/colespringer/waxlabel/waxerr"
)

// Header packet signatures.
var (
	vorbisID      = []byte("\x01vorbis")
	vorbisComment = []byte("\x03vorbis")
	opusHead      = []byte("OpusHead")
	opusTags      = []byte("OpusTags")
)

// parse reads Ogg metadata into a Media. Codec from the id header. Native doc
// keeps decoder-critical headers and audio-page descriptors for rewrite. c is the
// codec detection chose, which finds the stream behind a leading tag as detection did.
func parse(ctx context.Context, c Codec, src core.ReaderAtSized, opts core.ParseOptions) (*core.Media, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	size := src.Size()
	limit, maxElements := opts.Limits.MaxAllocBytes, opts.Limits.MaxElements

	// Stray leading ID3v2, preserved.
	d := &doc{}
	stray, streamStart, warnings, err := id3.ReadFrontStray(src, size, limit, maxElements, c, "Ogg", opts.Leading, nil)
	if err != nil {
		return nil, err
	}
	d.stray, d.streamStart = stray, streamStart
	walkStart := d.streamStart

	// Where tags at the end of the file seem to begin; the walk settles whether they are tags.
	tags, err := tail.Peeled(src, size, walkStart+pageFixedHdr, limit)
	if err != nil {
		return nil, err
	}
	r := &pageReader{src: src, limit: limit, maxElements: maxElements, d: d, grouping: true, tags: tags, maxPages: math.MaxInt}
	if limit > 0 {
		r.maxPages = int(min(limit/retainedPerPage, math.MaxInt))
	}
	page := r.page
	if opts.Unmeasured {
		page = r.pageToAudio
	}
	end, at, err := walkPages(ctx, src, walkStart, size, limit, r.suspect, page)
	if d.headOnly = errors.Is(err, errAudioFound); d.headOnly {
		end, err = d.audioEnd, nil
	}
	if err != nil {
		return nil, err
	}
	partial := at == stopCut
	switch {
	case r.pages == 0:
		return nil, fmt.Errorf("%w: not an Ogg stream", waxerr.ErrInvalidData)
	case !r.chosen:
		return nil, fmt.Errorf("%w: an Ogg Skeleton with no Vorbis, Opus or FLAC stream beside it", waxerr.ErrUnsupportedFormat)
	case !r.first.hdr.done:
		return nil, fmt.Errorf("%w: incomplete Ogg header packets", waxerr.ErrInvalidData)
	}
	hp := r.first.hdr.hp
	d.pagesEnd, d.gaveUp = end, at == stopBound
	d.startGranule = r.first.start
	if d.passedGap, err = d.pagesPassedOver(src, limit); err != nil {
		return nil, err
	}

	// What follows the pages: legacy tags in any order, and junk, copied on write. None
	// starts inside a page. A page the file ends inside runs up to the tags, and so are pages left
	// unread taken to.
	d.layout, err = tail.Scan(src, size, d.audioStart, end, limit, maxElements, func(_ core.ReaderAtSized, boundary int64) (int64, error) {
		if partial || d.headOnly {
			return boundary, nil
		}
		return end, nil
	})
	if err != nil {
		return nil, err
	}
	d.truncatedTail = partial && d.layout.Start > end

	// Streams that begin together: read the first audio stream. One after another: the tags and
	// properties of the first that holds audio, all of their lengths. Refuse write.
	d.multiplexed = len(r.serials) > 1
	if d.multiplexed {
		warnings = core.Warn(warnings, core.WarnMultiplexedStream, fmt.Sprintf(
			"%d logical streams begin this Ogg file together; its first Vorbis, Opus or FLAC stream is read and writing is refused", len(r.serials)))
	}
	if d.chained = r.chained; d.chained {
		warnings = core.Warn(warnings, core.WarnChainedStream,
			"chained Ogg stream: its length and bitrate are its links' added up, its tags and other properties those of its first link that holds audio, and writing is refused")
	}

	d.flacBlocks = hp.flacBlocks
	d.dupContent = hp.dupContent
	d.clean = hp.clean
	switch d.kind {
	case kindOpus:
		d.format = core.FormatOggOpus
	case kindFLAC:
		d.format = core.FormatOggFLAC
	default:
		d.format = core.FormatOggVorbis
	}

	// Native PICTURE before comments so FLAC cover order matches internal/flac.
	d.decodeFLACPictures(limit, &warnings)
	if len(d.dupContent) > 0 {
		warnings = core.Warn(warnings, core.WarnMultipleVorbisComment,
			"more than one Vorbis comment block; the first is authoritative and the extras are dropped if the file is rewritten")
	}
	if err := d.decodeComments(hp.comment, limit, maxElements, &warnings); err != nil {
		return nil, err
	}

	media := &core.Media{
		Format:     d.format,
		Native:     d,
		AudioStart: d.audioStart,
		AudioEnd:   d.audioEnd,
		// Keep each cover's stored MIME: media.Pictures is the write source, so a sniffed
		// type would rewrite an untouched cover's label on an unrelated edit. Type
		// detection runs at the display boundary (Document.Pictures and the linter, via
		// core.ProjectPictures).
		Pictures: d.pictures,
	}
	media.Tags, media.Families = vorbis.Project(d.comments)
	// Legacy tags into family entries, not canonical, and their content in file order. Opaque:
	// content the entries cannot carry, or bytes behind the leading tag, which a strip cannot
	// prove redundant; uncarried where nothing carries it.
	tailWarnings := d.layout.ProjectLegacy(media, "after the Ogg stream")
	lead := id3.LegacyV2Families(media.Tags, stray, maxElements)
	d.strayRead = lead.Read
	media.Families = append(media.Families, lead.Families...)
	media.Legacy = slices.Concat(lead.Content, media.Legacy)
	behind := len(d.stray.Raw) > 0 && d.streamStart > int64(len(d.stray.Raw))
	media.LegacyOpaqueContent = media.LegacyOpaqueContent || lead.Opaque || behind
	media.LegacyUncarried = media.LegacyUncarried || lead.Uncarried || behind
	warnings = append(warnings, lead.Warnings...)

	owned := vorbis.ProjectOwned(d.comments)
	media.Chapters, media.SyncedLyrics = owned.Chapters, owned.SyncedLyrics
	media.Substituted = core.NewSubstitutedText(vorbis.SubstitutedValues(d.comments), owned.SubstitutedTitles, owned.SubstitutedLyrics)
	warnings = append(warnings, vorbis.EncoderNoise(d.vendor, d.comments)...)
	warnings = append(warnings, vorbis.InvalidKeyWarnings(d.comments)...)
	warnings = append(warnings, vorbis.InvalidTextWarnings(d.comments)...)
	warnings = append(warnings, owned.Warnings...)
	if skipped := d.streamStart - walkStart; skipped > 0 {
		warnings = core.Warn(warnings, core.WarnLeadingBytes,
			fmt.Sprintf("%d byte(s) precede the Ogg stream; preserved", skipped))
	}
	if d.gapCount > 0 && !d.headOnly {
		warnings = core.Warn(warnings, core.WarnPageGap, fmt.Sprintf(
			"%d byte(s) between Ogg pages, in %d place(s), belong to no page; preserved", d.gapBytes, d.gapCount))
	}
	if d.gaveUp {
		// What the read left holds pages, not bytes that belong to nothing.
		tailWarnings = slices.DeleteFunc(tailWarnings, func(w core.Warning) bool { return w.Code == core.WarnTrailingBytes })
		warnings = core.Warn(warnings, core.WarnPageGap, fmt.Sprintf(
			"too much junk between Ogg pages: the read stops at offset %d, the duration counts the pages up to there, and what follows is not read; writing is refused", end))
	}
	if d.truncatedTail {
		warnings = core.Warn(warnings, core.WarnTruncatedAudio, fmt.Sprintf(
			"the file ends inside an Ogg page, %d byte(s) in; the page is not read and is preserved", d.layout.Start-end))
	}
	warnings = append(warnings, tailWarnings...)

	// Audio page bodies, interleaved with page headers, so not one contiguous run. Pages that hold no
	// byte hold no audio, as when header pages stand alone: their span is no essence.
	media.AudioRanges = r.ranges
	refusal := cmp.Or(d.streamRefusal(), d.layout.StripRefusal())
	switch {
	case d.headOnly:
		// From the end of the header pages, as measured, or the audio one of them holds.
		media.AudioStart, media.AudioEnd, media.AudioRanges = min(d.audioStart, r.ranges[0][0]), d.layout.Start, nil
		refusal = waxerr.ErrUnmeasured // what a write would refuse is not known
	case len(r.ranges) == 0:
		media.AudioEnd = media.AudioStart
	case d.chained:
		media.AudioEnd = d.pagesEnd // the later links are no metadata for a fingerprint to read
	}

	media.Properties = d.properties(r, &warnings)
	if w, ok := d.stray.Warning(refusal); ok {
		warnings = slices.Insert(warnings, 0, w)
	}
	media.Warnings = warnings
	if err := core.SetIdentity(src, media); err != nil {
		return nil, err
	}
	core.SyncTextItems(media)
	return media, nil
}

// pagesPassedOver says why bytes the walk passed over among the header pages could read as a page in
// the output of a rewrite that rebuilds those pages: it writes them as one run ahead of the pages it
// builds, with other bytes behind them than the file's, which can complete a page they open of the
// stream that begins none, taken unverified there ([pageReader.suspect]); a run too short to hold
// the fields that tell is taken for such a page. "" where it is none. Bytes ahead of the first page
// are none: they stay in place, and so does the first page behind them whose checksum holds, among
// them or the stream's first, which continues no stream they begin or begins inside the page they
// open, so the read passes over them whatever follows ([walker.ownFirstPage]).
func (d *doc) pagesPassedOver(src core.ReaderAtSized, limit int64) (string, error) {
	if len(d.headerGaps) == 0 {
		return "", nil
	}
	run, err := runHead(src, d.headerGaps, 18, limit)
	if err != nil || !opensPage(run) || len(run) >= 18 && (run[5]&flagBOS != 0 || binary.LittleEndian.Uint32(run[14:18]) != d.serial) {
		return "", err
	}
	return fmt.Sprintf("the bytes at offset %d, among the Ogg header pages, are shaped as a page of the stream that the read passed over, which a rewrite moving them ahead of the header pages it builds could complete", d.headerGaps[0].off), nil
}

// runHead returns up to n of the first bytes of runs laid end to end.
func runHead(src core.ReaderAtSized, runs []span, n, limit int64) ([]byte, error) {
	var head []byte
	for _, r := range runs {
		if int64(len(head)) >= n {
			break
		}
		b, err := bits.ReadSlice(src, r.off, min(r.len, n-int64(len(head))), limit)
		if err != nil {
			return nil, err
		}
		head = append(head, b...)
	}
	return head, nil
}

// beginsKnownStream reports whether head, the first bytes of a page's first packet, begins a stream
// the read knows: Vorbis, Opus, FLAC, or a Skeleton beside one.
func beginsKnownStream(head []byte) bool {
	return slices.ContainsFunc([][]byte{vorbisID, opusHead, flacID, skeletonID}, func(id []byte) bool { return bytes.HasPrefix(head, id) })
}

// opensPage reports whether b opens with the capture pattern and stream structure version 0.
func opensPage(b []byte) bool {
	return len(b) > len(oggMagic) && bytes.Equal(b[:len(oggMagic)], oggMagic) && b[len(oggMagic)] == 0
}

// maxStreams bounds the streams a file may open with: past it the file reads as chained.
const maxStreams = 64

// pageReader fills a doc from the pages a walk hands it, one at a time: the header packets of the
// file's first audio stream, then a descriptor and an essence range for each of its audio pages.
type pageReader struct {
	src         core.ReaderAtSized
	limit       int64
	maxElements int
	d           *doc

	pages int   // pages walked
	tags  int64 // where tags at the end of the file seem to begin

	// Streams that begin together open with a run of BOS pages (grouping, serials); the first
	// that is no Skeleton is read (chosen). One that begins later is a chained link (over).
	grouping bool
	serials  []uint32
	chosen   bool
	chained  bool
	over     bool

	first    link
	ranges   [][2]int64
	maxPages int // audio pages the limit covers, retainedPerPage each

	// A chained file's later links: the one being read, those read before it added up, and what
	// measuring the first of them to warn warned about.
	later    *link
	sum      chainLength
	measured []core.Warning
}

// link is a stream of the file as it plays alone: its header packets, then the granule positions
// and audio bytes it is measured from ([link.track]).
type link struct {
	serial   uint32
	page0Len int64 // its first page's length and sequence number
	page0Seq uint32
	hdr      headerAssembler
	dead     bool // its headers do not read: it adds nothing

	// The last granule position and the one before it: the samples of the last page.
	lastGranule, prevGranule uint64

	scan       *startScan // reads the first audio pages for the start; nil when it cannot
	start      uint64
	audioBytes int64 // audio page bodies
}

// headers takes the link's next page while its header packets are incomplete and reports whether
// the page completed them. Audio that page holds too (a stream that is not clean) is not measured
// for the start.
func (l *link) headers(src core.ReaderAtSized, p rawPage, limit int64, maxElements int) (bool, error) {
	if err := l.hdr.add(src, p, limit, maxElements); err != nil || !l.hdr.done {
		return false, err
	}
	hp := l.hdr.hp
	if samples := packetSamples(hp.kind, hp.id, hp.setup); samples != nil && hp.clean {
		l.scan = &startScan{src: src, samples: samples}
	}
	l.granule(p)
	return true, nil
}

// audio takes an audio page of the link.
func (l *link) audio(p rawPage) error {
	if l.scan != nil && !l.scan.done {
		var err error
		if l.start, err = l.scan.add(p); err != nil {
			return err
		}
	}
	l.granule(p)
	l.audioBytes += p.bodyLen
	return nil
}

// granule records p's granule position, which a page no packet ends on does not state, whatever
// its field holds (-1 by the spec).
func (l *link) granule(p rawPage) {
	if endsPacket(p.segs) && p.granule != l.lastGranule {
		l.prevGranule, l.lastGranule = l.lastGranule, p.granule
	}
}

// chainLength adds up the later links of a chained file: their samples, counted at the first
// link's rate, and their audio bytes.
type chainLength struct {
	links      int
	samples    uint64
	audioBytes int64
}

// endLater adds the later link being read to the chain's length, unless its headers did not read.
// The file ends inside one of its pages with cut, and the read gave up in it with gaveUp.
func (r *pageReader) endLater(cut, gaveUp bool) {
	l := r.later
	if l == nil || !l.hdr.done {
		return
	}
	r.later = nil
	var warnings []core.Warning
	t, _ := l.track(cut, gaveUp, &warnings)
	if r.measured == nil {
		r.measured = warnings
	}
	r.sum.links++
	r.sum.audioBytes += l.audioBytes
	r.sum.samples += atRate(t.TotalSamples, t.SampleRate, r.first.rate())
}

// atRate is n samples at rate from counted at rate to, rounded up: 0 where either rate is none, and
// the most a uint64 holds where the count does not fit.
func atRate(n uint64, from, to int) uint64 {
	switch {
	case from == to:
		return n
	case from <= 0 || to <= 0:
		return 0
	}
	hi, lo := mbits.Mul64(n, uint64(to))
	if hi >= uint64(from) {
		return math.MaxUint64
	}
	q, rem := mbits.Div64(hi, lo, uint64(from))
	if rem > 0 && q < math.MaxUint64 {
		q++
	}
	return q
}

// laterPage takes a page once a later link has begun: the link's own pages are measured, and those
// of other streams passed over. A link whose headers complete behind a first that holds no audio
// takes the first's place.
func (r *pageReader) laterPage(p rawPage) error {
	l := r.later
	switch {
	case l.dead || p.serial != l.serial:
		return nil
	case l.hdr.done:
		return l.audio(p)
	}
	done, err := l.headers(r.src, p, r.limit, r.maxElements)
	switch {
	case bits.IsFault(err):
		return err
	case err != nil:
		*l = link{dead: true}
	case done && r.first.hdr.done && len(r.ranges) == 0:
		d := r.d
		r.first, r.later, r.over = *l, nil, false
		d.serial, d.page0Len, d.page0Seq = l.serial, l.page0Len, l.page0Seq
		d.headerGaps, d.audioPages = nil, d.audioPages[:0]
		r.headersEnd(p)
	}
	return nil
}

// suspect is what the walk holds against p. The first page has to begin a stream detection
// knows, or it is bytes ahead of the stream; with its checksum failing it counts unverified only as
// the stream's own, and is those bytes too otherwise ([walker.ownFirstPage]). A page that straddles
// where tags seem to begin may be one cut short that a tag only seems to complete, and a page that
// would end the read of the stream, by beginning another or belonging to one that never began, may
// be junk shaped like one.
func (r *pageReader) suspect(p rawPage) (doubt, error) {
	if r.pages == 0 {
		if p.flags&flagBOS == 0 {
			return refused, nil
		}
		head, err := r.packetHead(p)
		if err != nil {
			return trusted, err
		}
		if !beginsKnownStream(head) {
			return refused, nil
		}
	}
	switch {
	case p.off < r.tags && p.off+p.total() > r.tags:
		return cut, nil
	case r.pages == 0:
		return opening, nil
	case r.chained:
		return trusted, nil
	case p.flags&flagBOS != 0, p.serial != r.d.serial && !slices.Contains(r.serials, p.serial):
		return forged, nil
	}
	return trusted, nil
}

// errAudioFound ends the walk of a parse that wants no length.
var errAudioFound = errors.New("ogg: the first page that holds audio was read")

// pageToAudio is page for a parse that wants no length: the walk ends, with [errAudioFound], at the
// first page that holds audio of the stream read. Its headers, and the streams that begin beside it,
// lie ahead of that.
func (r *pageReader) pageToAudio(p rawPage) error {
	r.first.scan = nil // where the stream starts matters to its length alone
	if err := r.page(p); err != nil || len(r.ranges) == 0 {
		return err
	}
	r.first.lastGranule, r.first.prevGranule = 0, 0 // one page's position is no length
	return errAudioFound
}

func (r *pageReader) page(p rawPage) error {
	d := r.d
	bos := p.flags&flagBOS != 0
	// Bytes the walk skipped ahead of the page: before the first they lead the stream, and
	// among the header pages a rewrite has to move them. A later link's are its own.
	switch {
	case p.gap == 0 || r.over:
	case r.pages == 0:
		d.streamStart = p.off
	default:
		d.gapCount++
		d.gapBytes += p.gap
		if !r.first.hdr.done {
			d.headerGaps = append(d.headerGaps, span{p.off - p.gap, p.gap})
		}
	}
	r.pages++
	switch {
	case bos && r.grouping && len(r.serials) == maxStreams:
		r.chained = true // more streams than are told apart
	case bos && r.grouping:
		r.serials = append(r.serials, p.serial)
		if !r.chosen {
			head, err := r.packetHead(p)
			if err != nil {
				return err
			}
			if !bytes.HasPrefix(head, skeletonID) {
				r.chosen = true
				d.serial, d.page0Len, d.page0Seq = p.serial, p.total(), p.seq
			}
		}
	case bos:
		r.chained, r.over = true, true
		r.endLater(false, false)
		r.later = &link{serial: p.serial, page0Len: p.total(), page0Seq: p.seq}
	default:
		r.grouping = false
		// A page of a stream that never began: what is left of an earlier link.
		if p.serial != d.serial && !slices.Contains(r.serials, p.serial) {
			r.chained = true
		}
	}
	if r.over {
		return r.laterPage(p)
	}
	if !r.chosen || p.serial != d.serial {
		return nil
	}
	if !r.first.hdr.done {
		if done, err := r.first.headers(r.src, p, r.limit, r.maxElements); err != nil || !done {
			return err
		}
		r.headersEnd(p)
		return nil
	}
	if len(d.audioPages) == r.maxPages {
		return fmt.Errorf("%w: the Ogg stream has more audio pages than Limits.MaxAllocBytes (%d bytes) holds descriptors for",
			waxerr.ErrSizeTooLarge, r.limit)
	}
	if err := r.first.audio(p); err != nil {
		return err
	}
	r.essence(p.bodyOff(), p)
	d.audioPages = append(grown(d.audioPages, r.maxPages), apage{off: p.off, total: p.total(), bodyLen: p.bodyLen, seq: p.seq, crc: p.crc})
	d.audioEnd = p.off + p.total()
	return nil
}

// headersEnd ends the first link's header region with p, the page that completes its headers. Audio
// p holds too is essence.
func (r *pageReader) headersEnd(p rawPage) {
	d, hp := r.d, r.first.hdr.hp
	d.kind, d.idPacket, d.setupPacket = hp.kind, hp.id, hp.setup
	d.audioStart = p.off + p.total()
	d.audioEnd = d.audioStart
	r.essence(max(p.bodyOff(), hp.audioByteStart), p)
}

// packetHead reads the first bytes of the packet that opens page p: enough to tell the stream
// it begins, a Skeleton's among them, which describes the streams beside it and is not read.
func (r *pageReader) packetHead(p rawPage) ([]byte, error) {
	var lacing int64
	if len(p.segs) > 0 {
		lacing = int64(p.segs[0])
	}
	head, err := bits.ReadSlice(r.src, p.bodyOff(), min(lacing, int64(len(skeletonID))), r.limit)
	if err != nil {
		return nil, fmt.Errorf("read Ogg page at %d: %w", p.off, err)
	}
	return head, nil
}

// grown returns s with room for one more element, its capacity raised by a quarter (by 1024
// elements at least) and no further than most, so that a parse keeps what it charges and no
// more, which append's own growth would not hold to.
func grown[T any](s []T, most int) []T {
	if len(s) < cap(s) {
		return s
	}
	out := make([]T, len(s), min(cap(s)+max(cap(s)/4, 1024), max(most, len(s)+1)))
	copy(out, s)
	return out
}

// essence records the audio p holds from offset lo to the end of its body.
func (r *pageReader) essence(lo int64, p rawPage) {
	if hi := p.bodyOff() + p.bodyLen; lo < hi {
		r.ranges = append(grown(r.ranges, r.maxPages), [2]int64{lo, hi})
	}
}

// headerPackets holds the reassembled header packets of a logical stream plus
// where they end, so the caller can split the file into header and audio
// regions.
type headerPackets struct {
	kind           kind
	id             []byte
	comment        []byte
	setup          []byte                  // Vorbis only
	flacBlocks     []fblock                // FLAC only: one metadata block per header packet
	dupContent     []core.DuplicateContent // FLAC only: what each extra comment block holds
	audioByteStart int64                   // absolute offset of the first audio byte (may sit mid-page when not clean)
	clean          bool                    // id alone on the first page and the last header packet ends at a page boundary
}

// headerAssembler reassembles a stream's header packets (3 for Vorbis, 2 for Opus, FLAC's up to
// the last-block flag) across its pages. It reports whether the stream is cleanly page-aligned:
// the id packet alone on the first page and the last header packet ending a page, so audio
// begins on a fresh page that can be copied verbatim.
type headerAssembler struct {
	hp        headerPackets
	need      int
	packets   [][]byte
	cur       []byte
	seenFirst bool
	idAlone   bool
	done      bool
}

// add takes the stream's next page; done is set once it completes the last header packet.
func (a *headerAssembler) add(src core.ReaderAtSized, p rawPage, limit int64, maxElements int) error {
	body, err := bits.ReadSlice(src, p.bodyOff(), p.bodyLen, limit)
	if fatal := bits.Fatal(err); fatal != nil {
		return fatal
	}
	if err != nil {
		return fmt.Errorf("%w: truncated header page body at %d", waxerr.ErrInvalidData, p.off)
	}
	o := 0
	completed := 0
	for si, lac := range p.segs {
		a.cur = append(a.cur, body[o:o+int(lac)]...)
		// Each page body is capped by limit, but a packet reassembled across
		// continuation pages is not, so a hostile stream could grow it to file size.
		// Cap it at the alloc limit, well above any comment header (tags + cover).
		if int64(len(a.cur)) > limit {
			return fmt.Errorf("%w: Ogg header packet exceeds the %d-byte limit", waxerr.ErrSizeTooLarge, limit)
		}
		o += int(lac)
		if lac == maxSegments {
			continue // packet continues onto the next segment/page
		}
		pkt := a.cur
		a.cur = nil
		a.packets = append(a.packets, pkt)
		completed++
		if len(a.packets) == 1 {
			k, n, derr := detectKind(pkt)
			if derr != nil {
				return derr
			}
			a.hp.kind, a.need = k, n
		}
		if headersDone(a.hp.kind, a.need, a.packets) {
			a.hp.clean = a.idAlone && si == len(p.segs)-1
			// o has advanced past this completing segment, so this is the first
			// byte after the last header packet: where audio begins, mid-page
			// when the stream is not clean.
			a.hp.audioByteStart = p.bodyOff() + int64(o)
			a.hp, err = finishHeaders(a.hp, a.packets, maxElements, limit)
			a.done = err == nil
			return err
		}
		// FLAC's header run is delimited by the last-block flag rather than a
		// count, so it needs its own bound; the other two are capped by need.
		if err := bits.CheckElementCap(len(a.packets), maxElements, "Ogg FLAC header packets"); err != nil {
			return err
		}
	}
	if !a.seenFirst {
		a.idAlone = completed == 1 && len(a.cur) == 0
		a.seenFirst = true
	}
	return nil
}

// headersDone reports whether the header run is complete. Vorbis and Opus have a
// fixed packet count; the FLAC mapping's count field may read "unknown", so its run
// ends where a metadata block sets the last-block flag, as a FLAC decoder does.
func headersDone(k kind, need int, packets [][]byte) bool {
	if k != kindFLAC {
		return len(packets) == need
	}
	if len(packets) < 2 {
		return false // the identification packet carries STREAMINFO; blocks follow it
	}
	last := packets[len(packets)-1]
	return len(last) > 0 && last[0]&0x80 != 0
}

func finishHeaders(hp headerPackets, packets [][]byte, maxElements int, limit int64) (headerPackets, error) {
	hp.id = packets[0]
	if hp.kind == kindFLAC {
		if err := checkFLACID(hp.id); err != nil {
			return hp, err
		}
		blocks, comment, dups, err := splitFLACBlocks(packets[1:], maxElements, limit)
		if err != nil {
			return hp, err
		}
		hp.flacBlocks = blocks
		hp.comment = comment
		hp.dupContent = dups
		return hp, nil
	}
	hp.comment = packets[1]
	if hp.kind == kindVorbis {
		hp.setup = packets[2]
	}
	return hp, nil
}

// detectKind identifies the codec from the identification packet and returns how
// many header packets it has.
func detectKind(pkt []byte) (kind, int, error) {
	switch {
	case bytes.HasPrefix(pkt, vorbisID):
		return kindVorbis, 3, nil
	case bytes.HasPrefix(pkt, opusHead):
		return kindOpus, 2, nil
	case bytes.HasPrefix(pkt, flacID):
		// The FLAC mapping's own count field may read "unknown", so the header run is
		// closed by the last-block flag instead; need is unused for this kind.
		return kindFLAC, 0, nil
	}
	return 0, 0, fmt.Errorf("%w: unrecognized Ogg codec (not Vorbis, Opus, or FLAC)", waxerr.ErrUnsupportedFormat)
}

// decodeFLACPictures decodes the native PICTURE blocks of a FLAC mapping. A
// malformed picture is warned and skipped, but its raw body is kept in the native
// doc and re-emitted on a picture edit.
func (d *doc) decodeFLACPictures(limit int64, warnings *[]core.Warning) {
	pics, malformed, ws := decodeFLACBlockPictures(d.flacBlocks, limit)
	d.pictures = append(d.pictures, pics...)
	d.malformedPictureBlocks = malformed
	*warnings = append(*warnings, ws...)
	for _, b := range d.flacBlocks {
		if b.code > flacBlkPicture && b.code != flacBlkInvalid {
			*warnings = core.Warn(*warnings, core.WarnUnknownBlock,
				fmt.Sprintf("metadata block type %d preserved verbatim", b.code))
		}
	}
}

// decodeComments parses the comment header packet into the vendor string, tag
// comments, and pictures, preserving any trailing padding (Opus). The comment
// list body is shared with FLAC via internal/vorbis; only the per-codec framing
// differs.
func (d *doc) decodeComments(pkt []byte, limit int64, maxElements int, warnings *[]core.Warning) error {
	// Record the raw packet length before splitting off the signature: it is the byte
	// count the header assembler caps, so the write-side whole-packet guard floors at it.
	d.origCommentPacketLen = int64(len(pkt))
	var list []byte
	switch d.kind {
	case kindVorbis:
		if !bytes.HasPrefix(pkt, vorbisComment) {
			return fmt.Errorf("%w: Vorbis comment header signature missing", waxerr.ErrInvalidData)
		}
		list = pkt[len(vorbisComment):]
	case kindFLAC:
		// The mapping requires a VORBIS_COMMENT block, but a stream missing one is read
		// with an empty comment list rather than refused; the writer inserts the block.
		if len(pkt) == 0 {
			return nil
		}
		list = pkt[4:] // strip the FLAC metadata block header
	default: // Opus
		if !bytes.HasPrefix(pkt, opusTags) {
			return fmt.Errorf("%w: OpusTags signature missing", waxerr.ErrInvalidData)
		}
		list = pkt[len(opusTags):]
	}
	vendor, comments, n, err := vorbis.ParseCommentList(list, limit, maxElements)
	if err != nil {
		return err
	}
	d.vendor = vendor
	d.origCommentCount = len(comments)
	// Preserve trailing bytes after the comment list: Opus comment-header padding
	// (RFC 7845 section 5.2). For Vorbis the next byte is the framing bit, which the
	// writer re-adds, so there is nothing to preserve there.
	if d.kind == kindOpus && n < int64(len(list)) {
		d.commentPad = slices.Clone(list[n:])
	}
	for _, cm := range comments {
		if !vorbis.IsPictureComment(cm.Name) {
			d.comments = append(d.comments, cm)
			continue
		}
		// A malformed picture is preserved as an opaque comment and warned. The decode
		// is shared with the FLAC parser.
		pic, derr := vorbis.DecodePictureComment(cm.Value, limit)
		if derr != nil {
			*warnings = core.WarnNamed(*warnings, core.WarnInvalidPicture, derr.Error(), []string{cm.Name})
			d.comments = append(d.comments, cm)
			continue
		}
		d.pictures = append(d.pictures, pic)
		if d.kind == kindFLAC {
			// FLAC's native store is the PICTURE block, so record the comment-sourced
			// subset: the writer materializes these when it re-renders the comment block,
			// which strips the entry.
			d.commentPictures = append(d.commentPictures, pic)
		}
	}
	return nil
}

// properties derives the audio properties: the first link's ([link.track]), but for a chained
// file's length, its links' samples added up at the first's rate, and its bitrate, over every
// link's audio pages.
func (d *doc) properties(r *pageReader, warnings *[]core.Warning) core.Properties {
	last := r.later == nil
	t, nominalBitrate := r.first.track(last && d.truncatedTail, last && d.gaveUp || d.headOnly, warnings)
	r.endLater(d.truncatedTail, d.gaveUp)
	*warnings = append(*warnings, r.measured...)
	if r.sum.links > 0 {
		t.TotalSamples += r.sum.samples
		t.Duration = core.SamplesToDuration(t.TotalSamples, t.SampleRate)
	}
	// Derive the average from the audio page bodies, the same measured figure every
	// other container reports. bitrate_nominal is used only when nothing can be
	// measured (zero duration: an unseekable stream).
	if t.Bitrate == 0 {
		t.Bitrate = core.AverageBitrate(r.first.audioBytes+r.sum.audioBytes, t.Duration.Seconds())
	}
	if t.Bitrate == 0 && nominalBitrate > 0 {
		t.Bitrate = nominalBitrate
	}
	return core.Properties{Container: "Ogg", Tracks: []core.AudioTrack{t}}
}

// rate is the sample rate the link plays at, from its identification header.
func (l *link) rate() int {
	switch id := l.hdr.hp.id; l.hdr.hp.kind {
	case kindFLAC:
		si, _ := vorbis.ParseStreamInfo(streamInfo(kindFLAC, id))
		return si.SampleRate
	case kindVorbis:
		// \x01vorbis(7) | version(4) | channels(1) | sample_rate(4) | ...
		if len(id) >= 16 {
			return int(binary.LittleEndian.Uint32(id[12:16]))
		}
		return 0
	}
	return 48000 // Opus always decodes at 48 kHz; the input rate is informational
}

// track measures the link as it plays alone, from its identification header and its granule
// positions: it lasts from the position it starts at to the last. The file ends inside one of its
// pages with cut, and the read left pages of it unread with gaveUp. nominalBitrate is the Vorbis
// identification header's encoder target, the fallback when nothing can be measured.
func (l *link) track(cut, gaveUp bool, warnings *[]core.Warning) (t core.AudioTrack, nominalBitrate int) {
	hp := l.hdr.hp
	t = core.AudioTrack{Codec: hp.kind.String(), SampleRate: l.rate()}
	span := uint64(0)
	if l.lastGranule > l.start {
		span = l.lastGranule - l.start
	}
	// The samples the last page added; positions that go down add nothing.
	lastPage := uint64(0)
	if l.lastGranule > l.prevGranule {
		lastPage = l.lastGranule - l.prevGranule
	}
	switch hp.kind {
	case kindFLAC:
		// STREAMINFO describes the track; its sample count, when it states one, beats what the
		// pages hold unless that is less: by more than a page, or the stream ends inside one, or
		// they hold no granule of audio. Pages the read did not reach say nothing of it.
		body := streamInfo(kindFLAC, hp.id)
		if si, err := vorbis.ParseStreamInfo(body); err == nil {
			t = si
		}
		if vorbis.PlaceholderTotal(body) {
			t.TotalSamples = 0
		}
		short := !gaveUp && span < t.TotalSamples && (cut || t.TotalSamples-span > lastPage)
		if short && !cut {
			*warnings = core.Warn(*warnings, core.WarnTruncatedAudio, fmt.Sprintf(
				"STREAMINFO declares %d samples, but the pages hold %d; file may be truncated, or cut from a longer stream", t.TotalSamples, span))
		}
		if t.TotalSamples == 0 || short {
			t.TotalSamples = span
			t.Duration = core.SamplesToDuration(span, t.SampleRate)
		}
	case kindVorbis:
		// \x01vorbis(7) | version(4) | channels(1) | sample_rate(4) |
		// bitrate_max(4) | bitrate_nominal(4) |...
		if len(hp.id) >= 16 {
			t.Channels = int(hp.id[11])
		}
		// bitrate_nominal is the encoder's target, not the delivered rate (on a VBR file
		// it can read several times higher).
		if len(hp.id) >= 24 {
			nominalBitrate = int(int32(binary.LittleEndian.Uint32(hp.id[20:24])))
		}
		t.TotalSamples = span
		t.Duration = core.SamplesToDuration(span, t.SampleRate)
	default: // Opus
		// OpusHead(8) | version(1) | channels(1) | pre_skip(2) | input_rate(4) |
		// output_gain(2) | mapping_family(1).
		var preSkip uint64
		if len(hp.id) >= 12 {
			t.Channels = int(hp.id[9])
			preSkip = uint64(binary.LittleEndian.Uint16(hp.id[10:12]))
		}
		t.OutputGain = opusOutputGain(hp.id)
		if span > preSkip {
			t.TotalSamples = span - preSkip
			t.Duration = core.SamplesToDuration(t.TotalSamples, t.SampleRate)
		}
	}
	return t, nominalBitrate
}

package flac

import (
	"context"
	"fmt"
	"slices"

	"github.com/colespringer/waxlabel/internal/bits"
	"github.com/colespringer/waxlabel/internal/core"
	"github.com/colespringer/waxlabel/internal/id3"
	"github.com/colespringer/waxlabel/internal/tail"
	"github.com/colespringer/waxlabel/internal/vorbis"
	"github.com/colespringer/waxlabel/waxerr"
)

var flacMagic = []byte("fLaC")

// Parse reads FLAC metadata into a Media. Native doc is the edit base; TagSet and
// typed fields are derived from it.
func (Codec) Parse(ctx context.Context, src core.ReaderAtSized, opts core.ParseOptions) (*core.Media, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	size := src.Size()
	limit := opts.Limits.MaxAllocBytes

	d := &doc{}

	// Stray leading ID3v2, preserved.
	stray, flacStart, warnings, err := id3.ReadFrontStray(src, size, limit, opts.Limits.MaxElements, Codec{}, "FLAC", opts.Leading, nil)
	if err != nil {
		return nil, err
	}
	d.stray, d.flacStart = stray, flacStart

	c := bits.NewCursorAt(src, d.flacStart, size-d.flacStart, limit)
	magic := c.Bytes(4)
	if err := bits.Fatal(c.Err()); err != nil {
		return nil, err
	}
	if string(magic) != string(flacMagic) {
		return nil, fmt.Errorf("%w: missing fLaC marker", waxerr.ErrInvalidData)
	}

	maxElements := opts.Limits.MaxElements
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := bits.CheckElementCap(len(d.blocks), maxElements, "FLAC metadata blocks"); err != nil {
			return nil, err
		}
		h0 := c.Byte()
		length := c.U24BE()
		if c.Err() != nil {
			// Keep cursor sentinel (e.g. ErrSizeTooLarge) via %w.
			return nil, fmt.Errorf("truncated block header: %w", c.Err())
		}
		code := h0 & 0x7F
		last := h0&0x80 != 0
		if code == blkInvalid {
			return nil, fmt.Errorf("%w: invalid block type 127", waxerr.ErrInvalidData)
		}
		body := c.Bytes(int64(length))
		if c.Err() != nil {
			return nil, fmt.Errorf("truncated %s block: %w", blockName(code), c.Err())
		}
		d.blocks = append(d.blocks, block{code: code, body: body})
		if last {
			break
		}
	}
	d.audioStart = c.Pos()

	if len(d.blocks) == 0 || d.blocks[0].code != blkStreamInfo {
		return nil, fmt.Errorf("%w: STREAMINFO must be the first block", waxerr.ErrInvalidData)
	}
	streamInfo, err := parseStreamInfo(d.blocks[0].body)
	if err != nil {
		return nil, err
	}
	d.streamInfo = streamInfo

	// The tail after the frames: legacy tags in any order, and junk, copied on write; none starts
	// inside the metadata. The frames end where the walk of their tail places the last one. When a tag
	// sits before the tags at the end of the file, the end is asked again over the file as a strip
	// leaves it, and the walk's length and warnings come from the last asking.
	var walkWarnings []core.Warning
	samples := streamInfo.TotalSamples
	placeholder := vorbis.PlaceholderTotal(d.blocks[0].body)
	d.layout, err = tail.ScanLegacy(src, size, d.audioStart, d.audioStart, limit, maxElements, func(in core.ReaderAtSized, boundary int64) (int64, error) {
		w, err := audioEnd(ctx, in, d.audioStart, boundary, streamInfo, placeholder, limit)
		walkWarnings, samples = w.warnings, w.samples
		return w.end, err
	}, nil)
	if err != nil {
		return nil, err
	}

	media := &core.Media{Format: core.FormatFLAC, Native: d}

	// First Vorbis comment block wins; warn on extras.
	var vcWarnings []core.Warning
	vcCount := 0
	for _, b := range d.blocks {
		if b.code != blkVorbisComment {
			continue
		}
		vcCount++
		if vcCount > 1 {
			vcWarnings = core.Warn(vcWarnings, core.WarnMultipleVorbisComment,
				"more than one Vorbis comment block; the first is authoritative and the extras are dropped if the file is rewritten")
			// Writer grades extras against what it stores; unparseable extras stay silent.
			if _, extra, err := parseVorbisComment(b.body, limit, maxElements); err == nil {
				lose, _ := projectComments(extra)
				d.dupContent = append(d.dupContent, core.DuplicateContent{Tags: lose})
			}
			continue
		}
		vendor, comments, err := parseVorbisComment(b.body, limit, maxElements)
		if err != nil {
			return nil, err
		}
		d.vendor = vendor
		d.comments = comments
		d.origCommentCount = len(comments)
	}

	// Legacy tags into family entries (not canonical), the tail's then the leading ID3v2's; conflicts
	// flagged. Their content goes in file order. Opaque when either holds content the entries cannot
	// carry, or bytes follow the leading tag, that a strip cannot prove redundant; uncarried where
	// nothing carries it.
	media.Tags, media.Families = projectComments(d.comments)
	tailWarnings, audioLen := d.layout.Project(media, d.audioStart, "after the FLAC stream")
	lead := id3.LegacyV2Families(media.Tags, stray, maxElements)
	d.strayRead = lead.Read
	media.Families = append(media.Families, lead.Families...)
	media.Legacy = slices.Concat(lead.Content, media.Legacy)
	behind := d.flacStart > int64(len(d.stray.Raw))
	media.LegacyOpaqueContent = media.LegacyOpaqueContent || lead.Opaque || behind
	media.LegacyUncarried = media.LegacyUncarried || lead.Uncarried || behind
	if w, ok := d.stray.Warning(d.layout.StripRefusal()); ok {
		warnings = slices.Insert(warnings, 0, w)
	}
	warnings = slices.Concat(warnings, lead.Warnings, tailWarnings, walkWarnings, vcWarnings)
	owned := vorbis.ProjectOwned(d.comments)
	media.Chapters, media.SyncedLyrics = owned.Chapters, owned.SyncedLyrics
	media.Substituted = core.NewSubstitutedText(vorbis.SubstitutedValues(d.comments), owned.SubstitutedTitles, owned.SubstitutedLyrics)
	warnings = append(warnings, vorbis.EncoderNoise(d.vendor, d.comments)...)
	warnings = append(warnings, vorbis.InvalidKeyWarnings(d.comments)...)
	warnings = append(warnings, vorbis.InvalidTextWarnings(d.comments)...)
	warnings = append(warnings, owned.Warnings...)

	// Malformed picture: warn, skip from Media.Pictures, keep raw body for re-emit.
	for _, b := range d.blocks {
		if b.code != blkPicture {
			continue
		}
		p, err := parsePictureBlock(b.body, limit)
		if err != nil {
			warnings = core.Warn(warnings, core.WarnInvalidPicture, err.Error())
			d.malformedPictureBlocks = append(d.malformedPictureBlocks, b.body)
			continue
		}
		media.Pictures = append(media.Pictures, p)
	}

	// Base64 METADATA_BLOCK_PICTURE comments (Ogg-style). Decode, strip from tags,
	// record for materialization on rewrite.
	var commentPics []core.Picture
	var picWarnings []core.Warning
	d.comments, commentPics, picWarnings = extractCommentPictures(d.comments, limit)
	d.commentPictures = commentPics
	media.Pictures = append(media.Pictures, commentPics...)
	warnings = append(warnings, picWarnings...)
	// media.Pictures keeps stored MIME/dimensions (edit/write source). Sniffed type
	// is applied at display (Document.Pictures / lint via core.ProjectPictures).

	for _, b := range d.blocks {
		if b.code > blkPicture && b.code != blkInvalid {
			warnings = core.Warn(warnings, core.WarnUnknownBlock,
				fmt.Sprintf("metadata block type %d preserved verbatim", b.code))
		}
	}

	track := streamInfo
	track.TotalSamples, track.Duration = samples, core.SamplesToDuration(samples, track.SampleRate)
	track.Bitrate = core.AverageBitrate(audioLen, track.Duration.Seconds())
	media.Properties = core.Properties{Container: "FLAC", Tracks: []core.AudioTrack{track}}

	media.Warnings = warnings
	if err := core.SetIdentity(src, media); err != nil {
		return nil, err
	}
	core.SyncTextItems(media)
	return media, nil
}

// extractCommentPictures splits METADATA_BLOCK_PICTURE comments out. Malformed
// picture comments stay verbatim and are warned (same as Ogg via vorbis). Fast path
// returns the input unchanged when none are present.
func extractCommentPictures(comments []comment, limit int64) (kept []comment, pics []core.Picture, ws []core.Warning) {
	has := false
	for _, cm := range comments {
		if vorbis.IsPictureComment(cm.Name) {
			has = true
			break
		}
	}
	if !has {
		return comments, nil, nil
	}
	kept = make([]comment, 0, len(comments))
	for _, cm := range comments {
		if !vorbis.IsPictureComment(cm.Name) {
			kept = append(kept, cm)
			continue
		}
		// Shared with Ogg so decode and invalid-base64 wording stay aligned.
		pic, err := vorbis.DecodePictureComment(cm.Value, limit)
		if err != nil {
			ws = core.WarnNamed(ws, core.WarnInvalidPicture, err.Error(), []string{cm.Name})
			kept = append(kept, cm)
			continue
		}
		pics = append(pics, pic)
	}
	return kept, pics, ws
}

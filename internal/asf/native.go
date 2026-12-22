package asf

import (
	"fmt"
	"slices"
	"time"

	"github.com/colespringer/waxlabel/internal/core"
	"github.com/colespringer/waxlabel/internal/id3"
	"github.com/colespringer/waxlabel/waxerr"
)

// objectSummary is one header child for the native view.
type objectSummary struct {
	id   guid
	size int
}

func cloneSummaries(s []objectSummary) []objectSummary { return slices.Clone(s) }

// doc is the ASF native document: audio description and header object list.
// No preservation state (ASF is never rewritten); see refuseWrite.
type doc struct {
	objects   []objectSummary
	pictures  []core.Picture
	headerEnd int64
	// dataStart/dataEnd: Data Object media packets, those the file holds of one it cuts, and to
	// [unsizedEnd] of one whose size is unset. Zero when not located (unknown extent; do not guess
	// rest-of-file).
	dataStart int64
	dataEnd   int64
	size      int64

	duration time.Duration
	// samples is what a decoder makes of the frames a file holds whose packets measure it, which
	// duration follows from; 0 where they are not counted.
	samples    uint64
	maxBitrate uint32
	// minPacket and maxPacket bound the data packets' size; equal, every packet is that long.
	minPacket, maxPacket uint32
	// noFileID says File Properties' File ID is zero, as ffmpeg's muxer writes it.
	noFileID bool
	// broadcast is the File Properties Broadcast flag: the file was written as it was sent, its sizes,
	// packet counts and durations unset.
	broadcast bool

	// preroll from File Properties; subtracted when projecting markers.
	preroll time.Duration
	// markers as stored (preroll still in presentation times). Chapters projects them.
	markers []marker

	haveAudio bool
	video     bool // a video stream shares the packets
	stream    byte // the audio stream's number
	// encrypted reports Windows Media DRM's Content Encryption or Extended Content Encryption object in
	// the header: the payloads are ciphertext.
	encrypted     bool
	formatTag     uint16
	channels      int
	sampleRate    int
	byteRate      int
	blockAlign    int
	bitsPerSample int
	extra         []byte // the codec extra bytes behind WAVEFORMATEX, never modified
	// losslessDepth from WMA Lossless codec extra bytes (0 if N/A). Shadows
	// bitsPerSample on the track only; digest salt stays the stored structure.
	losslessDepth int
	// waveFormat: first 16 WAVEFORMATEX bytes as stored (essence-digest salt).
	waveFormat [16]byte

	// ahead is the stray leading ID3v2 tag ahead of the Header Object, which every offset counts
	// from.
	ahead id3.StrayAhead
}

// marker is one Marker Object entry.
type marker struct {
	at   time.Duration
	desc string
}

func (d *doc) Format() core.Format { return core.FormatWMA }

// chapters projects markers onto the playback timeline (subtract preroll; clamp
// at 0). Sorted by start, stably, so equal-time markers keep file order.
func (d *doc) chapters() []core.Chapter {
	if len(d.markers) == 0 {
		return nil
	}
	chs := make([]core.Chapter, 0, len(d.markers))
	for _, m := range d.markers {
		chs = append(chs, core.Chapter{Start: max(0, m.at-d.preroll), Title: m.desc})
	}
	core.SortChaptersByStart(chs)
	return chs
}

// refuseWrite explains why ASF cannot be rewritten. Shared by Plan and
// Capabilities so advertised capability and write outcome cannot diverge.
// Uses ErrUnsupportedFormat (not ErrUnsupportedTag).
func refuseWrite() error {
	return fmt.Errorf("%w: WaxLabel reads WMA/ASF but does not write it; save to another format instead",
		waxerr.ErrUnsupportedFormat)
}

// Clone deep-copies so Document accessors stay detached.
func (d *doc) Clone() core.NativeDoc {
	c := *d
	c.objects = cloneSummaries(d.objects)
	c.pictures = core.ClonePictures(d.pictures)
	c.markers = slices.Clone(d.markers)
	c.ahead = d.ahead.Clone()
	return &c
}

// StrayAhead is the stray leading tag ahead of the Header Object ([id3.FrontedDoc]).
func (d *doc) StrayAhead() *id3.StrayAhead { return &d.ahead }

// CopyRefusal is [refuseWrite]: no ASF file is written, one a strip leaves as it is included
// ([id3.FrontedDoc]).
func (d *doc) CopyRefusal() error { return refuseWrite() }

// Describe summarizes header objects for dump/native views, a stray leading tag first.
func (d *doc) Describe() []core.NativeEntry {
	out := d.ahead.Entries()
	for _, o := range d.objects {
		out = append(out, core.NativeEntry{Kind: objectName(o.id), Size: o.size})
	}
	for range d.pictures {
		out = append(out, core.NativeEntry{Kind: "WM/Picture", Note: "embedded picture"})
	}
	out = append(out, core.NativeEntry{
		Kind: "data", Size: int(d.dataEnd - d.dataStart), Note: codecName(d.formatTag),
	})
	return out
}

// objectName is the spec name for a header object (opaque if unknown).
func objectName(id guid) string {
	switch id {
	case guidFileProps:
		return "File Properties"
	case guidStreamProps:
		return "Stream Properties"
	case guidHeaderExt:
		return "Header Extension"
	case guidContentDesc:
		return "Content Description"
	case guidExtContentDesc:
		return "Extended Content Description"
	case guidMetadata:
		return "Metadata"
	case guidMetadataLibrary:
		return "Metadata Library"
	case guidMarker:
		return "Marker"
	case guidCodecList:
		return "Codec List"
	case guidStreamBitrate:
		return "Stream Bitrate Properties"
	case guidContentEncryption:
		return "Content Encryption"
	case guidExtContentEncryption:
		return "Extended Content Encryption"
	}
	return "header object"
}

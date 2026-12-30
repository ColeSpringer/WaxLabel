package waxlabel

import "github.com/colespringer/waxlabel/internal/core"

// DefaultMaxSourceBytes is the default ceiling [OpenSource] applies when
// buffering a non-seekable stream (2 GiB). Exceeding it fails with
// [waxerr.ErrInputTooLarge]; [WithMaxSourceBytes](0) lifts the cap. CLI uses the
// same default for stdin via --max-size.
const DefaultMaxSourceBytes = core.DefaultMaxSourceBytes

// Option types are distinct per phase so a wrong-phase option fails at compile time.
type (
	// ParseOption configures Parse, ParseFile, and OpenSource.
	ParseOption func(*core.ParseOptions)
	// WriteOption configures Prepare and save destinations.
	WriteOption func(*core.WriteOptions)
	// HashOption configures audio-essence hashing.
	HashOption func(*hashOptions)
)

// WithLimits sets allocation and recursion limits for untrusted input. A zero
// field uses the default for that field (not unlimited). Every format refuses a
// structure it cannot read whole within MaxAllocBytes with [waxerr.ErrSizeTooLarge],
// except a Musepack SV8 chapter packet, which is skipped with a warning; a very
// small limit refuses even fixed-size records.
func WithLimits(l Limits) ParseOption {
	return func(o *core.ParseOptions) {
		d := core.DefaultParseOptions().Limits
		// Non-positive means unset: use default.
		if l.MaxAllocBytes <= 0 {
			l.MaxAllocBytes = d.MaxAllocBytes
		}
		if l.MaxDepth <= 0 {
			l.MaxDepth = d.MaxDepth
		}
		if l.MaxElements <= 0 {
			l.MaxElements = d.MaxElements
		}
		o.Limits = l
	}
}

// WithMaxSourceBytes bounds how many bytes [OpenSource] buffers from a
// non-seekable stream. n <= 0 disables the cap. Default is [DefaultMaxSourceBytes].
// No effect on [Parse] or [ParseFile].
func WithMaxSourceBytes(n int64) ParseOption {
	return func(o *core.ParseOptions) { o.MaxSourceBytes = n }
}

// WithSourceName sets the display name in "could not identify" diagnostics
// (e.g. original name for buffered stdin). Display-only; detection uses bytes.
func WithSourceName(name string) ParseOption {
	return func(o *core.ParseOptions) { o.SourceName = name }
}

// WithUnmeasuredAudio reads the metadata without measuring the audio, for a caller that wants the
// tags, pictures, chapters or lyrics and no length: no cluster, packet, page, block or frame is read
// for one. TotalSamples, Duration and Bitrate read 0 in every format. Tags, families, legacy
// content, pictures, chapters, lyrics and their warnings read as without it, and so do a track's
// codec, profile, rate and channels.
//
// Not reported, since only a walk of the audio shows it: [WarnTruncatedAudio] and
// [WarnTrailingBytes] that frames, packets, pages or blocks show; the count of ID3 tags between
// joined MP3 streams; [WarnPageGap]; [WarnChainedStream]; lint's chapter-past-duration. An Ogg
// file's stray-leading-id3 warning does not say what a write would do. Where only a walk finds the
// audio's end (ADTS, Ogg), the audio is taken to run to the tags that end the file, so a file with
// other bytes there has another fingerprint ([Document.Identity]), and an ID3v1 tag that only the
// audio's end tells from audio, as Debian's id3v2 writes for a title in Cyrillic, is not read. Nor is
// an APE tag amid the audio of an ADTS file joined of chapters that each end with one, but for those
// in the last 64 KiB ahead of the tags that end the file. An ID3 chapter at or past the end of the
// audio keeps its stored end where only frames give the length.
//
// Still stepped are the headers that lead to metadata or to the audio's end: a Matroska file's
// top-level elements, one read a Cluster, and every child of a Cluster of unknown size, as a
// browser's recording has; a Musepack SV8 stream's packets, its chapters among them; and a WavPack
// stream's blocks where the last ones do not settle its end. An MP4's sample tables and fragments,
// metadata themselves, are read as without it. A Matroska file of low bitrate has many small
// Clusters, so from a disk that streams faster than it seeks it can take longer than with its audio
// measured, unless it is cached.
//
// The Document is for reading ([Document.Unmeasured]): [Editor.Prepare], a transfer from or onto it
// and [Document.HashAudioEssence] refuse with [waxerr.ErrUnmeasured].
func WithUnmeasuredAudio() ParseOption {
	return func(o *core.ParseOptions) { o.Unmeasured = true }
}

// WithPadding sets post-metadata padding and marks it explicit so a
// padding-only change is still realized. Where padding needs a structure the
// file lacks (an MP4 with no ilst), only a floor (Min) creates it.
func WithPadding(p PaddingPolicy) WriteOption {
	return func(o *core.WriteOptions) {
		o.Padding = p
		o.PaddingExplicit = true
	}
}

// WithLegacyPolicy sets legacy-container handling. [LegacyStrip] removes them whatever values
// they alone hold, which the plan warns of ([WarnLegacyStripDropped]); a strip whose output would
// not read back with the same audio, or could lose some, is refused. On WAV and AIFF it moves
// the LIST/INFO and native text chunk values into the ID3 chunk and removes those
// chunks. [Document.PlanLintFix] never chooses strip when that would destroy unique data, and
// ahead of a WAV or AIFF removes a stray leading ID3v2 tag alone, the chunks left as they are.
func WithLegacyPolicy(p LegacyPolicy) WriteOption {
	return func(o *core.WriteOptions) { o.Legacy = p }
}

// WithPreserveModTime keeps mtime across save-back (default updates mtime).
func WithPreserveModTime() WriteOption {
	return func(o *core.WriteOptions) { o.PreserveModTime = true }
}

// WithNoReplace makes [SaveAsFile] refuse to replace a file at its path, including one that
// appears while the write runs: the error satisfies errors.Is(err, fs.ErrExist). On a filesystem
// without hard links (FAT, exFAT, some network shares) a file that appears in the last moment
// before the rename can still be replaced.
func WithNoReplace() WriteOption {
	return func(o *core.WriteOptions) { o.NoReplace = true }
}

// WithLockWait runs fn once when an in-place save has waited about a second for another process
// to release its lock on the file, so a caller can say why the save is not done.
func WithLockWait(fn func()) WriteOption {
	return func(o *core.WriteOptions) { o.LockWait = fn }
}

// WithVerifyEssence adds an audio check to the read-back every write runs: the output's essence,
// as a fresh parse finds it, must hash to the source's and sit where the plan placed it, whatever
// limits the Document was parsed under. SaveBack and SaveAsFile check the temp before the rename;
// WriteTo checks before streaming.
func WithVerifyEssence() WriteOption {
	return func(o *core.WriteOptions) { o.VerifyEssence = true }
}

// WithNumericGenre writes a recognized genre as its numeric reference where
// supported (e.g. ID3 TCON). Default writes the canonical name.
func WithNumericGenre() WriteOption {
	return func(o *core.WriteOptions) { o.NumericGenre = true }
}

// WithUnrecognizedPictures allows embedding a picture [IsRecognizedImage]
// rejects. Default refuses such AddPicture payloads. Pre-existing file pictures
// on a tags-only edit are unaffected.
func WithUnrecognizedPictures() WriteOption {
	return func(o *core.WriteOptions) { o.AllowUnrecognizedPictures = true }
}

// WithStripEncoderStamp drops removable transcoder stamps: WAV ISFT, Ogg/Opus/FLAC
// vendor string (rewritten to a neutral value; vendor is mandatory) and every
// file-level Matroska ENCODER SimpleTag holding one (the Info's MuxingApp and
// WritingApp are no tags and stay). Judged per-field by [IsTranscoderStamp]. Does
// not override an edit that sets [tag.Encoder].
func WithStripEncoderStamp() WriteOption {
	return func(o *core.WriteOptions) { o.StripEncoderStamp = true }
}

// WithWebMSubset narrows a file-less Matroska [CapabilitiesFor] query to WebM
// (no cover attachments). Write path ignores it.
func WithWebMSubset() WriteOption {
	return func(o *core.WriteOptions) { o.WebMSubset = true }
}

// WithAllowUnsupportedDrop makes [Editor.Prepare] drop an edit of a kind of item the file's
// format has nowhere to put, with a warning, and plan the rest: chapters, synced lyrics or an
// output gain where it stores none, a cover in WebM, a picture it cannot label (an image
// format an MP4 cover has no type for, a link or other non-image in an APE tag or Matroska),
// a picture no slot of an APE tag is left for. Without it each is refused with
// [waxerr.ErrUnsupportedTag]. An added picture it cannot label goes as [WithAllowUnwritableDrop]
// drops one: a replacement puts back what it took the place of, and [Editor.ClearPictures] with
// every added picture dropped leaves the file's pictures. An item of a kind the format does
// store, which it cannot hold as given, is [WithAllowUnwritableDrop]'s. CLI passes this for
// set/plan; --strict promotes the drop warning to failure.
func WithAllowUnsupportedDrop() WriteOption {
	return func(o *core.WriteOptions) { o.AllowUnsupportedDrop = true }
}

// WithAllowUnwritableDrop makes [Editor.Prepare] drop each item of an authored edit that no
// writer stores as given, with a warning that says why, and plan the rest. An edit fed from a
// caller's own model then loses what a copy of the same items loses
// ([Document.PrepareTransfer]). Without it each is refused. The file keeps what it held in
// the place of a dropped item:
//
//   - A key that is not valid ([tag.Key.Valid]), or one the edit writes whose values hold a
//     NUL byte or invalid UTF-8, or are past the size the format states for one value: every
//     operation on the key ([WarnValueDropped], its Keys the key as authored).
//   - A comment or lyric given a description or language of such text, or a comment under a
//     description that names machine data: the edit of COMMENT or LYRICS ([WarnValueDropped]).
//   - An added picture that is a second file icon of its type, past the size the format
//     states for one picture, or no recognized image where [WithUnrecognizedPictures] is not
//     set: that picture ([WarnPictureUnsupported]). An added picture's description of such
//     text is cleared and the picture kept ([WarnPictureMetadataDropped]).
//   - A chapter list with such text in a chapter the file does not hold, a start before zero,
//     an end before its start, or more chapters than the format stores: the whole list, since
//     a chapter left out moves the end of the one before it ([WarnChaptersUnsupported]).
//   - A synced lyrics set the file does not hold with such text: that set. Where more sets
//     are left than the format stores: all of them ([WarnSyncedLyricsUnsupported]).
//   - An output gain outside its signed 16-bit field, or one an R128 tag cannot be rebased
//     for: the gain edit ([WarnOutputGainUnsupported]).
//
// A chapter list or the synced lyrics dropped whole take the clear before them along. Pictures
// have no such operations to drop, so: a picture [Editor.ReplacePictures] placed puts back the
// pictures it took the place of when it is dropped; [Editor.RemovePictures] is the caller's own
// removal and stands, also beside an added picture that is dropped; and [Editor.ClearPictures]
// followed by adds sets the whole set, so with every added picture dropped the file keeps its
// pictures, and with one stored the set is what is stored. What a dropped replacement puts back
// is held to no picture call after it: a later RemovePictures or ReplacePictures never saw it, so
// it stays even where one of them would have matched it.
//
// Still refused: a kind of item the format has nowhere to put, which is
// [WithAllowUnsupportedDrop]'s; a limit on what items share, or on a count
// ([waxerr.ErrContentTooLarge], [waxerr.ErrPictureTooLarge]): a tag, block or item they can pass
// together while each fits, the size of an ID3v2 tag, a WAV, AIFF or MP4 file the write would
// take past the 4 GiB its 32-bit sizes and offsets reach, the memory an Ogg rewrite takes to
// renumber its pages, or the number of comments, frames or items; a part of the file the read
// limits cut short, or that the write reads again past them ([waxerr.ErrSizeTooLarge]); and a
// file too damaged to take the item, such as a Matroska title with no Info element. For a file
// with no audio, or one that cannot be written, nothing is dropped. A transfer has graded its
// items already and applies this to the chapters set on it ([Transfer.SetChapters]).
func WithAllowUnwritableDrop() WriteOption {
	return func(o *core.WriteOptions) { o.AllowUnwritableDrop = true }
}

// WithKeepR128Gains leaves R128_* untouched when changing output gain, instead
// of rebasing per RFC 7845. Prepare warns output-gain-r128-tags for each kept tag.
func WithKeepR128Gains() WriteOption {
	return func(o *core.WriteOptions) { o.KeepR128Gains = true }
}

// WithID3MultiValue selects how an ID3v2.3 tag stores a multi-valued field: the tag a
// new MP3 gets, and an existing v2.3 tag in any container. ID3v2.4 always NUL-separates.
func WithID3MultiValue(p ID3MultiValuePolicy) WriteOption {
	return func(o *core.WriteOptions) { o.ID3Multi = p }
}

// Policy presets bundle write options. Apply one first, then override:
//
//	plan, _:= ed.Prepare(waxlabel.Preserve, waxlabel.WithVerifyEssence())
var (
	// Preserve is the default: keep legacy, reuse padding in place.
	Preserve WriteOption = func(o *core.WriteOptions) {
		o.Legacy = core.LegacyPreserve
		o.Padding = core.DefaultPadding
	}
	// Compatible favors maximum reader compatibility.
	Compatible WriteOption = func(o *core.WriteOptions) {
		o.Legacy = core.LegacyPreserve
		o.Padding = core.PaddingPolicy{Target: 4096, Max: 1 << 20, ReuseInPlace: true}
		o.PaddingExplicit = true
	}
	// Minimal: no padding where the caller sets it, strip legacy (unconditional; warns if
	// unique data lost).
	Minimal WriteOption = func(o *core.WriteOptions) {
		o.Legacy = core.LegacyStrip
		o.Padding = core.PaddingPolicy{Target: 0, Max: 0}
		o.PaddingExplicit = true
	}
)

func resolveParseOptions(opts []ParseOption) core.ParseOptions {
	o := core.DefaultParseOptions()
	for _, fn := range opts {
		fn(&o)
	}
	return o
}

func resolveWriteOptions(opts []WriteOption) core.WriteOptions {
	o := core.DefaultWriteOptions()
	for _, fn := range opts {
		fn(&o)
	}
	return o
}

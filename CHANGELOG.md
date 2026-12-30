# Changelog

All notable changes to this project are documented here.

## [1.16.0]

### Added

- `Key.DescribesContainer()`, for a caller that copies audio packets into another container: of the
  keys `DescribesOwnAudio` reports, those that name a container and not the audio, as an MP4's brand
  and handler, a Matroska track's statistics and the SDK that wrote a WMA. `copy` is unchanged.
- `tag.SplitIDList`, `tag.NormalizeIDLists`, `tag.ParsePerformer` and `PerformerCredit.String()`.

### Changed

- The musicians of an ID3 tag are `PERFORMER`, as in every other format: Picard's `TMCL` in ID3v2.4,
  and in v2.3 the pairs of `IPLS` that are no production credit, read as `Ann (guitar)`. The custom
  key `TMCL`, which listed them as `guitar`, `Ann`, is gone. Performers are written there too, not to
  `TXXX:PERFORMER`, which still reads and moves with the next edit of them. In v2.3 they stay in it
  where one has a production role, as `Rudy (engineer)`, whom the one list would make the `ENGINEER`.
- A `MIXARTIST` field is `REMIXER`, in every format: Picard and Mp3tag name the remixer so in the APEv2
  tag of a WavPack, Musepack or Monkey's Audio file, and Mp3tag in a FLAC. It read as a custom key,
  and an edit of `REMIXER` put a second item beside it. A new remixer in an APEv2 tag is `MixArtist`.

### Fixed

- MP3 or ADTS AAC chapters that Debian's `id3v2` tagged with a title in Cyrillic, or one with a
  curly quote or a dash, read whole when joined: three of 60 s read 60. Such a title leaves control
  bytes in the ID3v1 tag, which passed for junk. At the end of a file it now reads as the ID3v1 tag
  it is, a strip removes it, and it no longer conflicts with the title it was cut from.
- ADTS AAC chapters joined that each end with an APE tag, as Mp3tag writes one, read whole: of forty,
  37 s of 12 minutes were read, the rest was reported as trailing bytes and a strip was refused. Each
  tag is legacy, as the last one is, and a strip removes them all. A join that breaks off in its last
  chapter warns `truncated-audio`, as it does without such tags.
- A join in which one MP3 chapter is a download that broke off is as long as its parts, wherever in a
  frame the cut fell, also ahead of a chapter with neither tag nor header, as speech services send
  them: with the first of five cut, 60 of 273 s were read, with a later one 25 ms too many.
- An MP3 whose frames are counted one by one, as one with no header or a cut chapter in it, reports
  the bytes between them that belong to none as `trailing-bytes` wherever they lie, a torn place or an
  APE tag between chapters; it did so for the last 64 KiB alone.
- An MP3 joined of chapters at several sample rates reads all of them: of one at 24 kHz and one at
  44.1, 47.8 of 85.6 s were read. The length, counted at the first one's rate, and the bitrate are
  those of all, the other properties the first one's, and the file warns `chained-stream`.
- An ADTS AAC stream that lost bytes on the way, as a radio rip does, reads on where its frames go
  on, in another format too, as behind a station's intro: 5.9 of 11.6 s were read. The bytes of the
  torn frame are reported `trailing-bytes` and stay in the audio, frames at another sample rate are
  counted at the first one's, and a change of format warns `chained-stream`.
- An MP3 whose header counts only the first part of it, kept over a longer stream, no longer counts
  the rest twice.
- Where the audio was taken to end early, as in such tagged chapters joined, in the join of 24 and
  44.1 kHz and in the torn AAC stream, its digest covers the rest now, so it is a new one.
- MusicBrainz artist, album artist and work ids joined in one field, with `/` as Picard and beets
  write several in ID3v2.3, or with `;` as ffmpeg does on the way from FLAC to Opus, MP3 or Matroska,
  read as ids of their own. The field stays as stored until it is edited. Two work ids lint as
  `single-valued-multi`, as two stored apart do.
- `Editor.SetTags` leaves alone what a field already says, so writing `Document.Fields` back, or
  back with one field changed, changes that one alone. Of a second album artist or work id it kept
  the first, a track number `04` became `4`, and an M4A whose track has tags of its own lost them.
- In a WavPack, Musepack or Monkey's Audio file an edit of `CATALOG`, the name taggers give the
  item, sets `CATALOGNUMBER`, as which that item reads; `--set CATALOG=x` put another item beside
  it on every run. In other formats `CATALOG` stays a field of its own, as the UPC of a cue sheet.
- `Tags.Performers` keeps a role that holds parentheses whole, `Ann (guitar (solo))` is Ann on
  `guitar (solo)`, and takes one only behind a space: `f(x)` is a name.

## [1.15.0]

### Added

- `WithUnmeasuredAudio()`, for a caller that wants tags, pictures, chapters or lyrics and no length:
  a parse reads none of the audio to measure it, and lengths and bitrates read 0. An hour of WMA
  takes 6 reads where it took 19,386, one of ADTS or headerless MP3 some 200 KiB at most where it
  was read whole, and a Matroska movie one read a cluster. Such a document is for reading only:
  `Document.Unmeasured` reports it, and a write, a transfer or an audio hash refuses with
  `waxerr.ErrUnmeasured` (exit 2, `unmeasured`).

### Changed

- `copy` leaves out an encoder's settings and the encoding person under the names other tools give
  them: `ENCODER SETTINGS` (dBpoweramp), `ENCODING SETTINGS` and `ENCODED BY` (foobar2000),
  `ENCODERSETTINGS` (Mp3tag, Picard), and `ENCODER_SETTINGS` and `ENCODING_SETTINGS` (Matroska).
- `export-picture` no longer measures the audio. A Matroska file of low bitrate can take longer from
  a disk that streams faster than it seeks: an hour of Opus, not in the page cache, took 0.1 s where
  it took 0.02.
- A chained Ogg file, as an Icecast rip is, is no longer read whole: a parse reads its page headers.
  Its `Identity` fingerprint is a new one, so a caller that keeps them sees such a file change once.
- A Matroska or WebM file takes about a sixth fewer reads to parse, a third fewer in an audio file.

### Fixed

- A long film with a few subtitle tracks reads: past some 14,000 cue points in its Matroska index,
  one a line of subtitles, a file `mkvmerge` wrote was `invalid-data`. In one ffmpeg wrote, an edit
  that moved the clusters left the later cue points where they were, so a seek landed seconds off;
  all of them move now. A file an earlier version edited so needs a remux.
- An edit that writes a Matroska index anew takes memory by the index's size: one of 7 MB packed with
  the smallest cue points took 290 MB, and takes 70.

## [1.14.0]

### Fixed

- An MP3 or ADTS AAC file that opens inside a frame, as a rip of an Icecast stream does, reads from
  its first whole frame, four or more following one another, and warns `leading-bytes`; it was
  `unsupported-format`. A write keeps the bytes ahead of it.
- An archive or compressed file that stores an Ogg file as it is, a tar, zip, 7z, RAR, cpio, gzip,
  xz, zstd, lz4 or lzop, is `unsupported-format`; it read as that file, and an edit broke it.
- An MP3 of under 16 KB joined to itself, behind an ID3v2 tag that declares a few bytes more than it
  holds, reads; the parse panicked.
- A WMA Pro, Lossless or Voice file cut short counts the frames it holds whole: Pro and Voice as
  ffmpeg decodes them, Lossless as Windows does, a frame fewer. 1.13.1 read the span of its packets,
  0.74 s where 0.56 s plays. A Pro or Voice copy ffmpeg writes to a pipe is counted too.
- A WMA whose format sits in a WAVEFORMATEXTENSIBLE, as `ffmpeg -c copy` writes a 5.1 or 96 kHz
  one, reads as WMA Pro or Lossless; it read `PCM (extensible)`.
- A WMA file ffmpeg wrote reads the length its frames play, as `ffmpeg -c copy` states one up to
  0.65 s off. So does any WMA Pro or Voice file, as Windows states up to 48 ms more than its own
  decoder plays of Pro.
- A Matroska or WebM movie's audio is counted by its frames, as an audio-only file's is. It was
  measured by its blocks' times, which put Vorbis and PCM some 20 samples off and took the gaps
  where `mkvmerge` or ffmpeg's concat joined two parts for audio, up to 0.16 s.
- TrueHD, MLP, ALAC, WavPack and WMA tracks in Matroska are counted by their frames too, and one
  nothing counts, as TTA, ends with its last block where another track shares the file. In a movie
  all of them read the movie's length; alone, ALAC that mkvmerge wrote read up to a frame long and
  WMA up to 0.65 s off. A WMA track shows its codec, `WMA v2`, where it showed `MS/ACM`.
- MakeMKV's `SOURCE_ID`, which it lists among a track's statistics, no longer reads as the file's.
- A Matroska copy ffmpeg makes from the middle of a DVD or TV recording no longer counts its first
  packet, the rest of a frame, which decoders drop; MP2, MP3, AC-3 and DTS read a frame long.
- A Matroska file with its Tracks behind the clusters, where mkvpropedit moves them when an edit
  outgrows their space, is counted by its frames; it read the Segment's Duration.
- A Musepack SV8 file cut in a packet's header, with other bytes behind its tag, is read-only where
  a rewrite would leave it reading as no audio; `plan` accepted an edit that `set` then refused.
- An M4A that GStreamer's mp4mux or qtmux wrote reads its tags and cover, which lie in the sound
  track, for whatever the movie's own stores lack; it read none. A write moves them to the movie's
  store, where other players look, and leaves none in the track; where the two disagreed, the
  movie's value stays and the write warns `duplicate-tag-block-dropped`.
- Such an M4A cut inside those tags, as a partial download that ends in the cover, reads its samples
  and the items ahead of the cut and is read-only, warning `truncated-audio`; it read
  `invalid-data`.

### Changed

- `copy` leaves out what tools stamp about the file they wrote: mp3gain's `MP3GAIN_*`, the
  ReplayGain reference loudness and ranges, opusenc's `ENCODER_OPTIONS`, FLAC's
  `WAVEFORMATEXTENSIBLE_CHANNEL_MASK`, an ID3v2 tag's `TLEN`, the version and loudness stamps of
  Windows' WMA encoders, and what ffmpeg carries off a file it converts: an MP4's `ITUNSMPB`,
  `ITUNNORM`, `ENCODING PARAMS`, brand, `HANDLER_NAME`, `VENDOR_ID` and `COM.ANDROID.VERSION`, and a
  Matroska track's `BPS`, `DURATION`, `NUMBER_OF_*` and `_STATISTICS_*`.
- A WMA file whose frames are counted is read through, not its header alone: an 8 MB song takes
  about 10 ms from an SSD.
- Reading a Matroska or WebM movie walks every cluster, not the first and last: from an SSD, not in
  the page cache, a 2 GB movie takes 0.5 to 2 s and a 46 GB remux 35 s, where they took 0.2 and 2 s.
  It takes no more memory.
- Clearing the last tag of an MP3 or ADTS file whose audio opens inside a frame removes its ID3v2
  tag, where an empty one stayed.

## [1.13.1]

### Fixed

- A WMA file cut short, as a Windows Media Player rip or a download cut off, reads what ffmpeg
  decodes from it, where it read its packets' send times: Windows Media Foundation sends packets
  ahead of their presentation, so they read 2.6 s where 1.35 s plays. WMA v1 and v2 count the
  superframes the file holds whole, in its last packet too, those Windows encodes by the frames each
  one's header states; WMA Pro, Lossless and Voice, and a copy-protected file, its payloads
  encrypted, read the span their whole packets present.
- A WMA or WMV ffmpeg writes to a pipe, its File Properties Broadcast flag set and its Data Object's
  size and play duration never filled in, reads its packets to the end of the file: it plays what
  ffmpeg decodes from them and hashes as the file ffmpeg finishes, where it read `no-audio` and
  `verify` refused it. Cut inside a packet, it warns `truncated-audio`.
- An M4A whose `moov` the end of the file cuts inside a box the sound track does not need, as a
  partial download cut in its cover, reads what is whole and is read-only, warning
  `truncated-audio`; a library file with its `moov` first reads `no-audio` and the items ahead of
  the cut. Both read `invalid-data`.
- A FLAC file cut where its frames begin reads 0 and `no-audio`, and one cut inside its first
  frame's header reads 0 and warns `truncated-audio`; both read STREAMINFO's total, a piped WAV's
  placeholder 6.8 hours. An Ogg FLAC file cut before its audio reads 0 likewise; it read its
  header's total.
- An MP3 or ADTS stream whose audio ends inside the header of the frame after its last whole one,
  as a cut of ffmpeg's pipe output leaves it, keeps those bytes as the cut frame and warns
  `truncated-audio`; they read as `trailing-bytes`.
- liquidsoap's Ogg files read as ffmpeg plays them: a page no packet ends on states no granule, so
  an Opus link no longer reads one sample long; a `%ogg(%flac)` link that ends in a page header
  with no body, the next link starting inside it, no longer swallows that link (40572 of 55700
  samples and `trailing-bytes`); and a file whose first link holds headers alone takes its tags and
  properties from the first link that holds audio, where it read `no-audio`.
- An Ogg FLAC stream from `flac --ogg -c` of a piped WAV, its STREAMINFO stating the WAV's
  placeholder total, reads its pages with no warning; it warned `truncated-audio`.
- A chained Ogg file whose links run at other rates, as an Icecast rip of a stream that changed its
  rate, adds each link converted to the first's rate and rounded up; the sum was rounded once, a
  sample short.
- An HE-AAC M4A that `MP4Box -add` builds from ADTS, its config naming only the LC core, reads the
  rate and channels a decoder plays: 44.1 kHz stereo where it read 22.05 kHz, HE-AAC v2's 48 kHz
  stereo where it read 24 kHz mono.
- An Opus track in MP4 takes its pre-skip off once: less what its first samples' durations already
  leave out, as GStreamer's mp4mux states them, and beside an edit list the larger of that and the
  edit's media time, as ffmpeg's HLS fMP4 needs; it read 312 samples short or long.
- An MP3 whose Xing or Info count no LAME or libav extension vouches for, as GStreamer's xingmux
  (GNOME rippers) writes it and mp3splt leaves it, is measured by its frames; the count read one or
  two frames long.
- A self-tagged MP3 from LAME 3.97 or earlier, whose Xing byte count takes in its ID3 tags, no
  longer warns `truncated-audio`.

### Changed

- An M4A with an iTunSMPB item and no edit list that plays media, as fdkaac, qaac and iTunes write
  it, takes off the item's delay and caps at its original length, as GStreamer and Apple play it;
  it read the priming and padding as audio, about 50 ms long. A cut file loses the delay alone.
- A Matroska or WebM stream copy, as `ffmpeg -c copy` makes of a LAME MP3 or an opusenc Opus, reads
  the track's encoder name as `ENCODER`, the muxer's stamp at another scope an echo; it read both
  and warned `conflicting-families`. `lint --fix` drops that stamp.
- A Matroska or WebM movie's audio track is measured from its first block, the span to its last
  rounded to whole frames (Opus to 2.5 ms), then the last block's samples less DiscardPadding, less
  CodecDelay, as ffmpeg plays it: a yt-dlp merge read 336 samples long, ffmpeg's H.264 with AAC 30
  short. Vorbis, PCM and TrueHD keep their measured span.
- E-AC-3 and DTS tracks in Matroska are counted by their frames, as AC-3's are, in audio-only files
  as in movies; they ended where their last block did, up to 48 samples off.
- An unfinished FLAC STREAMINFO's total, as `flac -c` writes it to stdout, is a claim unless it is a
  piped WAV's placeholder, so a stream cut between frames warns `truncated-audio`; 1.12.0 took any
  total there as none.

## [1.12.0]

### Fixed

- A USLT frame's text drops its trailing terminators by the encoding's width, as a COMM frame's
  does: lyrics written through mutagen, by Picard, beets or `mid3v2`, kept their closing NUL,
  linted `invalid-text`, and a copy to another format dropped them.
- A FLAC stream whose STREAMINFO its encoder never finished, as `ffmpeg -f flac pipe:1` and
  `flac -c` reading a pipe write it, reads the samples its frames hold: a total of 0 read no
  length, and the 0x3FFFFFFF a piped WAV gives read 24347 s and `truncated-audio`. A
  STREAMINFO with an all-zero MD5 and a minimum frame size of 0 is unfinished and states no total,
  so only a last frame the end of the file cuts warns there; a finished total the frames fall short
  of warns "STREAMINFO declares N samples, but the frames hold M", as Ogg FLAC does.
- A fragmented MP4, as ffmpeg's `frag_keyframe`, `empty_moov`, DASH and ismv output, reads the
  samples its fragments hold: one whose `moov` holds none read no length, a hybrid its sample
  table's half, and an ismv's all-ones `mdhd` duration 9223372036 s. An Opus track with no edit list
  loses its `dOps` pre-skip, which read as audio.
- A Matroska or WebM file with no Duration, as ffmpeg writes to a pipe, reads its frames; it read
  no length. An LC AAC track at 22.05 or 24 kHz that mkvmerge states at twice its rate reads the
  rate its config holds, as ffmpeg plays it; it read 44.1 or 48 kHz. An HE-AAC track mkvmerge
  remuxes reads the rate and channels a decoder plays, as MP4 and ADTS do, the digest unchanged:
  fdk's downsampled SBR read 96 kHz where 48 kHz plays, or 48 where 96 does, and HE-AACv2 1
  channel where 2 play.
- A chained Ogg file, as an Icecast stream ripped to disk, reads its links' lengths added up, each
  measured as it plays alone, and its bitrate over every link; it read its first link's alone: a
  file of a 0.4 s and a 0.3 s link read 0.4 s of 0.7 s. Tags and other properties stay the first
  link's, writes and the digest stay refused, and the warning and the digest's refusal say so.
- A Musepack stream written to a pipe, whose header holds the encoder's placeholder count, reads
  the frames it holds, as libmpcdec plays them, with no warning: mpcenc's SV8 read 17 hours,
  mppenc's SV7 10000 or 24 hours.
- A WMA file cut short reads the span of its whole packets and warns `truncated-audio`: its Data
  Object running past the end of the file was dropped, and it read `no-audio` at its full length.
- An ADTS stream, or an MP3 stream with no Xing, Info or VBRI header, whose last frame the end of
  the file cuts warns `truncated-audio`, as one a tag cuts did.

### Changed

- An MP3 stream whose Xing or Info header carries a LAME, Lavf or Lavc extension is trimmed as
  ffmpeg and mpg123 play it: the encoder's delay and the decoder's 529 samples at the head, the
  padding past those 529 at the tail. Streams padded under 529, as libshine, `ffmpeg -c:a copy`
  (stating a delay and padding of 0) and `-ss`/`-t` copies write them, read up to 529 samples
  shorter; those padded 529 or more read as before. Joined streams each take their own.
- A file cut short, as an interrupted download leaves it, reads the whole units it holds, trimmed
  as a decoder trims what they hold, where it read its header's length: MP3 and FLAC frames, MP4
  samples, Matroska blocks, WavPack blocks, Monkey's Audio frames, Musepack SV7 frames and
  SV8 frames as libmpcdec decodes them, and ASF packets. Each warns `truncated-audio`. A 1 s LAME
  MP3 cut near its middle read 1 s and reads 0.47 s, what ffmpeg decodes; a cut WavPack, Monkey's
  Audio or Musepack file read its header's length with no warning.
- In a Matroska or WebM file with no video track of more than one frame (a cover-art frame, as
  `ffmpeg -c copy` carries from an MP3, leaves it audio), a track's length is its frames' samples,
  every block and lace counted, less its CodecDelay (Opus with none: its pre-skip) and every
  DiscardPadding, as ffmpeg plays it, and `TotalSamples` is set; a parse of such a file reads every
  cluster. Info Duration, which it read, rounds to the millisecond and need not trim as the codec
  does: ffmpeg's encodes read 2 to 25 ms long, its stream copies off by their codec delay and
  padding either way (an MP3 copied in read 30 to 51 ms long, an M4A with an edit list 22 ms
  short). Opus, Vorbis, FLAC, AAC (not AAC-LD, AAC-ELD or xHE-AAC), MPEG audio, AC-3 and PCM
  frames are counted, under the header removal older mkvmerge applies too; a track of another
  codec, or in a file whose video track holds more than one frame, ends where its last block does.
- An MP4's length is its sound track's samples the file holds, from the sample table and each
  fragment, less the first edit's media time, capped at the edit list's segments where they fall
  short by more than a movie tick (a segment of 0, as ffmpeg's `delay_moov` writes, caps nothing),
  and `TotalSamples` is set. It read `mdhd`'s duration capped by the segments; besides the
  fragmented and cut files above, a file whose edit list rounded its length to the movie's
  milliseconds moves by under one tick.
- ffmpeg's Matroska and WebM files read one `ENCODER` value, the album's `Lavf` stamp, the track's
  `Lavc` stamp its echo: they read two, with `conflicting-families`, `single-valued-multi` and a
  `conflict` cardinality. A stamp beside a value that is no stamp still conflicts. Each stamp the
  file holds warns `inherited-encoder` once, one the tags leave out naming its scope; that warning
  in Matroska and MP4, and Matroska's `conflicting-families`, carry their key.
- A WAV, RF64, AIFF, Matroska, WebM, MP4 or ASF file behind a leading ID3v2 tag, as `mid3v2` and
  mutagen's `ID3().save` put ahead of any file, reads as itself, as FLAC and Ogg do: its own tags
  canonical, the ID3v2 tag a legacy family, `stray-leading-id3` first, the clean file's properties
  and digest. It read `could not identify`. An edit keeps the tag and `--legacy strip` removes it;
  on WAV and AIFF `lint --fix` removes a redundant one alone, leaving LIST/INFO and text chunks
  where they are. A fragmented MP4, or a Matroska file that is not rewritten (two SeekHeads, as
  mkvpropedit can leave), takes a strip that copies the container; ASF stays read-only. An MP4's
  warning adds that a player counting its offsets from the start of the file misreads the audio,
  where a sample table or a base data offset places it.

## [1.11.0]

### Fixed

- An MP3 stream with no Xing, Info or VBRI header, first in the file or joined behind headed
  streams, is measured by its frames, read through, where only its first and last 64 KiB were
  looked at: a stream joined behind it at its bitrate has its header's frame, delay and padding
  taken off, and tags or other bytes among its frames no longer count as audio. A 10.03 s
  headerless file and a 10.00 s LAME one joined read 20.03 s, where they read 20.09 s, and more by
  the bytes of a tag between them.
- A Musepack SV7 stream reads as long as the reference decoder, libmpcdec, plays it: its frames of
  1152 samples less what the last lacks where the header marks the stream true-gapless, else less
  the decoder's 481-sample synthesis delay, whether the header counts the frames or they are
  walked. It read as whole frames, a 2.000 s encode as 2.011 s, its bitrate as much too low. The
  digest does not change.
- An SV7 stream whose header counts no frames is whole up to what an encoder writes behind its last
  frame: the 11 bits counting that frame's samples and, where those and the decoder's delay pass a
  frame, the frame that drains the delay. Joined ahead of another behind a stray tag, it was passed
  over as a stale copy, as 13 of 15 real encodes with their count cleared were. Its frames are
  counted up to that count: where the last frame is whole, counted 0, the count and the high bits of
  the draining frame's length were taken for a frame, and the stream read a frame or two long.
- A legacy APEv2 tag holding a text item whose name no key takes (`Odd~Name`, a name that is not
  ASCII) holds content the tags do not show (`legacy-opaque-content`): `lint --fix` stripped the
  tag, losing the item, and `--legacy strip` did not warn of it (`legacy-strip-dropped`).
- A WavPack, Monkey's Audio or Musepack stream behind a stray leading ID3v2 tag that is found where
  it is only as the file ends moved once an edit wrote its APE tag behind it, and the read-back
  refused the output (`invalid-data`) after `Prepare` accepted the edit: an SV8 marker between the
  tag and the stream whose first packet ran past the end of the file came to fit, or a block header
  the end of the file cut came whole. Detection is asked again over the file followed by such a tag:
  where the stream moves, a rewrite that keeps the tag as the file holds it is refused and a legacy
  strip written, and one that gives the tag its true size holds the bytes ahead of the stream in a
  GEOB frame of it, or is refused where no tag can hold them.
- A WavPack file whose damaged first block is witnessed only by a block past its audio, that
  block's header running on into the APE tag, holds no whole block and is refused
  (`invalid-data`). It read with the damaged header's length, 4790 hours for 32 bytes, and an
  edit, rewriting that tag, failed its read-back after `Prepare` accepted it.
- A WavPack file whose first block states a size past the end of the file, read short to the block
  it leads into, is refused a rewrite whose output holds that many bytes from where the stream
  starts (`invalid-data`): the tag written behind the stream gave the block the bytes it states, and
  the read-back refused the output after `Prepare` accepted the edit. A rewrite whose output ends
  short of them goes ahead.

### Changed

- A parse reads every frame of an MP3 stream with no Xing, Info or VBRI header, so a file that opens
  with one is read whole; headed streams still cost a few reads each, and the `Duration` doc lists
  the joins a header's byte count hides.
- In `dump --native` each frame of a stray ID3v2 tag and each item of a legacy APEv2 tag that no
  reader takes is listed under its block (`not read`), the block's note counting them, and a chained
  stray tag reads `not read`. The legacy content note names only what no reader returns, as the view
  lists the rest, and the legacy-only tags note points to the families. The notes and
  `legacy-opaque-content` name frames and items not read among their kinds.

### Added

- `Document.HasUncarriedLegacyContent`: legacy content no accessor returns, neither `Families` nor
  `LegacyContent`: a Lyrics3 block, an APEv2 item neither text a key takes nor a cover that
  decodes, an ID3v2 frame no reader carries whole (a rating, private data, a chapter's image), items
  or bytes past what is read, a tag chained behind a stray leading one, or bytes kept with it.
  `HasOpaqueLegacyContent` reports it beside what `LegacyContent` returns.

## [1.10.0]

### Fixed

- A FLAC, WavPack, Monkey's Audio, Musepack, Ogg, ADTS or MP3 stream, free-format MP3 included,
  behind a leading ID3v2 tag whose declared size runs past the end of the file or past its frames
  and padding reads as itself, with the clean file's properties and digest; it read as an MP3,
  often with no audio, or lost the audio the size took in. The tag is read to where its frames
  and padding end, the bytes up to the stream and the size are reported (`leading-bytes`,
  `malformed-tag-entry`). One whose frames run on into the stream is read up to the first frame
  nothing bears out, its earlier frames kept: a frame of a known ID, v2.2's too, bears out the
  frame ahead of it, and units of the stream in a frame's body that end where it ends bear out
  that frame. With no frame ahead of that one, its v2.4 sizes parting ahead of it, or frames that
  cannot be stepped over unread, the tag is its 10-byte header.
- Units of the stream's own format inside such a tag's size, ahead of the stream, are told from
  its start by what they are. Units in the body of a frame of the tag that end where it ends are
  that frame's. Units the stream does not agree with (MPEG frames of another version, layer or
  sample rate, ADTS frames of another profile, rate or channel layout, WavPack blocks of another
  version or format or whose index goes back) are passed over, bytes between them and the stream
  or none, where they span 16 KiB or less, or two WavPack blocks and 16 KiB more; a longer run is
  a stream of its own, so the first of two MPEG or ADTS streams of different configurations joined
  behind such a tag, which state no end, reads as stale where it is that short. A copy of an MPEG,
  ADTS or WavPack stream's head, from its first bytes or partway in, cut short or holding a break,
  that the stream holds again exactly once behind it, as a tag writer that moved the stream
  leaves, by up to about half the allocation limit, is passed over too, as are an Ogg stream's
  first pages copied there, which a page beginning a stream of the same serial number follows
  within 64 KiB with no page ending that stream between, and a FLAC, Monkey's Audio or Musepack
  stream's first bytes, or such a stream cut short, which a marker of the stream's kind follows
  within 64 KiB with no end of that stream between; a copy of silence alone, or of one or two
  units right ahead of where they recur, is a stream's own bytes. A stream whole to its end, or
  joined to itself, is never passed over, and no write drops it: an Ogg, FLAC, Monkey's Audio,
  Musepack or WavPack stream that ends ahead of another, short or long, wherever the tag's size ends
  (a WavPack stream whose blocks from index 0 reach the total its first block states), or whose
  units, where its header states no end (a FLAC STREAMINFO of no total, an SV7 frame count of 0, an
  unknown WavPack total), chain whole up to the next stream; and an MPEG, ADTS or WavPack stream
  joined to itself, no more of the stream behind where the second holds it again. Units that agree
  with the stream and that it does not hold again are its start, a stream with a break to any
  reader. A stale `fLaC`, `MAC `, `MP+` or `MPCK` marker behind such a tag's frames, or a marker of
  the stream's format in its last unit that bytes behind the audio make whole, no longer starts the
  parse there.
- A leading ID3v2.4 tag of such a size whose frame sizes read two ways, sync-safe and plain, is
  settled by the frame where the readings part, its bytes ranked ahead of where either reading
  lands: a data-length indicator stating the plain reading, a size byte of 0x80 or more in a
  frame ahead, a cover whose image ends where one reading ends it, a character the sync-safe
  reading cuts, zero padding behind the frame, or remains of an older tag behind a text frame.
  Where the frame tells nothing, where the walks end decides; where both end short of the stream,
  the tag reads sync-safe, as the specification says, and warns that its sizes read two ways. The
  less likely reading, reaching the declared end through zeros of the stream's own, believes the
  size only where a tag or a stream opens there: a FLAC behind a stray tag whose cover's plain
  size runs into its padding reads as FLAC, and an MP3 edit no longer writes its Info frame into
  a comment. A tag of a true size whose frame sizes read two ways is read by the reading that
  reaches its end, not by a count of frame IDs: a private frame whose body holds a frame header
  no longer reads as a bogus album and an unreadable tail. One as long as it declares, the stream
  behind it, whose readings both end short of that, is read by the reading its frame settles, as
  one of a size in doubt is: an edit keeps a comment the sync-safe reading cuts in a character.
- No save takes recognized stream bytes for such a tag's. An MP3 or ADTS rewrite of a tag read to
  its frames' end keeps its frames and ID3 version, with a true size, and every byte after them;
  one read as its header is replaced as before. A rewrite gives a stray tag ahead of FLAC, Ogg,
  WavPack, Monkey's Audio or Musepack the size it is read to, writing its size field and footer
  and keeping every other byte, and `--legacy strip` writes the stream as it is alone; a tag
  whose size ends where the stream starts, behind zeros only, is kept as it is. Where a tag of
  its true size would leave the stream where detection does not find it (more than 64 KiB of
  bytes ahead of the audio, stale frames of another format or sample rate, a first frame whose
  successor is damaged), the bytes ahead of the audio go into one GEOB frame of the tag, its
  first in v2.4 and its last otherwise, described `bytes ahead of the audio` in an MP3's or ADTS
  file's `dump --native`, and the stream follows the tag. A tag past the end of the file was
  replaced by one of the default version (`malformed-tag-entry-dropped`, which `--strict`
  refused), and a save dropped the audio inside the size of one that overstated.
- An MP3 or ADTS edit is refused (`invalid-data`, exit 4) only where the tag's v2.4 sizes read
  two ways nothing settles; such a file reports itself read-only for that reason, and `lint`
  marks none of its findings fixable. A stray tag so tied, or one that takes no frame (a v2.4 tag
  flagging every frame unsynchronised, an undefined version, an extended header stating a CRC or
  restrictions, a tag past the parse limits), or whose GEOB would overrun a size field, leaves
  its file strip-only: an edit that keeps the tag is refused, `--legacy strip` is written, `caps`
  says so, the `stray-leading-id3` warning names the strip, and `lint --fix` strips alone,
  marking fixable only what that removes. Where the strip is refused too, the file is read-only
  with both reasons.
- Detection passes a leading tag chained past the eighth by its declared size where another tag
  or a stream opens at its end, and keeps its search for the stream within the allocation limit:
  nine leading tags ahead of FLAC read as FLAC, not MP3.
- A WavPack block whose marker or size is damaged no longer ends the stream or is left ahead of
  it: where its header places it in the stream (the stream's version and flags, an index leading
  into the block behind), the stream goes on past it, or starts at it behind a stray ID3v2 tag,
  its bytes stay in the essence, and a warning (`trailing-bytes`) names it and its samples, which
  a decoder may skip, stop at or refuse the file for. A 1.50 s file whose first block's marker is
  damaged, behind a tag, read 1.00 s, and a strip dropped that block. Nor does a block damaged
  past its header fields end the stream: it goes on at the next whole block in sequence, the
  bytes between named as a damaged block holding the samples that block's index passes over,
  which a stream stating no total counts in its length, and behind a stray tag a whole block in
  sequence ahead of the damage starts the stream. sample.wv with its second block's header gone
  read its first block alone, 41266 bytes behind it belonging to no tag, and behind a tag
  declaring its end on the third block read 500 ms from there, a strip dropping the first two.
  With no whole block ahead of it, a first block damaged past its header fields is none of the
  stream, which starts past sample 0 behind it. Bytes too few to hold a block, under 32, between
  two blocks are named as bytes between blocks, not a damaged block; the stream ended at them.
- A `--legacy strip` of a stray tag ahead of WavPack is refused where its output would open with
  a damaged block, which no reader recognizes, or where the stream starts past sample 0 behind 32
  bytes or more past the tags' frames and padding, inside a tag's declared size too, as a block
  holding the samples ahead may lie there; 1.9.0 wrote it, dropping those bytes. The unread tail
  of an unsynchronised tag counts the bytes the file holds. Where a chained tag is too large to
  read under the allocation limit, the refusal names the limit (`ErrSizeTooLarge`).
- The unreadable tail of an ID3v2.2 or v2.3 tag unsynchronised as a whole is counted in the
  file's bytes, each `FF 00` pair two of them, in the `malformed-tag-entry` warning and
  `dump --native`: 20 such pairs read 20 bytes, now 40.
- An MP3 whose frames no Xing, Info or VBRI header counts reads the length of its whole frames: a
  last frame the file cuts short no longer counts, a stream that never sets the padding bit is
  measured by its frames' own length, which bytes over bitrate read short, and an uncut one can
  move by under a frame, to the count ffmpeg decodes. A damaged header among the frames costs no
  more than its own frame.
- Such an MP3's frames are counted, reading them, behind a header that states no frame count (its
  frame no audio, its delay and padding taken off), where the last frames hold another bitrate
  than the first, and where tags or other bytes lie among or in place of the last frames, which
  the estimate counted as audio. Counted frames of one bitrate report that bitrate.
- A free-format MP3, whose frames state no bitrate, is measured by the frame length its stream
  shows: one with no header reads a length, where it read none, its frames counted where they
  pad, and a free-format stream joined behind another counts toward the length and the essence,
  where it read as trailing bytes (a 2.00 s file and a 1.00 s free-format one joined read
  3.00 s). A free-format frame opens a stream only as LAME writes one: Layer III, its CRC
  checking where it has one, the side information of it and the two frames behind within the
  standard's limits, so text and pictures in a tag are not taken for one.
- An ID3 tag between joined MP3 or ADTS streams whose size overstates ends as a leading tag does,
  where its frames and padding end, when a header frame of the stream opens there or frames of it
  run on from there to where the size lands: 180 frames behind a tag three frames over count 180,
  where ADTS counted 177, and a tag over a whole stream, for MP3 a headed one, hides none of it,
  which counts toward the length, and toward the digest where it read as trailing bytes outside
  the essence. One whose v2.4 sizes read two ways nothing settles, or whose frames pass the
  element limit, is as long as it declares. The `trailing-bytes` warning for ID3 tags between
  joined MPEG streams counts those at every joint, not only at the first and in the last 64 KiB,
  and a Layer I or II frame is no longer read for a Xing header.
- Every write's read-back refuses (`invalid-data`, exit 4), committing nothing, output whose
  audio a fresh parse finds elsewhere than the plan placed it, which only `--verify`
  (`WithVerifyEssence`) checked: a write that moved the audio was committed unseen, its digest
  changed. For a Document parsed under limits below the defaults it is still checked only under
  `WithVerifyEssence`.
- A WavPack, Monkey's Audio or Musepack file whose tail, once a rewrite moves its trailing bytes
  ahead of the APE tag and drops its duplicate tags, would read its audio as other bytes is
  read-only for that reason (`invalid-data`, exit 4, at `plan` too), and `lint` marks none of its
  findings fixable; such an edit changed the audio digest. A `--legacy strip` that alone would
  read the audio as other bytes, or leave a file that does not read back, is refused the same
  way, the file staying writable, in those formats and in MP3, ADTS, FLAC and Ogg; `lint` leaves
  a refused strip out of its fix, and the `legacy-conflict` warning no longer advises it.
- A Musepack SV7 stream whose header counts 0 frames states no length, as ffmpeg reads it: its
  duration is its frames walked to the stream's end, 1152 samples each, and an edit or a
  `--legacy strip` writes it, keeping every byte of the stream and its digest, behind a stray
  leading tag too. 1.9.0 read it as no audio (`no-audio`, no duration) and refused every write
  (`invalid-data`, exit 4).
- An Ogg file with a page beginning a Vorbis, Opus or FLAC stream ahead of its first page, its
  checksum failing, reads as the stream behind it, as ffmpeg reads it, the page reported as
  `leading-bytes` and kept by a write; it was refused (`invalid-data`:
  `incomplete Ogg header packets` or a header signature error). A failing first page whose next
  good page continues its stream from where it ends is the stream's own and reads as before.
  Bytes ahead of the first page shaped as a page beginning a stream, cut short by the end of the
  file or continued from inside the body its lacing values state, are passed over whatever a
  write puts behind them: a rewrite that completed such a page failed its read-back (exit 4).
- An Ogg file whose bytes among its header pages are shaped as a page of the stream, which the
  read passes over, reports its tags read-only (`caps`), and an edit of its tags, which rebuilds
  the header pages, is refused at `plan` (`invalid-data`, exit 4): a rewrite that grew enough to
  complete that page failed its read-back. A change of an Opus file's output gain and a legacy
  strip, which rebuild none, are written, and `lint` marks fixable only a strip; with neither,
  the file is read-only.
- An Ogg stream whose audio pages hold no byte reads as having no audio (`no-audio`), as one of
  header pages alone does, so `verify` and every write refuse it; its digest was taken over page
  headers, which a rewrite renumbers.
- An ID3v2 `CHAP` frame whose end comes before its start reads as an open chapter, as Matroska
  reads such an end, not with that end, which `Prepare` refused (`invalid-data`) where the
  chapter was set on another file.
- A Matroska FLAC track takes its sample rate, channels, bit depth, block sizes and MD5 from the
  STREAMINFO in its CodecPrivate, as decoders and ffmpeg do, over what its Audio element states,
  `OutputSamplingFrequency` included; 1.9.0 filled only the rate, channels and depth the track
  left out. A bare 34-byte STREAMINFO is read too, and the marker form's first four bytes are
  not checked for `fLaC`, as ffmpeg's demuxer leaves them. The digest does not change.
- An ASF Header Object is read by its objects' sizes to its end, as ffmpeg reads it, not by its
  child count: an object past the count (tags, markers, stream properties) went unread, and
  ffmpeg's muxer states one too few when it writes markers, so an ffmpeg file's Codec List now
  shows in `dump --native`. Nor is the Header Extension's data size read. Past `MaxElements` the
  header objects, descriptors and metadata records stop with `element-cap`, and bytes that form
  no object warn `malformed-tag-entry`, where those reads stopped silently.
- An MP4 chapter write, by `copy` too, puts its `mdat` behind the last whole atom, ahead of any
  bytes that form no atom or final box of size 0, and moves every chunk offset at or past that
  point along. Where a chunk offset lay at or past such bytes the `mdat` went after them: behind
  bytes that form no atom no read found it, so a write `Prepare` accepted failed
  (`invalid-data`), and in a box of size 0 each rewrite left the old samples and a clear removed
  none. An offset past the end of the file came to name the new samples, changing the digest.
- An MP4 write moves every chunk offset with the byte it names, also one at the byte where it
  inserts metadata, which a tag or chapter edit growing the `moov` at its end left naming the
  new bytes. A 64-bit offset no file position reaches stays as it is; a growing write rewrote it
  into the file. Plans report `offset table shift(s)` for each table a write moves, also where
  the `moov` keeps its length.
- An MP4 write that would replace or remove the bytes a sound chunk holds, or insert bytes among
  them, replace or remove the byte a chunk of another track or of `saio` data starts at, or leave
  a chunk offset behind bytes past the last atom that form no atom, is refused at `Prepare`
  (`invalid-data`). 1.9.0 carried such offsets onto the bytes around them, so a chapter clear
  failed after `Prepare` accepted it, or changed the audio.
- An MP4 track whose `dref` names another file (a `url` or `urn` entry naming it, an `alis`
  holding its alias) holds no audio of this one: its chunks leave the essence and digest, its
  offsets never move nor make stray bytes past the last atom refuse the parse, and a file with
  no other media track reads as holding no audio (`no-audio`), which `verify` and writes refuse.
  1.9.0 moved such offsets with this file's bytes, breaking the reference.
- A write its format has no room for is refused as `content-too-large` (exit 3,
  `ErrContentTooLarge`), not as a corrupt file (`invalid-data`, exit 4, `ErrSizeTooLarge`): an
  ID3v2 tag past its 28-bit size or a reader's frame count, or a v2.4 frame past its size (MP3,
  ADTS, WAV, AIFF); more than 65,536 APEv2 items or one past 4 GiB (WavPack, Monkey's Audio,
  Musepack); a WAV, AIFF or MP4 file taken past the 4 GiB its 32-bit sizes and offsets reach; an
  Ogg rewrite whose page renumbering passes the allocation limit.
- An APEv2 tag past 16 MiB by its values or several covers is `content-too-large`, where it read
  `picture-too-large`, and a picture no tag can hold, even alone, is `picture-too-large`, in an
  ID3v2.3 tag too.
- An `invalid-tag-key` warning for an MP4 keys item that holds no text where a known key would
  show it names that key in `Warning.Keys`, and an APEv2 `invalid-text` warning the key its item
  reads as; both were keyless. A `lint` finding raised from a warning that names one key carries
  it (`Finding.Key`, JSON `key`, `(TITLE)` in text), as lint's own findings do.

### Changed

- An MP3 of streams joined end to end, each with its Xing, Info or VBRI header or none, reports
  the sum of their lengths, each measured as it would be alone, as `Duration` now defines it:
  the length of the audio the file holds, for an MP3 its frames less the delay and padding its
  header states, that header's frame no audio. It counted the frames less the first header's
  delay and padding alone, or at one bitrate took its bytes, the tags between included: two
  joined 2.00 s files read 4.06 s, now 4.00 s.
- A decoder that trims a join by its first header alone plays 0.05 to 0.1 s more a joint, so a
  chapter timed by its playback can start past the end (`chapter-past-duration`). Headed streams
  cost a few reads each; the `Duration` doc lists the joins a parse that does not read the whole
  file cannot see.
- An MP3 with an Info header reports the bitrate of its frames, as ffprobe does (64000 for a
  64 kbps file that read 64712), alone and among joined streams, and one with a Xing or VBRI
  header its audio frames' bytes over their length, the header's own frame left out. A
  free-format stream reports the bitrate its frame length gives.
- MPEG frames lying raw in an ID3 tag behind the audio, outside any frame of it, that run on to
  where its size lands are a stream joined there, as at the head of a file, so the length, the
  audio and its digest take them in; behind a stream with a header they were bytes after the
  audio. Frames inside a frame of such a tag behind a stream with no header are the tag's,
  outside the length and the digest, which took them in.
- An MP3 or ADTS file whose leading ID3v2 tag declares more than its frames and padding fill,
  with the audio starting inside that size, starts its essence at its first frame, as with a tag
  of a true size, so its digest differs from 1.9.0's; the `mp3-frames-v2` and `aac-adts-v2`
  labels stay. A tag whose frames and padding fill its size reads as before.
- An ID3v2.4 frame size holding a byte of 0x80 or more is read as a plain integer, as TagLib
  reads it, wherever ID3v2.4 is read (MP3, ADTS, WAV and AIFF tags, a stray leading tag, chapter
  subframes); it was masked and read sync-safe. Such a frame ahead of a larger one whose size
  reads both ways has that one read plain too.
- Stray ID3v2 tags chained ahead of a FLAC, Ogg, WavPack, Monkey's Audio or Musepack stream are
  each listed in `dump --native`, those behind the first as `leading, chained`; they were listed
  as leading bytes. `leading-bytes` counts only the bytes behind the last of them, the
  `stray-leading-id3` warning says how many are chained behind the first, and the note of `dump`
  and `lint` on legacy content not shown names a chained tag. What a write keeps is unchanged.
- A refusal of chapter or synced-lyrics text no writer stores reads as a transfer reason does
  (`a chapter title contains a NUL byte`), the warning for ID3v2 frames of a non-standard ID
  lists each ID once, and the one for an APEv2 item that is not UTF-8 quotes its name shortened
  at 96 bytes, as other warnings quote a name.
- Under `WithAllowUnsupportedDrop()`, which `set` and `plan` pass, an added picture the format
  cannot label (a GIF in MP4) is dropped as `WithAllowUnwritableDrop()` drops one: a
  `ClearPictures` whose every added picture is dropped leaves the file's pictures, which it
  removed, and a dropped `ReplacePictures` puts back what it took out, which was lost.
- An Ogg Opus file whose OpusHead is too short to hold an output gain reports none (`caps`), and
  under `WithAllowUnsupportedDrop()` a gain change is dropped with that reason
  (`output-gain-unsupported`) and the rest of the edit written; the whole edit was refused
  (`invalid-data`), as it still is without the option.

### Added

- `WithAllowUnwritableDrop()`: `Editor.Prepare` drops each item of an authored edit that no
  writer stores as given, as a copy does, warning why, and plans the rest; the file keeps what
  it held in each one's place. Limits on what items share, or on the number of comments, frames
  or items, still refuse.
- Under it a key that is not valid, or whose values hold a NUL or invalid UTF-8 or pass the
  format's size, loses its edit (`value-dropped`, keyed as authored), as does a comment or lyric
  whose description or language is such text, or a comment described as machine data. An added
  picture that is a second file icon, too large or unrecognized is dropped
  (`picture-unsupported`), one whose description is such text loses only that
  (`picture-metadata-dropped`), and a dropped `ReplacePictures` puts back what it took out.
- Under it too a chapter list with such text, a start before zero, an end before its start or
  more chapters than the format stores is dropped whole (`chapters-unsupported`), a
  synced-lyrics set with such text is dropped, as is every set where more are left than the
  format stores (`synced-lyrics-unsupported`), and so is an output gain outside Q7.8 or one an
  R128 tag cannot be rebased for (`output-gain-unsupported`). Chapters set on a `Transfer` with
  a time no writer stores are graded dropped, instead of refusing `Plan` and `Prepare`.
- `tag.TagPatch.Without(keys...)`, the patch less every operation on those keys.
- `Warning.NativeNames`: the names the file gives the fields a warning names, whole and
  unescaped, all of them where the message names the first: an `invalid-tag-key` warning's
  unmapped name, in every store, and the native names other warnings quote (APEv2 items, ID3v2
  frame IDs, Vorbis comments, MP4 `udta` atoms, AIFF text chunks, `METADATA_BLOCK_PICTURE`,
  `WM/Picture`). JSON warnings gain `keys` and `nativeNames`, a byte of a name that is not UTF-8
  shown as `\xNN`.
- `Finding.NativeNames`, the names of the warning a finding was raised from, as a `NameList`
  (`NewNameList`, `Names`, a quoting `String`, a JSON array), which keeps `Finding` comparable;
  `lint --json` findings gain `nativeNames`.
- `Document.LegacyContent` and `LegacyContent`: each legacy container's content beyond its
  family entries, in file order: a stray leading ID3v2 tag's pictures, chapters, synced lyrics,
  and comments and lyrics with their descriptions and languages, and a legacy APEv2 tag's
  covers; `dump --native` lists them, `legacyContent` in JSON. What in one does not read cleanly
  (a picture, text, an item name, a frame past the tag, an undefined ID3v2 version) warns as in
  a file owning it, keyless, marked `leading ID3v2 tag (legacy):` or `APEv2 tag (legacy):`, the
  latter numbered where a file holds more than one (`APEv2 tag 1 of 2 (legacy):`).
- `NameTable(family)` and `NameMapping`: the native names a family's readers map onto canonical
  keys, each with its store (MP4 `atom`, `freeform`, `keys`, `udta`; ID3v2 `frame`, `TXXX`,
  `TIPL`, `UFID`; APE `item`, ASF `descriptor`, Vorbis `comment`, RIFF `INFO`, AIFF `chunk`;
  Matroska `track`, `album`, `info`) and the keys it reads as, a number's total among them, none
  for a name a reader leaves out. Names read by a rule of the reader's own are rows too (`trkn`,
  `TRCK`, the date frames, a MusicBrainz `UFID`).
- `Capabilities.StripOnlyReason` (and `WithStripOnlyReason`): why a write that keeps the file's
  legacy containers is refused where a legacy strip is written. `Capabilities.TagsReadOnlyReason`
  (and `WithTagsReadOnlyReason`): why a change of the tags is refused where an output-gain change
  that leaves the R128 gain tags alone (`--keep-r128`), or a legacy strip, is written.
  `Capabilities.OutputGainReason` (and `WithOutputGainReason`): why a file of a format that stores
  an output gain holds none. `caps` prints each, `stripOnlyReason`, `tagsReadOnlyReason` and
  `outputGainReason` in JSON; a file whose tags are read-only lists no editable keys.
- Plan operation lines `leading ID3v2 size corrected (N declared, M read)`, where a rewrite gives
  a stray tag its true size, and `N leading byte(s) moved into a GEOB frame`.

## [1.9.0]

### Fixed

- A save refuses a source that changed while it ran, not only since parse: bytes appended
  or cut off during the copy, an in-place edit that kept the size and mtime (the change time
  catches it on Unix), and a competitor that renamed its own file over the path before the
  commit. Concurrent saves of one file take an advisory `flock` and run one at a time; `set`,
  `copy` and `lint --fix` say when another process's lock holds up a save. A deleted source,
  or a path that no longer names the file parsed, is `source-changed` (exit 5).
- `HashAudioEssence` and `HashFile` (and so `verify`) refuse a file that changed since
  the parse as `source-changed` instead of hashing it with the parsed file's layout; a
  deleted file reads `source-changed` (exit 5) rather than `not-found` (exit 6).
- A metadata fingerprint the save cannot re-read refuses the write, naming the read error,
  instead of skipping the check, and fingerprints stream, so a metadata region over the
  allocation limit is still covered.
- A read error during the copy, while a write reads its output back, or in `verify`
  (`HashAudioEssence`, `HashFile`) keeps its cause (`io`, exit 6) instead of reporting
  corrupt data.
- A source whose `ReadAt` returns `io.EOF` together with a full read at the end of the input
  no longer makes `Parse` drop a tag that ends there or `HashAudioEssence` fail; a short read
  that reports no error is now an error instead of zero-filled bytes.
- `--preserve-mtime` (`WithPreserveModTime`) keeps an mtime of exactly the epoch and
  dates outside 1678-2262, leaves the access time alone, and fails the save when it
  cannot set the time. On standard input it notes there is nothing to keep.
- `export-picture -o` writes atomically: `--overwrite` replaces a read-only target, or
  one hard-linked elsewhere, without touching the other links.
- The Document a write returns is parsed from the written bytes, so its warnings, padding
  and lint findings always match a fresh parse. Every write reads its output back first and
  refuses as `invalid-data` (exit 4), committing nothing, when the output would no longer
  be recognized as the same format, would not parse, would hold no audio, or would hold a
  different number of chapters, pictures or synced lyrics than planned (not checked for a
  Document parsed under limits below the defaults); `WriteTo` checks before streaming a byte.
- `--verify` (`WithVerifyEssence`) hashes the output once, over the audio a fresh parse
  finds, and refuses when that digest differs from the source's or the audio is not where
  the plan placed it. `WriteTo` now verifies too instead of skipping the check.
- A Monkey's Audio header is read where its descriptor declares it, and one that would run
  into the trailing tags or past the end of the file is refused as `invalid-data` instead of
  read from a guessed offset, which gave wrong audio properties or let a tag edit change them.
- A tag or other structure larger than `MaxAllocBytes` is refused with `ErrSizeTooLarge` in
  every format instead of parsing as absent (an edit then buried it), being read in part, or
  failing as `ErrInvalidData`; only a Musepack SV8 chapter packet over the limit is still
  skipped, reported (`malformed-tag-entry`). An ASF header or a WAV/AIFF metadata chunk over
  64 MiB is read whole instead of cut there.
- WavPack and Monkey's Audio files behind a leading ID3v2 tag are read, not refused as
  unsupported: the tag is legacy (`stray-leading-id3`), kept by an edit and dropped by
  `--legacy strip`. `dump --native` no longer counts a Musepack leading tag as audio.
- ADTS behind an ID3v2 tag with a gap or a second tag is read as AAC instead of MP3, the gap
  reported as `leading-bytes`. FLAC, Musepack, WavPack and Monkey's Audio streams behind a
  tag and a gap, or behind up to eight chained tags, are read too, the gap kept with the
  tag: an edit preserves both, `--legacy strip` drops both, and `lint --fix` keeps them. An
  MP4 whose `ftyp` follows a leading free, skip or wide box within the first KiB is identified.
- WavPack, Monkey's Audio, Musepack, MP3, ADTS and FLAC read every stacked ID3v1 tag after the
  stream into the family view (MP3 read none of a stacked run, FLAC only the last): `lint --fix`
  keeps them when they hold the only copy of a value, and one `--legacy strip` removes the whole
  run, warning `legacy-strip-dropped` (`--strict` refuses) for a value only they hold. An ID3v1
  tag sealed between the stream and the APE tag is found instead of read as audio.
- An APE tag behind junk, a Lyrics3 block or another APE tag after a WavPack, Monkey's Audio,
  Musepack, MP3, ADTS or FLAC stream is found where it opens at the end of the stream, ends in the
  64 KiB before the tags at the end of the file, or abuts such a tag. Junk is kept and reported
  (`trailing-bytes`); a Lyrics3 block is kept and reported (`trailing-lyrics3`), and `lint --fix`
  keeps it.
- A rewrite of the WavPack, Monkey's Audio or Musepack tag moves the junk after it ahead of it, so
  the tag stays at the end of the file. Of two APE tags after such a stream the one nearest the end
  is read and the other reported (`duplicate-tag-block`); a rewrite drops it, warning
  `duplicate-tag-block-dropped` (`--strict` refuses) when it held a value the kept tag does not.
- Tags after an ADTS or FLAC stream are read as legacy, as after MP3: an APEv2 tag is reported
  (`legacy-ape`), every tag goes into the family view, a second APE tag included, an edit keeps
  them and `--legacy strip` removes them. They were hashed as audio, or, after FLAC, which read
  only an ID3v1 tag, reported as junk.
- After MP3, ADTS or FLAC a tag found before the tags at the end of the file ends the audio even
  where the frames or a VBR header's byte count claim its bytes. FLAC measures its end as a legacy
  strip leaves the file, as MP3 and ADTS do, so frames that go on after a tag stay in the essence
  and a strip keeps the digest.
- An MP3 or ADTS stream whose frames or VBR byte count claim such a tag's bytes is reported
  `truncated-audio`, by the bytes claimed past the audio, unless the stream goes on after the tag.
- A FLAC file whose frames are followed by zeros past the 4 MiB its frame walk reads back keeps
  the clean file's digest and bitrate: the zeros before the tags are measured first, within
  `MaxAllocBytes`, and left out of the essence; a run that limit cannot span stays audio,
  reported (`trailing-bytes`). The `flac-frames-v2` label stays, as a well-formed FLAC hashes
  as before, so a digest stored for a file with such zeros, or with a tag found inside its
  frames, no longer matches.
- A read that fails inside the file fails the parse, format detection included: a device error as
  `io` (exit 6), keeping its cause, and a source that serves fewer bytes than its size as
  `invalid-data` (exit 4). It read as `invalid-data`, an unrecognized format (exit 3) or an absent
  tag, audio end or chapter, which could give the digest of another layout or leave the file
  without the metadata fingerprint a save checks; only bytes past the end of the file read as
  absent.
- A tag footer that places its tag inside the first block, frame, file header or stream header
  of a WavPack, Monkey's Audio, Musepack, MP3, ADTS or FLAC stream is reported
  (`malformed-tag-entry`) instead of ignored, or after MP3 read as a tag over the audio.
- An MP3 behind a second ID3v2 tag or a gap reads its audio from the first frame detection finds,
  instead of reporting no audio when the frame lay past the first 64 KiB; a gap before it is
  reported (`leading-bytes`) and kept after the tag, as ADTS keeps it.
- An MP3 whose VBR header's byte count ends where the same stream goes on, right there or behind
  the ID3 tags a file joined there opens with, no longer takes its duration from the header's
  frame count, which doubled the bitrate of a joined pair: its frames are counted where their
  bitrates vary, and its bytes taken at their bitrate where they do not. The second stream and
  the tags between stay audio.
- An MP3 whose VBR byte count runs past the tags keeps the declared duration and is reported
  `truncated-audio` when it claims at least the stream's shortest frame more than the file
  holds, where only an average below 8 kbps was. A byte count that ends where no frame ends
  places no end, so one a byte off leaves neither junk nor a cut. Where no VBR header places
  the end, bytes the MPEG frames go on past in the 64 KiB before the tags are reported
  (`trailing-bytes`) and stay in the essence.
- ADTS whose frames the SBR probe cannot parse (AAC Main, SSR) is probed over its first 16
  frames, not read to the end a second time.
- A WavPack stream takes its length from its blocks when its first block states none (as ffmpeg
  leaves it writing to a pipe; such a file read as holding no audio and refused a tag edit) or
  starts past sample 0, as a cut does, whose stated length is the cut's or the whole original's.
  A cut also adds up all of its channels and reads a rate kept in a sub-block, and a length of
  2^32 - 1 samples or more reads as the reference encoder stores it.
- An ID3v2 frame whose ID is printable but not A-Z and 0-9 (`Tlow`) is read by its size and kept
  verbatim, reported (`malformed-tag-entry`), so the frames after it read and survive an edit
  instead of being taken for padding. An ID with a control or non-ASCII byte, a frame header the
  tag ends inside, or padding holding non-zero bytes ends the frame walk as an unreadable tail, as a
  frame running past the tag does: reported, and warned `malformed-tag-entry-dropped` by a rewrite
  (`--strict` refuses).
- ID3v2.4 tags whose frame sizes are plain integers rather than sync-safe, as iTunes once wrote
  them, read every frame instead of losing the rest after the first one over 127 bytes, and a
  chapter's sub-frames sized that way keep a long title whole; `dump --native` notes such sizes,
  and a rewrite writes them sync-safe. Where the sizes cannot tell, the tag reads sync-safe, as
  mutagen and ffmpeg read it, and reports what that leaves.
- Of the ID3v2 tags chained at the start of an MP3 or ADTS file, the first readable one that is
  not empty is read and the others are reported (`duplicate-tag-block`) instead of counted as
  leading bytes; a rewrite drops them, warning `duplicate-tag-block-dropped` (`--strict`
  refuses) when one held content the file holds nowhere else or could not be read. A second
  WAV or AIFF id3 chunk is graded the same way; an id3 chunk that cannot be read is reported,
  and warned `malformed-tag-entry-dropped` when a fresh one replaces it.
- A TXXX frame whose description is an alias spelling reads as the canonical key (ffmpeg passes a
  FLAC's `TOTALTRACKS`, `ALBUM ARTIST` or `UNSYNCEDLYRICS` through and writes LYRICS as
  `TXXX:USLT`), so an edit or `--clear` of that key reaches it instead of leaving it behind.
- An ID3v2 front tag of a major version no specification defines is ignored and reported
  (`malformed-tag-entry`) instead of refusing the file, and one declaring more bytes than the file
  holds is an unreadable region up to the first frame instead of audio; a rewrite replaces either
  with a tag of the format's default version, warning `malformed-tag-entry-dropped`.
- An ID3v1 field holding what ID3v1 can store of the ID3v2 value, a title cut at 30 bytes or the
  year of a full date, is no longer a `conflicting-families` finding. An ID3v2.2 `PIC` link (format
  `-->`) reads as a link instead of an unreadable JPEG. Frame grouping bytes and status flags
  survive a rewrite of the tag around them, and a GENRE name keeps its surrounding whitespace, as
  in FLAC.
- An ID3v2 chapter edit warns `chapter-metadata-dropped` (`--strict` refuses) when it drops a
  chapter's second title or unreadable bytes, a chapter that does not decode, or a table of
  contents' title or nesting, as it did for a chapter's image or URL.
- An ID3v2 track or disc number edit no longer leaves a second copy of a total kept in a TXXX
  frame (`TOTALTRACKS`, `TRACKTOTAL`, `TOTALDISCS`), nor a credit edit one of a credit kept in a
  TXXX frame; a second, different total stays.
- A stray ID3v2 tag before FLAC, WavPack, Monkey's Audio or Musepack that holds a frame the
  canonical view does not carry (a rating, private data, a frame of a non-standard ID) is legacy
  content a strip cannot prove redundant: `--legacy strip` warns `legacy-strip-dropped`
  (`--strict` refuses) and `lint --fix` keeps the tag.
- An MP3's duration leaves out the delay and padding its encoder states behind the Xing or Info
  header (LAME, libav), the length a decoder plays and ffmpeg 8 reports: a file that read
  2.04 s reads 2.00 s. An MP3 of mixed bitrates that no Xing or VBRI header counts reports the
  length and average bitrate of its frames instead of an estimate at the first frame's
  bitrate; counting them reads the whole stream at parse, the one case that does.
- Clearing the last frame of an MP3 or ADTS ID3v2 tag that bytes separate from the first audio
  frame leaves an empty tag (`ID3v2 emptied`), padded as the policy sizes any front tag, so the
  file still reads as its format; the write left a file that could not be identified.
- A WAV or AIFF edit copies each tag chunk it does not change whole and in place: an AIFF text
  chunk is no longer moved or cut at a NUL, a LIST/INFO chunk keeps a tail its items do not
  account for, and an id3 chunk whose frames stay keeps its padding and reports no rewrite. A
  rewritten id3 chunk keeps its identifier (`ID3 ` in WAV, `id3 ` in AIFF) and, where the new
  frames fit its padding, its size; `--padding` and `--no-padding` leave that padding alone.
- Bytes after the NUL that ends an AIFF text value, and bytes that follow the ID3v2 tag inside a
  WAV or AIFF id3 chunk, are reported (`malformed-tag-entry`) and warned
  `malformed-tag-entry-dropped` (`--strict` refuses) when an edit of that chunk or a strip drops
  them, which went unsaid; behind a duplicate chunk's tag they count among what
  `duplicate-tag-block-dropped` names.
- WAV `--legacy strip` warns `legacy-strip-dropped`, naming the key, when the LIST/INFO chunk it
  removes holds a value the id3 chunk disagrees with, as AIFF does (`--strict` refuses); setting
  that value in the same run keeps it. Under `--legacy strip` or `--preset minimal` a WAV or AIFF
  without tags takes new ones in the ID3 chunk alone, not in a native chunk the next strip
  removed. The warning names `--legacy preserve` as the remedy instead of telling a
  `--preset minimal` run to omit a `--legacy strip` it never passed.
- `--id3-multi` help, `WithID3MultiValue` and the README state the rule the writer follows: it
  shapes an ID3v2.3 tag, which a new MP3 gets and a WAV, AIFF or ADTS file may hold, and ID3v2.4
  ignores it. `--legacy` help and the README describe what strip does to WAV and AIFF.
- `copy` writes an ID3 comment's or lyric's language as the source holds it instead of
  resetting it to `eng`. An ID3 write of several LYRICS values keeps each one a description or
  language tells apart and warns `value-dropped` for the rest, instead of writing only the
  first without saying so.
- A FLAC or Ogg write that would hold more than 100,000 Vorbis comments (an Ogg cover's comment
  among them), or a FLAC or Ogg FLAC more metadata blocks than a reader takes, is refused as
  `content-too-large` (exit 3); it was written, and WaxLabel refused the file afterwards. A file
  read under a raised `MaxElements` keeps the count it holds. A comment block past the 24-bit block
  length, or an Ogg comment header past the allocation limit that no cover the edit adds accounts
  for, is `content-too-large` too. `caps` states the comment limit.
- A Vorbis field name with a byte outside ASCII or whitespace at an edge (`tıtle`, ` ALBUM`) is
  left alone and reported (`invalid-tag-key`, whose message now quotes the name in every
  format) instead of read as the key that case folding or trimming made of it, which no other
  reader sees there; setting the key writes the real field beside it. `SYNCEDLYRICS` and
  `METADATA_BLOCK_PICTURE` match in ASCII case only. A hand-built `tag.Key` with a space at
  its edge warns `value-dropped` instead of being written.
- A Vorbis comment that is not valid UTF-8 warns `invalid-text`, naming the key, and keeps its
  bytes when an edit of that key keeps the value, which was rewritten with U+FFFD in their place;
  a chapter title keeps its bytes through a chapter edit likewise. `lint` reports
  `invalid-text`, which it left out.
- An ID3 text, comment or lyrics frame and a Matroska tag or title holding bytes that are no
  text in their encoding warn `invalid-text`, naming the key; they showed U+FFFD and said
  nothing.
- `copy` grades text read with U+FFFD lossy, as the copy holds the U+FFFD: a value in FLAC,
  Ogg, ID3 and Matroska, and a chapter title or lyric line in FLAC and Ogg. Only a destination
  that stores the same bytes holds it as given; one that reads the same text from other bytes
  is graded lossy and left as it is.
- `CHAPTERxxx` and `SYNCEDLYRICS` comments that do not read (a time that does not parse, a
  repeated chapter, a title with no time, an untimed or second `SYNCEDLYRICS`) are reported
  (`malformed-tag-entry`), and they and a cover comment or FLAC PICTURE block that does not
  decode are removed by `--clear-chapters`, `--clear-synced-lyrics`, `--remove-pictures` or a
  `--clear` of their exact name; nothing could remove them. Chapters or synced lyrics set
  over unread ones warn `malformed-tag-entry-dropped` (`--strict` refuses).
- A `METADATA_BLOCK_PICTURE` comment whose base64 lacks its padding reads as the cover.
- An edit that is discarded (every change dropped with a warning) no longer rewrites a FLAC only
  to give it the padding it lacks; it writes nothing, as in the other formats.
- A size refusal whose size and limit round alike prints both byte counts (`16.0 MiB (16777258
  bytes), max 16.0 MiB (16777215 bytes)`) instead of `16.0 MiB (max 16.0 MiB)`.
- Padding figures agree: a FLAC padding-only plan counts from the padding `dump` shows (`padding
  8192 -> 0`, was 8196), and a plan with nothing to do reports the file's padding in JSON
  `paddingAfter` instead of 0. Padding no option sizes (an Opus comment header's, a WAV or AIFF
  ID3 chunk's, which `dump` now shows) prints `(not adjustable)` in a plan, without the hint to
  `--padding`.
- `--add-cover` puts the new front cover where the old one stood instead of last.
- An Ogg rewrite numbers its pages on from the first page's sequence number instead of from 0,
  so a stream that does not start at 0 no longer gets a break in its numbering from a tag edit,
  a cover or an `--output-gain` edit. A header page no packet ends on is written with granule
  position -1, not 0.
- An Ogg file that ends inside its last page is read up to the last whole page and reported
  (`truncated-audio`) instead of refused as `invalid-data`; a rewrite keeps the cut page's
  bytes.
- Bytes between two Ogg pages no longer end the read: it goes on at the next page within
  64 KiB whose checksum holds, so the duration and the essence count the pages behind them.
  They are reported (`page-gap`) and kept by a rewrite, which renumbers around them; more
  than 64 KiB of them makes the file read-only (`unsupported-alignment`).
- An Ogg stream behind bytes that are no tag is identified and read when its first page
  begins within 64 KiB and its checksum holds; the bytes are reported (`leading-bytes`) and
  kept.
- An Ogg stream of very many pages (about 900,000 of one packet each, fewer of more) is no
  longer refused. What the page walk keeps, 48 bytes a page (it was 72 and the page's lacing
  values), is bounded by `Limits.MaxAllocBytes`, and the refusal names that limit. So is what a
  rewrite takes to renumber the pages, 88 bytes each: over the limit it is refused as
  `ErrSizeTooLarge`.
- Ogg durations count from the granule position the stream starts at, read from the packets
  of its first audio page in all three mappings: a stream cut from a longer one with its
  timestamps kept no longer reports the original's length, and the bitrate follows. An Ogg
  FLAC whose `STREAMINFO` declares more than a page beyond what its pages hold, cut at
  either end, is reported (`truncated-audio`) and takes its duration from the pages.
- Ogg files behind an ID3v2 tag (with a gap or chained tags, as for FLAC) or ahead of ID3v1,
  Lyrics3 or APE tags are read. The tags are legacy (`stray-leading-id3`, `trailing-id3v1`,
  `trailing-lyrics3`, `legacy-ape`): out of the essence, kept by an edit, removed by
  `--legacy strip`, the ID3 and APE values shown in the family view. 1.8.0 refused a leading
  tag and read trailing ones as junk.
- An Ogg file whose streams begin together, as audio beside a Skeleton stream, is read and
  reported `multiplexed-stream`, where it read as `chained-stream` or, the Skeleton first, was
  refused. Like a chained file it refuses writes, and `caps` reports both, and a stream whose
  audio shares a page with its headers, as read-only.
- `copy`, `dump` and `caps` name the Ogg mapping (`Ogg Vorbis`, `Ogg Opus`, `Ogg FLAC`)
  where they printed `Ogg`, and JSON `subformat` carries it.
- A chapter edit on a QuickTime file whose tags are classic `udta` text atoms (a plain `.mov`)
  no longer plans every tag as removed.
- Of several `chpl` atoms the first holding chapters is read, and of several `udta` text atoms
  of one name the first holding a value; a clear left the second `chpl` to read back. The
  file is reported (`duplicate-tag-block`); an edit of the chapters or of that key removes
  the duplicates, warning `duplicate-tag-block-dropped` (`--strict` refuses) when one held
  content the file holds nowhere else, and any other edit keeps them. Of several `moov`
  atoms the first is read where the last was, and a write leaves the others as they are.
- A final `mdat` declared as running to the end of the file takes its real size before a
  chapter track's samples go behind it. The appended samples read as audio, so every chapter
  edit changed the digest, which `--verify` passed. Such an `mdat` over 4 GiB, or one cut short
  of its declared size, refuses the chapter track as unsupported (exit 3); tag edits still write.
- An MP4 chapter track's samples go behind the last whole atom, ahead of bytes that are none
  (an ID3v1 tag appended to the file, stray bytes, a second `moov` cut short). Written after
  them the samples read as part of those bytes, so each chapter rewrite left the previous
  ones in the file and a clear removed none.
- A chapter rewrite removes the old chapter samples' trailing `mdat` only when a text track's
  samples fill it end to end: one that opens with them and holds more, which lost those bytes,
  stays whole. An `mdat` they fill elsewhere in the file, which cannot be removed, is marked
  `free`.
- An MP4 whose chunk offsets land in no `mdat` keeps its digest through a chapter write: the
  fallback that hashes every `mdat` whole leaves out the ones chapter samples fill.
- Reading an MP4 with tens of thousands of `mdat` atoms and chunk offsets no longer takes time
  quadratic in them (16 s for a crafted 1 MiB file, now under a second).
- MP4 plans report `offset table shift(s)` only for a table an entry of which moves: none when
  the audio sits ahead of the `moov`, never the replaced chapter track's own table, and one on
  a first tag write ahead of the audio, which reported none.
- An MP4 chapter title that is not UTF-8 is read through a code page and reported
  (`invalid-text`), where it read as empty: Windows-1252 in a Nero `chpl`, Mac OS Roman in a
  chapter track, and the `chpl`'s page in a track beside such a list, so the two agree. A
  chapter edit stores it as UTF-8. A title ends at its first NUL, so a NUL-terminated one no
  longer makes `--add-chapter` or `copy` refuse the file.
- The MP4 chapter track is the first text or subtitle track that another track's `tref`
  `chap` entry names, in any track. A video track named there holds chapter thumbnails and a
  sound track is never one: where a list named a video track that came first in the file, the
  titles went unread, `--clear-chapters` deleted the video track and a chapter write replaced
  it with the text track, as one naming the audio track itself did to the audio. A chapter
  track only the video track names is read and edited.
- An MP4 chapter clear takes the chapter track out of every track's `chap` list, where it
  rewrote the audio track's alone and left the video track naming a track that was gone
  (ffmpeg's `Referenced QT chapter track not found`). The list keeps the video tracks it named
  and nothing else, so no reader takes another track for chapters. A new chapter track is
  named by every sound track and every video track that holds no thumbnails, in one list of
  it and the thumbnail tracks: ffmpeg takes the last list it reads for the whole movie.
- MP4 chapter titles in UTF-16 behind a byte-order mark, as QuickTime stores a title that is
  not ASCII, are read. They read as empty, raised `chapter-source-conflict` beside a `chpl`,
  and the next chapter edit wrote the empty titles to both stores. A track title that reads
  empty takes the `chpl`'s.
- An MP4 chapter track whose first chapter starts after zero runs its media on to where the
  last chapter ends. ffmpeg takes the media duration for that end, so it ended the last chapter
  early by the first chapter's start. Tracks written before read as they did. A chapter track
  whose media runs past the edit list that plays it, as another writer's can, ends its last
  chapter with the edits where that falls after the chapter's start.
- Planning an MP4 chapter write no longer takes time quadratic in the file's tracks and chunk
  offsets (2.4 s for a crafted 1 MiB file of 8,000 tracks, now under 10 ms).
- An MP4 keys store (`mdta`) reads ffmpeg's names as the canonical keys: `album_artist`,
  `track`, `disc`, `sort_name` and the other `sort_*`, `synopsis`, `compilation`,
  `gapless_playback`, `media_type`, `rating` (ITUNESADVISORY) and `tmpo`, and any alias
  spelling, in a freeform name too (`DATE`, `TOTALTRACKS`). They read as custom keys such as
  `TRACK`, which `--clear TRACK` could not reach. A new entry takes ffmpeg's name, and a track
  or disc number shares one `n/total` entry with its total.
- Two MP4 items holding one key (`gnre` beside `©gen`, `software` beside `encoder`, a freeform
  beside its atom) no longer merge into one two-valued item on the next edit. The first is
  read, the others show in the families (`conflicting-families`) and stay where they are until
  the key is edited, even to the value it has, which leaves one and reports the removal. Two
  items of one atom are both read and stay two until then, when they become one item of two
  values (`mp4-multi-value`). A bare year beside the full date of its key, as Picard's
  `originalyear` beside `originaldate`, is no conflict: the date is read.
- A tag store in a `meta` directly under `moov`, as Apple's recorders write, is read and edited
  where it is, with a chapter edit too; it went unread, and a write added a second store under
  `moov.udta`. Beside a store under `moov.udta.meta` it shows in the families, fills the keys
  that one lacks, keeps the keys it alone holds and follows each write for the others.
- Cover art in an MP4 keys store is read from Apple's `com.apple.quicktime.artwork` key and
  written there, where ffmpeg reads it. A tag edit keeps a cover item as it is, and no longer
  re-keys a `covr` item into an entry ffmpeg cannot read.
- An `mp4a` entry holding Vorbis, DTS, AC-3, E-AC-3, Opus or QCELP names that codec from its
  `esds` object type, MPEG audio its layer from the first frame, and any other object type
  itself, instead of `AAC`.
- MP4 bitrate counts the audio track's samples, not every `mdat` byte (a video beside it).
- `--no-padding`, `--padding 0` and `--preset minimal` remove the padding beside an MP4 `ilst`,
  and a padding policy alone no longer writes an empty `ilst` into a file with none.
  `--padding N` still reserves the space, now also in a file whose tags are QuickTime text
  atoms, which gains an `ilst` for it (it reported no changes). A shrink reads `-N bytes`, not
  `+-N`.
- An MP4 item in the atom of its key keeps the encoding the file gave it while its value stands
  (ffmpeg's 8-byte `disk`, an implicit-typed text), so an edit that stores nothing
  (`--set BPM=abc`) writes nothing. One under another spelling of its key (a freeform `DATE`)
  still moves to the key's atom with the next edit, which the plan now lists
  (`1 ilst item respelled`). A `trkn` or `disk` with no total field and an unsigned-typed
  `stik` or `cpil` are read.
- An MP4 `moov.udta` text atom whose key takes several values, or more than 65535 bytes, no
  longer holds it (`native-value-reduced`): the atom goes, or its entry is cleared where other
  languages share it, and the `ilst` holds the value. It was cut short, or kept the first
  value, and then disagreed with the `ilst`.
- Bytes behind an MP4's last atom that form none (a size under 8, a cut 64-bit header) are
  kept and reported (`trailing-bytes`) instead of failing the parse, as are fewer than 8, which
  went unreported.
- TrueHD in MP4 reports its name and the rate and 24-bit word length of its first major sync,
  where it read `mlpa`, 0 Hz and 16 bits. The DTS fourccs read `DTS`, and Matroska's
  `A_TRUEHD` and DTS variants take the same names.
- An MP4 keys item that is no text and hides a value a key would show (Apple's `rating.user`
  float, or an entry named for a canonical key) warns `invalid-tag-key` instead of going
  unmentioned.
- An MP4 keys item whose index lies past the keys table no longer takes the name of a key a
  write appends there.
- A Matroska element that runs past its parent, or bytes no element header parses from, in the
  Info, Tags, Chapters or Attachments is reported (`malformed-tag-entry`) and read as nothing,
  and a rewrite of that element leaves it out (`malformed-tag-entry-dropped`, refused under
  `--strict`). An edit wrote its tags and chapters inside the element's reach, where neither
  WaxLabel nor ffmpeg found them again. The `matroska-clusters-v2` label stays: only a file
  whose track states its codec or geometry in such an element hashes differently.
- A Matroska file cut short warns `truncated-audio`, and an edit that moves the audio keeps
  the Segment declaring the bytes the file lacks. It was resized to the cut file, which left
  the last Cluster running past it.
- Bytes between the elements of a Matroska Segment that head no element are stepped over to
  the next element, as ffmpeg does, kept where they are and reported (`trailing-bytes`). The
  read ended at them, so tags behind them went unread and an edit that moved the audio dropped
  them with everything behind. More than 64 KiB of them end the read, and a write is refused.
- Matroska text ends at its first NUL, with `malformed-tag-entry` when anything but padding
  follows, so a value read that way copies to a format that refuses a NUL.
- A Matroska track that states no channel count or sampling frequency reads the format's
  defaults, one channel and 8000 Hz, which mkvmerge leaves out (a mono file read no channel
  count), and FLAC takes them and its bit depth from the STREAMINFO in the CodecPrivate.
- A Matroska SeekHead that stands behind the Clusters follows an edit the padding absorbs,
  patched where it stands; it kept the old positions.
- A chapter that starts before zero or ends before it starts is refused at `Prepare`
  (`invalid-data`), on a `Transfer` too, instead of being written with another time.
- A new Matroska ChapterUID or FileUID takes eight bytes whatever its value, so a dry run
  reports the size the write has.
- A second Matroska `Chapters` element, which is not read, is reported (`duplicate-tag-block`),
  and the chapter edit that drops it says so (`duplicate-tag-block-dropped`).
- A picture edit leaves the Matroska attachments it does not change as they are, where they
  stand: file name, MIME type, description and UID. Every image attachment was written again
  as `cover` or `small_cover` with a new UID, and one with no data was dropped. An image type
  declared for bytes the sniffer knows no signature for (SVG) is the picture's type, in every
  format, instead of `application/octet-stream`, with the size declared beside it; `copy`
  carries it so, and Matroska names its attachment by it (`.svg`, not `.jpg`).
- An edit of another key, or `lint --fix`, leaves Matroska `TITLE` SimpleTags alone. With no
  `Info.Title` in the file it moved the first into one and dropped the rest, which `--strict`
  refused. An edit of the title still writes `Info.Title`, and one that only repeats values a
  single title cannot hold is a no-op that warns, not a rewrite.
- Matroska tags targeted at an attachment, a chapter, an edition or a track that holds no audio
  stay out of the file's tags and out of `copy`; they are listed in `dump --native`
  (`ScopeAttachment` is new) and no edit of the file's tags changes them. They read as the
  file's own values, raised conflicts, were dropped by an edit of the same key, and a Tag
  naming an attachment took the file's new tags. A target UID of 0 names every target, so
  such a Tag is the file's own, at the scope its level gives.
- In a Matroska file tagged by level, a `TITLE` at album level beside a `TITLE` at level 40 or
  under, the album-level `TITLE` and `ARTIST` read as `ALBUM` and `ALBUMARTIST` instead of a
  second, conflicting title and artist. Each key is written back where the file keeps it, and
  an edit that ends the layout respells what stays at album level as `ALBUM` and
  `ALBUM_ARTIST`. A file with album-level tags alone reads as before.
- A Matroska SimpleTag named by an alias spelling (`YEAR`, `TOTALTRACKS`, `ORGANIZATION`,
  `USLT`) reads under the key the alias names, as in the other formats.
- WebM chapters are written without the `EditionFlagDefault`, `ChapterFlagHidden` and
  `ChapterFlagEnabled` its subset lacks; a hidden or disabled chapter warns
  `chapter-metadata-dropped` and `copy` grades it lossy.
- A Matroska SimpleTag whose value an edit keeps is written again as it is, so its
  `TagLanguageBCP47`, `TagDefault` and nested SimpleTags survive an added value.
  `tag-structure-dropped` now reports a `TagDefault` of 0 and no longer a `TagLanguageBCP47`
  of `und`.
- Clearing the chapters of a Matroska file with several editions says that the others go too
  (`chapter-metadata-dropped`, refused under `--strict`), as `caps` now states.
- `copy` into Matroska or WebM keeps a last chapter end that equals the source's duration
  where the destination is as long; it was written open. Into a shorter file it still is.
- A Matroska key cut to a value that several SimpleTags of one narrower scope hold reads back
  that value once. With the album-scope value gone those copies led the reading, the value read
  twice, and the same edit wrote again; such a key is now written whole at album scope.
- A key whose APEv2 item name would fall outside the 2 to 255 printable ASCII characters the
  format allows (`X`, a 256-character key) is not written to WavPack, Monkey's Audio or
  Musepack: the write warns (`value-dropped`) and keeps the items the file holds, and `copy`
  grades the key dropped. Such a name already in a file is reported (`malformed-tag-entry`).
- A refused set of a key that several APEv2 items hold (a reserved name, a cover item's, one
  outside the format's rule) keeps every one of them; the items after the first were dropped.
- Every binary `Cover Art (<role>)` item is read as a picture of its role, not only the front
  and back covers: the names Mp3tag, Kid3 and TagLib# write, foobar2000's `Artist Picture` and
  `Cover Art (Disc)`, and an unknown role as Other. A picture of any role is written under a
  name of its own, as Mp3tag and Kid3 spell it; a third picture was dropped and an artist
  picture stored as a cover. Only a second new picture of a role has no name left
  (`picture-unsupported`), and adding again the picture a file holds changes nothing.
- A picture edit leaves the APEv2 cover items it does not change as they are: item name, stored
  file name and flags. Every cover was written again under a made-up file name.
- `--remove-pictures` (`ClearPictures`) also removes the APEv2 cover items that did not decode,
  as it removes such pictures from FLAC and Ogg.
- The read-only flag of an APEv2 tag, set in its header or its footer, survives a rewrite in
  both, and `dump --native` shows it; it does not stop an edit.
- APEv2 item bytes past the items the footer counts, or behind an item that does not parse, are
  reported (`malformed-tag-entry`), and the rewrite that drops them says so
  (`malformed-tag-entry-dropped`, refused under `--strict`); they went silently. In a legacy
  tag a strip removes, or a duplicate tag a rewrite drops, they count as content only that
  tag holds. A write that leaves the items of a WavPack, Monkey's Audio or Musepack tag as
  they are copies the tag as it is.
- `dump --native` names an APEv2 item's type, `external locator` and `reserved type 3` beside
  `binary`, and marks a read-only item.
- An empty value ahead of or between the values of an APEv2 item is stored and read back. One
  at the end reads as a terminator, so it is dropped with a warning (`value-dropped`) and
  graded lossy by `copy`. Empty values were dropped silently, and a key set to nothing but
  empty values was cleared; it now holds one empty value.
- A slashed APEv2 track or disc number behind a NUL terminator is a number and a total like
  any other: an unrelated edit added a second, stray total item.
- A WMA string is read up to its first NUL, as Windows reads it: a value, a descriptor name, a
  marker description. Text behind the NUL is reported (`malformed-tag-entry`); it was read into
  the value, NUL and all, or kept the descriptor from being read.
- `WM/IsCompilation` in a WMA file reads as `COMPILATION`.
- `copy` grades each item by what the destination holds once written, so the report and
  `--strict` say what the file gets. Lossy where they read carried: a second value on an ID3
  key whose frame holds one, values `--id3-multi slash` joins into one, a custom key the
  format reads back under another name (`TCMP` in ID3), a language an ID3 frame cuts to
  three bytes, a chapter time finer than the format counts in or past the largest it stores,
  and the size a FLAC picture block declares for a link, copied to a format with no size
  fields. `PlanTransfer` grades these from the format alone; a prepared copy is also held to
  what its own plan writes.
- A copy no longer fails whole over one item the destination cannot take: the item is dropped
  with the reason and the rest is written. That covers a value, chapter list or synced lyrics
  set holding a NUL byte, a link picture onto WavPack, Monkey's Audio or Musepack, a cover or
  value over what the store holds, and an item the writer stores nothing of. A dropped item
  is left unwritten, so the destination keeps what it held: an empty track number in MP4
  deleted the number the destination had. Values that fit one by one and overflow together
  still refuse the write (`content-too-large`).
- A copy onto a file that already holds the source's metadata writes nothing and loses
  nothing, onto itself too: what the destination holds as given is carried whatever its format
  can write. `copy X X` rewrote an AIFF's text chunks, graded a Musepack file's chapters
  dropped (so `--strict` refused), failed on WMA and on a file with no audio, trimmed the
  spaces around a number, and on an MP3 holding a lyric in `eng` beside one in no language
  kept only one of the two. A repeat of a copy finds what the first stored and writes nothing.
- A copy that could store nothing says `no changes written; N item(s) could not be stored`
  where it said `already up to date`. A refused or failed copy names the destination
  (`waxlabel: <dest>: ...`), and `--json` reports a failed save in the copy object, `error`
  beside the `transfer` report.
- `set --id3-multi slash` warns (`value-dropped`, refused under `--strict`) when it joins
  several values into one; it was silent.
- An edit checks chapters and synced lyrics for NUL bytes and invalid UTF-8 only where it adds
  them: one the file already holds no longer refuses `--add-chapter` or a lyrics edit beside
  it.
- An MP4 tag value over the allocation limit refuses the write as `content-too-large` (exit
  3), like a cover, not `invalid-data` (exit 4).
- `copy` and `diff` read the spellings of a boolean every writer stores alike (`yes` and `1`
  under COMPILATION) as one value.
- `AddPicture` of a link picture on WavPack, Monkey's Audio or Musepack is refused
  (`unsupported-tag`), or dropped with a warning under `WithAllowUnsupportedDrop`; the URL was
  stored as a cover.
- Matroska writes a slashed track or disc number that stands among several values as the
  number, and its total under TRACKTOTAL or DISCTOTAL where the file states none, the way it
  is read back. Left slashed, every rewrite of the file added another total.
- A closed output pipe (`... | head`) no longer cancels the writes of `set`, `copy`,
  `lint --fix`, `clean --remove` or `export-picture`: they finish, and the exit status is the
  one the writes earned, where files were left unwritten behind an exit 0. An interrupt still
  stops them (exit 130). `set --json` and `copy --json` keep a file's failure when the JSON
  itself cannot be written, and `diff --json` its exit 1 for files that differ.
- An unquoted value with a space in it is refused before anything is read or written (exit
  2, naming the stray word) for every flag that takes a value, not `--set` and `--add`
  alone: `--add-chapter 0:00.5=Intro Part` saved a chapter `Intro`, and `--padding 8 KiB`
  padded by 8 bytes, before failing on the second word.
- `lint --json` `fixable` agrees with `--fix`: false on a file the fix cannot be written to
  (WMA, fragmented MP4, a chained or unaligned Ogg stream, a Matroska file that cannot be
  rewritten, no audio) and for a stamp under `ENCODEDBY` beside one under `ENCODER`; true
  for a `conflicting-families` finding the fix settles by removing a stamp, and for
  `single-valued-multi` of an `ENCODER` it leaves one value or none of.
- `lint --fix` removes stamps and a legacy container's copies of what the tags hold, and no
  value the file holds once. A legacy container with a value of its own under a key the tags
  hold too (another title, a clean encoder name beside a stamp) is kept; it was stripped
  whenever it held no key of its own. Under a stamped `TSSE`, a WAV `ISFT` naming the real
  encoder is written to `ENCODER`; it was cleared with the stamp, unreported.
- `caps` reports a Matroska file no edit can be written to (bytes inside the Segment that
  are no element, a linked or unread index, an unread Segment CRC-32) as read-only, with
  the reason, as it does a chained Ogg stream, and `copy` onto one lists each item as
  dropped before it refuses; the items read `carried`.
- A file name can no longer forge a line of output: the outcome lines of `set` and `copy`
  (`Saved`, `Wrote`, `No changes`, `Edit discarded`, `Dry run`), the extension-mismatch
  warning, and the reason of a per-file error or post-write note print a newline as `\x0a`.
  The per-file line of a FIFO or other non-regular file names the path once.
- `caps`, `diff`, `copy` and `export-picture` report each operand on its own. A directory or
  missing path beside a good file no longer ends `caps` before the file is described, and
  `diff` and `copy` read both operands, so the exit class no longer depends on their order
  (`diff missing corrupt` exited 6, `diff corrupt missing` 4). Their JSON error names the
  operand.
- Standard input over `--max-size`, or that cannot be buffered, is the `-` operand's own
  failure (`<stdin>` in its line and JSON element): the other operands are still read, and a
  corrupt one outranks it. A buffering failure is `io` and names the temp directory;
  `TMPDIR=/nonexistent` read `not-found` and named the temp file.
- The first Ctrl-C ends a read of standard input that is still waiting for data (exit 130);
  it took two.
- A key the tag model refuses (`--set 'Ä=1'`, `--clear 'a=b'`) reports the `invalid-key`
  code the README lists; it read `usage`.
- `--max-size` refuses a size that is not a whole number of bytes, as `--padding` does:
  `0.5` meant unlimited and `1.5` one byte. A whole size written with a fraction (`8.2MB`,
  `2.01GB`) is taken exactly; `--padding` refused some. `--output-gain` takes a plain decimal
  only (`1_0`, `0x1p-2` and `1e1` were accepted), and an empty `--output-gain`,
  `--synced-lyrics-lang` or `--picture-description` is a usage error, not unset.
- `caps --format` takes every format and container name the tool prints (`"Ogg Vorbis"`,
  `"AAC (ADTS)"`, `"Monkey's Audio"`, `WavPack`, `Musepack`), and `rf64`, `bw64` and `aifc`,
  which report that container as the subformat; `wma` and `asf` report `ASF`, as a file does.
- A `--remove-picture` value that is neither a role nor a 1-based index is one usage error
  for the run (exit 2), not a failure per file (exit 6), and `--synced-lyrics-lang` is checked
  whether or not the run authors lyrics.
- `--set TRACKNUMBER=3/10 --clear TRACKTOTAL` warns (`number-total-conflict`) that the `/10`
  is not stored; the total vanished silently.
- Text output elides a key over 96 bytes, as it elides a long value; a 50,000-character key
  printed whole. A chapter title, a synced lyric line, a description and a per-family value
  of `dump --native` are held to the 4 KiB a tag value is, and no line of text output passes
  16 KiB. A change line of a key with very many values shows about 4 KiB of them and counts
  the rest (`…[+872 more]`). JSON keeps them whole, but for a lint finding, which quotes a
  malformed value at 96 bytes.
- Text output also escapes the invisible operators (U+2061 to U+2064), the deprecated format
  characters (U+206A to U+206F), interlinear annotation marks, tag characters, the soft
  hyphen, the combining grapheme joiner, the Mongolian vowel separator, the Khmer inherent
  vowels and the Hangul fillers, as `\uXXXX` or `\UXXXXXXXX`: a title `Pay\u2062pal` no
  longer reads `Paypal`. Joiners and variation selectors still print; a flag emoji spelled
  with tag characters (Scotland's) now shows as escapes.
- JSON `file`, `output`, `source`, `a` and `b` carry a file name that is not UTF-8 with each
  invalid byte as `\xNN`, as text output shows it, instead of U+FFFD, which named no file;
  so does the message of an error that names the path.
- `lint` reports a tag value, chapter title or synced lyric line holding a NUL byte
  (`invalid-text`): no writer stores one, so an edit of the key that keeps the value is refused
  and a copy does not write it. It said `no issues`, and marked an encoder stamp beside such an
  `ENCODER` value fixable, which `--fix` then failed on.
- The note for an unknown key spelled like an ID3 frame ID suggests the key that frame holds
  (`TCON`: GENRE, `TDRC`: RECORDINGDATE) instead of the nearest spelling (`TDRC` suggested
  ISRC), and nothing for a frame that holds no one key (`TIPL`, `WOAR`).
- A track or disc number written `3 of 12` reads as the number and its total in every format,
  as `3/12` does. It read as no number (0) in `Fields()` and `tag.ParseNumPair`, the canonical
  `TRACKNUMBER` held the text whole and linted `malformed-number`, and a copy to MP4 dropped
  it. The word may be in any case, with or without spaces, and either side may be empty; other
  text that holds it (`Part 3 of 12`) is still `malformed-number`. `--set TRACKNUMBER="3 of 12"`
  stores 3 and 12, an edit that changes either half rewrites the stored text as the format
  writes a pair, and an edit that leaves both alone keeps it as it keeps `3/12`.
  `tag.NumberTotalSplit`, `tag.ValidNumericValue`, `tag.NegativeNumericValue`,
  `tag.EmptyNumberWithTotal` and, for a track or disc number, `tag.NumericValuesEqual` take
  the form; `tag.SplitNumberTotal`, which takes no key, still knows the slash alone.
- A legacy tag that holds a number and its total as one value (an APE `Track=3/12` beside an
  ID3 `TRCK`) is compared half by half: one that agrees no longer lints
  `conflicting-families` and `lint --fix` strips it, and a total only it holds is
  `legacy-only-tags`.
- An MP4 freeform `TRACKNUMBER` or `DISCNUMBER` item reads as the number and total its text
  holds, as a keys-store entry does. One with no total (`3/`) hid the total of the `trkn` atom
  or of another item, which an edit of the number then removed; one that repeats the `trkn`
  atom linted `conflicting-families`; and with several, one holding a total, clearing the
  total wrote one.
- A WAV `IPRT` item that holds a total and no number (`/12`) keeps the total through an edit
  that names it: setting the value it held dropped the total where an `id3 ` chunk stood
  beside it, and a new value went to an `id3 ` chunk the file did not have.
- A WAV track number or total given several values keeps the first and reports the rest
  `value-dropped`, once, and gains no `id3 ` chunk for them: its `TRCK` frame holds one of
  each too. A second number added a chunk that held no more, and a second total went with no
  more than `single-valued-multi`. `native-value-reduced`, which says the `id3 ` chunk keeps
  the full set, is given only where it does: not for a WAV track number or date, nor for
  values a slash policy joins.
- An ID3 `TXXX:TRACKNUMBER` or `TXXX:DISCNUMBER` frame holding `3/12` reads as the number and
  its total, as `TRCK` does, and an edit of either half leaves one of each. It read whole; a
  total set beside it gave two numbers, and a new number dropped its total.
- An edit that re-renders an ID3 `TRCK`, `TPOS` or `MVIN` frame warns `value-dropped` for a
  value past the first of its number or total that no frame of the written tag holds
  (`--strict` refuses), as MP4 does. It dropped them unreported. A value a `TXXX` frame still
  holds, or one that repeats or respells what is kept (`03` beside `3`, `3/12` beside a number
  3 and a total 12), is not one.
- An ID3 edit warns `value-dropped` once for one loss. A value no frame took (an all-empty
  number, genre, date or recording ID, a total beside a number that is none, a v2.3 date with
  no year) also warned of the trailing empty that went with it, and an empty credit warned
  twice. An empty value past the first of a number or total is reported as one the frame
  leaves out: it read as a list's trailing empty, and went unreported under `--id3-multi
  repeat` or `slash`.
- An MP4 number set to several values, the first holding its total (`3/12`, `4`), stores the
  first number, as it does of several plain ones. It kept the number the file had.

### Changed

- Matroska's transfer reason for a number with its total among several values reads `a number
  with its total among several values ...`; it read `a slashed number ...`.
- New files take their mode from the umask (0644 under the usual 022, 0600 under 077)
  instead of a fixed 0644. A rewrite keeps the replaced file's owner and group where the
  caller may set them and, on Linux, its `user.*` attributes and POSIX access ACL, or its
  lack of one where the directory's default ACL would add one. Windows replaces through
  `ReplaceFileW`, which keeps the file's ACL and attributes, and falls back to a plain
  rename on a share that refuses it.
- `-o` without `--overwrite` also refuses a target created while the write runs, except at
  the last moment on a filesystem without hard links (FAT, exFAT, some network shares).
- MP3's write report renames its trailing-tag operations: 1.8.0's `ID3v1 strip`,
  `ID3v1 preservation`, `APEv2 strip` and `APEv2 preservation` read `trailing ID3v1 strip` and
  so on, as FLAC and the APE-tagged formats word them, with `(N stacked tags)` for a run and
  `trailing Lyrics3v2 strip` for a Lyrics3 block; ADTS and FLAC follow. In `dump --native` and
  JSON `native[].kind`, `APEv2 (legacy)`, `ID3v1 (trailing)` and `ID3v2 (leading)` read `APEv2`
  (`APEv1` for a version 1 tag), `ID3v1` and `ID3v2`.
- **The `wavpack-v2`, `monkeys-audio-v2`, `musepack-v2`, `mp3-frames-v2` and `aac-adts-v2`
  essence extents** leave trailing, stacked and duplicate tags, Lyrics3 blocks and junk out of
  the essence, which v1 hashed as audio, and the MP3 and ADTS extents the bytes between the ID3v2
  tag and the first frame too. `verify` labels the change; stored v1 digests stay labeled v1 and
  never compare equal, so those digests need a rehash.
- **The MP4 essence extent is `mp4-samples-v4`**: the sound tracks' sample chunks, so a video
  track's and the chapter track's samples are out of the digest and two files with the same
  sample entry and audio packets hash the same. A file whose sample tables cannot be read, or
  place a chunk in no `mdat`, keeps `mp4-mdat-v3`: every `mdat` from its first chunk but those
  chapter samples fill. `verify` labels the change; a stored v3 digest of any other file never
  compares equal and needs a rehash.
- The v2 essence ends where the stream says it does: by the WavPack blocks' sample counts (with a
  length every block states, those in the 64 KiB before the tags, so a break at or before the first
  of them, or a stream of that length joined there, reads as part of the stream), a Monkey's Audio
  3.98+ descriptor's byte counts, a Musepack SV8 `SE` packet, the ADTS frames, or an MP3 VBR
  header's byte count that ends a frame, else the MPEG frames in the 64 KiB before the tags; a last
  ADTS or MPEG frame the tags cut short stays audio.
- MP3 and ADTS measure that end as a legacy strip leaves the file, so the essence does not depend
  on the tags and a strip keeps the digest: an APE tag between two concatenated streams leaves the
  second in the essence, as do the ID3v1 and ID3v2 tags `cat` leaves between two tagged files,
  which stay there unread and are counted in a `trailing-bytes` warning (ADTS goes on past at most
  `MaxElements` such joins).
- Where no v2 end is known (Musepack SV7, Monkey's Audio before 3.98, an MP3 whose frames do not
  end cleanly before the tags, or an SV8 or WavPack stream too long to walk within `MaxElements`
  headers, a WavPack one only when the 64 KiB before the tags do not settle its end, whose digest
  then depends on that limit), junk found after the tag still hashes.
- A custom key spelled like an ID3 frame ID this library reads as something else (`TBPM`, `TCON`,
  `TIT2`, `TXXX`) is stored as a `TXXX` frame of that name and reads back unchanged, instead of
  writing that frame (`--set TBPM=128` read back as BPM); `TCMP` reads back as COMPILATION, the
  spelling ffmpeg writes. `USLT` is an alias of LYRICS on every format.
- `PaddingPolicy.Max` also caps the padding an MP3 or ADTS front tag or a FLAC reuses in place, so
  a rewrite shrinks one with more free space than that (1 MiB by default) to it; `--padding N`
  sets no cap. A FLAC plan lists the cut (`padding 4194304 -> 1048576`).
- The `comment-description-dropped` warning is gone: every ID3 comment frame keeps its own
  description and language through an edit. A described `USLT` frame reads as LYRICS, and
  lyrics told apart by description or language no longer lint `single-valued-multi`. A WAV or
  AIFF gains an ID3 chunk when a comment or lyric has a description or language to store. A
  stray or duplicate ID3v2 tag whose comment or lyric has a description, or a language other
  than `eng`, counts as content a strip keeps and a drop reports.
- `HashAudioEssence`, and so `verify`, refuses a chained Ogg file (`unsupported-stream`, exit
  3): only its first link is read, so the digest stood for part of the audio. The Ogg extents
  keep their names; a file with junk between its pages hashes the pages behind the junk too,
  and a second stream within 64 KiB of junk behind the first makes the file chained, where
  it read as trailing bytes. A file with more junk between its pages than a read crosses has
  no digest and takes no write (`invalid-data`).

### Added

- `FamilyValue.Targeted`, and `"targeted": true` on a `dump --json` source, mark the values of
  one Matroska target (a chapter, an edition, an attachment, tracks with no audio), which are
  listed and are not among the tags; `dump --native` says whose they are.
- `ErrContentTooLarge` (`content-too-large`, exit 3), for a write that would exceed a
  format's size or count limit for content other than a picture.
- Warning codes `trailing-lyrics3` (a Lyrics3 block), `leading-bytes` (bytes between a
  leading tag and the first frame), `page-gap` (bytes between Ogg pages) and
  `multiplexed-stream` (concurrent Ogg streams). `lint` reports the first three as warnings
  and the last at info severity.
- Canonical keys `SHOW`, `SHOWSORT`, `EPISODEID`, `EPISODENUMBER`, `SEASONNUMBER` and
  `NETWORK`. An edit trims the two numbers like other single-token values.
- MP4 reads and writes them as the iTunes TV atoms (`tvsh`, `sosn`, `tven`, `tves`, `tvsn`,
  `tvnn`) and, in a keys store, under ffmpeg's `show`, `sort_show`, `episode_id`,
  `episode_sort`, `season_number` and `network`. A number the integer atom cannot hold as
  written is stored as text.
- `WithNoReplace()`, a write option that makes `SaveAsFile` refuse an existing file with
  an error matching `fs.ErrExist`, and `WithLockWait(fn)`, called when an in-place save
  waits on another process's lock.
- Comments and lyrics carry a description and language: `Document.Comments`,
  `Document.Lyrics`, `Editor.SetComments`, `Editor.SetLyrics`, and `--comment-desc`,
  `--comment-lang`, `--lyrics-desc` and `--lyrics-lang` for the values an invocation sets or
  adds. ID3 keeps both, one `COMM` or `USLT` frame per description and language, and Matroska
  the `TagLanguage`; elsewhere an authored one warns `value-reduced`, and a comment description
  naming machine data (`iTunNORM`, ReplayGain) is refused. Language codes read in lowercase.
  `copy` carries them and grades a dropped one lossy, `diff` compares them where both formats
  store them, `dump` prints them, `caps` lists them, and JSON `dump` and `diff` gain `comments`
  and `lyrics`.
- `Editor.ReplacePictures(match, p)` puts a picture in place of the ones a predicate selects,
  keeping the order of the rest.
- `Capability.ChapterTimeUnit` and `Capability.ChapterTimeMax`, the step a format counts
  chapter times in and the largest it stores, and `Capability.PictureGeometry`, set where a
  format has fields for a picture's size.
- `TransferReport.NoChangesLine`, the headline of a transfer whose plan writes nothing: what
  could not be stored, or nothing left to bring. `Plan.String` prints it for such a plan
  where it printed `the edit was discarded`.
- `verify` lists what reading a file warned about under its digests, as `dump` does (not with
  `--quiet`), and its JSON gains `warnings`; a chained file it refuses has that warning on
  stderr ahead of the error. `caps` says why a file of a format it writes is read-only, and
  its JSON gains `readOnlyReason`.
- `tag.ElideKey` and `tag.ElideSnippet`, a key or quoted text shortened for display as
  `tag.ElideValue` shortens a value; `tag.ElideValues`, a key's values joined for one line,
  the ones past the display length counted; and `Warning.Text`, a warning's message with the
  keys it names shortened, which `Warning.String` prints.
- An `inherited-encoder` warning from an ID3, APEv2 or ASF tag names the field that holds the
  stamp in `Warning.Keys`.

## [1.8.0]

### Fixed

- QuickTime and ISOBMFF audio fourccs (`.mp3`, `sowt`, `lpcm`, `ipcm`, `fl32`, `fpcm`,
  `ulaw`, `ima4`, ...) report the canonical codec with the fourcc as `codecProfile`, so a
  `.mov` MP3 reads `MP3`/`.mp3` like its `mp4a` twin. A QuickTime `ms` + WAVE-format-tag
  fourcc names the codec that tag names in a WAV or WMA file.
- Uncompressed MP4 entries report their real bit width, not the fixed 16 the sample entry
  stores: from the fourcc for `in24`/`in32`/`fl32`/`fl64`/`ulaw`/`alaw`/`ima4`, the `pcmC`
  box for `ipcm`/`fpcm`, and a v2 entry's format flags for a float `lpcm` stream.
- A hi-res ISOBMFF `ipcm`/`fpcm` track reports its sample rate. The 16.16 entry field holds
  nothing above 65535 and these entries carry no configuration, so the rate came out as 0.
- AIFF-C compression types report the same codec and `codecProfile` as the matching
  `.mov` fourcc: `sowt` reads `PCM`/`sowt`, `ima4` reads `IMA ADPCM`/`ima4`, `.mp3` reads
  `MP3`/`.mp3`, and a `ms` + WAVE-format-tag type names that tag's codec. The AIFF-only
  names (`AIFF-C XYZ!`, `PCM (little-endian)`) are gone.
- WAV and WMA name format tag 0x0050 `MP2`.
- WMA Lossless bit depth comes from the codec extra bytes, where decoders read it, not
  from the decorative `wBitsPerSample`.
- Declared lengths in a WMA file and a TIFF cover image are bounds-checked against the
  remaining bytes. Adding them to an offset first let a crafted length overflow negative and
  pass the check, which panicked a 32-bit build. A WMA Data Object declaring an impossible
  length reports an unknown audio extent on any platform.
- AIFF-C `ima4` and MACE report their real length. COMM's `numSampleFrames` counts packets
  for those types, so an `ima4` file read 64 times too short. Sample count, duration and
  bitrate follow the packet layout; `ima4` reads 4-bit and `alaw`/`ulaw` 8-bit whatever
  COMM says; `mac3` reads as `MAC3`, as ffmpeg does; a packing the reader cannot size keeps
  the declared count and reports no bitrate.
- An AIFF whose layout the reader can size never reports more audio than its SSND chunk
  holds, and reports `truncated-audio` when COMM overstates. This also covers a well-formed
  file with an overstated COMM, such as an `ima4` written with the spec-literal frame count,
  as WAV does. The document a write returns agrees with a fresh parse of its output.
- A hostile AIFF COMM whose bitrate exceeds `int32` reports the saturated maximum rather
  than an intermediate clamp divided down again.
- The document an MP4 write returns carries the `invalid-tag-key` warnings a fresh parse of
  the output raises for the preserved freeform items.
- An AIFF sample width that is not a whole number of bytes reports the bitrate of the stored
  bytes, as ffprobe does: a 20-bit stream stores 3 bytes per sample, so stereo 44100 Hz
  reads 2116800 bps, not the 1764000 the declared width implied.

### Changed

- **The ASF essence extent is `asf-packets-v2`**, salting the WAVEFORMATEX fixed fields as
  stored, including the full-width byte rate and the block align. v1 kept 16 bits of the
  byte rate, so streams whose rates differed by a multiple of 65536 salted alike.
  `verify` labels the change; stored `asf-packets-v1` digests stay labeled v1 and never
  compare equal, so every WMA digest needs a rehash.
- `dump` shows no bit depth for lossy WMA (v1, v2, Pro, Voice).

## [1.7.0]

### Added

- `Document.Transfer()`, a builder for a metadata copy with a replacement timeline:
  `SetChapters` and `SetSyncedLyrics` write the given list in place of the source's, so a
  caller that has remapped a cut copies in one write. A replacement is written as given
  against the destination's timeline, so a final chapter meant to run to the destination's
  end carries a zero `End`; passing none clears the destination's own.
  `PlanTransfer`/`PrepareTransfer` are unchanged.
- The Ogg Opus output gain, the decoder-applied gain `OpusHead` declares. It reads into
  `Properties` and shows in `dump` (`gain -3.50 dB`, `outputGainDb` in `--json`, an
  `OpusHead` note in `--native`), `caps` (`output gain`), and `diff`, which no longer calls
  two files identical when only their header gain differs. `Editor.SetOutputGain` and
  `set --output-gain DB` write it, leaving every audio page byte for byte, and touch page 0
  alone when no R128 rebase accompanies it. The unit is the raw Q7.8 integer the spec and
  the R128 tags use; the CLI takes decibels. RFC 7845 applies `R128_TRACK_GAIN` and
  `R128_ALBUM_GAIN` on top of the header, so a gain edit rebases them by the same change and
  playback loudness is unchanged, unless the same edit sets, clears, or keeps them
  (`WithKeepR128Gains`, `--keep-r128`). A rebase outside the signed 16-bit range refuses the
  edit. New codes: `output-gain-unsupported`, for a format that stores none (`--strict`
  escalates it), and `output-gain-r128-tags`, an advisory for an R128 tag a gain change left
  alone, either kept by request or not a Q7.8 integer.
- QuickTime version 2 sound sample entries, the shape ffmpeg writes into a hi-res `.mov`:
  their float64 rate and 32-bit channel count are read, so such a file reports its geometry.
- HEIF/HEIC, AVIF and JPEG XL in the image sniffer, so such a cover embeds under its own
  type instead of as `application/octet-stream` under `--force`. The image-sequence brands
  report their registered types (`image/heic-sequence` and siblings), and a JPEG XL
  codestream reports its canvas size. Cover file names built from a MIME (a Matroska
  `cover.<ext>` attachment, an APE Cover Art item) cover every format the sniffer knows, so
  a WebP or TIFF cover is no longer named `.jpg` or left without an extension.
- `UnrecognizedMIME`, `LinkMIME` and `RecognizedImageFormats` name the MIME a junk cover
  reads under, the `-->` URL-link sentinel, and the formats `IsRecognizedImage` accepts, so
  callers need not hardcode them.
- `Finding.Fixable` and the `fixable` field of `lint --json` say whether `lint --fix` acts on a
  finding, decided by the same gates the fix applies.
- `set` and `copy` take `--id3-multi null|repeat|slash`, the CLI form of `WithID3MultiValue`,
  so an MP3 can be written with one frame per value for readers that do not split the
  NUL-separated form.
- `waxlabel clean DIR...` lists the `.waxlabel-*.tmp` files an interrupted write left beside
  its target and deletes them with `--remove`; files newer than an hour are skipped unless
  `--all`. `--recursive` follows a symlinked root and reports an unreadable subtree as an
  `io` error (exit 6) while cleaning the rest. Recursive `dump`/`plan`/`set`/`lint`/`verify`
  count the leftovers they pass by the same rule, so the note never points at a command that
  then finds nothing. `IsTempFileName`, `TempFilePrefix` and `TempFileSuffix` expose the
  naming rule.
- RIFF INFO `ITCH` (ffmpeg's `encoded_by`) and `IENG` read and write as `ENCODEDBY` and
  `ENGINEER`. An MP4 mdta name that is not a valid key as spelled (`custom_key`,
  `com.apple.quicktime.author`, `org.example.thing`) folds to a custom key (`CUSTOM_KEY`,
  `AUTHOR`, `ORG.EXAMPLE.THING`) so `copy` and `diff` see it; this surfaces a phone
  recording's `MAKE`, `MODEL` and `LOCATION.ISO6709`. An edit rewrites the file's entry
  under its original spelling. `tag.FoldKey` is the folding rule.

### Changed

- `durationMs`, chapter `startMs`/`endMs`, synced-lyric `timeMs`, and the human chapter and
  lyric timestamps round to the nearest millisecond instead of truncating. `diff` still
  compares the exact stored offsets, so a Musepack chapter starting between two milliseconds
  (it stores sample offsets) still differs from its copy into a whole-millisecond store
  (ID3 `CHAP`).
- Every LRC line the parser drops counts in `synced-lyrics-line-dropped`, including a bare
  `[Chorus]`-style section header; only LRC metadata tags and blank lines are exempt.
  `--strict` therefore refuses an LRC file with section headers.
- Human output escapes the Unicode bidirectional controls, zero width space, word joiner,
  byte order mark and line/paragraph separators as `\uXXXX`, and `dump`'s tag table
  prints a line break as `\x0a` for every key except LYRICS, COMMENT, DESCRIPTION and
  LONGDESCRIPTION, whose values keep the indented multi-line display.
- **The Ogg Opus essence extent is `ogg-opus-packets-v2`**, hashing the `OpusHead` with its
  `output_gain` masked, so a gain edit keeps the digest and two copies differing only in
  gain dedup. `verify` labels the change; stored `ogg-opus-packets-v1` digests stay labeled
  v1 and never compare equal, so every Opus digest needs a rehash.

### Fixed

- A picture whose bytes no decoder can read reports the unrecognized MIME with no
  dimensions, whatever its container declared (an APIC or FLAC PICTURE claiming `image/png`
  over junk), so `lint` flags it, `export-picture` labels it as such, and a transfer never
  re-labels it as the claimed type. `Editor.AddPicture` applies the same rule to a caller's
  MIME. A `-->` URL-link picture keeps its declaration, since it describes its payload
  rather than claiming an image format, so a picture edit no longer rewrites an ID3 or FLAC
  link as a broken cover holding a URL.
- A cover in an image format the sniffer does not know is carried into Matroska again. Its
  picture capability claimed only `image/*`, while its writer and reader handle the
  unrecognized MIME under the cover-art name, so a transfer dropped a cover the write would
  have stored.
- A WAV's LIST/INFO items untouched by an edit are copied verbatim rather than regenerated
  from the merged tag set, so an INFO value the id3 chunk disagrees with, a second
  identifier for the same key (`IPRT` and `ITRK`), and duplicate items survive an unrelated
  edit, which no longer spawns an id3 chunk to hold INFO's duplicates. An explicit set of a
  conflicting key re-renders the INFO item and reports
  `LIST/INFO conflict resolved (KEY)`; a track edit updates every identifier that carried it.
  AIFF's `NAME`, `AUTH`, `(c) ` and `ANNO` chunks follow the same rule, reporting
  `native text chunk conflict resolved (KEY)`.
- WAV and AIFF report what a write does to their native tag container: an edit that clears
  every value reports the deletion (`LIST/INFO drop`, `native text chunk drop`, and the same
  for an emptied id3 chunk), and a container left byte for byte no longer claims a rewrite.
  The rewrite line tracks bytes, not values, so a chunk that only loses an unreadable tail
  or moves in a regrouping still reports one.
- `--legacy strip` on an AIFF reports the native text values it destroys. The strip
  consolidates into the ID3 chunk, and a chunk value the projection did not select has no
  canonical key to carry it, so it was deleted without warning.
- `set --set ENCODER=<the stamp the file already carries>` on a WAV keeps the value. The
  writer judged authorship from the value diff alone, so setting the key to what `ISFT`
  already held read as unauthored, and the inherited-stamp strip the CLI enables for any
  `ENCODER` edit removed the value the edit wrote. Both read the same signal: an edit
  naming the key.
- An MP4 whose `stsd` runs past the caller's allocation limit no longer parses with no
  codec and no geometry, which gave the same bytes a different `mp4-mdat-v3` digest per
  limit. The prefix read is clamped to the limit rather than refused.
- Hi-res ALAC and FLAC-in-MP4 report their real sample rate. The sample entry's 16.16 field
  cannot hold a rate above 65535, so a 96 kHz file read back as 65535, 0, or 48000. The
  rate, channel count, bit depth, and FLAC block-size bounds come from the codec
  configuration: the ALAC magic cookie, or the `dfLa` `STREAMINFO` the FLAC-in-ISOBMFF spec
  makes authoritative. The digest salt keeps the raw entry values, so stored MP4 digests
  are unchanged.
- Hi-res AAC-in-MP4 too, from the `esds` AudioSpecificConfig. The config describes the
  core coder while an SBR stream plays at twice its rate, so the entry still matters: a
  config declaring SBR gives the played rate outright (downsampled SBR, whose extension
  rate equals the core rate, is not doubled); a config silent about SBR whose entry rate is
  exactly double an AAC LC core rate is an implicitly signalled stream the muxer already
  decoded, so the entry stands; otherwise the core rate wins, even over a config that
  denies SBR. Raw ADTS is a separate entry below. `codecProfile` reads the object type
  (`AAC LC`, `HE-AAC`, `HE-AAC v2`, `xHE-AAC`) from a config, the `mp4a` fourcc without
  one. Digests unchanged.
- An MP4 `mp4a` entry whose `esds` declares MPEG-1 or MPEG-2 audio reports `MP3` rather than
  `AAC`.
- A Matroska track's `OutputSamplingFrequency` is read, so an HE-AAC `.mka` reports the rate
  a player produces instead of half of it. An `A_AAC*` `CodecPrivate` names the object type
  and, when the track declares no output frequency, supplies the played rate and channel
  count; where it says nothing about SBR the `CodecID` suffix (`/SBR`, `/LC`, ...) names the
  profile. The digest salt stays on `SamplingFrequency`.
- An MP4 `dfLa` box declaring more bytes than its sample entry holds no longer decodes
  `STREAMINFO` out of the bytes that follow the entry.
- `set --strict --set R128_TRACK_GAIN=0`, which `--output-gain`'s help text recommends, is
  accepted rather than refused as an unknown key. The two RFC 7845 keys are validated
  (`lint` reports `malformed-number` for a value that is not a signed 16-bit integer) and
  trimmed like the `REPLAYGAIN_*` keys, and `lint` no longer calls them `custom-key`.
- `copy` excludes `R128_TRACK_GAIN` and `R128_ALBUM_GAIN`, like the `REPLAYGAIN_*` keys:
  they describe the source's audio, so the destination keeps its own.
- An ID3 picture frame missing its description terminator no longer splits inside the
  image at the PNG header's first NUL: the description reads empty and the image is whole,
  for v2.2 `PIC` and v2.3/v2.4 `APIC` alike (`APIC` dropped the frame).
- An ID3v2.2 tag with the compression flag set is ignored, as the spec directs for a scheme
  it never defined; the parse warns `malformed-tag-entry` and a rewrite warns
  `malformed-tag-entry-dropped` (`--strict` refuses).
- `--recursive` reports an unreadable directory as an `io` error entry (exit 6) and
  continues the walk.
- A chapter authored past the media duration reads back with no end on MP3, WAV, AIFF and
  AAC, as on MP4 and the start-only stores; the ID3 `CHAP` frame still carries the bounded
  `end == start` a player needs.
- `tag.Merge` with `Union` treats empty and whitespace-only values as absent, as `FillEmpty`
  does.
- Raw ADTS HE-AAC reports the played rate, channel count and profile, as the same audio in
  MP4 does, instead of the core coder's (22050 Hz, AAC LC for a 44100 Hz HE-AAC stream;
  1 channel for HE-AAC v2). The frames are parsed (AAC-LC syntax through the SBR fill
  element, and a mono core's SBR payload through its parametric stereo extension), so both
  containers agree with ffprobe. Digests are unchanged.

## [1.6.2]

### Fixed

- Musepack SV8 chapter packets are read, where the reference decoder reads them: after
  the seek table the seek-offset packet points at, else the run ending at the end marker.
  A transcode or `copy` out of an `.mpc` carries its chapters, and `dump`, `diff`, and
  `lint` see them. Every rewrite preserves them by copying the stream verbatim; none
  writes them: the capability reads `read full, write none`, a chapter edit is refused (or
  dropped under the unsupported-drop option, warned `chapters-unsupported` with read-only
  wording), and `copy` into an `.mpc` grades chapters dropped as "cannot write". A packet
  stream declaring a stream version other than 8 is refused, as the reference decoder
  refuses it.
- WMA Marker Object entries are read as chapters, on the playback timeline (the preroll
  subtracted, as for the duration), so a WMA audiobook's chapters carry out of it.
- A chapter clear on a file whose chapters WaxLabel reads but cannot write is refused,
  not planned as a no-op that keeps them. The cover-art drop gate takes the same shape,
  so clearing a WebM's cover is dropped with a warning under the unsupported-drop option
  instead of reaching the writer's refusal.
- A caller-supplied source that answers a zero-length read at its end with EOF, as
  `bytes.Reader` does, no longer fails a parse that reads an empty element there.
- The `element-cap` warning code is exported as `WarnElementCap`, so a library caller can
  match it by name like every other code.

## [1.6.1]

### Fixed

- APEv2 cover writes keep item names unique, as the format requires. The Cover Art
  convention has one front and one back item, and the picture set resolves onto those
  two slots: a front or back cover keeps its name, any other role takes a free cover name
  (reading back as that cover; warned `picture-metadata-dropped` and graded lossy by
  `copy`), and an added cover replaces a same-role one the file already had. A picture
  with no name left is refused for library callers without the unsupported-drop option
  and otherwise dropped with a `picture-unsupported` warning that `--strict` escalates;
  `copy` grades it dropped. An undecodable cover item keeps its slot against spilling
  roles and is replaced (warned `malformed-tag-entry-dropped`) only when the edit claims
  its exact name or no other slot is free. A back cover with no description grades as a
  clean carry.
- The same uniqueness holds for every APEv2 item the rebuild authors: a set on a key
  whose name a binary item occupies replaces that item (`tag-structure-dropped`), a
  cover write displaces a text item on its Cover Art name (`value-dropped`), and a text
  value under a `Cover Art` name is refused like a reserved name, with `copy` grading the
  key dropped. Collisions a file already carried are preserved as found, and the
  post-write warnings are recomputed from the written items, so a replaced item's
  parse-time warning does not outlive it.

## [1.6.0]

### Added

- WavPack (`.wv`), Monkey's Audio (`.ape`), and Musepack (`.mpc`), written through APEv2,
  which is now a writable container: items, multi-values, and the `Cover Art` convention.
- Ogg FLAC (`.oga`), sharing the Ogg page layer. Cover art is a native `PICTURE` block.
- WMA/ASF (`.wma`, `.asf`), read-only: Content Description, `WM/*`, and `WM/Picture`.
- RF64 and BW64. `ds64` is recomputed on save-back and the form is never downgraded.
- `.m4r`, `.mpga`, `.adts`, and `.mov` as claimed extensions.
- `dump` reports `paddingBytes` wherever a padding region exists, not only on FLAC: MP3
  and AAC (inside the ID3v2 tag), MP4 (the `free` atom next to `ilst`), and Ogg Opus
  (RFC 7845 comment padding). The figure matches what `plan` reports for an in-place
  write. An Ogg FLAC `PADDING` block is not counted: every Ogg rewrite drops it.
- A note when one `--set` key is given twice with different values, naming the value that
  survived. `--set DATE` plus `--set RECORDINGDATE` was already noted.
- `copy --strict`, which refuses (exit 2) when the projection is not lossless or when
  writing the destination would itself lose metadata, writing nothing. `set --strict`
  already did the second half.
- `dump --native` shows the description a `COMM`, `USLT`, or `TXXX` frame carries, so a
  described frame is identifiable.
- FLAC truncation and trailing-junk detection, from a walk over the frame headers at the
  end of the audio region: a stream stopping short of STREAMINFO's declared sample count
  is flagged truncated, and bytes past the final frame's CRC-located end are flagged and
  carved out of the audio extent (still copied verbatim on rewrites), so a junk-appended
  rip dedup-matches its clean twin under `verify`. The extent name becomes
  `flac-frames-v2`; persisted `flac-frames-v1` digests stay labeled v1.
- QuickTime `keys`/`mdta` metadata, the shape `ffmpeg -movflags +use_metadata_tags`
  writes: the `keys` index is read and its items decoded, so such a file reports its
  tags, and an edit writes keys entries rather than four-character atoms. Apple's
  `com.apple.quicktime.*` names and ffmpeg's bare ones both resolve.
- Classic QuickTime `moov.udta` text atoms (`(c)nam`, `(c)swr`, ...), a plain `.mov`'s
  whole tag store, are read and written. Multi-language entries keep their translations,
  and a value the file also keeps in an `ilst` is rewritten to match. `dump --native`
  lists `moov.udta`.
- `duplicate-tag-block-dropped`, a write-time warning for a rewrite that discards a
  duplicate tag container holding content the written set does not, across WAV, AIFF, FLAC
  and Ogg FLAC. `--strict` escalates it; a redundant duplicate stays silent. Ogg FLAC also
  gains the read-side `multiple-vorbis-comment` warning native FLAC already had.
- `malformed-tag-entry`, one read-side warning for an entry a tag container holds but no
  reader can interpret: a RIFF INFO list missing a word-alignment pad byte, a Vorbis
  comment with no `=`, an ID3 frame or tag header whose declared size overruns. `lint`
  reports it as a warning.
- `malformed-tag-entry-dropped`, its write-side counterpart, for a rewrite that cannot
  carry a region the parser never read. `--strict` escalates it.
- `unknown-chunk-size`, for a WAV or AIFF chunk declaring the `0xFFFFFFFF` size-unknown
  value. `lint` reports it at info severity, so a piped capture still exits 0.
- `lint --fix` reports anything its rewrite destroyed as `lost in the rewrite` (`lost` in
  `--json`). Re-linting cannot show it: the condition is gone from the output.

### Fixed

- A WAV or RF64 LIST/INFO list missing a word-alignment pad byte re-synchronizes; a region
  still unreadable is warned about on read and reported as dropped on write. The reader
  stepped over a byte that was not there and lost every item past the first odd-size one,
  and the next rewrite rebuilt the chunk from what it had read.
- A Vorbis comment entry with no `=` is kept verbatim and rendered back unchanged, across
  FLAC, Ogg Vorbis, Ogg Opus and Ogg FLAC; its own length prefix frames it. It was dropped
  at parse and erased by the next rewrite.
- An ID3 frame whose declared size overruns the tag is warned about, `dump` no longer
  counts the unread remainder as padding, and a rewrite says what it could not carry. A
  front tag header declaring more bytes than the whole file is warned about too, instead
  of reading as no tag.
- The `--strict` refusal says `(omit --strict to continue with a warning)`. The old
  `(omit --strict to write anyway)` was false for the discard family: without the flag the
  item is dropped either way, and for an item the format cannot store nothing is written
  at all.
- A WAV or AIFF chunk declaring the `0xFFFFFFFF` size-unknown value is reported. The clamp
  takes the rest of the file as that chunk, so a LIST/INFO after a sentinel-sized `data`
  chunk is swallowed into the audio extent and the file reads as untagged; the size is
  still clamped.
- An MP4 with a leading `free`, `skip` or `wide` box before `ftyp` is detected; the sniff
  steps over such a box inside its 64-byte window. It was unsupported (exit 3) though the
  parser handles it.
- A LIST/INFO item declaring bytes past its NUL terminator reports them as lost on
  rewrite: the writer emits the value up to the terminator plus one NUL. A run of
  alignment zeros is not reported, since a rewrite re-creates it.
- An RF64/BW64 chunk whose `ds64` entry is missing or unusable keeps its own size and
  clamps like any other overrun, so a truncated file gets `truncated-audio`. Inside those
  containers the 32-bit `0xFFFFFFFF` is always the `ds64` marker, not the plain-RIFF
  streaming sentinel.
- Warnings that quote file-derived text (an inherited encoder stamp, an unreadable comment
  entry, a key the vocabulary cannot represent) elide an oversized value. A comment list
  full of unreadable entries is one warning with a count.
- The family view indexes once per key. Grading each native item against the whole
  authoritative value list cost quadratic time at the element cap.
- `dump --native` accounts for the region of an ID3v2 tag the frame walk could not read,
  as it does for a LIST/INFO chunk, so the block size agrees with the frames listed under
  it.
- A stray leading ID3v2 whose frame walk stopped early counts as opaque legacy content, so
  `lint --fix` keeps it rather than stripping a region nothing could read.
- An MP4's final chapter end is reported verbatim. The QuickTime reader canonicalized an
  end on the movie duration back to open, so `dump` showed `null` where ffprobe showed the
  duration and `SetChapters(End: duration)` did not round-trip. A chapter starting past
  the file end still reads open: that tail is a placeholder the writer invents, not a
  value the file states.
- `copy` and the transfer read one rule for a final chapter running to the source's end of
  file: the transfer opens it and loses nothing, so `copy` no longer grades it lossy.
- `Lavc`/`libavcodec` counts as a transcoder stamp alongside `Lavf`/`libavformat`, so an
  `ENCODER` naming the codec is flagged. `lint --fix` and `--strip-encoder` discard a
  value like `Lavc61.19.101 libopus`.
- Ogg Vorbis reports its measured average bitrate, like every other format, instead of the
  identification header's `bitrate_nominal` encoder target, which read several times high
  on a VBR file. Nominal is kept only when nothing can be measured.
- A WAV or AIFF whose header declares less than its chunks occupy is re-walked against the
  file size, recovering tags and audio, including a `LIST`/`NAME` appended without updating
  the header, which a rewrite duplicated. A truncated or tag-appended file keeps its
  `no-audio`/`trailing-bytes` verdict.
- `--padding` accepts the size suffixes `--max-size` does (`8KiB`, `32k`, `31.5KiB`), and
  rejects a value that would truncate, such as `0.4`, rather than treating it as
  `--no-padding`.
- An empty value for a key ID3 cannot store one for (`GENRE=`, `TRACKNUMBER=`, `DISCNUMBER=`,
  `MOVEMENT=`) reports its drop, and genre no longer leaves a stub `TCON` frame behind; the
  plain text frames still store a present-empty value.
- A plan whose edit was wholly discarded (cover art on WebM) says so, from the same
  predicate `--strict` gates on. It reported "no changes (already up to date)", which
  claims the file holds what was asked for.
- An MP4 key held by both its `ilst` and its `moov.udta` atoms reports the ilst value once,
  with the udta value as a family entry. Merging the two doubled the value and let an
  unrelated edit store both in the ilst, hiding the disagreement.
- The header flag in an APE footer is confirmed before it is believed. A footer claiming
  a header record that is not there moved the tag's start 32 bytes into the audio, so a
  rewrite wrote the tag over it while `--verify` passed, both sides deriving the extent
  from the same wrong offset.
- An APE slash pair (`Track=3/12`) is rewritten as a number plus a total on an edit to
  either half, so clearing a total takes effect and an unrelated edit no longer appends
  a total item the file never had.
- An APE tag whose item list was cut short by the element limit is no longer rewritten,
  which would have deleted every item the parse did not read.
- An APE text item whose bytes are not valid UTF-8 (APEv1's code page) reads as Latin-1
  with a warning instead of poisoning a later `copy`, and its raw bytes still round-trip.
  An APEv1 tag keeps its version and footer-only shape on write.
- WavPack bit depth comes from the storage width, not the magnitude field, which tracks
  how loud the recording is; a 32-bit stream reported 13-bit. A streamed file's
  "unknown" sample count is recognized, instead of reporting 27 hours.
- An absurd declared header size in a Monkey's Audio or WavPack file no longer hides the
  file's real APEv2 tag behind a second one appended on write.
- RF64 truncation is reported when the `ds64` size happens to equal `0xFFFFFFFF`, the
  streaming sentinel that only applies to a size nothing resolved.
- ASF duration, bitrate, and sample count are range-checked, and the audio extent is
  bounded at the Data Object, so a rebuilt index no longer changes a WMA's audio digest.
- An edit to a read-only file reports the format's own refusal for chapters, pictures,
  and synced lyrics, as for tags, instead of exiting 0 with a storage warning.
- `set KEY=` stores an empty value on WavPack, Monkey's Audio, and Musepack, matching
  every other writable format, and `dump` reports it as present-empty, as for LIST/INFO.
  `--clear` still removes the item. A zero-length item in an MP3's trailing APEv2 stays
  uncounted in the legacy view, as ID3v1's blank fields are, so it does not block
  `lint --fix` from stripping an otherwise redundant container.
- `malformed-date` says which fault it found. `"2001-13-01" is not YYYY, YYYY-MM, or
  YYYY-MM-DD` was false: the shape is right and the month does not exist. Such a value
  reads `is not a real date`; a shape fault keeps the old wording.
- `set` with thousands of unknown keys or per-value advisories lists ten `note:` lines and
  counts the rest. The `--strict` failure message still names every key: a strict run
  writes nothing, so that list is the only account of what to fix.
- A malformed value says which fault it found where a category has more than one. `BPM`
  and the MP4 integer keys (`MEDIATYPE`, `ITUNESADVISORY`, `MOVEMENT`, `MOVEMENTTOTAL`)
  name the per-key ceiling a non-negative number exceeds, instead of "is not a
  non-negative number". A negative ReplayGain *peak* is reported as negative rather than
  as an unrecognized ReplayGain value.
- `dump --json` on an RF64 or BW64 file reports `"subformat": "RF64"`/`"BW64"` rather than
  `"WAV"`, which the parser already tracked and preserved on write. `properties.container`
  carries the same value for library callers.
- `--legacy strip` says what it destroys. It removes legacy containers unconditionally, so
  a value living only there died without a word, against the contract that unaffected data
  is preserved and warned about, never stripped. `set`, `copy`, and `--preset minimal` warn
  naming the lost keys, and `--strict` refuses the write. The warning judges the edit's own
  tags, so a strip that also writes the value does not claim to lose it. `lint --fix`
  chooses the strip only when nothing would be lost. On WAV the same flag consolidates
  LIST/INFO into the `id3 ` chunk, which cannot carry an item with no canonical key
  (`IENG`, `ISBJ`); that drop is reported too.
- `copy` onto a read-only destination exits 3 with the codec's own refusal, after printing
  the per-field drops. It exited 0 because nothing was set on the destination editor and
  the write collapsed into a no-op before the codec could refuse. A WMA keeps
  `unsupported-format` and a fragmented MP4 keeps `unsupported-fragmentation`. A transfer
  with nothing to carry still exits 0, and a writable destination that drops an unstorable
  item is unaffected.
- A described ID3 `COMM` frame (Windows Explorer and CDDB-era taggers write one) is read
  as `COMMENT`; it was invisible to `dump`, `lint` and `diff`, and `copy` left it behind
  while reporting a clean carry. On write, a single described frame keeps its description
  and language across an edit, and a merge that cannot keep one warns
  (`comment-description-dropped`, which `--strict` escalates). Machine descriptions
  (`iTunNORM`, `iTunSMPB`, ReplayGain) stay unprojected and untouched. With several
  comment frames, the first frame's language wins rather than the last.
- WAV `ISFT` is `ENCODER` on both sides. A stock ffmpeg WAV showed no `ENCODER` under
  `dump` while `ffprobe` showed `encoder=Lavf`, and writing `ENCODER` created an `id3 `
  chunk for a value LIST/INFO has a slot for. Consequences: clearing `ENCODER` (which
  `--strip-encoder` does) removes the `ISFT` item; a WAV whose `id3 ` chunk and `ISFT`
  disagree reports `conflicting-families` and the next write reconciles them, as for every
  other key both containers hold; and an inherited transcoder stamp is never promoted into
  an `id3 ` chunk a write creates, so an unrelated edit does not author a second copy of
  the stamp the linter flags.
- `lint --fix` no longer restructures a LIST/INFO-only WAV. Reading `IPRT=4/9` splits it
  into a track number and a total; the total had no INFO slot, so the fix spawned an `id3 `
  chunk for it and rewrote `IPRT` to a bare `4`. The pair recombines into the item it came
  from, so the round trip is byte-stable. `DISCNUMBER` has no INFO identifier and still
  promotes the file.
- WAV duration and bitrate for a compressed payload come from the `fact` chunk's sample
  count. A one-second MS-ADPCM file reported 1.408 s at the nominal 128 kbps, and a WAV
  carrying MP3 payload reported both as null. The declared count is sanity-checked first,
  so a hostile `0xFFFFFFFF` falls back instead of reporting 27 hours. `totalSamples` for
  such a format is 0 rather than a block count, which was wrong by three orders of
  magnitude. PCM, IEEE float, A-law and mu-law are unchanged: their byte rate is exact.
- APEv2 no longer writes the item names the specification reserves (`ID3`, `TAG`, `OggS`,
  `MP+`), each the magic another structure is found by. Such a key is dropped with a
  warning that `--strict` escalates, and `copy` grades it dropped. A file that already
  holds such an item keeps it, whether the edit leaves it alone or changes it, so a refused
  write never costs the existing value as well.
- A canonical key cannot contain `~` (0x7E): the rule is the intersection of every format's
  key syntax, and the Vorbis comment specification stops at 0x7D. `~` in a key is exit 2
  (`invalid-key`); a file already carrying one is preserved verbatim, as any unrepresentable
  native key is.
- Every format that holds string keys reports one it cannot represent (`invalid-tag-key`):
  APEv2 items, ID3 `TXXX` descriptions, MP4 freeform names, Matroska `SimpleTag` names and
  ASF `WM/*` descriptors, alongside Vorbis comments. Such a value is preserved on disk but
  never reaches the canonical set, so it was absent from `dump`, `lint` and `diff` while
  `copy` reported a clean carry. Intended exclusions (Matroska's `BPS`/`NUMBER_OF_*`
  statistics, ASF's technical descriptors) are not reported, since nothing is lost there.
- An ID3v2.3 date stored in full but read back respelled (`2001-02-03 10:20` comes back as
  `2001-02-03T10:20`, since the frames store neither separator) is reported as a coercion
  and escalated by `--strict`; it was neither a drop nor a precision loss, so nothing
  reported it. The three date fates come from one predicted-read-back rule.
- `dump`'s human `format:` line names the container rather than the codec family where the
  two differ, so an RF64, BW64, AIFC or WebM file is no longer reported as WAV, AIFF or
  Matroska. `--json` already reported it as `subformat`; `copy` and `caps` say it too.
- `dump`'s `paddingBytes` and `plan`'s padding agree in three more places. A FLAC holding
  several `PADDING` blocks under-reported by four bytes per extra block, which a rewrite
  reclaims when it collapses them. An MP4 whose `free` atom uses the 64-bit largesize form
  under-reported by eight, which a rewrite reclaims by re-rendering the atom with a 32-bit
  header. And a chapters-only MP4 edit planned "padding: none" for a `free` atom the write
  leaves untouched.

### Changed

- `--recursive` descends into `.mov`, `.m4r`, `.mpga`, and `.adts`, and reports each `.wma`
  it finds as failed (exit 3), since WMA cannot be written.
- `caps --format` refuses an extension claimed by more than one format, naming both.
  `.oga` and `.ogg` are now Ogg Vorbis and Ogg FLAC alike; pass `oggflac` to pick FLAC.
  `ogg` still names Ogg Vorbis, as it always has.
- The legacy-conflict warning is gated on a container being legacy, not on its name. An
  APEv2-native file no longer warns about its own tag; a FLAC whose stray leading ID3v2
  disagrees with an edit does.
- An APE `DATE` resolves to `RECORDINGDATE`, and a slashed `Track` splits into the
  canonical number/total pair.
- **`lint` reports more, and some files that were clean will now exit 1.** The new
  findings, all warnings: `chapter-past-duration` and `duplicate-chapter` (raised only at
  write time before, while `set --help` pointed at `lint`); `chained-stream` (which `dump`
  already reported); `trailing-bytes`, for a region of a WAV, AIFF or Ogg belonging to no
  chunk or page (the bytes were already preserved); `oversized-chunk`, which `dump`
  reported but `lint` did not, and which is also how bytes appended after an MP4's last
  atom read; `invalid-tag-key` on four more formats; and `non-conforming-icon`, for a
  file-icon picture that is not the 32x32 PNG ID3v2 requires. Mapping WAV `ISFT` to
  `ENCODER` also makes a WAV whose `id3 ` chunk and `ISFT` disagree a `conflicting-families`
  finding, which `lint --fix` resolves. FLAC gained its own trailing-region detection
  later; see the frame-tail entry above.
- **New refusals, where a write that could not happen used to exit 0 or name the wrong
  fault.** `copy` onto a read-only destination (WMA, a fragmented MP4) is exit 3 instead of
  exit 0, and `~` in a canonical key is exit 2 instead of accepted; both are described
  under Fixed. Authoring a second file-icon picture is exit 3 (`unsupported-tag`) instead
  of exit 4 (`invalid-data`), which called the file corrupt when only the write was
  impossible, and it no longer outranks a corrupt file in a batch run. FLAC and Ogg cap
  chapters at 1000, the size of the `CHAPTERxxx` 3-digit namespace; a file already holding
  more becomes chapter-uneditable at exit 3 while its tag edits keep working, and a `copy`
  from such a source drops the chapter set, as the 255-chapter formats already do.

## [1.5.0]

### Added

- Eight canonical iTunes keys (writable): `ITUNESADVISORY` (content advisory; integer 0-255,
  1 = explicit, 2 = clean, 0 = none, legacy 4 = explicit), `ITUNESGAPLESS` and `SHOWMOVEMENT`
  (booleans), `BPM` (non-negative decimal up to 65535, fractions accepted), `WORK`,
  `MOVEMENTNAME`, and the `MOVEMENT`/`MOVEMENTTOTAL` pair (integers 0-65535, no pair syntax
  at the tag level). Stored as the structured MP4 atoms (`rtng`, `pgap`, `shwm`, `tmpo`,
  `©wrk`, `©mvn`, `©mvi`, `©mvc`), on ID3 as `TBPM`, `MVNM`, and one `MVIN` `n/total` frame
  plus `TXXX` user frames for the rest (`WORK` as Picard's `TXXX:WORK`), and under their own
  names on Vorbis, Matroska, and APE. `ENCODEDBY` now maps to the MP4 `©enc` atom.

### Changed

- The MP4 atoms above project and rebuild like any owned atom; they survived edits only as
  preserved unknown items, invisible to dump, diff, copy, and `Get`.
- ID3 `TBPM` projects as `BPM` instead of the custom key `TBPM`. Consumers keyed on `TBPM`
  must move.
- A freeform `----:ITUNESADVISORY`-style MP4 representation migrates to the structured atom
  on the next edit; a stale ID3 `TXXX:BPM` migrates to `TBPM` on the next edit that changes
  the key. `ENCODEDBY`'s MP4 write spelling moves from a freeform to `©enc`.
- Recognized boolean words canonicalize to `1`/`0` on ID3 `TXXX` frames for boolean keys, so
  `ITUNESGAPLESS=yes` stores `1` on MP3 as it does on FLAC and MP4.
- These names no longer draw the custom-key lint info, and their values are validated: an
  invalid or out-of-range value drops with a warning on MP4 writes (escalated by
  `--strict`) instead of writing a freeform, and a copy into MP4 excludes it (the
  destination keeps its own). A fractional `BPM` rounds to nearest on MP4 with a coercion
  warning, which `--strict` escalates to exit 2 like a drop; a copy of one into MP4 grades
  lossy. An MP4 edit that makes one of these values unstorable keeps the stored value, with
  the warning, matching the track/disc slots.
- `lint` flags a malformed value on these keys (`malformed-number`/`malformed-boolean`,
  exit 1) instead of passing it as custom text. A library carrying free-text BPM values
  ("120-125", "Unknown") flips a lint gate on upgrade.
- ffmpeg folds both `©too` and `©enc` onto its single `encoder` tag, so ffprobe reports
  whichever atom comes later when a file carries `ENCODER` and `ENCODEDBY` together; iTunes
  and Mp3tag keep them distinct.
- Setting a raw mapped frame ID as a key (`--set TBPM=128`) writes the value to that frame,
  which reads back under the canonical key; it wrote nothing once the frame joined the
  mapping table. Same for the other mapped frame IDs.
- Giving a structured single-atom MP4 key several values warns that only the first is
  stored, and a copy grades it lossy; the surplus vanished without a warning (pre-existing
  for `MEDIATYPE`/`COMPILATION` and the track/disc slots).
- Matroska canonicalizes boolean words to `1`/`0` on write like FLAC, ID3, and MP4, so
  `ITUNESGAPLESS=yes` stores `1` on MKA too.
- The Matroska native tag spellings (`PART_NUMBER`, `TOTAL_PARTS`, `TOTAL_DISCS`,
  `LEAD_PERFORMER`, `DATE_RECORDED`, `DATE_RELEASED`, `DATE_RELEASE`, `DATE_ORIGINAL`,
  `ORIGINAL_DATE`, `ENCODED_BY`, `CATALOG_NUMBER`, `PUBLISHER`, `REMIXED_BY`,
  `CONTENT_GROUP`) are aliases of their canonical keys, so `--set PART_NUMBER=x` replaces
  the value; it wrote a custom field that projected back onto `TRACKNUMBER`, an append that
  left a single-valued key holding conflicting values. The aliases apply on every format,
  and Vorbis-family, ID3 `TXXX`, MP4 freeform, and APE reads fold these spellings onto the
  canonical keys, so a set replaces a foreign field stored under the spelling.
- `--strict` escalates the numeric-genre coercion with or without `--numeric-genre`:
  `--set GENRE=17` stores a reference that reads back as `Rock` on MP3, AAC, AIFF, and WAV
  files carrying an `id3 ` chunk, and the same loss failed with the flag but passed without
  it. It exits 2 either way, including when the write no-ops because the file already
  projects the coerced name, so `--strict` runs that set a bare numeric genre change from
  exit 0 to exit 2. WAV files whose genre stays literal in `LIST/INFO` are unaffected.

### Fixed

- `copy` grades a bare numeric genre reference (`GENRE=17`) lossy, with the reason, onto
  MP3, AAC, AIFF, and WAV-with-id3 destinations, which read it back as the genre name;
  spelled-out genres and MP4 destinations still carry clean.
- With `--numeric-genre`, setting a bare numeric genre warns once: the `[value-reduced]`
  capability reduction is suppressed when the `[numeric-genre]` warning already names the
  loss.
- Setting one of Matroska's reserved technical tag names (`DURATION`, `BPS`, `NUMBER_OF_*`,
  `_STATISTICS_*`) drops the value with a keyed warning (escalated by `--strict`); it
  reported an empty plan but wrote the element into the native store, where no read path
  surfaces it. A plan whose rendered result equals the file is a no-op instead of a tags
  rewrite with no changes.
- Writing a canonical key that Matroska carries in more than one target scope keeps a
  still-wanted value at its scope, drops removed values from every scope, and writes only
  values new to the file at album scope. It collapsed every scope into the album-scope
  `Tag` block, relocating a per-track value to per-album scope (reachable through
  `lint --fix`).
- `copy` prints the carried line beside the lossy one for a chapter, picture, or
  synced-lyrics set that split into carried and lossy parts; a two-chapter transfer showed
  `lossy chapters (1)` alone and read as a chapter gone missing. The `TransferReport` doc
  comment attributed splits to pictures alone; chapter and synced-lyrics sets split the
  same way.

## [1.4.2]

### Fixed

- ALAC files reported 16 bits per sample whatever the real depth: the MP4 sample entry pins
  that field at 16 by convention. The depth is now read from the ALAC magic cookie.

## [1.4.1]

### Fixed

- `--numeric-genre` rewrites whenever the stored representation differs, on MP3, AAC, AIFF,
  MP4, and on WAV files carrying an `id3 ` chunk; it did nothing when the stored genre
  already matched the requested value, so a bulk normalisation run re-encoded only files
  whose genre also changed. A file that cannot be rewritten, such as a fragmented MP4,
  reports that refusal rather than no changes.
- On MP4 the stored genre encoding is kept unless the genre's value changes; an unrelated
  edit converted a numeric `gnre` atom back to the text one, undoing an earlier
  `--numeric-genre` run.
- `--set GENRE=17 --numeric-genre` reaches the same stored form on ID3v2.3 as
  `--set GENRE=Rock`; it stored a bare `17` where the name stored `(17)`, so one pass could
  leave a library holding both.
- An oversized picture exits 3 with the new `picture-too-large` code instead of 4
  (`invalid-data`, "the file is corrupt") for a healthy file. Behavior change for scripts
  branching on the exit code.
- In-place writes work on Windows. The library held its own read handle on the source across
  the rename that replaces it, which Windows refuses with `Access is denied`, so `set`,
  `copy`, and `lint --fix` failed in the shipped Windows binaries, as did `SaveBack` for
  library callers. The handle is released once the copy is done.
- The post-rename directory fsync is a no-op on Windows, where the filesystem journals the
  rename; it always failed there, so even a successful save returned an error.
- A write whose bytes were written but whose post-commit step failed counts as changed,
  names the step in a warning on stderr (a `postWriteWarning` field under `--json`), and
  leaves the exit code clean, since the edit is applied and the plan cannot run again. It
  was reported as a per-file failure and counted unchanged. Behavior change, on Linux too,
  where an ENOSPC or EIO from the directory fsync produced the same wrong report.
- `Plan.Execute` returns a nil Document for a failed save, matching every other failure
  path; it returned one describing the untouched original. Behavior change for library
  callers.
- Editing a read-only file works on Windows, where a rename refuses such a target: the
  attribute is cleared for the rename and carried over to the rewritten file.
- `waxlabel dump --recursive DIR | head` exits 0 on Windows instead of 6: the broken-pipe
  check tested only `EPIPE`, which Windows never returns.
- A missing file's human message read `The system cannot find the file specified.` on Windows
  while `--json` said `no such file or directory`. Both now use the canonical wording.
- A per-file `--json` error and its stderr line agree; they stated one failure two ways:
  `open a.flac: permission denied` against `a.flac: permission denied`, and `canceled`
  against `context canceled`. The JSON message drops the path already in `file` and Go's
  syscall verb, and an interrupted or timed-out run's human line reads `canceled` or
  `operation timed out`.
- A directory whose fsync answers `EINVAL`, as some FUSE and network mounts do, counts as
  the platform having no such step, alongside `ENOSYS`/`ENOTSUP`, instead of warning after
  every save. `ENOSPC`, `EIO`, and `EDQUOT` still surface.
- `--preserve-mtime` updated the timestamp on a file dated before 1970 instead of keeping it.
- A failed atomic commit names the destination alone, as the temp-create failure already
  did, instead of the internal temp file: a Windows sharing violation read
  `rename C:\...\.waxlabel-2559819126.tmp C:\...\track.flac: Access is denied.`.
- lint's per-file loop handles a closed output pipe as the other list commands do:
  `lint --recursive DIR | head` printed a per-file line for every file it had not reached,
  and `lint --json ... | head` exited 0 even when a file carried an error-severity finding.

## [1.4.0]

### Added

- Fragmented MP4 (a top-level `moof`) is read: tags in the initial movie box project
  normally, the file carries a `fragmented` warning, and only the write is
  refused, with the new `waxerr.ErrFragmented` sentinel (exit 3, `unsupported-fragmentation`).
  Such a file reports read-only in `caps`.
- MP4 `saio` sample-auxiliary offset tables are collected and shifted on a rewrite. They were
  never patched before, so a growing edit corrupted them.
- README documents the exit codes and their aggregate precedence.

### Fixed

- MP4 files whose `moov` declares `mvex` but carries no fragment read and write normally as
  ordinary progressive files; they were rejected.
- MP4 offset-table collection resolves the `moov > trak > mdia > minf > stbl` path instead of
  searching the whole `moov` by name, where an `ilst` item named `stco`, or one named `stbl`
  holding a crafted table, decoded as a real offset table and failed the parse or corrupted
  a write.
- An `iloc` is refused wherever it sits, not only in `moov.udta.meta`. The spec's usual
  placement is a top-level `meta`, where a growing edit shifted the media out from under its
  extents while reporting success.
- A shrinking MP4 rewrite (clearing chapters) refuses a chunk offset that points inside the
  replaced metadata region as invalid data; it was written to a `co64` as a ~18-exabyte
  value and the write reported success.
- MP4 files this codec cannot rewrite (one carrying an `iloc`, or a `saio` of an
  unrecognized version) report read-only, matching the fragmented case. A transfer onto one
  reports per-item drops instead of failing the whole plan.

## [1.3.0]

### Added

- Three canonical release-detail keys (writable): `RELEASECOUNTRY`, `RELEASESTATUS`, and
  `RELEASETYPE`, the last multivalued (one primary release-group type plus any secondary
  types). Stored natively on Vorbis and Matroska,
  as `TXXX:MusicBrainz Album Release Country` / `... Album Status` / `... Album Type` on ID3,
  as those same names in MP4 `com.apple.iTunes` freeforms, and on APE as `RELEASECOUNTRY` /
  `MUSICBRAINZ_ALBUMSTATUS` / `MUSICBRAINZ_ALBUMTYPE`, the last two also accepted as aliases.
  `RELEASECOUNTRY` takes a two-letter code (ISO 3166-1 alpha-2, plus MusicBrainz's `XW`/`XE`),
  checked by the new `malformed-country` lint code.

### Changed

- Several spellings project under the canonical keys instead of as custom fields, so
  consumers keyed on the old names must move: on ID3 the frames above (previously
  `MUSICBRAINZ ALBUM RELEASE COUNTRY` / `... STATUS` / `... TYPE`), on MP4 the equivalent
  atoms (which did not project at all), and `MUSICBRAINZ_ALBUMSTATUS` / `MUSICBRAINZ_ALBUMTYPE`
  on every format. Editing under an alias spelling writes the canonical key, so
  `--set MUSICBRAINZ_ALBUMTYPE=album` stores `RELEASETYPE`. A file carrying two spellings of
  one key lints `single-valued-multi`; on ID3 and Matroska the next edit touching the key
  collapses them to one element, while MP4 merges them into one multi-value atom on any
  write, which keeps both values and the lint.

## [1.2.0]

### Added

- Six canonical contributor-role keys (writable, multivalued): `PRODUCER`, `ENGINEER`,
  `MIXER`, `ARRANGER`, `WRITER`, and `DJMIXER`. On ID3 the first five are stored in the
  involved-people list (`TIPL` in v2.4, `IPLS` in v2.3) using the de-facto Picard involvement
  strings (`producer`/`engineer`/`mix`/`arranger`/`DJ-mix`), so they interoperate with
  MusicBrainz Picard; `WRITER` uses a `TXXX:Writer` user frame. Cross-format parity: MP4
  `com.apple.iTunes` freeforms, Vorbis/Matroska native identity, and APE. Unmodeled
  involvements already present in a `TIPL`/`IPLS` frame (e.g. `mastering`) are preserved when
  a role is edited.

## [1.1.0]

### Added

- Canonical `LYRICIST` tag key (writable, multivalued), modeled on `COMPOSER`, with
  cross-format parity: ID3 `TEXT` frame, MP4 `com.apple.iTunes` freeform, Vorbis/Matroska
  native identity, WAV/AIFF via embedded ID3, and APE. A legacy `TXXX:LYRICIST` frame reads
  onto `LYRICIST` and re-renders as the conformant `TEXT` frame on the next edit that
  touches it.

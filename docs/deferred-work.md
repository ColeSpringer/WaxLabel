# Deferred work

- MP3: a free-format stream joined behind an ordinary one is left out of the length. A stream of
  228595 samples followed by an Info-headed stream of 500 free-format frames reads 228595 where
  the file holds 802939, and the second stream is kept as trailing bytes. The frame chain that
  ends the audio and the frame walk cannot follow free-format frames, whose length no header
  states: that needs the frame length discovered from the stream itself. The work would go in
  `internal/mp3`, in `chainEnd` (`end.go`) and `walkMPEGFrames` (`mpeg.go`).
- MP3: an ID3 tag between joined streams whose size runs on by whole frames of a headerless
  stream behind it hides them, 180 frames behind a tag 3 frames over reading 177, and one that
  runs on by a whole headed stream, to the header frame of the next, hides that stream. Only a
  header frame where a tag's frames and padding end tells that its size overstates, not frames,
  which a tag's body may spell; and a size landing on a header frame is believed unread, which
  keeps a headed join to a few reads a stream. The work would go in `internal/mp3`
  (`skipJoint`, `parse.go`; `walkMPEGFrames`, `mpeg.go`).

- Leading ID3v2.4 of a size in doubt: a tag written with plain frame sizes whose last frame is 128
  bytes or more, followed by bytes no frame holds, is read with sync-safe sizes, that frame cut
  short and its rest kept ahead of the stream: a 300-character comment reads as 172, ahead of every
  format. Neither reading ends where anything begins, so the specification's reading is taken.
  MP3 and ADTS refuse an edit ("invalid data: the leading ID3v2 tag declares 17827 bytes, more
  than its frames fill, and their v2.4 sizes read two ways, sync-safe and plain, both ending short
  of the stream; nothing in the file tells which, so a rewrite could write a frame cut short or run
  on; refusing to rewrite it"), and so does a tag written with sync-safe sizes that reads alike.
  A stray tag is kept byte for byte by an edit and removed whole by a legacy strip. Telling the
  readings apart needs the frames' own content. The work would go in `internal/id3`
  (`ContentEnd`, `frames.go`).
- Stale frames of a stream's own format inside a leading ID3v2 tag's declared size, ahead of the
  stream: MPEG frames ahead of MP3, ADTS frames ahead of ADTS and WavPack blocks ahead of WavPack,
  of any number, read as the stream's start, as nothing tells them from a stream that a damaged
  unit breaks, so the digest is not the clean file's. The tag's frames read right where the stale
  frames lie behind them, and a last frame whose body holds them leaves the tag its header, its
  frames kept as bytes ahead of the stream. A save keeps every byte, and a strip of a stray
  WavPack tag drops none of the stream's blocks. They are passed over only where the next sync
  behind them is a stream of their format at the tag's declared end; the file then reads right, a
  strip of a stray tag writes exactly the stream, and an MP3 edit refuses with the moved-stream
  reason below. Stale frames of another format
  (MPEG frames ahead of FLAC, WavPack, Monkey's Audio, Musepack, Ogg or ADTS) are passed over and
  the file reads right; an ADTS edit then refuses with the moved-stream reason. No byte is lost in
  any of them. Telling stale frames from audio needs the audio's own content. The work would go
  in `internal/core` (`streamSearch.counts`, `codec.go`).
- MP3 and ADTS behind a leading ID3v2 of a size in doubt, where a rewrite giving the tag a true
  size would leave the audio where detection does not find it, read with their audio but refuse an
  edit. The audio starts more than 64 KiB past where the tag's frames end (a 70 KiB cover with a
  frame running on into the audio, the tag then read as its header alone, or 70 KiB of bytes no
  frame holds before it): "invalid data: the first MPEG frame lies 71776 bytes past the leading
  ID3v2 tag, where it would not be found once a rewrite gives the tag a true size; refusing to
  rewrite", "the first ADTS frame" for ADTS. Or a frame of the tag ahead of one running on into
  the audio holds a sync of its own, as two MPEG frames in a PRIV do, which detection would take
  first behind the rewritten tag: the same refusal, 890 bytes past it, the tag read as its header
  alone. So do stale frames passed over ahead of the stream (MPEG frames ahead of ADTS, or ahead of
  the MP3 stream at the declared end of a tag of a true size), which the rewritten tag leaves as
  the first sync behind it, and a first frame whose successor is damaged, which nothing confirms:
  the file reads from it, the tag that runs on into it reads as its header, and an edit refuses
  ("the first MPEG frame lies 40 bytes past the leading ID3v2 tag, ..."), as the rewritten file's
  detection would take the first confirmed frame behind it. Past a tag of a true size the stream
  is looked for only within 64 KiB, at the first sync confirmed there. The edit should keep those
  bytes and the audio behind them. The work would go in `internal/core` (`DetectLeading`,
  `LeadingChain.StreamStart`), looking on past that window when nothing is found in it, at the
  cost of a scan through a file that holds no stream behind its tag, and in the MP3 and ADTS
  writers, which would have to keep a sync in the bytes ahead of the stream from being taken for
  it.
- WavPack behind a stray leading ID3v2 tag whose last frame runs on into a block whose marker is
  damaged reads from the next whole block, so the damaged block's samples are left out of the
  length and the digest: a file of 66150 samples whose first block is damaged reads 44100.
  `--legacy strip` refuses ("invalid data: a WavPack block whose marker is damaged lies 50 bytes
  in, ahead of the stream, inside the bytes a strip of the leading ID3v2 tag would drop; refusing
  to strip"), and an edit keeps the tag and the block as they are. The damaged block is found by
  the length it still states, landing on the stream, or, whatever its size, by the rest of its
  header: the stream's version and the flags its blocks share, and an index running on to the
  stream's. One whose header is damaged past those fields, or that opens more than 1 MiB ahead of
  the stream, is not found, and the strip drops it with the tag. Reading the damaged block needs
  its marker and size inferred from the block after it. The work would go in `internal/wavpack`
  (`parse`, `parse.go`; `damagedBlockAhead`, `wavpack.go`).

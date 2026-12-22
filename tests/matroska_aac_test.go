package waxlabel_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	wl "github.com/colespringer/waxlabel"
	"github.com/colespringer/waxlabel/internal/testfile"
)

// mkFloat builds an EBML 8-byte float element, the form the two frequency elements take.
func mkFloat(id uint64, f float64) []byte {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], math.Float64bits(f))
	return testfile.El(id, b[:])
}

// mkAudioTrackFile assembles a one-track Matroska around the given CodecID, Audio children,
// and CodecPrivate. A cluster carries the essence so the file can be hashed.
func mkAudioTrackFile(codecID string, private []byte, audioKids ...[]byte) []byte {
	entry := concat(testfile.Uint(testfile.IDTrackType, 2), mkStr(testfile.IDCodecID, codecID), testfile.El(idAudio, concat(audioKids...)))
	if private != nil {
		entry = append(entry, testfile.El(idCodecPrivate, private)...)
	}
	seg := concat(testfile.AudioCluster(0), testfile.El(testfile.IDTracks, testfile.El(testfile.IDTrackEntry, entry)))
	return concat(testfile.EBMLHeader("matroska"), testfile.El(testfile.IDSegment, seg))
}

// shortAndPadded reads the track of the file mkAudioTrackFile assembles around private, and of the
// same file with 4 MiB behind private, parsed under a 1 MiB allocation limit that reading the
// CodecPrivate whole would exceed.
func shortAndPadded(t *testing.T, codecID string, private []byte, audioKids ...[]byte) (short, long wl.AudioTrack) {
	t.Helper()
	short = mustParseBytes(t, mkAudioTrackFile(codecID, private, audioKids...)).Properties().First()
	padded := mkAudioTrackFile(codecID, concat(private, make([]byte, 4<<20)), audioKids...)
	doc, err := wl.Parse(context.Background(), wl.BytesSource(padded), wl.WithLimits(wl.Limits{MaxAllocBytes: 1 << 20}))
	if err != nil {
		t.Fatalf("%s CodecPrivate padded with 4 MiB, under a 1 MiB allocation limit: %v", codecID, err)
	}
	return short, doc.Properties().First()
}

// An SBR track declares the core rate in SamplingFrequency and the played rate in
// OutputSamplingFrequency; the played one is reported. The digest salt stays on
// SamplingFrequency, so adding the output element must not move it.
func TestMatroskaOutputSamplingFrequency(t *testing.T) {
	t.Parallel()
	asc := mp4ASC(t, "2b920800") // hierarchical SBR: core 22050, extension 44100
	withOutput := mkAudioTrackFile("A_AAC/MPEG4/LC/SBR", asc,
		mkFloat(idSampFreq, 22050), mkFloat(idOutSampFreq, 44100), testfile.Uint(idChannels, 2))
	without := mkAudioTrackFile("A_AAC/MPEG4/LC/SBR", asc,
		mkFloat(idSampFreq, 22050), testfile.Uint(idChannels, 2))

	tr := mustParseBytes(t, withOutput).Properties().First()
	if tr.SampleRate != 44100 || tr.Channels != 2 {
		t.Errorf("track = %d Hz / %d ch, want the played 44100/2", tr.SampleRate, tr.Channels)
	}
	if tr.Codec != "AAC" || tr.CodecProfile != "HE-AAC" {
		t.Errorf("codec = %q/%q, want AAC with profile HE-AAC", tr.Codec, tr.CodecProfile)
	}
	if digest, other := essenceOf(t, withOutput), essenceOf(t, without); !digest.Equal(other) {
		t.Errorf("digest changed with OutputSamplingFrequency: %s vs %s (the salt is SamplingFrequency)", digest, other)
	}
}

// muxer that omits OutputSamplingFrequency still declares SBR in the CodecPrivate, which is enough
// to report the played rate.
func TestMatroskaAACRateFromCodecPrivate(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name         string
		asc          string
		coreRate     float64
		coreChannels uint64
		rate         int
		channels     int
		profile      string
	}{
		{"hierarchical sbr", "2b920800", 22050, 2, 44100, 2, "HE-AAC"},
		{"hierarchical ps", "eb098800", 24000, 1, 48000, 2, "HE-AAC v2"},
		{"downsampled sbr does not double", "29918800", 48000, 2, 48000, 2, "HE-AAC"},
		{"tail denies sbr", "120856e500", 44100, 1, 44100, 1, "AAC LC"},
		{"no sbr signalling at all", "1390", 22050, 2, 22050, 2, "AAC LC"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			data := mkAudioTrackFile("A_AAC", mp4ASC(t, tc.asc),
				mkFloat(idSampFreq, tc.coreRate), testfile.Uint(idChannels, tc.coreChannels))
			tr := mustParseBytes(t, data).Properties().First()
			if tr.SampleRate != tc.rate || tr.CodecProfile != tc.profile {
				t.Errorf("track = %d Hz / %q, want %d/%q", tr.SampleRate, tr.CodecProfile, tc.rate, tc.profile)
			}
			// A played rate taken from the config has to bring its channel count with it, or
			// a parametric-stereo track reads as "HE-AAC v2" over one channel.
			if tr.Channels != tc.channels {
				t.Errorf("Channels = %d, want %d", tr.Channels, tc.channels)
			}
		})
	}
}

// A CodecPrivate that says nothing about SBR does not contradict the CodecID's /SBR suffix, so
// the suffix stands. Letting the config win would make the same file report "AAC LC" with a
// CodecPrivate and "HE-AAC" without one.
func TestMatroskaAACCodecIDSBRSurvivesSilentConfig(t *testing.T) {
	t.Parallel()
	kids := []([]byte){mkFloat(idSampFreq, 22050), testfile.Uint(idChannels, 2)}
	silent := mkAudioTrackFile("A_AAC/MPEG4/LC/SBR", mp4ASC(t, "1390"), kids...)
	none := mkAudioTrackFile("A_AAC/MPEG4/LC/SBR", nil, kids...)
	for name, data := range map[string][]byte{"silent config": silent, "no config": none} {
		if got := mustParseBytes(t, data).Properties().First().CodecProfile; got != "HE-AAC" {
			t.Errorf("%s: CodecProfile = %q, want HE-AAC from the CodecID suffix", name, got)
		}
	}
	// A config that does address SBR outranks the suffix, which a muxer may have left stale.
	stale := mkAudioTrackFile("A_AAC/MPEG4/LC/SBR", mp4ASC(t, "120856e500"), kids...)
	if got := mustParseBytes(t, stale).Properties().First().CodecProfile; got != "AAC LC" {
		t.Errorf("CodecProfile = %q, want AAC LC (the config denies SBR)", got)
	}
}

// config that names nothing more specific than the codec leaves the CodecID suffix as the best
// description available.
func TestMatroskaAACProfileFallsBackToCodecID(t *testing.T) {
	t.Parallel()
	// Object type 17 (error-resilient AAC LC): a real type with no distinguishing name here.
	data := mkAudioTrackFile("A_AAC/MPEG4/LC", mp4ASC(t, "8a20"),
		mkFloat(idSampFreq, 44100), testfile.Uint(idChannels, 2))
	tr := mustParseBytes(t, data).Properties().First()
	if tr.Codec != "AAC" || tr.CodecProfile != "AAC LC" {
		t.Errorf("codec = %q/%q, want AAC with the CodecID's AAC LC", tr.Codec, tr.CodecProfile)
	}
	if tr.SampleRate != 44100 {
		t.Errorf("SampleRate = %d, want 44100", tr.SampleRate)
	}
}

// A config that declares SBR is played at its extension rate, as MP4 reads the same config, over
// an output rate the container states otherwise.
func TestMatroskaSBRConfigBeatsOutputSamplingFrequency(t *testing.T) {
	t.Parallel()
	data := mkAudioTrackFile("A_AAC", mp4ASC(t, "2b920800"),
		mkFloat(idSampFreq, 22050), mkFloat(idOutSampFreq, 32000), testfile.Uint(idChannels, 2))
	if tr := mustParseBytes(t, data).Properties().First(); tr.SampleRate != 44100 {
		t.Errorf("SampleRate = %d, want the config's 44100", tr.SampleRate)
	}
}

// adtsBlocks returns the raw data blocks of the first n frames of an ADTS file whose headers carry
// no CRC.
func adtsBlocks(t testing.TB, path string, n int) [][]byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var out [][]byte
	for off := 0; len(out) < n; {
		if off+7 > len(b) || b[off] != 0xFF || b[off+1] != 0xF1 {
			t.Fatalf("%s: no CRC-less ADTS frame at %d", path, off)
		}
		size := int(b[off+3]&3)<<11 | int(b[off+4])<<3 | int(b[off+5])>>5
		out = append(out, b[off+7:off+size])
		off += size
	}
	return out
}

// HE-AAC in Matroska reads the rate and channels a decoder plays, as the same stream reads in MP4
// and ADTS: a config that declares SBR over what the Audio element states (mkvmerge states twice a
// downsampled stream's rate and omits Channels for parametric stereo), and where the config cannot
// tell, the frames (mkvmerge's remux of ADTS). The essence digest still folds what the Audio element
// states, so it stays where it was.
func TestMatroskaHEAACReadsThePlayedGeometry(t *testing.T) {
	t.Parallel()
	v1 := adtsBlocks(t, "../testdata/heaac_v1.aac", 20) // SBR over a 22.05 kHz stereo core
	v2 := adtsBlocks(t, "../testdata/heaac_v2.aac", 20) // SBR and parametric stereo over a 24 kHz mono core
	track := func(number uint64, asc string, audio ...[]byte) []byte {
		return testfile.El(testfile.IDTrackEntry, testfile.Uint(testfile.IDTrackNumber, number), testfile.Uint(testfile.IDTrackType, 2),
			mkStr(testfile.IDCodecID, "A_AAC"), testfile.El(idCodecPrivate, mp4ASC(t, asc)), testfile.El(idAudio, concat(audio...)))
	}
	clusters := func(number uint64, frames [][]byte) []byte {
		return concat(testfile.Cluster(0, testfile.SimpleBlock(number, 0, testfile.NoLacing, frames[0]),
			testfile.SimpleBlock(number, 40, testfile.XiphLacing, frames[1:10]...)),
			testfile.Cluster(400, testfile.SimpleBlock(number, 0, testfile.EBMLLacing, frames[10:]...)))
	}
	video := testfile.El(testfile.IDTrackEntry, testfile.Uint(testfile.IDTrackNumber, 1), testfile.Uint(testfile.IDTrackType, testfile.TrackVideo),
		testfile.El(testfile.IDCodecID, []byte("V_VP9")))
	movie := func(audio []byte, frames [][]byte) []byte {
		vb := func(ts int16) []byte { return testfile.SimpleBlock(1, ts, testfile.NoLacing, make([]byte, 100)) }
		return testfile.AudioFile(0, 0, [][]byte{video, audio},
			testfile.Cluster(0, vb(0), testfile.SimpleBlock(2, 0, testfile.XiphLacing, frames[:10]...), vb(40)),
			testfile.Cluster(400, vb(0), testfile.SimpleBlock(2, 0, testfile.XiphLacing, frames[10:]...)))
	}
	psTrack := func(number uint64) []byte {
		return track(number, "130856e598", mkFloat(idSampFreq, 24000), mkFloat(idOutSampFreq, 48000))
	}
	dsTrack := track(1, "29918800", mkFloat(idSampFreq, 48000), testfile.Uint(idChannels, 2), mkFloat(idOutSampFreq, 96000))
	for _, c := range []struct {
		name           string
		file           []byte
		rate, channels int
		profile        string
		samples        uint64
		digest         string
	}{
		{"downsampled SBR declared, twice its rate stated", testfile.AudioFile(0, 0, [][]byte{dsTrack}, clusters(1, v1)),
			48000, 2, "HE-AAC", 20 * 1024, "2200cb42456ae6491074333fa92f3ac60810317ea7ea0feda19b73762b5721de"},
		{"parametric stereo declared, no Channels stated",
			testfile.AudioFile(0, 0, [][]byte{track(1, "eb098800", mkFloat(idSampFreq, 24000), mkFloat(idOutSampFreq, 48000))}, clusters(1, v2)),
			48000, 2, "HE-AAC v2", 20 * 2048, "fdd6c111e203cb0849149fa60962a2dfd7ab6dd60a6a8dbd88b2c66db3097195"},
		{"SBR in the frames of a config silent on it",
			testfile.AudioFile(0, 0, [][]byte{track(1, "1390", mkFloat(idSampFreq, 22050), testfile.Uint(idChannels, 2))}, clusters(1, v1)),
			44100, 2, "HE-AAC", 20 * 2048, "ff715d3c5f06fd6524a3d91f791818011b81204fd3b3be1d45cb7fc8601b9508"},
		{"parametric stereo in the frames of a config silent on it",
			testfile.AudioFile(0, 0, [][]byte{psTrack(1)}, clusters(1, v2)), 48000, 2, "HE-AAC v2", 20 * 2048, "fdd6c111e203cb0849149fa60962a2dfd7ab6dd60a6a8dbd88b2c66db3097195"},
		{"parametric stereo in the frames of a movie's track", movie(psTrack(2), v2), 48000, 2, "HE-AAC v2", 0, "47910f439e0351772564de45e06bb36dfea17584561ff8409cee4771ba4cb7f4"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			tr := mustParseBytes(t, c.file).Properties().First()
			if tr.SampleRate != c.rate || tr.Channels != c.channels || tr.CodecProfile != c.profile {
				t.Errorf("track = %d Hz / %d ch / %q, want %d/%d/%q", tr.SampleRate, tr.Channels, tr.CodecProfile, c.rate, c.channels, c.profile)
			}
			if c.samples != 0 && tr.TotalSamples != c.samples {
				t.Errorf("TotalSamples = %d, want %d", tr.TotalSamples, c.samples)
			}
			if got, want := essenceOf(t, c.file).String(), "sha256/matroska-clusters-v2:"+c.digest; got != want {
				t.Errorf("digest = %s, want %s, which folds the geometry the Audio element states", got, want)
			}
			checkUnmeasured(t, c.file)
		})
	}
}

// A config that denies SBR is played at its core rate, as ffmpeg decodes it, whatever output rate
// the container states: mkvmerge states twice the rate of a low-rate track ffmpeg encoded (an LC
// config at 22.05 kHz, its sync extension denying SBR). Its frames count 1024 samples at that rate.
func TestMatroskaConfigDenyingSBRBeatsOutputSamplingFrequency(t *testing.T) {
	t.Parallel()
	track := testfile.El(testfile.IDTrackEntry, testfile.Uint(testfile.IDTrackNumber, 1), testfile.Uint(testfile.IDTrackType, 2),
		mkStr(testfile.IDCodecID, "A_AAC"), testfile.El(idCodecPrivate, mp4ASC(t, "139056e500")),
		testfile.Uint(testfile.IDCodecDelay, 46439909),
		testfile.El(idAudio, mkFloat(idSampFreq, 22050), mkFloat(idOutSampFreq, 44100), testfile.Uint(idChannels, 2)))
	data := testfile.AudioFile(0, 0, [][]byte{track},
		testfile.Cluster(0, testfile.SimpleBlock(1, 0, testfile.XiphLacing, bytes.Repeat([]byte{0x21}, 100), bytes.Repeat([]byte{0x21}, 100))),
		testfile.Cluster(93, testfile.SimpleBlock(1, 0, testfile.NoLacing, bytes.Repeat([]byte{0x21}, 100))))
	if tr := mustParseBytes(t, data).Properties().First(); tr.SampleRate != 22050 || tr.TotalSamples != 2*1024 {
		t.Errorf("%d Hz, %d samples; want 22050 Hz, 2048 samples (three frames less the delay)", tr.SampleRate, tr.TotalSamples)
	}
}

// NaN, infinite, or negative output rate is not a rate, and must leave the core rate standing
// rather than poisoning the track.
func TestMatroskaHostileOutputSamplingFrequency(t *testing.T) {
	t.Parallel()
	for _, f := range []float64{math.NaN(), math.Inf(1), math.Inf(-1), -44100, 0, math.MaxInt32} {
		data := mkAudioTrackFile("A_FLAC", nil,
			mkFloat(idSampFreq, 22050), mkFloat(idOutSampFreq, f), testfile.Uint(idChannels, 2))
		if tr := mustParseBytes(t, data).Properties().First(); tr.SampleRate != 22050 {
			t.Errorf("output rate %v: SampleRate = %d, want 22050", f, tr.SampleRate)
		}
	}
}

// mkvmerge and older ffmpeg builds write no CodecPrivate at all, and then the CodecID suffix is the
// only thing naming the object type.
func TestMatroskaAACProfileFromCodecID(t *testing.T) {
	t.Parallel()
	cases := []struct{ codecID, profile string }{
		{"A_AAC/MPEG4/LC/SBR", "HE-AAC"},
		{"A_AAC/MPEG2/LC/SBR", "HE-AAC"},
		{"A_AAC/MPEG4/MAIN", "AAC Main"},
		{"A_AAC/MPEG4/LC", "AAC LC"},
		{"A_AAC/MPEG4/SSR", "AAC SSR"},
		{"A_AAC/MPEG4/LTP", "AAC LTP"},
		{"A_AAC/MPEG2/LC", "AAC LC"},
		{"A_AAC", ""}, // nothing to say beyond the canonical name
	}
	for _, tc := range cases {
		t.Run(tc.codecID, func(t *testing.T) {
			t.Parallel()
			data := mkAudioTrackFile(tc.codecID, nil, mkFloat(idSampFreq, 44100), testfile.Uint(idChannels, 2))
			tr := mustParseBytes(t, data).Properties().First()
			if tr.Codec != "AAC" || tr.CodecProfile != tc.profile {
				t.Errorf("codec = %q/%q, want AAC/%q", tr.Codec, tr.CodecProfile, tc.profile)
			}
			if tr.SampleRate != 44100 {
				t.Errorf("SampleRate = %d, want 44100 (no config to read)", tr.SampleRate)
			}
		})
	}
}

// config decoder consumes a couple of dozen bytes, so a CodecPrivate declaring far more is read as
// a bounded prefix rather than allocated whole. The answer must be the same as for the short form.
func TestMatroskaLargeCodecPrivateReadsPrefixOnly(t *testing.T) {
	t.Parallel()
	short, long := shortAndPadded(t, "A_AAC", mp4ASC(t, "2b920800"), mkFloat(idSampFreq, 22050), testfile.Uint(idChannels, 2))
	if short.SampleRate != long.SampleRate || short.CodecProfile != long.CodecProfile {
		t.Errorf("padded config read as %d Hz / %q, want the short form's %d / %q",
			long.SampleRate, long.CodecProfile, short.SampleRate, short.CodecProfile)
	}
	if long.SampleRate != 44100 || long.CodecProfile != "HE-AAC" {
		t.Errorf("track = %d Hz / %q, want 44100/HE-AAC", long.SampleRate, long.CodecProfile)
	}
}

// only an AAC track's CodecPrivate is an AudioSpecificConfig; a FLAC one must not be read as though
// it were.
func TestMatroskaNonAACCodecPrivateIgnored(t *testing.T) {
	t.Parallel()
	data := mkAudioTrackFile("A_FLAC", mp4ASC(t, "2b920800"),
		mkFloat(idSampFreq, 44100), testfile.Uint(idChannels, 2), testfile.Uint(idBitDepth, 16))
	tr := mustParseBytes(t, data).Properties().First()
	if tr.Codec != "FLAC" || tr.CodecProfile != "" || tr.SampleRate != 44100 {
		t.Errorf("track = %q/%q at %d Hz, want FLAC with no profile at 44100", tr.Codec, tr.CodecProfile, tr.SampleRate)
	}
}

// ffmpeg copying an HE-AAC track into Matroska writes the core rate in SamplingFrequency and the
// played one in OutputSamplingFrequency. Reading only the first reports half the rate ffprobe does.
func TestMatroskaDifferentialHEAACRemux(t *testing.T) {
	t.Parallel()
	requireTool(t, "ffmpeg")
	requireTool(t, "ffprobe")
	required := os.Getenv("WAXLABEL_REQUIRE_FFMPEG") != ""

	path := filepath.Join(t.TempDir(), "heaac.mka")
	out, err := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error",
		"-i", "../testdata/heaac_v1.m4a", "-c", "copy", "-y", path).CombinedOutput()
	if err != nil {
		if required {
			t.Fatalf("ffmpeg remux: %v\n%s", err, out)
		}
		t.Skipf("ffmpeg cannot remux here: %v\n%s", err, out)
	}
	tr := mustParseFile(t, path).Properties().First()
	rate, channels, _ := ffprobeAudio(t, path)
	if rate != 44100 || channels != 2 {
		t.Fatalf("ffprobe says %d Hz / %d ch, want 44100/2", rate, channels)
	}
	if tr.SampleRate != rate || tr.Channels != channels {
		t.Errorf("track = %d Hz / %d ch, want ffprobe's %d/%d", tr.SampleRate, tr.Channels, rate, channels)
	}
	if tr.CodecProfile != "HE-AAC" {
		t.Errorf("CodecProfile = %q, want HE-AAC", tr.CodecProfile)
	}
}

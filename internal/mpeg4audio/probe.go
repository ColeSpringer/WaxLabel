package mpeg4audio

// ProbeFrames is how many of a stream's first frames an [SBRProbe] examines. SBR is in every HE-AAC
// frame, so a majority of those that parse decides; a frame that does not parse abstains but still
// counts, so a stream of them costs no more.
const ProbeFrames = 16

// SBRProbe tells from a stream's first frames whether they carry SBR, which a config that does not
// declare it leaves to the frames, and whether a mono core's SBR payload carries parametric stereo.
type SBRProbe struct {
	sbrRateIdx                                 int
	state                                      SBRState
	examined, parsed, sbrFrames, sce, psFrames int
}

// NewSBRProbe starts a probe of a stream whose core rate has index rateIdx. ok is false where twice
// that rate, the one SBR plays at, has no index.
func NewSBRProbe(rateIdx int) (*SBRProbe, bool) {
	idx, ok := RateIndex(2 * SampleRate(rateIdx))
	if !ok {
		return nil, false
	}
	return &SBRProbe{sbrRateIdx: idx}, true
}

// Done reports whether the probe has examined its frames.
func (p *SBRProbe) Done() bool { return p.examined >= ProbeFrames }

// Frame examines one raw data block coded under cfg; nil abstains.
func (p *SBRProbe) Frame(block []byte, cfg FrameConfig) {
	if p.Done() {
		return
	}
	p.examined++
	if block == nil {
		return
	}
	info, err := ParseRawDataBlock(block, cfg)
	if err != nil {
		return
	}
	p.parsed++
	if info.SBR {
		p.sbrFrames++
	}
	if info.SBRPayload == nil {
		return
	}
	// A payload that does not parse abstains from the PS vote.
	if ps, ok := ParseSBRSingleChannel(info.SBRPayload, info.SBRBits, info.SBRCRC, p.sbrRateIdx, &p.state); ok {
		p.sce++
		if ps {
			p.psFrames++
		}
	}
}

// Result reports SBR where most frames that parsed carry it, and parametric stereo where most mono
// SBR payloads that parsed do. Too few parsed frames report neither.
func (p *SBRProbe) Result() (sbr, ps bool) {
	sbr = p.parsed > 0 && 2*p.sbrFrames > p.parsed
	return sbr, sbr && p.sce > 0 && 2*p.psFrames > p.sce
}

// RateIndex is the samplingFrequencyIndex of rate; ok is false for a rate the table does not hold.
func RateIndex(rate int) (int, bool) {
	if rate <= 0 {
		return 0, false
	}
	for i, r := range sampleRates {
		if r == rate {
			return i, true
		}
	}
	return 0, false
}

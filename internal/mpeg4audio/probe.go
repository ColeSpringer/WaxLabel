package mpeg4audio

import "github.com/colespringer/waxlabel/internal/core"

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

// MaxFrame is the longest AAC frame a probe reads, the ADTS frame ceiling; 8 channels code at most
// 6144 bytes.
const MaxFrame = 8191

// Implicit probes the first frames of an AAC LC stream whose config leaves to them what a decoder
// plays: SBR where the config is silent on it, parametric stereo where it declares SBR but not
// parametric stereo over a mono core.
type Implicit struct {
	probe    *SBRProbe
	cfg      FrameConfig
	declared bool // the config declares SBR
}

// NewImplicit is the probe of the frames of a stream of config asc, nil where the config leaves
// nothing to them.
func NewImplicit(asc *Config) *Implicit {
	if asc == nil || asc.ObjectType != 2 {
		return nil
	}
	if asc.SBRSignalled && !(asc.SBR && asc.ChannelConfig == 1 && !asc.PS) {
		return nil
	}
	idx, ok := RateIndex(asc.SampleRate)
	if !ok {
		return nil
	}
	p, ok := NewSBRProbe(idx)
	if !ok {
		return nil
	}
	return &Implicit{probe: p, cfg: FrameConfig{ObjectType: 2, SampleRateIdx: idx, ChannelConfig: asc.ChannelConfig}, declared: asc.SBR}
}

// Done reports whether the probe has examined its frames.
func (p *Implicit) Done() bool { return p.probe.Done() }

// Frame examines the stream's next raw data block; nil abstains.
func (p *Implicit) Frame(block []byte) { p.probe.Frame(block, p.cfg) }

// Apply sets on t what a decoder plays the stream as where its frames carry what the config left to
// them: twice the core rate for SBR the config does not declare, two channels for parametric
// stereo, and the profile they make. A nil probe sets nothing.
func (p *Implicit) Apply(t *core.AudioTrack) {
	if p == nil {
		return
	}
	sbr, ps := p.probe.Result()
	if sbr && !p.declared {
		t.SampleRate, t.Codec = 2*SampleRate(p.cfg.SampleRateIdx), "HE-AAC"
	}
	if ps {
		t.Channels, t.Codec = 2, "HE-AAC v2"
	}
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

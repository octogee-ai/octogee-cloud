package voice

import (
	"encoding/binary"
	"math"
)

const (
	VADSampleRate        = 16000
	VADFrameSamples      = 512
	TalkOutputSampleRate = 24000
)

type SpeechProbabilityModel interface {
	Process(frame []float32) float64
	Reset()
}

type VadFramer struct {
	carry []int16
}

func (f *VadFramer) Push(pcm16le []byte) [][]float32 {
	incomingLen := len(pcm16le) / 2
	samples := make([]int16, len(f.carry)+incomingLen)
	copy(samples, f.carry)
	for i := 0; i < incomingLen; i++ {
		samples[len(f.carry)+i] = int16(binary.LittleEndian.Uint16(pcm16le[i*2 : i*2+2]))
	}
	var frames [][]float32
	offset := 0
	for len(samples)-offset >= VADFrameSamples {
		frame := make([]float32, VADFrameSamples)
		for i := 0; i < VADFrameSamples; i++ {
			frame[i] = float32(samples[offset+i]) / 32768.0
		}
		frames = append(frames, frame)
		offset += VADFrameSamples
	}
	f.carry = append(f.carry[:0], samples[offset:]...)
	return frames
}

func (f *VadFramer) Reset() {
	f.carry = f.carry[:0]
}

type SpectralVad struct {
	noiseFloorRMS float64
	initialized   bool
}

func NewSpectralVad() *SpectralVad {
	return &SpectralVad{noiseFloorRMS: 0.004}
}

func (v *SpectralVad) Reset() {
	v.noiseFloorRMS = 0.004
	v.initialized = false
}

func goertzelBandPower(frame []float32, freqHz float64) float64 {
	n := len(frame)
	k := math.Round(float64(n) * freqHz / float64(VADSampleRate))
	omega := (2.0 * math.Pi * k) / float64(n)
	coeff := 2.0 * math.Cos(omega)
	var q1, q2 float64
	for _, s := range frame {
		q0 := coeff*q1 - q2 + float64(s)
		q2 = q1
		q1 = q0
	}
	power := q1*q1 + q2*q2 - q1*q2*coeff
	if power < 0 {
		return 0
	}
	return power / float64(n*n)
}

var speechProbeFreqs = []float64{300, 500, 800, 1100, 1500, 2000, 2600, 3200}

func (v *SpectralVad) Process(frame []float32) float64 {
	if len(frame) != VADFrameSamples {
		return 0
	}
	var sumSq float64
	zeroCross := 0
	prev := float64(frame[0])
	for i := 0; i < len(frame); i++ {
		s := float64(frame[i])
		sumSq += s * s
		if i > 0 {
			if (prev >= 0 && s < 0) || (prev < 0 && s >= 0) {
				zeroCross++
			}
		}
		prev = s
	}
	rms := math.Sqrt(sumSq / float64(len(frame)))
	if rms < 1e-6 {
		return 0
	}
	if !v.initialized {
		v.initialized = true
		if rms < 0.02 {
			v.noiseFloorRMS = math.Max(0.001, rms)
		}
	} else if rms < v.noiseFloorRMS*1.5 {
		v.noiseFloorRMS = 0.9*v.noiseFloorRMS + 0.1*math.Max(0.001, rms)
	}

	var speechPower float64
	for _, hz := range speechProbeFreqs {
		speechPower += goertzelBandPower(frame, hz)
	}
	totalPower := sumSq / float64(len(frame))
	spectralRatio := 0.0
	if totalPower > 0 {
		spectralRatio = speechPower / totalPower
	}
	zcr := float64(zeroCross) / float64(len(frame)-1)
	snr := rms / math.Max(v.noiseFloorRMS, 0.001)

	energyScore := clamp01((rms - 0.008) / 0.03)
	snrScore := clamp01((snr - 1.5) / 4.0)
	bandScore := clamp01((spectralRatio - 0.03) / 0.20)
	zcrScore := 1.0
	if zcr > 0.45 {
		zcrScore = clamp01(1.0 - (zcr-0.45)/0.35)
	} else if zcr < 0.01 {
		zcrScore = 0.5
	}

	prob := 0.45*energyScore + 0.30*snrScore + 0.15*bandScore + 0.10*zcrScore
	if rms < 0.005 {
		prob *= 0.2
	}
	return clamp01(prob)
}

func clamp01(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

type EndpointerProfile struct {
	StartThreshold float64
	StopThreshold  float64
	StartFrames    int
	SilenceMs      int64
	MinSpeechMs    int64
	MaxSpeechMs    int64
}

var EndpointerProfiles = map[string]EndpointerProfile{
	"normal": {
		StartThreshold: 0.5,
		StopThreshold:  0.35,
		StartFrames:    2,
		SilenceMs:      650,
		MinSpeechMs:    250,
		MaxSpeechMs:    45000,
	},
	"patient": {
		StartThreshold: 0.5,
		StopThreshold:  0.35,
		StartFrames:    2,
		SilenceMs:      1100,
		MinSpeechMs:    250,
		MaxSpeechMs:    60000,
	},
}

type EndpointerEvent struct {
	Type     string
	AtMs     int64
	SpeechMs int64
	Reason   string
}

type Endpointer struct {
	profile         EndpointerProfile
	speaking        bool
	candidateFrames int
	speechStartMs   int64
	lastSpeechMs    int64
}

func NewEndpointer(profile EndpointerProfile) *Endpointer {
	return &Endpointer{profile: profile}
}

func (e *Endpointer) SetProfile(profile EndpointerProfile) {
	e.profile = profile
}

func (e *Endpointer) IsSpeaking() bool {
	return e.speaking
}

func (e *Endpointer) Reset() {
	e.speaking = false
	e.candidateFrames = 0
	e.speechStartMs = 0
	e.lastSpeechMs = 0
}

func (e *Endpointer) Push(probability float64, atMs int64) *EndpointerEvent {
	if !e.speaking {
		if probability >= e.profile.StartThreshold {
			e.candidateFrames++
			if e.candidateFrames >= e.profile.StartFrames {
				e.speaking = true
				e.speechStartMs = atMs
				e.lastSpeechMs = atMs
				e.candidateFrames = 0
				return &EndpointerEvent{Type: "speech.start", AtMs: atMs}
			}
		} else {
			e.candidateFrames = 0
		}
		return nil
	}
	if probability >= e.profile.StopThreshold {
		e.lastSpeechMs = atMs
	}
	speechMs := atMs - e.speechStartMs
	if speechMs >= e.profile.MaxSpeechMs {
		e.speaking = false
		return &EndpointerEvent{Type: "speech.end", AtMs: atMs, SpeechMs: speechMs, Reason: "max"}
	}
	if atMs-e.lastSpeechMs >= e.profile.SilenceMs {
		e.speaking = false
		voiced := e.lastSpeechMs - e.speechStartMs
		if voiced < e.profile.MinSpeechMs {
			return &EndpointerEvent{Type: "speech.discard", AtMs: atMs, SpeechMs: voiced}
		}
		return &EndpointerEvent{Type: "speech.end", AtMs: atMs, SpeechMs: voiced, Reason: "silence"}
	}
	return nil
}

func (e *Endpointer) ForceEnd(atMs int64) *EndpointerEvent {
	if !e.speaking {
		return nil
	}
	e.speaking = false
	voiced := e.lastSpeechMs - e.speechStartMs
	if voiced < 0 {
		voiced = 0
	}
	return &EndpointerEvent{Type: "speech.end", AtMs: atMs, SpeechMs: voiced, Reason: "silence"}
}

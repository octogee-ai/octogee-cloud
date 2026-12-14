package voice

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
)

const (
	wavFormatPCM        = 1
	wavFormatIEEEFloat  = 3
	wavFormatExtensible = 0xfffe
	maxWavHeaderBytes   = 1 << 20
)

type PCMFormat struct {
	SampleRate int
	Channels   int
	Encoding   string
}

type WavStreamParser struct {
	pending    []byte
	headerDone bool
	format     *PCMFormat
	bitsPer    int
	trailing   []byte
}

func (p *WavStreamParser) Format() *PCMFormat {
	return p.format
}

func (p *WavStreamParser) BytesPerFrame() int {
	if p.format == nil {
		return 0
	}
	return (p.bitsPer / 8) * p.format.Channels
}

func (p *WavStreamParser) Feed(chunk []byte) ([]byte, error) {
	if p.headerDone {
		return p.frameAligned(chunk), nil
	}
	p.pending = append(p.pending, chunk...)
	if len(p.pending) > maxWavHeaderBytes {
		return nil, errors.New("WAV header exceeds 1 MiB without a data chunk")
	}
	rest, ready, err := p.tryParseHeader()
	if err != nil {
		return nil, err
	}
	if !ready {
		return nil, nil
	}
	p.headerDone = true
	p.pending = nil
	return p.frameAligned(rest), nil
}

func (p *WavStreamParser) frameAligned(chunk []byte) []byte {
	buf := chunk
	if len(p.trailing) > 0 {
		buf = append(append([]byte{}, p.trailing...), chunk...)
		p.trailing = nil
	}
	frame := p.BytesPerFrame()
	if frame <= 1 {
		return buf
	}
	usable := len(buf) - (len(buf) % frame)
	if usable < len(buf) {
		p.trailing = append([]byte{}, buf[usable:]...)
	}
	return buf[:usable]
}

func (p *WavStreamParser) tryParseHeader() ([]byte, bool, error) {
	buf := p.pending
	if len(buf) < 12 {
		return nil, false, nil
	}
	if string(buf[0:4]) != "RIFF" || string(buf[8:12]) != "WAVE" {
		return nil, false, errors.New("not a RIFF/WAVE stream")
	}
	offset := 12
	for {
		if len(buf) < offset+8 {
			return nil, false, nil
		}
		id := string(buf[offset : offset+4])
		size := int(binary.LittleEndian.Uint32(buf[offset+4 : offset+8]))
		body := offset + 8
		if id == "fmt " {
			need := size
			if need > 40 {
				need = 40
			}
			if len(buf) < body+need {
				return nil, false, nil
			}
			if err := p.readFmt(buf[body:], size); err != nil {
				return nil, false, err
			}
			offset = body + size + (size % 2)
			continue
		}
		if id == "data" {
			if p.format == nil {
				return nil, false, errors.New("WAV data chunk before fmt chunk")
			}
			return buf[body:], true, nil
		}
		if len(buf) < body+size {
			return nil, false, nil
		}
		offset = body + size + (size % 2)
	}
}

func (p *WavStreamParser) readFmt(at []byte, size int) error {
	if size < 16 || len(at) < 16 {
		return errors.New("WAV fmt chunk too short")
	}
	audioFormat := int(binary.LittleEndian.Uint16(at[0:2]))
	channels := int(binary.LittleEndian.Uint16(at[2:4]))
	sampleRate := int(binary.LittleEndian.Uint32(at[4:8]))
	bitsPerSample := int(binary.LittleEndian.Uint16(at[14:16]))
	if audioFormat == wavFormatExtensible {
		if size < 40 || len(at) < 40 {
			return errors.New("WAV extensible fmt chunk too short")
		}
		audioFormat = int(binary.LittleEndian.Uint16(at[24:26]))
	}
	var enc string
	if audioFormat == wavFormatPCM && bitsPerSample == 16 {
		enc = "s16le"
	} else if audioFormat == wavFormatIEEEFloat && bitsPerSample == 32 {
		enc = "f32le"
	} else {
		return fmt.Errorf("unsupported WAV sample format %d/%d-bit", audioFormat, bitsPerSample)
	}
	if channels < 1 || channels > 8 {
		return fmt.Errorf("unsupported WAV channel count %d", channels)
	}
	if sampleRate < 8000 || sampleRate > 96000 {
		return fmt.Errorf("unsupported WAV sample rate %d", sampleRate)
	}
	p.bitsPer = bitsPerSample
	p.format = &PCMFormat{SampleRate: sampleRate, Channels: channels, Encoding: enc}
	return nil
}

func DecodePCMToMonoInt16(raw []byte, format PCMFormat) []int16 {
	bytesPerSample := 2
	if format.Encoding == "f32le" {
		bytesPerSample = 4
	}
	frameBytes := bytesPerSample * format.Channels
	if frameBytes == 0 {
		return nil
	}
	frames := len(raw) / frameBytes
	out := make([]int16, frames)
	for i := 0; i < frames; i++ {
		var acc float64
		for c := 0; c < format.Channels; c++ {
			at := i*frameBytes + c*bytesPerSample
			if format.Encoding == "f32le" {
				bits := binary.LittleEndian.Uint32(raw[at : at+4])
				f := float64(math.Float32frombits(bits))
				if f < -1 {
					f = -1
				} else if f > 1 {
					f = 1
				}
				acc += f * 32767
			} else {
				acc += float64(int16(binary.LittleEndian.Uint16(raw[at : at+2])))
			}
		}
		v := math.Round(acc / float64(format.Channels))
		if v > 32767 {
			v = 32767
		} else if v < -32768 {
			v = -32768
		}
		out[i] = int16(v)
	}
	return out
}

type Int16Resampler struct {
	FromRate int
	ToRate   int
	carry    []int16
	pos      float64
}

func NewInt16Resampler(fromRate, toRate int) (*Int16Resampler, error) {
	if fromRate <= 0 || toRate <= 0 {
		return nil, errors.New("resampler rates must be positive")
	}
	return &Int16Resampler{FromRate: fromRate, ToRate: toRate}, nil
}

func (r *Int16Resampler) Process(input []int16) []int16 {
	if r.FromRate == r.ToRate {
		return input
	}
	samples := input
	if len(r.carry) > 0 {
		samples = make([]int16, len(r.carry)+len(input))
		copy(samples, r.carry)
		copy(samples[len(r.carry):], input)
		r.carry = nil
	}
	if len(samples) < 2 {
		r.carry = append([]int16{}, samples...)
		return nil
	}
	step := float64(r.FromRate) / float64(r.ToRate)
	out := make([]int16, 0, int(float64(len(samples))/step)+1)
	pos := r.pos
	for pos+1 < float64(len(samples)) {
		i := int(math.Floor(pos))
		frac := pos - float64(i)
		val := float64(samples[i])*(1-frac) + float64(samples[i+1])*frac
		out = append(out, int16(math.Round(val)))
		pos += step
	}
	consumed := int(math.Floor(pos))
	keepFrom := consumed
	if keepFrom < 0 {
		keepFrom = 0
	}
	if keepFrom > len(samples)-1 {
		keepFrom = len(samples) - 1
	}
	r.carry = append([]int16{}, samples[keepFrom:]...)
	r.pos = pos - float64(keepFrom)
	return out
}

func Int16ToBytes(samples []int16) []byte {
	out := make([]byte, len(samples)*2)
	for i, s := range samples {
		binary.LittleEndian.PutUint16(out[i*2:i*2+2], uint16(s))
	}
	return out
}

func BytesToInt16(raw []byte) []int16 {
	n := len(raw) / 2
	out := make([]int16, n)
	for i := 0; i < n; i++ {
		out[i] = int16(binary.LittleEndian.Uint16(raw[i*2 : i*2+2]))
	}
	return out
}

func EncodeWAV(samples []int16, sampleRate, channels int) []byte {
	if channels <= 0 {
		channels = 1
	}
	dataBytes := len(samples) * 2
	out := make([]byte, 44+dataBytes)
	copy(out[0:4], "RIFF")
	binary.LittleEndian.PutUint32(out[4:8], uint32(36+dataBytes))
	copy(out[8:12], "WAVE")
	copy(out[12:16], "fmt ")
	binary.LittleEndian.PutUint32(out[16:20], 16)
	binary.LittleEndian.PutUint16(out[20:22], wavFormatPCM)
	binary.LittleEndian.PutUint16(out[22:24], uint16(channels))
	binary.LittleEndian.PutUint32(out[24:28], uint32(sampleRate))
	binary.LittleEndian.PutUint32(out[28:32], uint32(sampleRate*channels*2))
	binary.LittleEndian.PutUint16(out[32:34], uint16(channels*2))
	binary.LittleEndian.PutUint16(out[34:36], 16)
	copy(out[36:40], "data")
	binary.LittleEndian.PutUint32(out[40:44], uint32(dataBytes))
	for i, s := range samples {
		binary.LittleEndian.PutUint16(out[44+i*2:44+i*2+2], uint16(s))
	}
	return out
}

package voice

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/jstext"
)

const (
	TTSOutputSampleRate  = 24000
	TTSMaxInputChars     = 2000
	ttsHeaderTimeout     = 15 * time.Second
	ttsMaxErrorBodyBytes = 400
	ttsMaxEnvelopeBytes  = 32 * 1024 * 1024
)

type TTSRequest struct {
	Text  string
	Voice string
	Speed *float64
}

type TTSUpstreamError struct {
	Status  int
	Message string
}

func (e *TTSUpstreamError) Error() string {
	return e.Message
}

func BuildTTSRequestBody(cfg VoiceTtsConfig, req TTSRequest) map[string]any {
	voice := strings.TrimSpace(req.Voice)
	if voice == "" {
		voice = cfg.Voice
	}
	body := map[string]any{
		"model":           cfg.Model,
		"input":           req.Text,
		cfg.VoiceParam:    voice,
		"response_format": cfg.Format,
	}
	if cfg.SpeedParam != nil && req.Speed != nil && *req.Speed != 1 {
		body[*cfg.SpeedParam] = *req.Speed
	}
	for k, v := range cfg.ExtraBody {
		body[k] = v
	}
	return body
}

func ClassifySpeechTransport(contentType string) string {
	mime, _, _ := strings.Cut(contentType, ";")
	mime = strings.ToLower(strings.TrimSpace(mime))
	if mime == "" || strings.HasPrefix(mime, "audio/") || mime == "application/octet-stream" {
		return "audio"
	}
	if mime == "application/json" {
		return "json"
	}
	if mime == "text/event-stream" {
		return "sse"
	}
	return ""
}

func SynthesizeSpeech(ctx context.Context, cfg VoiceTtsConfig, req TTSRequest, client *http.Client, onChunk func([]byte) error) error {
	text := strings.TrimSpace(req.Text)
	if text == "" {
		return nil
	}
	if jstext.Length(text) > TTSMaxInputChars {
		return &TTSUpstreamError{Status: http.StatusRequestEntityTooLarge, Message: fmt.Sprintf("speech input exceeds %d characters", TTSMaxInputChars)}
	}
	if client == nil {
		client = &http.Client{Timeout: ttsHeaderTimeout}
	}
	payloadBytes, _ := json.Marshal(BuildTTSRequestBody(cfg, req))
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.URL, bytes.NewReader(payloadBytes))
	if err != nil {
		return err
	}
	httpReq.Header.Set("Authorization", "Bearer "+cfg.APIKey)
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(httpReq)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		detail, _ := io.ReadAll(io.LimitReader(resp.Body, ttsMaxErrorBodyBytes))
		msg := fmt.Sprintf("speech upstream HTTP %d", resp.StatusCode)
		if len(detail) > 0 {
			msg += ": " + string(detail)
		}
		return &TTSUpstreamError{Status: resp.StatusCode, Message: msg}
	}

	transport := ClassifySpeechTransport(resp.Header.Get("Content-Type"))
	if transport == "" {
		return &TTSUpstreamError{Status: http.StatusBadGateway, Message: "speech upstream returned unexpected content-type"}
	}

	var resampler *Int16Resampler
	normalizeAndEmit := func(sampleBytes []byte, fmtInfo PCMFormat) error {
		if len(sampleBytes) == 0 {
			return nil
		}
		if resampler == nil {
			resampler, err = NewInt16Resampler(fmtInfo.SampleRate, TTSOutputSampleRate)
			if err != nil {
				return err
			}
		}
		mono := DecodePCMToMonoInt16(sampleBytes, fmtInfo)
		outSamples := resampler.Process(mono)
		if len(outSamples) == 0 {
			return nil
		}
		return onChunk(Int16ToBytes(outSamples))
	}

	var wavParser *WavStreamParser
	var rawCarry []byte
	frameBytes := 2
	if cfg.PCMEncoding == "f32le" {
		frameBytes = 4
	}
	if cfg.Format == "wav" {
		wavParser = &WavStreamParser{}
	}
	decodeAudio := func(audioBytes []byte) error {
		if len(audioBytes) == 0 {
			return nil
		}
		if wavParser != nil {
			samples, ferr := wavParser.Feed(audioBytes)
			if ferr != nil {
				return ferr
			}
			if wavParser.Format() == nil || len(samples) == 0 {
				return nil
			}
			return normalizeAndEmit(samples, *wavParser.Format())
		}
		buf := audioBytes
		if len(rawCarry) > 0 {
			buf = append(append([]byte{}, rawCarry...), audioBytes...)
			rawCarry = nil
		}
		usable := len(buf) - (len(buf) % frameBytes)
		if usable < len(buf) {
			rawCarry = append([]byte{}, buf[usable:]...)
		}
		if usable == 0 {
			return nil
		}
		return normalizeAndEmit(buf[:usable], PCMFormat{SampleRate: cfg.PCMSampleRate, Channels: 1, Encoding: cfg.PCMEncoding})
	}

	switch transport {
	case "json":
		raw, rerr := io.ReadAll(io.LimitReader(resp.Body, ttsMaxEnvelopeBytes+1))
		if rerr != nil {
			return rerr
		}
		if len(raw) > ttsMaxEnvelopeBytes {
			return &TTSUpstreamError{Status: http.StatusBadGateway, Message: "speech upstream envelope exceeds 32 MiB"}
		}
		var env struct {
			AudioData string `json:"audio_data"`
		}
		if jerr := json.Unmarshal(raw, &env); jerr != nil || env.AudioData == "" {
			return &TTSUpstreamError{Status: http.StatusBadGateway, Message: "speech upstream JSON has no audio_data"}
		}
		dec, derr := base64.StdEncoding.DecodeString(env.AudioData)
		if derr != nil {
			return derr
		}
		return decodeAudio(dec)
	case "sse":
		raw, rerr := io.ReadAll(io.LimitReader(resp.Body, ttsMaxEnvelopeBytes+1))
		if rerr != nil {
			return rerr
		}
		if len(raw) > ttsMaxEnvelopeBytes {
			return &TTSUpstreamError{Status: http.StatusBadGateway, Message: "speech upstream event stream exceeds 32 MiB"}
		}
		norm := strings.ReplaceAll(string(raw), "\r\n", "\n")
		for _, blk := range strings.Split(norm, "\n\n") {
			audio, perr := parseSSEAudioBlock(blk)
			if perr != nil {
				return perr
			}
			if len(audio) > 0 {
				if derr := decodeAudio(audio); derr != nil {
					return derr
				}
			}
		}
		return nil
	default:
		buf := make([]byte, 32*1024)
		for {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			n, rerr := resp.Body.Read(buf)
			if n > 0 {
				if derr := decodeAudio(buf[:n]); derr != nil {
					return derr
				}
			}
			if rerr == io.EOF {
				return nil
			}
			if rerr != nil {
				return rerr
			}
		}
	}
}

func parseSSEAudioBlock(blk string) ([]byte, error) {
	var dataLines []string
	var evName string
	for _, line := range strings.Split(blk, "\n") {
		if strings.HasPrefix(line, "data:") {
			val := strings.TrimPrefix(line[5:], " ")
			dataLines = append(dataLines, val)
		} else if strings.HasPrefix(line, "event:") {
			evName = strings.TrimSpace(line[6:])
		}
	}
	if len(dataLines) == 0 {
		return nil, nil
	}
	data := strings.Join(dataLines, "\n")
	if data == "[DONE]" {
		return nil, nil
	}
	var env map[string]any
	if err := json.Unmarshal([]byte(data), &env); err != nil {
		return nil, &TTSUpstreamError{Status: http.StatusBadGateway, Message: "speech upstream event is not JSON"}
	}
	typ, _ := env["type"].(string)
	if typ == "" {
		typ = evName
	}
	if typ == "speech.audio.done" {
		return nil, nil
	}
	b64, _ := env["audio_data"].(string)
	if typ != "speech.audio.delta" && b64 == "" {
		return nil, nil
	}
	if b64 == "" {
		return nil, &TTSUpstreamError{Status: http.StatusBadGateway, Message: "speech upstream event missing audio_data"}
	}
	return base64.StdEncoding.DecodeString(b64)
}

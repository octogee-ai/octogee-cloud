package voice

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

const (
	DefaultSTTDelayMs       = 480
	DefaultTTSPCMSampleRate = 24000
	TalkVoiceIDMax          = 128
)

var talkVoiceIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 _.:/-]*$`)

type TalkVoice struct {
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	Language string   `json:"language,omitempty"`
	Gender   string   `json:"gender,omitempty"`
	Tags     []string `json:"tags,omitempty"`
}

type TalkVoiceCatalog struct {
	Configured bool        `json:"configured"`
	Default    *TalkVoice  `json:"default"`
	Voices     []TalkVoice `json:"voices"`
}

func IsTalkVoiceID(v string) bool {
	if len(v) > TalkVoiceIDMax {
		return false
	}
	return v == "" || talkVoiceIDRe.MatchString(v)
}

type VoiceSttConfig struct {
	Provider         string
	URL              string
	Model            string
	APIKey           string
	Language         string
	StreamingDelayMs int
}

type VoiceTtsConfig struct {
	URL           string
	Model         string
	APIKey        string
	Voice         string
	VoiceParam    string
	SpeedParam    *string
	Format        string
	PCMSampleRate int
	PCMEncoding   string
	ExtraBody     map[string]any
	Voices        []TalkVoice
}

type VoiceRelayConfig struct {
	STT VoiceSttConfig
	TTS VoiceTtsConfig
}

type VoiceCapabilities struct {
	Speed bool `json:"speed"`
}

type VoiceEngines struct {
	STT string `json:"stt"`
	TTS string `json:"tts"`
}

var sttDefaults = map[string]struct{ url, model string }{
	"mistral-realtime":  {url: "wss://api.mistral.ai/v1/audio/transcriptions/realtime", model: "voxtral-mini-transcribe-realtime-2602"},
	"openai-compatible": {url: "https://openrouter.ai/api/v1/audio/transcriptions", model: "mistralai/voxtral-mini-transcribe-2602"},
}

func readEnvTrimmed(getenv func(string) string, key string) string {
	if getenv == nil {
		return ""
	}
	return strings.TrimSpace(getenv(key))
}

func requiredEnv(getenv func(string) string, key string) (string, error) {
	v := readEnvTrimmed(getenv, key)
	if v == "" {
		return "", fmt.Errorf("%s is required when voice relay is enabled", key)
	}
	return v, nil
}

func validateURL(raw, key string, allowed []string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || !u.IsAbs() {
		return "", fmt.Errorf("%s must be an absolute URL", key)
	}
	scheme := strings.ToLower(u.Scheme)
	ok := false
	for _, a := range allowed {
		if scheme == a {
			ok = true
			break
		}
	}
	if !ok {
		return "", fmt.Errorf("%s uses unsupported scheme %q", key, u.Scheme)
	}
	return u.String(), nil
}

func ParseVoiceRelayConfig(getenv func(string) string) (*VoiceRelayConfig, error) {
	sttProv := readEnvTrimmed(getenv, "VOICE_STT_PROVIDER")
	sttURLRaw := readEnvTrimmed(getenv, "VOICE_STT_URL")
	ttsURLRaw := readEnvTrimmed(getenv, "VOICE_TTS_URL")
	if sttProv == "" && sttURLRaw == "" && ttsURLRaw == "" {
		return nil, nil
	}
	if sttProv == "" {
		sttProv = "mistral-realtime"
	}
	def, ok := sttDefaults[sttProv]
	if !ok {
		return nil, fmt.Errorf("VOICE_STT_PROVIDER must be mistral-realtime or openai-compatible")
	}
	if sttURLRaw == "" {
		sttURLRaw = def.url
	}
	schemes := []string{"https", "http"}
	if sttProv == "mistral-realtime" {
		schemes = []string{"wss", "ws"}
	}
	sttURL, err := validateURL(sttURLRaw, "VOICE_STT_URL", schemes)
	if err != nil {
		return nil, err
	}
	sttModel := readEnvTrimmed(getenv, "VOICE_STT_MODEL")
	if sttModel == "" {
		sttModel = def.model
	}
	sttKey, err := requiredEnv(getenv, "VOICE_STT_API_KEY")
	if err != nil {
		return nil, err
	}
	delayMs := DefaultSTTDelayMs
	if rawDelay := readEnvTrimmed(getenv, "VOICE_STT_DELAY_MS"); rawDelay != "" {
		n, perr := strconv.Atoi(rawDelay)
		if perr != nil || n <= 0 {
			return nil, errors.New("VOICE_STT_DELAY_MS must be a positive integer")
		}
		delayMs = n
	}

	ttsURLReq, err := requiredEnv(getenv, "VOICE_TTS_URL")
	if err != nil {
		return nil, err
	}
	ttsURL, err := validateURL(ttsURLReq, "VOICE_TTS_URL", []string{"https", "http"})
	if err != nil {
		return nil, err
	}
	ttsModel, err := requiredEnv(getenv, "VOICE_TTS_MODEL")
	if err != nil {
		return nil, err
	}
	ttsKey, err := requiredEnv(getenv, "VOICE_TTS_API_KEY")
	if err != nil {
		return nil, err
	}
	ttsVoice, err := requiredEnv(getenv, "VOICE_TTS_VOICE")
	if err != nil {
		return nil, err
	}
	voiceParam := readEnvTrimmed(getenv, "VOICE_TTS_VOICE_PARAM")
	if voiceParam == "" {
		voiceParam = "voice"
	}
	rawSpeedParam := readEnvTrimmed(getenv, "VOICE_TTS_SPEED_PARAM")
	var speedParamPtr *string
	if rawSpeedParam == "" {
		s := "speed"
		speedParamPtr = &s
	} else if rawSpeedParam != "none" {
		speedParamPtr = &rawSpeedParam
	}
	format := readEnvTrimmed(getenv, "VOICE_TTS_FORMAT")
	if format == "" {
		format = "wav"
	}
	if format != "wav" && format != "pcm" {
		return nil, errors.New("VOICE_TTS_FORMAT must be wav or pcm")
	}
	pcmRate := DefaultTTSPCMSampleRate
	if rawRate := readEnvTrimmed(getenv, "VOICE_TTS_PCM_SAMPLE_RATE"); rawRate != "" {
		n, perr := strconv.Atoi(rawRate)
		if perr != nil || n <= 0 {
			return nil, errors.New("VOICE_TTS_PCM_SAMPLE_RATE must be a positive integer")
		}
		pcmRate = n
	}
	pcmEnc := readEnvTrimmed(getenv, "VOICE_TTS_PCM_ENCODING")
	if pcmEnc == "" {
		pcmEnc = "s16le"
	}
	if pcmEnc != "s16le" && pcmEnc != "f32le" {
		return nil, errors.New("VOICE_TTS_PCM_ENCODING must be s16le or f32le")
	}
	extraBody := map[string]any{}
	if rawExtra := readEnvTrimmed(getenv, "VOICE_TTS_EXTRA_BODY"); rawExtra != "" {
		if jerr := json.Unmarshal([]byte(rawExtra), &extraBody); jerr != nil {
			return nil, errors.New("VOICE_TTS_EXTRA_BODY must be a JSON object")
		}
	}
	var voices []TalkVoice
	if rawVoices := readEnvTrimmed(getenv, "VOICE_TTS_VOICES"); rawVoices != "" {
		if jerr := json.Unmarshal([]byte(rawVoices), &voices); jerr != nil {
			return nil, errors.New("VOICE_TTS_VOICES must be a JSON array")
		}
		for i, v := range voices {
			v.Name = strings.TrimSpace(v.Name)
			if v.ID == "" || !IsTalkVoiceID(v.ID) || v.Name == "" {
				return nil, fmt.Errorf("VOICE_TTS_VOICES[%d] needs a valid id and name", i)
			}
			voices[i] = v
		}
	}

	return &VoiceRelayConfig{
		STT: VoiceSttConfig{
			Provider:         sttProv,
			URL:              sttURL,
			Model:            sttModel,
			APIKey:           sttKey,
			Language:         readEnvTrimmed(getenv, "VOICE_STT_LANGUAGE"),
			StreamingDelayMs: delayMs,
		},
		TTS: VoiceTtsConfig{
			URL:           ttsURL,
			Model:         ttsModel,
			APIKey:        ttsKey,
			Voice:         ttsVoice,
			VoiceParam:    voiceParam,
			SpeedParam:    speedParamPtr,
			Format:        format,
			PCMSampleRate: pcmRate,
			PCMEncoding:   pcmEnc,
			ExtraBody:     extraBody,
			Voices:        voices,
		},
	}, nil
}

func DescribeVoiceCapabilities(cfg *VoiceRelayConfig) VoiceCapabilities {
	return VoiceCapabilities{Speed: cfg != nil && cfg.TTS.SpeedParam != nil}
}

func DescribeVoiceEngines(cfg *VoiceRelayConfig) VoiceEngines {
	if cfg == nil {
		return VoiceEngines{}
	}
	return VoiceEngines{
		STT: fmt.Sprintf("%s:%s", cfg.STT.Provider, cfg.STT.Model),
		TTS: cfg.TTS.Model,
	}
}

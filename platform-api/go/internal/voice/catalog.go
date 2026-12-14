package voice

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode"
)

const (
	voiceCatalogTTL     = 10 * time.Minute
	voicePreviewNameMax = 60
	voicePreviewMaxChar = 160
)

type VoiceCatalog interface {
	List(ctx context.Context) (TalkVoiceCatalog, error)
	Preview(ctx context.Context, voice, name string) ([]byte, error)
}

type VoiceCatalogError struct {
	Status  int
	Message string
}

func (e *VoiceCatalogError) Error() string {
	return e.Message
}

func PreviewText(name string) string {
	var sb strings.Builder
	for _, r := range name {
		if unicode.IsLetter(r) || unicode.IsNumber(r) || r == ' ' || r == '\'' || r == '.' || r == '-' {
			sb.WriteRune(r)
		}
	}
	clean := strings.TrimSpace(sb.String())
	if len(clean) > voicePreviewNameMax {
		clean = clean[:voicePreviewNameMax]
	}
	var out string
	if clean != "" {
		out = fmt.Sprintf("Hi, I'm %s. This is how I sound. Shall we get started?", clean)
	} else {
		out = "Hi! This is how I sound. Shall we get started?"
	}
	if len(out) > voicePreviewMaxChar {
		out = out[:voicePreviewMaxChar]
	}
	return out
}

func DiscoveryURL(ttsURL string) string {
	u, err := url.Parse(ttsURL)
	if err != nil || !strings.HasSuffix(u.Path, "/audio/speech") {
		return ""
	}
	u.Path = strings.TrimSuffix(u.Path, "/audio/speech") + "/audio/voices"
	u.RawQuery = "limit=100&type=preset"
	return u.String()
}

type RelayVoiceCatalog struct {
	Config     *VoiceRelayConfig
	HTTPClient *http.Client
	Now        func() time.Time
	mu         sync.Mutex
	cachedAt   time.Time
	cached     []TalkVoice
	hasCache   bool
}

func (c *RelayVoiceCatalog) List(ctx context.Context) (TalkVoiceCatalog, error) {
	if c == nil || c.Config == nil {
		return TalkVoiceCatalog{Configured: false, Voices: []TalkVoice{}}, nil
	}
	voices := c.discover(ctx)
	var def *TalkVoice
	for i := range voices {
		if voices[i].ID == c.Config.TTS.Voice {
			cp := voices[i]
			def = &cp
			break
		}
	}
	if def == nil {
		def = &TalkVoice{ID: c.Config.TTS.Voice, Name: c.Config.TTS.Voice}
	}
	if voices == nil {
		voices = []TalkVoice{}
	}
	return TalkVoiceCatalog{Configured: true, Default: def, Voices: voices}, nil
}

func (c *RelayVoiceCatalog) discover(ctx context.Context) []TalkVoice {
	if len(c.Config.TTS.Voices) > 0 {
		return c.Config.TTS.Voices
	}
	nowFn := c.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	c.mu.Lock()
	if c.hasCache && nowFn().Sub(c.cachedAt) < voiceCatalogTTL {
		out := c.cached
		c.mu.Unlock()
		return out
	}
	c.mu.Unlock()

	discURL := DiscoveryURL(c.Config.TTS.URL)
	if discURL == "" {
		return nil
	}
	client := c.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 8 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, discURL, nil)
	if err != nil {
		return nil
	}
	req.Header.Set("Authorization", "Bearer "+c.Config.TTS.APIKey)
	resp, err := client.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil
	}
	items, _ := parsed["items"].([]any)
	if items == nil {
		items, _ = parsed["data"].([]any)
	}
	if items == nil {
		items, _ = parsed["voices"].([]any)
	}
	var out []TalkVoice
	for _, rawItem := range items {
		m, ok := rawItem.(map[string]any)
		if !ok {
			continue
		}
		id, _ := m["slug"].(string)
		if id == "" {
			id, _ = m["id"].(string)
		}
		if id == "" || !IsTalkVoiceID(id) {
			continue
		}
		name, _ := m["name"].(string)
		name = strings.TrimSpace(name)
		if name == "" {
			name = id
		}
		v := TalkVoice{ID: id, Name: name}
		if g, _ := m["gender"].(string); g != "" {
			v.Gender = g
		}
		if langs, ok := m["languages"].([]any); ok && len(langs) > 0 {
			if l0, ok := langs[0].(string); ok {
				v.Language = l0
			}
		}
		out = append(out, v)
	}
	c.mu.Lock()
	c.cachedAt = nowFn()
	c.cached = out
	c.hasCache = true
	c.mu.Unlock()
	return out
}

func (c *RelayVoiceCatalog) Preview(ctx context.Context, voice, name string) ([]byte, error) {
	if c == nil || c.Config == nil {
		return nil, &VoiceCatalogError{Status: http.StatusServiceUnavailable, Message: "voice_not_configured"}
	}
	if !IsTalkVoiceID(voice) {
		return nil, &VoiceCatalogError{Status: http.StatusBadRequest, Message: "invalid_voice"}
	}
	var pcm bytes.Buffer
	err := SynthesizeSpeech(ctx, c.Config.TTS, TTSRequest{Text: PreviewText(name), Voice: voice}, c.HTTPClient, func(chunk []byte) error {
		pcm.Write(chunk)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return EncodeWAV(BytesToInt16(pcm.Bytes()), TTSOutputSampleRate, 1), nil
}

type OpenAIVoiceCatalog struct {
	APIKey     string
	HTTPClient *http.Client
	TTSURL     string
}

var openAIVoices = []TalkVoice{
	{ID: "marin", Name: "Marin"},
	{ID: "cedar", Name: "Cedar"},
}

func (c *OpenAIVoiceCatalog) List(_ context.Context) (TalkVoiceCatalog, error) {
	def := openAIVoices[0]
	return TalkVoiceCatalog{
		Configured: true,
		Default:    &def,
		Voices:     openAIVoices,
	}, nil
}

func (c *OpenAIVoiceCatalog) Preview(ctx context.Context, voice, name string) ([]byte, error) {
	if voice == "" {
		voice = "marin"
	}
	found := false
	for _, cand := range openAIVoices {
		if cand.ID == voice {
			found = true
			break
		}
	}
	if !found {
		return nil, &VoiceCatalogError{Status: http.StatusBadRequest, Message: "invalid_voice"}
	}
	ttsURL := c.TTSURL
	if ttsURL == "" {
		ttsURL = "https://api.openai.com/v1/audio/speech"
	}
	spd := "speed"
	cfg := VoiceTtsConfig{
		URL:           ttsURL,
		Model:         "gpt-4o-mini-tts",
		APIKey:        c.APIKey,
		Voice:         voice,
		VoiceParam:    "voice",
		SpeedParam:    &spd,
		Format:        "pcm",
		PCMSampleRate: TTSOutputSampleRate,
		PCMEncoding:   "s16le",
	}
	var pcm bytes.Buffer
	err := SynthesizeSpeech(ctx, cfg, TTSRequest{Text: PreviewText(name), Voice: voice}, c.HTTPClient, func(chunk []byte) error {
		pcm.Write(chunk)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return EncodeWAV(BytesToInt16(pcm.Bytes()), TTSOutputSampleRate, 1), nil
}

package voice

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/publicroutes"
)

func speechClient(spoken *[]string) *http.Client {
	return &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		input, _ := body["input"].(string)
		*spoken = append(*spoken, input)
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"audio/pcm"}},
			Body:       io.NopCloser(bytes.NewReader(Int16ToBytes([]int16{1, 2}))),
		}, nil
	})}
}

func TestSpeechInputLimitCountsCharactersAsTypeScript(t *testing.T) {
	cfg := VoiceTtsConfig{URL: "https://tts.example.com/v1/audio/speech", Model: "tts-1", APIKey: "k", Voice: "alloy", VoiceParam: "voice", Format: "pcm", PCMSampleRate: TTSOutputSampleRate, PCMEncoding: "s16le"}
	for _, tc := range []struct {
		name    string
		text    string
		refused bool
	}{
		{"700 CJK characters", strings.Repeat("あ", 700), false},
		{"2000 accented characters", strings.Repeat("é", 2000), false},
		{"1000 emoji are 2000 UTF-16 units", strings.Repeat("👍", 1000), false},
		{"2001 CJK characters", strings.Repeat("あ", 2001), true},
		{"2001 ASCII characters", strings.Repeat("a", 2001), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var spoken []string
			err := SynthesizeSpeech(context.Background(), cfg, TTSRequest{Text: tc.text}, speechClient(&spoken), func([]byte) error { return nil })
			var upstream *TTSUpstreamError
			refused := errors.As(err, &upstream) && upstream.Status == http.StatusRequestEntityTooLarge
			if refused != tc.refused || !refused && (err != nil || len(spoken) != 1) {
				t.Fatalf("SynthesizeSpeech refused=%v err=%v spoken=%d, want refused=%v", refused, err, len(spoken), tc.refused)
			}
		})
	}
}

func TestRelaySpeechRouteLimitCountsCharactersAsTypeScript(t *testing.T) {
	cfg := &VoiceRelayConfig{TTS: VoiceTtsConfig{URL: "https://tts.example.com/v1/audio/speech", Model: "tts-1", APIKey: "k", Voice: "alloy", VoiceParam: "voice", Format: "pcm", PCMSampleRate: TTSOutputSampleRate, PCMEncoding: "s16le"}}
	for _, tc := range []struct {
		name string
		text string
		code int
	}{
		{"700 CJK characters", strings.Repeat("あ", 700), http.StatusOK},
		{"2000 accented characters", strings.Repeat("é", 2000), http.StatusOK},
		{"2001 CJK characters", strings.Repeat("あ", 2001), http.StatusRequestEntityTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var spoken []string
			h := NewVoiceRelayRoutesHandler(VoiceRelayDeps{Config: cfg, HTTPClient: speechClient(&spoken)})
			body, _ := json.Marshal(map[string]string{"text": tc.text})
			req := httptest.NewRequest(http.MethodPost, "/tts", bytes.NewReader(body))
			req = req.WithContext(middleware.WithBoundTenant(req.Context(), middleware.BoundTenant{Kind: "gateway", GatewayID: "gw-1"}))
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.code {
				t.Fatalf("POST /tts = %d %s, want %d", rec.Code, rec.Body, tc.code)
			}
		})
	}
}

func TestPreviewTextCutsTheNameAtSixtyCharactersOnACodePoint(t *testing.T) {
	got := PreviewText("a" + strings.Repeat("é", 70))
	want := "Hi, I'm a" + strings.Repeat("é", 59) + ". This is how I sound. Shall we get started?"
	if got != want {
		t.Fatalf("PreviewText = %q, want %q", got, want)
	}
}

func TestPreviewRouteCutsTheNameAtSixtyCharacters(t *testing.T) {
	var spoken []string
	policy := publicroutes.NewFeaturePolicy(publicroutes.NewStaticFeatureFlagProvider([]publicroutes.FeatureFlagKey{flagVoiceTalk}), time.Second, nil)
	h := NewPublicVoiceHandler(VoiceRoutesDeps{
		Store:         newFakeVoiceTicketStore(),
		FeaturePolicy: policy,
		Catalog:       &OpenAIVoiceCatalog{APIKey: "k", HTTPClient: speechClient(&spoken)},
		APIPublicURL:  "https://api.example.com",
		VerifyToken: func(context.Context, string) (middleware.AuthUser, error) {
			return middleware.AuthUser{UID: "u1"}, nil
		},
	})
	body, _ := json.Marshal(map[string]string{"voice": "marin", "name": strings.Repeat("é", 70)})
	req := httptest.NewRequest(http.MethodPost, "/preview", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer u1-tok")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	want := "Hi, I'm " + strings.Repeat("é", 60) + ". This is how I sound. Shall we get started?"
	if rec.Code != http.StatusOK || len(spoken) != 1 || spoken[0] != want {
		t.Fatalf("POST /preview = %d, spoke %q, want %q", rec.Code, spoken, want)
	}
}

package voice

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"math"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/ws"
)

func testVoiceConfig() *VoiceRelayConfig {
	return &VoiceRelayConfig{
		STT: VoiceSttConfig{
			Provider:         "mistral-realtime",
			URL:              "wss://stt.example.com/realtime",
			Model:            "voxtral",
			APIKey:           "stt-key",
			StreamingDelayMs: 480,
		},
		TTS: VoiceTtsConfig{
			URL:           "https://tts.example.com/v1/audio/speech",
			Model:         "tts-1",
			APIKey:        "tts-key",
			Voice:         "en_paul_neutral",
			VoiceParam:    "voice_id",
			SpeedParam:    strPtr("speed"),
			Format:        "wav",
			PCMSampleRate: 24000,
			PCMEncoding:   "s16le",
		},
	}
}

func strPtr(s string) *string { return &s }

func TestVoiceRelayAuthCapsAndErrors(t *testing.T) {
	cfg := testVoiceConfig()
	withTenant := func(req *http.Request, gw string) *http.Request {
		if gw == "" {
			return req
		}
		return req.WithContext(middleware.WithBoundTenant(req.Context(), middleware.BoundTenant{Kind: "gateway", GatewayID: gw}))
	}

	unconfigured := NewVoiceRelayRoutesHandler(VoiceRelayDeps{Config: nil, NativeOpenAI: true})
	rec := httptest.NewRecorder()
	unconfigured.ServeHTTP(rec, withTenant(httptest.NewRequest(http.MethodGet, "/status?gatewayId=gw-mom", nil), "gw-mom"))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"configured":false`) || !strings.Contains(rec.Body.String(), `"nativeOpenAi":true`) {
		t.Fatalf("unconfigured status = %d %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	unconfigured.ServeHTTP(rec, withTenant(httptest.NewRequest(http.MethodPost, "/tts", strings.NewReader(`{"text":"x"}`)), "gw-mom"))
	if rec.Code != 503 {
		t.Fatalf("unconfigured tts = %d, want 503", rec.Code)
	}

	upstreamErr := NewVoiceRelayRoutesHandler(VoiceRelayDeps{
		Config: cfg,
		HTTPClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 500, Body: io.NopCloser(strings.NewReader("nope"))}, nil
		})},
	})
	for _, tc := range []struct {
		name, method, path, body, gw string
		want                         int
	}{
		{"unbound tts", http.MethodPost, "/tts", `{"text":"x"}`, "", 403},
		{"foreign gateway tts", http.MethodPost, "/tts", `{"gatewayId":"gw-other","text":"x"}`, "gw-mom", 403},
		{"blank text tts", http.MethodPost, "/tts", `{"text":"   "}`, "gw-mom", 400},
		{"upstream 500 tts", http.MethodPost, "/tts", `{"text":"hi"}`, "gw-mom", 502},
		{"status foreign gateway", http.MethodGet, "/status?gatewayId=gw-other", "", "gw-mom", 403},
		{"status own gateway", http.MethodGet, "/status?gatewayId=gw-mom", "", "gw-mom", 200},
	} {
		r := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		r = withTenant(r, tc.gw)
		w := httptest.NewRecorder()
		upstreamErr.ServeHTTP(w, r)
		if w.Code != tc.want {
			t.Fatalf("%s = %d %s, want %d", tc.name, w.Code, w.Body.String(), tc.want)
		}
	}

	unauthUpgrader := NewVoiceRelayUpgradeHandler(VoiceRelayUpgradeDeps{
		Config: cfg,
		Authorize: func(*http.Request) (VoiceUpgradeAuthResult, error) {
			return VoiceUpgradeAuthResult{OK: false, Status: 403}, nil
		},
	})
	w := httptest.NewRecorder()
	unauthUpgrader.ServeHTTP(w, httptest.NewRequest(http.MethodGet, VoiceRelaySTTPath, nil))
	if w.Code != 403 {
		t.Fatalf("unauthorized stt upgrade = %d, want 403", w.Code)
	}

	unconfiguredUpgrader := NewVoiceRelayUpgradeHandler(VoiceRelayUpgradeDeps{
		Config: nil,
		Authorize: func(*http.Request) (VoiceUpgradeAuthResult, error) {
			return VoiceUpgradeAuthResult{OK: true, GatewayID: "gw-mom"}, nil
		},
	})
	w = httptest.NewRecorder()
	unconfiguredUpgrader.ServeHTTP(w, httptest.NewRequest(http.MethodGet, VoiceRelaySTTPath, nil))
	if w.Code != 503 {
		t.Fatalf("unconfigured stt upgrade = %d, want 503", w.Code)
	}

	providerErrUpgrader := NewVoiceRelayUpgradeHandler(VoiceRelayUpgradeDeps{
		Config: cfg,
		Authorize: func(*http.Request) (VoiceUpgradeAuthResult, error) {
			return VoiceUpgradeAuthResult{OK: true, GatewayID: "gw-mom"}, nil
		},
		STTDeps: STTSessionDeps{
			WSDial: func(context.Context, string, http.Header) (*ws.Conn, error) {
				cRaw, sRaw := net.Pipe()
				srv := ws.NewConn(sRaw, true, 1<<20)
				go func() {
					defer srv.Close()
					_ = srv.WriteText([]byte(`{"type":"session.created"}`))
					_, _, _ = srv.ReadMessage()
					_ = srv.WriteText([]byte(`{"type":"error","error":{"message":"rate limited"}}`))
				}()
				return ws.NewConn(cRaw, false, 1<<20), nil
			},
		},
	})
	c := dialWSOverHandler(t, providerErrUpgrader, VoiceRelaySTTPath)
	defer c.Close()
	_, _, _ = c.ReadMessage()
	_, errMsg, err := c.ReadMessage()
	if err != nil || !strings.Contains(string(errMsg), `"rate limited"`) {
		t.Fatalf("expected forwarded error, got %q err=%v", errMsg, err)
	}

	capUpgrader := NewVoiceRelayUpgradeHandler(VoiceRelayUpgradeDeps{
		Config: cfg,
		Authorize: func(*http.Request) (VoiceUpgradeAuthResult, error) {
			return VoiceUpgradeAuthResult{OK: true, GatewayID: "gw-cap"}, nil
		},
		STTDeps: STTSessionDeps{
			WSDial: func(context.Context, string, http.Header) (*ws.Conn, error) {
				cRaw, sRaw := net.Pipe()
				srv := ws.NewConn(sRaw, true, 1<<20)
				go func() {
					defer srv.Close()
					_ = srv.WriteText([]byte(`{"type":"session.created"}`))
					for {
						if _, _, err := srv.ReadMessage(); err != nil {
							return
						}
					}
				}()
				return ws.NewConn(cRaw, false, 1<<20), nil
			},
		},
	})
	var conns []*ws.Conn
	for i := 0; i < MaxSTTSessionsPerGateway; i++ {
		conn := dialWSOverHandler(t, capUpgrader, VoiceRelaySTTPath)
		conns = append(conns, conn)
	}
	fifth := httptest.NewRecorder()
	capUpgrader.ServeHTTP(fifth, httptest.NewRequest(http.MethodGet, VoiceRelaySTTPath, nil))
	if fifth.Code != 429 {
		t.Fatalf("expected 429 past stt cap, got %d", fifth.Code)
	}
	for _, conn := range conns {
		_ = conn.Close()
	}
}

func TestTTSEdgeCases(t *testing.T) {
	cfg := testVoiceConfig().TTS
	speedOne := 1.0
	body := BuildTTSRequestBody(cfg, TTSRequest{Text: "hi", Speed: &speedOne})
	if _, hasSpeed := body["speed"]; hasSpeed {
		t.Fatal("speed=1 should be omitted")
	}
	noSpeedCfg := cfg
	noSpeedCfg.SpeedParam = nil
	speed11 := 1.1
	bodyNoSpeed := BuildTTSRequestBody(noSpeedCfg, TTSRequest{Text: "hi", Speed: &speed11})
	if _, hasSpeed := bodyNoSpeed["speed"]; hasSpeed {
		t.Fatal("speed must be omitted when SpeedParam is nil")
	}

	called := false
	nopClient := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		called = true
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(""))}, nil
	})}
	if err := SynthesizeSpeech(t.Context(), cfg, TTSRequest{Text: strings.Repeat("x", TTSMaxInputChars+1)}, nopClient, func([]byte) error { return nil }); err == nil || called {
		t.Fatalf("expected error without upstream call for overlong text (called=%v err=%v)", called, err)
	}
	if err := SynthesizeSpeech(t.Context(), cfg, TTSRequest{Text: "   "}, nopClient, func([]byte) error { return nil }); err != nil || called {
		t.Fatalf("expected no-op for blank text (called=%v err=%v)", called, err)
	}

	samples := make([]int16, 1200)
	for i := range samples {
		samples[i] = int16(i - 600)
	}
	wav := EncodeWAV(samples, 24000, 1)
	jsonBody, _ := json.Marshal(map[string]string{"audio_data": base64.StdEncoding.EncodeToString(wav)})
	jsonClient := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: 200,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(bytes.NewReader(jsonBody)),
		}, nil
	})}
	var jsonPCM bytes.Buffer
	if err := SynthesizeSpeech(t.Context(), cfg, TTSRequest{Text: "hi"}, jsonClient, func(b []byte) error {
		jsonPCM.Write(b)
		return nil
	}); err != nil || jsonPCM.Len() != len(samples)*2 {
		t.Fatalf("json audio_data = (%d, %v)", jsonPCM.Len(), err)
	}

	htmlClient := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: 200,
			Header:     http.Header{"Content-Type": {"text/html"}},
			Body:       io.NopCloser(strings.NewReader("<html>login</html>")),
		}, nil
	})}
	if err := SynthesizeSpeech(t.Context(), cfg, TTSRequest{Text: "hi"}, htmlClient, func([]byte) error { return nil }); err == nil {
		t.Fatal("expected error for unexpected text/html content-type")
	}

	pcm48kCfg := cfg
	pcm48kCfg.Format = "pcm"
	pcm48kCfg.PCMSampleRate = 48000
	pcm48kCfg.PCMEncoding = "f32le"
	floats := make([]byte, 4*4800)
	for i := 0; i < 4800; i++ {
		bits := math.Float32bits(float32(math.Sin(float64(i)/20.0) * 0.5))
		binary.LittleEndian.PutUint32(floats[i*4:], bits)
	}
	f32Client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: 200,
			Header:     http.Header{"Content-Type": {"audio/pcm"}},
			Body:       io.NopCloser(bytes.NewReader(floats)),
		}, nil
	})}
	var resampled bytes.Buffer
	if err := SynthesizeSpeech(t.Context(), pcm48kCfg, TTSRequest{Text: "hi"}, f32Client, func(b []byte) error {
		resampled.Write(b)
		return nil
	}); err != nil {
		t.Fatalf("48k f32le failed: %v", err)
	}
	n := resampled.Len() / 2
	if n < 2398 || n > 2400 {
		t.Fatalf("resampled sample count = %d, want ~2400", n)
	}
}

func TestSTTSessionSegmentsQueueAndBatch(t *testing.T) {
	if got := MistralRealtimeURL(testVoiceConfig().STT); got != "wss://stt.example.com/realtime?model=voxtral&target_streaming_delay_ms=480" {
		t.Fatalf("MistralRealtimeURL = %q", got)
	}

	var mu sync.Mutex
	var received []string
	var srvConn *ws.Conn
	releaseCh := make(chan struct{})
	doneCh := make(chan string, 1)
	readyCh := make(chan struct{}, 1)

	sess := NewSTTSession(testVoiceConfig().STT, STTEvents{
		OnReady: func() { readyCh <- struct{}{} },
		OnFinal: func(text string) { doneCh <- text },
	}, STTSessionDeps{
		WSDial: func(context.Context, string, http.Header) (*ws.Conn, error) {
			cRaw, sRaw := net.Pipe()
			srvConn = ws.NewConn(sRaw, true, 1<<20)
			go func() {
				defer srvConn.Close()
				<-releaseCh
				_ = srvConn.WriteText([]byte(`{"type":"session.created"}`))
				for {
					_, msg, err := srvConn.ReadMessage()
					if err != nil {
						return
					}
					mu.Lock()
					received = append(received, string(msg))
					mu.Unlock()
					if strings.Contains(string(msg), "input_audio.end") {
						_ = srvConn.WriteText([]byte(`{"type":"transcription.text.delta","text":"First sen"}`))
						_ = srvConn.WriteText([]byte(`{"type":"transcription.segment","text":"First sentence."}`))
						_ = srvConn.WriteText([]byte(`{"type":"transcription.text.delta","text":"Second"}`))
						_ = srvConn.WriteText([]byte(`{"type":"transcription.done","text":"ignored"}`))
						return
					}
				}
			}()
			return ws.NewConn(cRaw, false, 1<<20), nil
		},
	})

	sess.SendAudio([]byte{9, 9})
	sess.SendAudio([]byte{8, 8})
	close(releaseCh)
	select {
	case <-readyCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for OnReady")
	}
	sess.End()
	select {
	case got := <-doneCh:
		if got != "First sentence. Second" {
			t.Fatalf("final transcript = %q, want %q", got, "First sentence. Second")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for OnFinal")
	}
	mu.Lock()
	joined := strings.Join(received, "\n")
	mu.Unlock()
	if !strings.Contains(joined, `"session.update"`) || !strings.Contains(joined, `"input_audio.append"`) || !strings.Contains(joined, `"input_audio.flush"`) {
		t.Fatalf("missing queued messages: %s", joined)
	}

	batchCfg := VoiceSttConfig{
		Provider: "openai-compatible",
		URL:      "https://openrouter.ai/api/v1/audio/transcriptions",
		Model:    "mistralai/voxtral-mini-transcribe-2602",
		APIKey:   "or-key",
		Language: "en",
	}
	var batchCalled bool
	emptyFinal := make(chan string, 1)
	batchEmpty := NewSTTSession(batchCfg, STTEvents{
		OnFinal: func(text string) { emptyFinal <- text },
	}, STTSessionDeps{
		HTTPClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			batchCalled = true
			return &http.Response{StatusCode: 500, Body: io.NopCloser(strings.NewReader(""))}, nil
		})},
	})
	batchEmpty.End()
	if got := <-emptyFinal; got != "" || batchCalled {
		t.Fatalf("empty batch got (%q, called=%v)", got, batchCalled)
	}

	batchFinal := make(chan string, 1)
	batchOK := NewSTTSession(batchCfg, STTEvents{
		OnFinal: func(text string) { batchFinal <- text },
	}, STTSessionDeps{
		HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.Header.Get("Authorization") != "Bearer or-key" {
				t.Fatalf("missing batch auth header")
			}
			_, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
			if err != nil {
				t.Fatal(err)
			}
			mr := multipart.NewReader(r.Body, params["boundary"])
			var gotModel, gotLang string
			var wavPrefix string
			for {
				part, err := mr.NextPart()
				if err == io.EOF {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				b, _ := io.ReadAll(part)
				switch part.FormName() {
				case "model":
					gotModel = string(b)
				case "language":
					gotLang = string(b)
				case "file":
					wavPrefix = string(b[:4])
				}
			}
			if gotModel != batchCfg.Model || gotLang != "en" || wavPrefix != "RIFF" {
				t.Fatalf("unexpected multipart fields model=%q lang=%q wav=%q", gotModel, gotLang, wavPrefix)
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"text":"  Call my daughter.  "}`))}, nil
		})},
	})
	batchOK.SendAudio([]byte{0, 1, 0, 2})
	batchOK.End()
	if got := <-batchFinal; got != "Call my daughter." {
		t.Fatalf("batch transcript = %q", got)
	}

	errCh := make(chan error, 1)
	batchFail := NewSTTSession(batchCfg, STTEvents{
		OnError: func(err error) { errCh <- err },
	}, STTSessionDeps{
		HTTPClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 401, Body: io.NopCloser(strings.NewReader("bad key"))}, nil
		})},
	})
	batchFail.SendAudio([]byte{1, 1})
	batchFail.End()
	if err := <-errCh; err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("batch 401 err = %v", err)
	}
}

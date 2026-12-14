package voice

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/publicroutes"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/ws"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

type hijackConnRecorder struct {
	*httptest.ResponseRecorder
	conn     net.Conn
	br       *bufio.Reader
	hijacked bool
}

func (h *hijackConnRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	h.hijacked = true
	return h.conn, bufio.NewReadWriter(h.br, bufio.NewWriter(h.conn)), nil
}

func dialWSOverHandler(t *testing.T, handler http.Handler, path string) *ws.Conn {
	t.Helper()
	clientRaw, serverRaw := net.Pipe()
	t.Cleanup(func() {
		_ = clientRaw.Close()
		_ = serverRaw.Close()
	})
	go func() {
		br := bufio.NewReader(serverRaw)
		req, err := http.ReadRequest(br)
		if err != nil {
			_ = serverRaw.Close()
			return
		}
		rec := &hijackConnRecorder{
			ResponseRecorder: httptest.NewRecorder(),
			conn:             serverRaw,
			br:               br,
		}
		handler.ServeHTTP(rec, req)
		if !rec.hijacked {
			_ = rec.Result().Write(serverRaw)
			_ = serverRaw.Close()
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	c, err := ws.Dial(ctx, "ws://voice.local"+path, ws.DialOptions{
		Dial: func(context.Context, string, string) (net.Conn, error) {
			return clientRaw, nil
		},
	})
	if err != nil {
		t.Fatalf("ws dial failed: %v", err)
	}
	return c
}

func TestConfigAudioFormatAndTTS(t *testing.T) {
	if _, err := ParseVoiceRelayConfig(func(k string) string {
		if k == "VOICE_STT_PROVIDER" {
			return "mistral-realtime"
		}
		return ""
	}); err == nil {
		t.Fatalf("expected error on half-configured voice relay")
	}

	cfg, err := ParseVoiceRelayConfig(func(k string) string {
		m := map[string]string{
			"VOICE_STT_PROVIDER": "openai-compatible",
			"VOICE_STT_API_KEY":  "stt-key",
			"VOICE_TTS_URL":      "https://tts.example.com/v1/audio/speech",
			"VOICE_TTS_MODEL":    "tts-1",
			"VOICE_TTS_API_KEY":  "tts-key",
			"VOICE_TTS_VOICE":    "alloy",
			"VOICE_TTS_FORMAT":   "wav",
		}
		return m[k]
	})
	if err != nil || cfg == nil {
		t.Fatalf("ParseVoiceRelayConfig failed: %v", err)
	}

	samples := []int16{100, -100, 200, -200}
	wav := EncodeWAV(samples, 24000, 1)
	var gotPCM bytes.Buffer
	client := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"audio/wav"}},
				Body:       io.NopCloser(bytes.NewReader(wav)),
			}, nil
		}),
	}
	if err := SynthesizeSpeech(context.Background(), cfg.TTS, TTSRequest{Text: "hello"}, client, func(b []byte) error {
		gotPCM.Write(b)
		return nil
	}); err != nil {
		t.Fatalf("SynthesizeSpeech wav failed: %v", err)
	}
	if gotPCM.Len() != 8 {
		t.Fatalf("expected 8 PCM bytes, got %d", gotPCM.Len())
	}

	ssePayload := "event: speech.audio.delta\ndata: {\"type\":\"speech.audio.delta\",\"audio_data\":\"" + base64.StdEncoding.EncodeToString(wav) + "\"}\n\ndata: [DONE]\n\n"
	var sseOut bytes.Buffer
	sseClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(ssePayload)),
			}, nil
		}),
	}
	if err := SynthesizeSpeech(context.Background(), cfg.TTS, TTSRequest{Text: "hello sse"}, sseClient, func(b []byte) error {
		sseOut.Write(b)
		return nil
	}); err != nil {
		t.Fatalf("SynthesizeSpeech sse failed: %v", err)
	}
	if sseOut.Len() != 8 {
		t.Fatalf("expected 8 SSE PCM bytes, got %d", sseOut.Len())
	}
}

func TestRelaySTTAndOpenAILiveOverNetPipe(t *testing.T) {
	cfg := &VoiceRelayConfig{
		STT: VoiceSttConfig{
			Provider:         "mistral-realtime",
			URL:              "wss://stt.example.com/realtime",
			Model:            "voxtral",
			APIKey:           "k",
			StreamingDelayMs: 480,
		},
		TTS: VoiceTtsConfig{
			URL:           "https://tts.example.com/audio/speech",
			Model:         "tts-1",
			APIKey:        "k",
			Voice:         "alloy",
			VoiceParam:    "voice",
			Format:        "pcm",
			PCMSampleRate: 24000,
			PCMEncoding:   "s16le",
		},
	}

	sttUpgrader := NewVoiceRelayUpgradeHandler(VoiceRelayUpgradeDeps{
		Config: cfg,
		Authorize: func(r *http.Request) (VoiceUpgradeAuthResult, error) {
			return VoiceUpgradeAuthResult{OK: true, GatewayID: "gw-1"}, nil
		},
		STTDeps: STTSessionDeps{
			WSDial: func(ctx context.Context, rawURL string, hdr http.Header) (*ws.Conn, error) {
				cRaw, sRaw := net.Pipe()
				srv := ws.NewConn(sRaw, true, 1<<20)
				go func() {
					defer srv.Close()
					_ = srv.WriteText([]byte(`{"type":"session.created"}`))
					for {
						_, data, err := srv.ReadMessage()
						if err != nil {
							return
						}
						if strings.Contains(string(data), "input_audio.append") {
							_ = srv.WriteText([]byte(`{"type":"transcription.text.delta","text":"hi "}`))
						}
						if strings.Contains(string(data), "input_audio.end") {
							_ = srv.WriteText([]byte(`{"type":"transcription.done","text":"hi there"}`))
							return
						}
					}
				}()
				return ws.NewConn(cRaw, false, 1<<20), nil
			},
		},
	})

	clientWS := dialWSOverHandler(t, sttUpgrader, VoiceRelaySTTPath)
	defer clientWS.Close()

	_, readyMsg, err := clientWS.ReadMessage()
	if err != nil || !strings.Contains(string(readyMsg), `"ready"`) {
		t.Fatalf("expected ready message, got %q err=%v", readyMsg, err)
	}
	_ = clientWS.WriteBinary([]byte{1, 2, 3, 4})
	_, partialMsg, err := clientWS.ReadMessage()
	if err != nil || !strings.Contains(string(partialMsg), `"partial"`) {
		t.Fatalf("expected partial message, got %q err=%v", partialMsg, err)
	}
	_ = clientWS.WriteText([]byte(`{"type":"end"}`))
	_, finalMsg, err := clientWS.ReadMessage()
	if err != nil || !strings.Contains(string(finalMsg), `"final"`) {
		t.Fatalf("expected final message, got %q err=%v", finalMsg, err)
	}

	liveUpgrader := NewOpenAILiveUpgradeHandler(OpenAILiveDeps{
		APIKey: "openai-key",
		Authorize: func(r *http.Request) (VoiceUpgradeAuthResult, error) {
			return VoiceUpgradeAuthResult{OK: true, GatewayID: "gw-1"}, nil
		},
		WSDial: func(ctx context.Context, rawURL string, hdr http.Header) (*ws.Conn, error) {
			cRaw, sRaw := net.Pipe()
			srv := ws.NewConn(sRaw, true, 1<<20)
			go func() {
				defer srv.Close()
				_, startData, err := srv.ReadMessage()
				if err != nil {
					return
				}
				_ = srv.WriteText([]byte(`{"type":"session.started","echo":` + string(startData) + `}`))
			}()
			return ws.NewConn(cRaw, false, 1<<20), nil
		},
	})

	liveWS := dialWSOverHandler(t, liveUpgrader, OpenAILiveRelayPath+"?gatewayId=gw-1")
	defer liveWS.Close()
	_ = liveWS.WriteText([]byte(`{"type":"session.start","session":{"model":"gpt-live-1","delegation":{"type":"client"}}}`))
	_, echoMsg, err := liveWS.ReadMessage()
	if err != nil || !strings.Contains(string(echoMsg), `"session.started"`) {
		t.Fatalf("expected live session.started echo, got %q err=%v", echoMsg, err)
	}
}

type fakeVoiceTicketStore struct {
	mu      sync.Mutex
	tickets map[string]platformstate.GatewayTicket
}

func newFakeVoiceTicketStore() *fakeVoiceTicketStore {
	return &fakeVoiceTicketStore{tickets: map[string]platformstate.GatewayTicket{}}
}

func (f *fakeVoiceTicketStore) CreateGatewayTicket(_ context.Context, t platformstate.GatewayTicket) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tickets[t.TicketID] = t
	return nil
}

func (f *fakeVoiceTicketStore) GetGatewayTicket(_ context.Context, id string) (*platformstate.GatewayTicket, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	t, ok := f.tickets[id]
	if !ok {
		return nil, nil
	}
	cp := t
	data, _ := json.Marshal(t.Grant)
	cp.Grant = nil
	if err := json.Unmarshal(data, &cp.Grant); err != nil {
		return nil, err
	}
	return &cp, nil
}

func (f *fakeVoiceTicketStore) UpdateGrant(_ context.Context, id string, change func(*platformstate.GatewayTicket) error) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	t, ok := f.tickets[id]
	if !ok {
		return errors.New("not found")
	}
	if err := change(&t); err != nil {
		return err
	}
	f.tickets[id] = t
	return nil
}

func TestPublicVoiceAndConversationRoutes(t *testing.T) {
	store := newFakeVoiceTicketStore()
	policy := publicroutes.NewFeaturePolicy(publicroutes.NewStaticFeatureFlagProvider([]publicroutes.FeatureFlagKey{flagVoiceTalk}), time.Second, nil)
	cat := &OpenAIVoiceCatalog{
		APIKey: "k",
		HTTPClient: &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"audio/pcm"}},
					Body:       io.NopCloser(bytes.NewReader(Int16ToBytes([]int16{10, 20, 30, 40}))),
				}, nil
			}),
		},
	}

	pubH := NewPublicVoiceHandler(VoiceRoutesDeps{
		Store:         store,
		FeaturePolicy: policy,
		Catalog:       cat,
		APIPublicURL:  "https://api.example.com",
		VerifyToken: func(_ context.Context, tok string) (middleware.AuthUser, error) {
			if tok != "u1-tok" {
				return middleware.AuthUser{}, errors.New("bad")
			}
			return middleware.AuthUser{UID: "u1"}, nil
		},
		ResolveConversation: func(_ context.Context, uid, chID, rootID string) (*VoiceChannelScope, error) {
			return &VoiceChannelScope{
				GatewayID:        "gw-1",
				WorkspaceSlug:    "alice",
				OwnerUID:         uid,
				ChannelID:        chID,
				ThreadRootPostID: "root1234567890123456789012",
				SessionKey:       "agent:octogee-alice-coach:mattermost:channel:" + chID,
			}, nil
		},
	})

	chID := "chan1234567890123456789012"
	tReq := httptest.NewRequest(http.MethodPost, "/ticket", strings.NewReader(`{"channelId":"`+chID+`"}`))
	tReq.Header.Set("Authorization", "Bearer u1-tok")
	tRec := httptest.NewRecorder()
	pubH.ServeHTTP(tRec, tReq)
	if tRec.Code != http.StatusOK || !strings.Contains(tRec.Body.String(), `"wsTicket"`) {
		t.Fatalf("POST /ticket failed: %d %s", tRec.Code, tRec.Body.String())
	}

	var minted struct{ WsTicket string }
	if err := json.Unmarshal(tRec.Body.Bytes(), &minted); err != nil {
		t.Fatal(err)
	}
	issued, err := store.GetGatewayTicket(t.Context(), minted.WsTicket)
	if err != nil || issued == nil || issued.Grant["purpose"] != "voice-ws" || issued.Grant["payload"].(map[string]any)["channelId"] != chID {
		t.Fatal("voice ticket contract")
	}
	pReq := httptest.NewRequest(http.MethodPost, "/preview", strings.NewReader(`{"voice":"marin","name":"Octo"}`))
	pReq.Header.Set("Authorization", "Bearer u1-tok")
	pRec := httptest.NewRecorder()
	pubH.ServeHTTP(pRec, pReq)
	if pRec.Code != http.StatusOK || pRec.Header().Get("Content-Type") != "audio/wav" {
		t.Fatalf("POST /preview failed: %d %s", pRec.Code, pRec.Header().Get("Content-Type"))
	}

	grantSecret := strings.Repeat("a", 43)
	sum := sha256.Sum256([]byte(grantSecret))
	_ = store.CreateGatewayTicket(context.Background(), platformstate.GatewayTicket{
		TicketID:  hex.EncodeToString(sum[:]),
		UID:       "u1",
		GatewayID: "gw-1",
		ExpiresAt: time.Now().Add(10 * time.Minute).UnixMilli(),
		Grant: map[string]any{
			"purpose": "voice.turn.post", "workspaceSlug": "alice", "ownerUid": "u1", "agentId": "octogee-alice-coach", "sessionKey": "agent:octogee-alice-coach:mattermost:channel:" + chID, "turns": fields{}, "createdAt": time.Now().UnixMilli(),
			"channelId":        chID,
			"threadRootPostId": "root1234567890123456789012",
		},
	})

	calls := 0
	caller, agent := strings.Repeat("u", 26), strings.Repeat("a", 26)
	convH := NewVoiceConversationHandler(VoiceConversationDeps{
		Store: store,
		ResolveConversation: func(ctx context.Context, uid, cid, rid string) (*VoiceChannelScope, error) {
			return &VoiceChannelScope{UID: uid, CallerMMUserID: caller, AgentID: "octogee-alice-coach", AgentMMUserID: agent, GatewayID: "gw-1", WorkspaceSlug: "alice", OwnerUID: uid, ChannelID: cid, ThreadRootPostID: rid, SessionKey: "agent:octogee-alice-coach:mattermost:channel:" + cid,
				Post: func(ctx context.Context, asAgent bool, msg string, props fields) (fields, error) {
					calls++
					author := caller
					if asAgent {
						author = agent
						if strings.Contains(msg, "@") || !strings.Contains(msg, "＠test") {
							t.Fatal(msg)
						}
					} else if msg != "🎙 hello world" {
						t.Fatal(msg)
					}
					return fields{"id": "post1234567890123456789012", "channel_id": cid, "root_id": rid, "user_id": author}, nil
				}}, nil
		},
	})
	withGateway := func(req *http.Request) *http.Request {
		return req.WithContext(middleware.WithBoundTenant(req.Context(), middleware.BoundTenant{Kind: "gateway", GatewayID: "gw-1"}))
	}

	bindReq := withGateway(httptest.NewRequest(http.MethodPost, "/bind", strings.NewReader(`{"voiceGrant":"`+grantSecret+`","sessionId":"sess-1"}`)))
	bindRec := httptest.NewRecorder()
	convH.ServeHTTP(bindRec, bindReq)
	if bindRec.Code != http.StatusOK {
		t.Fatalf("POST /bind failed: %d %s", bindRec.Code, bindRec.Body.String())
	}

	turnReq := withGateway(httptest.NewRequest(http.MethodPost, "/turn", strings.NewReader(`{"voiceGrant":"`+grantSecret+`","sessionId":"sess-1","turnId":"t1","text":"hello world"}`)))
	turnRec := httptest.NewRecorder()
	convH.ServeHTTP(turnRec, turnReq)
	if turnRec.Code != http.StatusOK || !strings.Contains(turnRec.Body.String(), `"postId":"post1234567890123456789012"`) {
		t.Fatalf("POST /turn failed: %d %s", turnRec.Code, turnRec.Body.String())
	}

	var postOut map[string]any
	_ = json.Unmarshal(turnRec.Body.Bytes(), &postOut)
	if postOut["channelId"] != chID || postOut["userId"] != caller || !strings.Contains(bindRec.Body.String(), caller) {
		t.Fatalf("unexpected postOut: %v", postOut)
	}
	for _, tc := range []struct {
		path, extra string
		code        int
	}{
		{"bind", `"sessionId":"sess-2"`, 403},
		{"turn", `"sessionId":"sess-1","turnId":"t1","text":"hello world"`, 200},
		{"turn", `"sessionId":"sess-1","turnId":"t1","text":"mismatch"`, 409},
		{"archive", `"sessionId":"sess-1","entries":[],"truncated":false`, 400},
		{"archive", `"sessionId":"sess-1","entries":[{"transcriptId":"tr1","role":"user","text":"@test"}],"truncated":false`, 200},
		{"archive", `"sessionId":"sess-1","entries":[{"transcriptId":"tr1","role":"user","text":"@test"}],"truncated":false`, 200},
		{"end", `"sessionId":"sess-2"`, 403},
		{"end", `"sessionId":"sess-1"`, 200},
		{"bind", `"sessionId":"sess-1"`, 403},
	} {
		rec := httptest.NewRecorder()
		convH.ServeHTTP(rec, withGateway(httptest.NewRequest(http.MethodPost, "/"+tc.path, strings.NewReader(`{"voiceGrant":"`+grantSecret+`",`+tc.extra+`}`))))
		if rec.Code != tc.code {
			t.Fatalf("%s: %d %s", tc.path, rec.Code, rec.Body)
		}
	}
	if calls != 2 {
		t.Fatalf("got %d posts", calls)
	}
}

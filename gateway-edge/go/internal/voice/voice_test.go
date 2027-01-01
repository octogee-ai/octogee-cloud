package voice

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/ws"
)

func synthPCM16Sine(freqHz, amp float64, samples int) []byte {
	buf := make([]byte, samples*2)
	for i := 0; i < samples; i++ {
		val := amp * math.Sin(2.0*math.Pi*freqHz*float64(i)/float64(VADSampleRate))
		s := int16(val * 32767.0)
		binary.LittleEndian.PutUint16(buf[i*2:i*2+2], uint16(s))
	}
	return buf
}

func TestSpectralVADAndEndpointer(t *testing.T) {
	vad := NewSpectralVad()
	var framer VadFramer

	silence := make([]byte, VADFrameSamples*2*2)
	for _, fr := range framer.Push(silence) {
		p := vad.Process(fr)
		if p >= 0.3 {
			t.Fatalf("expected low probability on silence, got %f", p)
		}
	}

	speech := synthPCM16Sine(600, 0.35, VADFrameSamples*3)
	for _, fr := range framer.Push(speech) {
		p := vad.Process(fr)
		if p < 0.5 {
			t.Fatalf("expected speech probability >= 0.5, got %f", p)
		}
	}

	ep := NewEndpointer(EndpointerProfiles["normal"])
	if ev := ep.Push(0.8, 0); ev != nil {
		t.Fatal("expected no start on first frame")
	}
	if ev := ep.Push(0.8, 32); ev == nil || ev.Type != "speech.start" {
		t.Fatalf("expected speech.start on second frame, got %+v", ev)
	}
	if ev := ep.Push(0.9, 400); ev != nil {
		t.Fatalf("expected no end yet, got %+v", ev)
	}
	if ev := ep.Push(0.1, 1100); ev == nil || ev.Type != "speech.end" || ev.Reason != "silence" {
		t.Fatalf("expected speech.end by silence, got %+v", ev)
	}
}

func TestSpeechTextAndSentenceChunker(t *testing.T) {
	in := "# Hello\nCheck [docs](https://example.com) and `code` with https://example.com/a\n```ts\nconst x = 1;\n```\n- First item\n"
	got := PrepareSpeechText(in)
	if !strings.Contains(got, "Hello.") || !strings.Contains(got, "(code omitted)") || !strings.Contains(got, "a link.") || !strings.Contains(got, "First item.") {
		t.Fatalf("unexpected prepared speech text: %q", got)
	}

	sents := SplitSentences("Dr. Smith weighed 3.5 kg. Next sentence! Done?")
	if len(sents) != 3 {
		t.Fatalf("expected 3 sentences, got %+v", sents)
	}

	var chunker SentenceChunker
	c1 := chunker.Push("Sure. Here is a full sentence that explains it. ")
	if len(c1) != 1 || !strings.HasPrefix(c1[0], "Sure. Here is a full sentence") {
		t.Fatalf("expected merged short first sentence, got %+v", c1)
	}
}

func TestVoiceEventRelayAndMigrationRegistry(t *testing.T) {
	relay, err := NewVoiceEventRelay("gw-secret", 30*time.Second, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var got []BrainEvent
	unsub := relay.Source("octogee-alice-coach").Subscribe(func(ev BrainEvent) {
		got = append(got, ev)
	})
	defer unsub()

	req := httptest.NewRequest(http.MethodPost, VoiceEventRelayPath, strings.NewReader(`{"schemaVersion":1,"agentId":"octogee-alice-coach","event":{"kind":"inbound","messageId":"m1","sessionKey":"sk-1","ts":1}}`))
	req.RemoteAddr = "127.0.0.1:4321"
	req.Header.Set("Authorization", "Bearer gw-secret")
	rec := httptest.NewRecorder()
	relay.ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted || len(got) != 1 || !relay.Readiness("octogee-alice-coach") {
		t.Fatalf("unexpected relay response %d got=%d ready=%v", rec.Code, len(got), relay.Readiness("octogee-alice-coach"))
	}

	reqBad := httptest.NewRequest(http.MethodPost, VoiceEventRelayPath, strings.NewReader(`{}`))
	reqBad.RemoteAddr = "10.0.0.5:4321"
	reqBad.Header.Set("Authorization", "Bearer gw-secret")
	recBad := httptest.NewRecorder()
	relay.ServeHTTP(recBad, reqBad)
	if recBad.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 non-loopback, got %d", recBad.Code)
	}

	reg := NewVoiceMigrationRegistry(50*time.Millisecond, nil)
	ended := make(chan struct{}, 1)
	rel := reg.Begin("alice", func() {
		select {
		case ended <- struct{}{}:
		default:
		}
	})
	if rel == nil {
		t.Fatal("expected begin allowed")
	}
	migH, _ := NewVoiceMigrationHandler("gw-secret", reg)
	mReq := httptest.NewRequest(http.MethodPost, VoiceMigrationPath, strings.NewReader(`{"slug":"alice","operationId":"op-1","phase":"hold"}`))
	mReq.RemoteAddr = "127.0.0.1:1234"
	mReq.Header.Set("Authorization", "Bearer gw-secret")
	mRec := httptest.NewRecorder()
	migH.ServeHTTP(mRec, mReq)
	if mRec.Code != http.StatusOK || !strings.Contains(mRec.Body.String(), `"activeCalls":1`) {
		t.Fatalf("unexpected hold %d %s", mRec.Code, mRec.Body.String())
	}
	if reg.Begin("alice", func() {}) != nil {
		t.Fatal("expected hold to block new calls")
	}
	select {
	case <-ended:
	case <-time.After(time.Second):
		t.Fatal("expected active call drained after grace")
	}
	rel()
	if _, err := reg.Resume("alice", "op-1"); err != nil {
		t.Fatal(err)
	}
	rel2 := reg.Begin("alice", func() {})
	if rel2 == nil {
		t.Fatal("expected resume to allow calls again")
	}
	rel2()
}

type mockSTT struct {
	events SttStreamEvents
}

func (m *mockSTT) SendAudio([]byte) {}
func (m *mockSTT) End() {
	if m.events.OnFinal != nil {
		m.events.OnFinal("hello octo")
	}
}
func (m *mockSTT) Abort() {}

type mockRelay struct{}

func (m *mockRelay) OpenSTT(events SttStreamEvents) SttStream {
	return &mockSTT{events: events}
}
func (m *mockRelay) TTS(ctx context.Context, req TTSRequest, onChunk func([]byte) error) error {
	return onChunk([]byte{1, 2, 3, 4})
}

type mockPostClient struct {
	relay *VoiceEventRelay
}

func (p *mockPostClient) CreatePost(ctx context.Context, channelID, text, turnID string) (string, error) {
	go func() {
		p.relay.Publish("octogee-alice-coach", BrainEvent{
			Kind:       "inbound",
			MessageID:  "post-1",
			SessionKey: "sk-1",
			TS:         1,
		})
		p.relay.Publish("octogee-alice-coach", BrainEvent{
			Kind:       "agent",
			RunID:      "run-1",
			Stream:     "lifecycle",
			SessionKey: "sk-1",
			TS:         2,
			Data:       map[string]any{"phase": "start"},
		})
		p.relay.Publish("octogee-alice-coach", BrainEvent{
			Kind:       "agent",
			RunID:      "run-1",
			Stream:     "assistant",
			SessionKey: "sk-1",
			TS:         3,
			Data:       map[string]any{"delta": "Hi there! How can I help today? "},
		})
		p.relay.Publish("octogee-alice-coach", BrainEvent{
			Kind:       "agent",
			RunID:      "run-1",
			Stream:     "lifecycle",
			SessionKey: "sk-1",
			TS:         4,
			Data:       map[string]any{"phase": "end"},
		})
	}()
	return "post-1", nil
}

type mockVoiceBroker struct {
	chID     string
	threadID string
	ended    chan struct{}
}

func (b *mockVoiceBroker) ResolveConversation(context.Context, string, string, string, string, string) (*VoiceConversation, error) {
	return &VoiceConversation{
		UID:              "uid-1",
		GatewayID:        "gw-alice",
		WorkspaceSlug:    "alice",
		ChannelID:        b.chID,
		ThreadRootPostID: b.threadID,
		AgentID:          "octogee-alice-coach",
		SessionKey:       "sk-1",
		CallerMMUserID:   b.chID,
		NativeInterrupt:  false,
	}, nil
}
func (b *mockVoiceBroker) BindGrant(_ context.Context, _ string, sessionID string) (*VoiceGrantBinding, error) {
	return &VoiceGrantBinding{
		VoiceConversation: VoiceConversation{
			UID:              "uid-1",
			GatewayID:        "gw-alice",
			WorkspaceSlug:    "alice",
			ChannelID:        b.chID,
			ThreadRootPostID: b.threadID,
			AgentID:          "octogee-alice-coach",
			SessionKey:       "sk-1",
			CallerMMUserID:   b.chID,
		},
		SessionID: sessionID,
		ExpiresAt: time.Now().Add(30 * time.Second).UnixMilli(),
	}, nil
}
func (b *mockVoiceBroker) EndGrant(context.Context, string, string) error {
	select {
	case b.ended <- struct{}{}:
	default:
	}
	return nil
}
func (b *mockVoiceBroker) PostTurn(_ context.Context, _, _, _, _ string) (*VoiceTurnPost, error) {
	return &VoiceTurnPost{
		PostID:           "post-1",
		ChannelID:        b.chID,
		ThreadRootPostID: b.threadID,
		UserID:           b.chID,
	}, nil
}
func (b *mockVoiceBroker) ArchiveCall(context.Context, string, string, []VoiceArchiveEntry, bool) (*VoiceArchivePost, error) {
	return nil, nil
}

func TestVoiceWSRouteEndToEndOverPipeListener(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		chID := "abcdefghijklmnopqrstuvwxyz"
		threadID := "zyxwvutsrqponmlkjihgfedcba"
		relay, _ := NewVoiceEventRelay("gw-secret", 30*time.Second, nil, nil)
		broker := &mockVoiceBroker{chID: chID, threadID: threadID, ended: make(chan struct{}, 2)}

		var sessEventsMu sync.Mutex
		var events []string
		var audioBytes int
		sess := NewTalkSession(TalkSessionDeps{
			Send: func(ev map[string]any) {
				sessEventsMu.Lock()
				if typ, ok := ev["type"].(string); ok {
					events = append(events, typ)
				}
				sessEventsMu.Unlock()
			},
			SendAudio: func(pcm []byte) {
				sessEventsMu.Lock()
				audioBytes += len(pcm)
				sessEventsMu.Unlock()
			},
			Relay: &mockRelay{},
			CreateBrain: func() *MattermostBrain {
				return NewMattermostBrain(MattermostBrainOptions{
					Posts:              &mockPostClient{relay: relay},
					Events:             relay.Source("octogee-alice-coach"),
					ExpectedSessionKey: "sk-1",
				})
			},
			Engines:      VoiceEngines{STT: "mock", TTS: "mock"},
			Capabilities: defaultTalkCapabilities(),
		})
		defer sess.Close()

		_ = sess.HandleText(`{"type":"session.start","protocol":1,"mode":"converse","channelId":"` + chID + `","threadRootPostId":"` + threadID + `"}`)
		_ = sess.HandleText(`{"type":"listen.start"}`)
		sess.HandleAudio(synthPCM16Sine(600, 0.35, VADFrameSamples*25))
		time.Sleep(100 * time.Millisecond)
		_ = sess.HandleText(`{"type":"turn.commit"}`)

		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			sessEventsMu.Lock()
			gotEnd := false
			for _, e := range events {
				if e == "audio.end" {
					gotEnd = true
				}
			}
			ab := audioBytes
			sessEventsMu.Unlock()
			if gotEnd && ab == 4 {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		sessEventsMu.Lock()
		if audioBytes != 4 {
			t.Fatalf("expected 4 TTS bytes, got %d (events=%v)", audioBytes, events)
		}
		sessEventsMu.Unlock()

		wsRouter := ws.NewUpgradeRouter()
		ticketUUID := "11111111-2222-3333-4444-555555555555"
		RegisterVoiceWSRoute(wsRouter, VoiceRouteConfig{
			AllowOrigin: func(string, bool) bool { return true },
			RedeemTicket: func(ctx context.Context, ticket string) (*RedeemedVoiceTicket, int, error) {
				if ticket != ticketUUID {
					return nil, http.StatusUnauthorized, nil
				}
				return &RedeemedVoiceTicket{
					UID:                 "uid-1",
					GatewayID:           "gw-alice",
					ExpectedAgentID:     "octogee-alice-coach",
					OwnerUID:            "uid-1",
					WorkspaceSlug:       "alice",
					ChannelID:           chID,
					ThreadRootPostID:    threadID,
					SessionKey:          "sk-1",
					VoiceGrant:          strings.Repeat("a", 43),
					VoiceGrantExpiresAt: time.Now().Add(time.Minute).UnixMilli(),
				}, http.StatusOK, nil
			},
			EventSourceFor: func(agentID string) AgentEventSource { return relay.Source(agentID) },
			IsAgentReady:   func(string) bool { return true },
			ReadRelayStatus: func(context.Context, string) (*RelayStatus, error) {
				return &RelayStatus{Configured: true, Engines: &VoiceEngines{STT: "m", TTS: "m"}}, nil
			},
			CreateRelayClient: func(string) VoiceRelayClient { return &mockRelay{} },
			BrokerClient:      broker,
		})

		ln := ws.NewPipeListener()
		defer ln.Close()
		srv := &http.Server{
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !wsRouter.Dispatch(w, r) {
					http.NotFound(w, r)
				}
			}),
		}
		go func() { _ = srv.Serve(ln) }()
		defer srv.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		conn, _, err := ws.Dial(ctx, "ws://edge/api/voice/ws/"+ticketUUID, ws.DialOptions{DialContext: ln.DialContext})
		if err != nil {
			t.Fatal(err)
		}
		if err := conn.WriteText(`{"type":"session.start","protocol":1,"mode":"converse","channelId":"` + chID + `","threadRootPostId":"` + threadID + `"}`); err != nil {
			t.Fatal(err)
		}
		_, msg, err := conn.ReadMessage()
		if err != nil {
			t.Fatal(err)
		}
		var ready map[string]any
		_ = json.Unmarshal(msg, &ready)
		if ready["type"] != "session.ready" {
			t.Fatalf("expected session.ready, got %s", string(msg))
		}
		_, stMsg, err := conn.ReadMessage()
		if err != nil {
			t.Fatal(err)
		}
		var stEv map[string]any
		_ = json.Unmarshal(stMsg, &stEv)
		if stEv["type"] != "state" || stEv["state"] != "idle" {
			t.Fatalf("expected state idle, got %s", string(stMsg))
		}
		_ = conn.WriteText(`{"type":"session.end"}`)
		_ = conn.Close()

		select {
		case <-broker.ended:
		case <-time.After(2 * time.Second):
			t.Fatal("expected voice grant revoked on close")
		}
	})
}

func TestSpectralVadEdgeCases(t *testing.T) {
	vad := NewSpectralVad()
	if got := vad.Process(make([]float32, 100)); got != 0 {
		t.Fatalf("wrong frame length scored %f, want 0", got)
	}

	var f VadFramer
	quietHiss := synthPCM16Sine(7500, 0.004, VADFrameSamples)
	quietFrames := f.Push(quietHiss)
	if len(quietFrames) != 1 {
		t.Fatalf("expected 1 quiet frame, got %d", len(quietFrames))
	}
	if p := vad.Process(quietFrames[0]); p >= 0.2 {
		t.Fatalf("expected quiet high-frequency hiss < 0.2, got %f", p)
	}

	loudHiss := synthPCM16Sine(7500, 0.05, VADFrameSamples)
	loudHissFrames := f.Push(loudHiss)
	loudSpeech := synthPCM16Sine(600, 0.05, VADFrameSamples)
	loudSpeechFrames := f.Push(loudSpeech)
	if len(loudHissFrames) != 1 || len(loudSpeechFrames) != 1 {
		t.Fatalf("expected 1 frame each, got %d and %d", len(loudHissFrames), len(loudSpeechFrames))
	}
	hissProb := vad.Process(loudHissFrames[0])
	speechProb := vad.Process(loudSpeechFrames[0])
	if speechProb <= hissProb {
		t.Fatalf("expected 600Hz speech (%f) > 7500Hz hiss (%f) at equal amplitude", speechProb, hissProb)
	}

	vad.Reset()
	speech := synthPCM16Sine(600, 0.35, VADFrameSamples)
	sFrames := f.Push(speech)
	if len(sFrames) != 1 {
		t.Fatalf("expected 1 speech frame, got %d", len(sFrames))
	}
	if p := vad.Process(sFrames[0]); p < 0.5 {
		t.Fatalf("expected speech probability >= 0.5 after Reset, got %f", p)
	}
}

func TestEndpointerBehavior(t *testing.T) {
	const frameMs = 32
	runProbs := func(ep *Endpointer, probs []float64) []EndpointerEvent {
		var out []EndpointerEvent
		for i, p := range probs {
			if ev := ep.Push(p, int64(i*frameMs)); ev != nil {
				out = append(out, *ev)
			}
		}
		return out
	}
	fill := func(n int, v float64) []float64 {
		s := make([]float64, n)
		for i := range s {
			s[i] = v
		}
		return s
	}
	concat := func(parts ...[]float64) []float64 {
		var out []float64
		for _, p := range parts {
			out = append(out, p...)
		}
		return out
	}
	eventTypes := func(evs []EndpointerEvent) string {
		var ts []string
		for _, e := range evs {
			ts = append(ts, e.Type)
		}
		return strings.Join(ts, ",")
	}

	spurious := runProbs(NewEndpointer(EndpointerProfiles["normal"]), concat(fill(2, 0.05), []float64{0.9}, fill(30, 0.05)))
	if len(spurious) != 0 {
		t.Fatalf("single spurious frame emitted %+v", spurious)
	}

	blip := runProbs(NewEndpointer(EndpointerProfiles["normal"]), concat(fill(3, 0.9), fill(30, 0.05)))
	if eventTypes(blip) != "speech.start,speech.discard" {
		t.Fatalf("short blip events = %q", eventTypes(blip))
	}

	paused := runProbs(NewEndpointer(EndpointerProfiles["normal"]), concat(fill(10, 0.9), fill(10, 0.05), fill(10, 0.9), fill(30, 0.05)))
	if eventTypes(paused) != "speech.start,speech.end" {
		t.Fatalf("short pause events = %q", eventTypes(paused))
	}

	waitProbs := concat(fill(10, 0.9), fill(25, 0.05))
	if got := eventTypes(runProbs(NewEndpointer(EndpointerProfiles["normal"]), waitProbs)); got != "speech.start,speech.end" {
		t.Fatalf("normal profile events = %q", got)
	}
	if got := eventTypes(runProbs(NewEndpointer(EndpointerProfiles["patient"]), waitProbs)); got != "speech.start" {
		t.Fatalf("patient profile events = %q", got)
	}

	maxProf := EndpointerProfiles["normal"]
	maxProf.MaxSpeechMs = 1000
	mono := runProbs(NewEndpointer(maxProf), fill(60, 0.9))
	if eventTypes(mono) != "speech.start,speech.end,speech.start" || mono[1].Reason != "max" {
		t.Fatalf("monologue max duration events = %+v", mono)
	}

	ep := NewEndpointer(EndpointerProfiles["normal"])
	if ev := ep.ForceEnd(10); ev != nil {
		t.Fatalf("ForceEnd while idle returned %+v", ev)
	}
	runProbs(ep, fill(5, 0.9))
	if ev := ep.ForceEnd(1000); ev == nil || ev.Type != "speech.end" || ev.SpeechMs != 3*frameMs || ep.IsSpeaking() {
		t.Fatalf("ForceEnd while speaking = %+v speaking=%v", ev, ep.IsSpeaking())
	}
}

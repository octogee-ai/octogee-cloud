package voice

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/openclawrpc"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/ws"
)

const nativePortKey = "agent:octogee-alice-coach:mattermost:group:abcdefghijklmnopqrstuvwxyz"

type nativePort struct {
	mu          sync.Mutex
	sent        []map[string]any
	audio       int
	methods     []string
	reauthorize error
	session     *NativeTalkSession
	upstream    *ws.Conn
}

func (h *nativePort) called(method string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, m := range h.methods {
		if m == method {
			return true
		}
	}
	return false
}

func (h *nativePort) wait(t *testing.T, match func(map[string]any) bool) map[string]any {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		h.mu.Lock()
		for _, ev := range h.sent {
			if match(ev) {
				h.mu.Unlock()
				return ev
			}
		}
		h.mu.Unlock()
		time.Sleep(5 * time.Millisecond)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	t.Fatalf("event not sent; got %v", h.sent)
	return nil
}

func (h *nativePort) event(body string) {
	_ = h.upstream.WriteText(`{"type":"event","event":"talk.event","payload":{"relaySessionId":"relay-1",` + body + `}}`)
}

func startNativePort(t *testing.T, provider string, script func(h *nativePort, conn *ws.Conn, id, method string) bool) *nativePort {
	t.Helper()
	h := &nativePort{}
	upstream := make(chan *ws.Conn, 1)
	ln := ws.NewPipeListener()
	t.Cleanup(func() { _ = ln.Close() })
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := ws.Accept(w, r, ws.AcceptOptions{})
		if err != nil {
			return
		}
		upstream <- conn
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var req struct {
				ID     string `json:"id"`
				Method string `json:"method"`
			}
			if json.Unmarshal(data, &req) != nil {
				continue
			}
			h.mu.Lock()
			h.methods = append(h.methods, req.Method)
			h.mu.Unlock()
			if script != nil && script(h, conn, req.ID, req.Method) {
				continue
			}
			if req.Method == "talk.session.create" {
				createdOK(conn, req.ID)
				continue
			}
			_ = conn.WriteText(`{"type":"res","id":"` + req.ID + `","ok":true,"payload":{"ok":true}}`)
		}
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	h.session = NewNativeTalkSession(NativeTalkOptions{
		Provider:     provider,
		VoiceGrant:   "grant",
		Conversation: VoiceConversation{UID: "fixture-user", GatewayID: "fixture", AgentID: "octogee-alice-coach", SessionKey: nativePortKey},
		Send: func(ev map[string]any) {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.sent = append(h.sent, ev)
		},
		SendAudio: func([]byte) {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.audio++
		},
		Reauthorize: func(context.Context) error {
			h.mu.Lock()
			defer h.mu.Unlock()
			return h.reauthorize
		},
		BindSession: func(_ context.Context, sessionID string) (*VoiceGrantBinding, error) {
			return &VoiceGrantBinding{SessionID: sessionID}, nil
		},
		OpenSocket: func(ctx context.Context, _ openclawrpc.NativeUserSocketOptions) (*openclawrpc.NativeUserSocket, error) {
			conn, _, err := ws.Dial(ctx, "ws://openclaw.test/", ws.DialOptions{DialContext: ln.DialContext})
			if err != nil {
				return nil, err
			}
			return &openclawrpc.NativeUserSocket{Conn: conn, RPC: openclawrpc.AttachUpstreamRPCClient(conn, 5*time.Second)}, nil
		},
	})
	t.Cleanup(h.session.Close)
	if err := h.session.HandleText(sessionStart("")); err != nil {
		t.Fatal(err)
	}
	select {
	case h.upstream = <-upstream:
	case <-time.After(3 * time.Second):
		t.Fatal("native voice never connected")
	}
	deadline := time.Now().Add(3 * time.Second)
	for h.session.BoundNativeSessionID() == "" {
		if time.Now().After(deadline) {
			t.Fatal("native voice never bound")
		}
		time.Sleep(5 * time.Millisecond)
	}
	h.event(`"type":"ready"`)
	h.wait(t, func(ev map[string]any) bool { return ev["type"] == "session.ready" })
	return h
}

func TestNativeVoiceArchivesOnlyFinalSpeechFromTheBoundCallOnce(t *testing.T) {
	h := startNativePort(t, "", nil)
	h.event(`"type":"transcript","role":"assistant","text":"Provisional text","final":false`)
	h.event(`"type":"transcript","role":"user","text":"Find my glasses","final":true,"transcriptId":"voice:native:1"`)
	h.event(`"type":"transcript","role":"user","text":"Find my glasses","final":true,"transcriptId":"voice:native:1"`)
	_ = h.upstream.WriteText(`{"type":"event","event":"talk.event","payload":{"relaySessionId":"other","type":"transcript","role":"assistant","text":"Another caller","final":true,"transcriptId":"voice:other:1"}}`)
	h.event(`"type":"transcript","role":"assistant","text":"On the kitchen table","final":true,"textMode":"snapshot","transcriptId":"voice:native:2"`)
	h.wait(t, func(ev map[string]any) bool {
		return ev["type"] == "reply.final" && ev["text"] == "On the kitchen table"
	})
	h.session.Close()
	entries, truncated := h.session.Archive()
	want := []VoiceArchiveEntry{{TranscriptID: "voice:native:1", Role: "user", Text: "Find my glasses"}, {TranscriptID: "voice:native:2", Role: "assistant", Text: "On the kitchen table"}}
	if !reflect.DeepEqual(entries, want) || truncated {
		t.Fatalf("archive %v truncated=%v", entries, truncated)
	}
}

func TestNativeVoiceFinalizeDrainsOnlyTheBoundCallsFinalSpeech(t *testing.T) {
	ending := make(chan struct{})
	h := startNativePort(t, "octogee-openai", func(h *nativePort, conn *ws.Conn, id, method string) bool {
		if method != "talk.session.end" {
			return false
		}
		go func() {
			<-ending
			h.event(`"type":"transcript","role":"user","text":"Final words","final":true,"transcriptId":"voice:native:1"`)
			_ = conn.WriteText(`{"type":"event","event":"talk.event","payload":{"relaySessionId":"foreign","type":"transcript","role":"user","text":"Wrong call","final":true,"transcriptId":"voice:foreign:1"}}`)
			h.event(`"type":"audio","audioBase64":"AQI="`)
			_ = conn.WriteText(`{"type":"res","id":"` + id + `","ok":true,"payload":{"ok":true}}`)
		}()
		return true
	})
	done := make(chan struct{})
	go func() {
		_ = h.session.Finalize(context.Background())
		close(done)
	}()
	deadline := time.Now().Add(3 * time.Second)
	for !h.called("talk.session.end") {
		if time.Now().After(deadline) {
			t.Fatal("finalize never ended the native session")
		}
		time.Sleep(5 * time.Millisecond)
	}
	h.session.HandleAudio([]byte{1, 2})
	close(ending)
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("finalize did not return")
	}
	entries, _ := h.session.Archive()
	if want := []VoiceArchiveEntry{{TranscriptID: "voice:native:1", Role: "user", Text: "Final words"}}; !reflect.DeepEqual(entries, want) {
		t.Fatalf("archive %v", entries)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.audio != 0 {
		t.Fatalf("relayed %d audio chunks while draining", h.audio)
	}
	for _, m := range h.methods {
		if m == "talk.audio.append" {
			t.Fatal("forwarded caller audio while draining")
		}
	}
}

func TestNativeVoiceContinuousAudioRefusesOutputCancellation(t *testing.T) {
	h := startNativePort(t, "octogee-openai", nil)
	ready := h.wait(t, func(ev map[string]any) bool { return ev["type"] == "session.ready" })
	if caps, _ := ready["capabilities"].(TalkCapabilities); caps.ContinuousOutput == nil || !*caps.ContinuousOutput {
		t.Fatalf("ready %v", ready)
	}
	if err := h.session.HandleText(`{"type":"listen.start"}`); err != nil {
		t.Fatal(err)
	}
	h.event(`"type":"audio","audioBase64":"AQI="`)
	h.wait(t, func(ev map[string]any) bool { return ev["type"] == "audio.start" })
	if h.session.CurrentState() != "listening" {
		t.Fatalf("state %s", h.session.CurrentState())
	}
	if err := h.session.HandleText(`{"type":"speak.cancel"}`); err != nil {
		t.Fatal(err)
	}
	h.wait(t, func(ev map[string]any) bool { return ev["type"] == "error" && ev["recoverable"] == true })
	if h.called("talk.session.cancelOutput") {
		t.Fatal("cancelled continuous output")
	}
}

func TestNativeVoiceInterruptionIsConfirmedOnlyByTheNativeRun(t *testing.T) {
	t.Run("a pending run whose speech cleared", func(t *testing.T) {
		h := startNativePort(t, "", func(h *nativePort, conn *ws.Conn, id, method string) bool {
			if method != "talk.session.steer" {
				return false
			}
			h.event(`"type":"clear"`)
			_ = conn.WriteText(`{"type":"res","id":"` + id + `","ok":true,"payload":{"ok":true,"aborted":false,"reason":"no_active_run","sessionKey":"` + nativePortKey + `"}}`)
			return true
		})
		h.event(`"type":"transcript","role":"user","text":"Open the news","final":true,"transcriptId":"voice:native:1"`)
		h.wait(t, func(ev map[string]any) bool { return ev["type"] == "state" && ev["state"] == "thinking" })
		_ = h.session.HandleText(`{"type":"agent.interrupt","requestId":"pending"}`)
		h.wait(t, func(ev map[string]any) bool {
			return ev["type"] == "agent.interrupted" && ev["requestId"] == "pending" && ev["status"] == "failed"
		})
	})
	t.Run("revoked conversation authority", func(t *testing.T) {
		h := startNativePort(t, "", nil)
		h.mu.Lock()
		h.reauthorize = errors.New("Conversation access was revoked")
		h.mu.Unlock()
		_ = h.session.HandleText(`{"type":"agent.interrupt","requestId":"revoked"}`)
		h.wait(t, func(ev map[string]any) bool {
			return ev["type"] == "agent.interrupted" && ev["requestId"] == "revoked" && ev["status"] == "failed" && ev["message"] == "Conversation access was revoked"
		})
		if h.called("talk.session.steer") {
			t.Fatal("steered after authority was revoked")
		}
	})
}

func TestNativeVoiceUICommandsNeedTheBoundSessionKey(t *testing.T) {
	const key = "agent:octogee-alice-coach:mattermost:channel:conversation"
	f, upstream := startNativeTalkFixture(t, "octogee-alice-coach", key, nil)
	for _, payload := range []string{
		`{"agentId":"octogee-alice-coach","command":{"kind":"agent-only"}}`,
		`{"sessionKey":null,"command":{"kind":"null-session"}}`,
		`{"sessionKey":"` + key + `","agentId":"octogee-bob-coach","command":{"kind":"other-agent"}}`,
		`{"command":{"kind":"bound","sessionKey":"` + key + `"}}`,
	} {
		_ = upstream.WriteText(uiCommandFrame(payload))
	}
	waitForNativeReady(t, f, upstream)
	var kinds []string
	for _, ev := range f.events("ui.command") {
		kinds = append(kinds, ev["payload"].(map[string]any)["command"].(map[string]any)["kind"].(string))
	}
	if !reflect.DeepEqual(kinds, []string{"bound"}) {
		t.Fatalf("forwarded %v", kinds)
	}
}

func (b *fallbackBroker) ArchiveCall(_ context.Context, _, sessionID string, entries []VoiceArchiveEntry, truncated bool) (*VoiceArchivePost, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.journal = append(b.journal, "archive:"+sessionID)
	b.archived = append([]VoiceArchiveEntry(nil), entries...)
	b.archTime = time.Now()
	if truncated {
		b.journal = append(b.journal, "truncated")
	}
	if b.archive != nil {
		return b.archive()
	}
	return &VoiceArchivePost{PostID: "post-1", ChannelID: fallbackChannelID, ThreadRootPostID: fallbackThreadID}, nil
}

func (b *fallbackBroker) EndGrant(ctx context.Context, grant, sessionID string) error {
	b.mu.Lock()
	b.journal = append(b.journal, "end-grant")
	b.mu.Unlock()
	return b.mockVoiceBroker.EndGrant(ctx, grant, sessionID)
}

func TestVoiceRouteArchivesTheDrainedCallBeforeRevokingItsGrant(t *testing.T) {
	run := startFallbackRun(t, false, func(conn *ws.Conn, reqID, method string) {
		switch method {
		case "talk.session.create":
			createdOK(conn, reqID)
			talkEvent(conn, `"type":"ready"`)
		case "talk.session.end":
			talkEvent(conn, `"type":"transcript","role":"user","text":"Final words on close","final":true,"transcriptId":"voice:native:3"`)
			_ = conn.WriteText(`{"type":"res","id":"` + reqID + `","ok":true,"payload":{"ok":true}}`)
		default:
			_ = conn.WriteText(`{"type":"res","id":"` + reqID + `","ok":true,"payload":{"ok":true}}`)
		}
	}, sessionStart(""))
	run.waitFor(t, func(ev map[string]any) bool { return ev["type"] == "session.ready" })
	native := <-run.native
	talkEvent(native, `"type":"transcript","role":"user","text":"Find my glasses","final":true,"transcriptId":"voice:native:1"`)
	talkEvent(native, `"type":"transcript","role":"assistant","text":"Checking","final":false`)
	talkEvent(native, `"type":"transcript","role":"assistant","text":"On the kitchen table","final":true,"transcriptId":"voice:native:2"`)
	run.waitFor(t, func(ev map[string]any) bool {
		return ev["type"] == "reply.final" && strings.HasSuffix(fmt.Sprint(ev["text"]), "On the kitchen table")
	})
	run.broker.mu.Lock()
	early := len(run.broker.journal)
	run.broker.mu.Unlock()
	if early != 0 {
		t.Fatalf("archived or revoked during the call: %v", run.broker.journal)
	}
	if err := run.client.WriteText(`{"type":"session.end"}`); err != nil {
		t.Fatal(err)
	}
	select {
	case <-run.broker.ended:
	case <-time.After(3 * time.Second):
		t.Fatal("grant never revoked")
	}
	run.broker.mu.Lock()
	defer run.broker.mu.Unlock()
	if want := []string{"archive:relay-1", "end-grant"}; !reflect.DeepEqual(run.broker.journal, want) {
		t.Fatalf("journal %v", run.broker.journal)
	}
	want := []VoiceArchiveEntry{
		{TranscriptID: "voice:native:1", Role: "user", Text: "Find my glasses"},
		{TranscriptID: "voice:native:2", Role: "assistant", Text: "On the kitchen table"},
		{TranscriptID: "voice:native:3", Role: "user", Text: "Final words on close"},
	}
	if !reflect.DeepEqual(run.broker.archived, want) {
		t.Fatalf("archived %v", run.broker.archived)
	}
}

func TestVoiceRouteEndsTheCallWhenTheAgentStopsAnswering(t *testing.T) {
	broker := newFallbackBroker()
	var ready atomic.Bool
	ready.Store(true)
	broker.ready, broker.poll = ready.Load, 5*time.Millisecond
	run := startFallbackRunWith(t, broker, true, false, func(conn *ws.Conn, reqID, method string) {
		if method == "talk.session.create" {
			createdOK(conn, reqID)
			talkEvent(conn, `"type":"ready"`)
			return
		}
		_ = conn.WriteText(`{"type":"res","id":"` + reqID + `","ok":true,"payload":{"ok":true}}`)
	}, sessionStart(""))
	run.waitFor(t, func(ev map[string]any) bool { return ev["type"] == "session.ready" })
	ready.Store(false)
	run.waitFor(t, func(ev map[string]any) bool {
		return isFatalError(ev) && ev["message"] == "Your Octo is not reachable right now."
	})
	select {
	case <-broker.ended:
	case <-time.After(3 * time.Second):
		t.Fatal("grant never revoked")
	}
}

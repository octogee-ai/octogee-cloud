package voice

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/openclawrpc"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/ws"
)

const (
	fallbackChannelID = "abcdefghijklmnopqrstuvwxyz"
	fallbackThreadID  = "zyxwvutsrqponmlkjihgfedcba"
	fallbackTicket    = "11111111-2222-3333-4444-555555555555"
)

type fallbackBroker struct {
	mockVoiceBroker
	mu       sync.Mutex
	bound    []string
	rebind   func(b *VoiceGrantBinding)
	binding  chan struct{}
	hold     chan struct{}
	resolve  func(c *VoiceConversation, call int)
	resolves int
	registry *VoiceMigrationRegistry
	grantTTL time.Duration
	archTime time.Time
	check    time.Duration
	journal  []string
	archived []VoiceArchiveEntry
	ready    func() bool
	poll     time.Duration
	archive  func() (*VoiceArchivePost, error)
	logs     []loggedLine
}

type loggedLine struct {
	msg    string
	fields map[string]any
}

func (b *fallbackBroker) log(msg string, fields map[string]any) {
	b.mu.Lock()
	b.logs = append(b.logs, loggedLine{msg, fields})
	b.mu.Unlock()
}

func (b *fallbackBroker) conversation() VoiceConversation {
	return VoiceConversation{
		UID: "uid-1", GatewayID: "gw-alice", WorkspaceSlug: "alice", ChannelID: fallbackChannelID,
		ThreadRootPostID: fallbackThreadID, AgentID: "octogee-alice-coach", SessionKey: "sk-1",
		CallerMMUserID: fallbackChannelID, NativeInterrupt: true,
	}
}

func (b *fallbackBroker) ResolveConversation(context.Context, string, string, string, string, string) (*VoiceConversation, error) {
	c := b.conversation()
	b.mu.Lock()
	b.resolves++
	call, resolve := b.resolves, b.resolve
	b.mu.Unlock()
	if resolve != nil {
		resolve(&c, call)
	}
	return &c, nil
}

func (b *fallbackBroker) BindGrant(_ context.Context, _ string, sessionID string) (*VoiceGrantBinding, error) {
	b.mu.Lock()
	b.bound = append(b.bound, sessionID)
	rebind := b.rebind
	b.mu.Unlock()
	if b.binding != nil {
		b.binding <- struct{}{}
		<-b.hold
	}
	binding := &VoiceGrantBinding{VoiceConversation: b.conversation(), SessionID: sessionID, ExpiresAt: time.Now().Add(30 * time.Second).UnixMilli()}
	if rebind != nil {
		rebind(binding)
	}
	return binding, nil
}

type countingRelay struct {
	mu   sync.Mutex
	stt  int
	tts  int
	base mockRelay
}

func (r *countingRelay) OpenSTT(events SttStreamEvents) SttStream {
	r.mu.Lock()
	r.stt++
	r.mu.Unlock()
	return r.base.OpenSTT(events)
}

func (r *countingRelay) TTS(ctx context.Context, req TTSRequest, onChunk func([]byte) error) error {
	r.mu.Lock()
	r.tts++
	r.mu.Unlock()
	return r.base.TTS(ctx, req, onChunk)
}

type nativeScript func(conn *ws.Conn, reqID, method string)

type fallbackRun struct {
	mu     sync.Mutex
	events []map[string]any
	client *ws.Conn
	broker *fallbackBroker
	relay  *countingRelay
	native chan *ws.Conn
}

func (r *fallbackRun) waitFor(t *testing.T, match func(map[string]any) bool) map[string]any {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		r.mu.Lock()
		for _, ev := range r.events {
			if match(ev) {
				r.mu.Unlock()
				return ev
			}
		}
		r.mu.Unlock()
		time.Sleep(5 * time.Millisecond)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	t.Fatalf("expected event not received; got %v", r.events)
	return nil
}

func (r *fallbackRun) none(t *testing.T, match func(map[string]any) bool) {
	t.Helper()
	time.Sleep(time.Second)
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, ev := range r.events {
		if match(ev) {
			t.Fatalf("unexpected event %v", ev)
		}
	}
}

func isReadyWithEngine(stt string) func(map[string]any) bool {
	return func(ev map[string]any) bool {
		engines, _ := ev["engines"].(map[string]any)
		return ev["type"] == "session.ready" && engines["stt"] == stt
	}
}

func isFatalError(ev map[string]any) bool {
	return ev["type"] == "error" && ev["recoverable"] == false
}

func newFallbackBroker() *fallbackBroker {
	return &fallbackBroker{mockVoiceBroker: mockVoiceBroker{ended: make(chan struct{}, 4)}}
}

func startFallbackRun(t *testing.T, relayConfigured bool, script nativeScript, start string) *fallbackRun {
	t.Helper()
	return startFallbackRunWith(t, newFallbackBroker(), true, relayConfigured, script, start)
}

func startFallbackRunWith(t *testing.T, broker *fallbackBroker, native, relayConfigured bool, script nativeScript, start string) *fallbackRun {
	t.Helper()
	run := &fallbackRun{broker: broker, relay: &countingRelay{}, native: make(chan *ws.Conn, 1)}
	grantTTL := broker.grantTTL
	if grantTTL == 0 {
		grantTTL = time.Minute
	}

	nativeLn := ws.NewPipeListener()
	t.Cleanup(func() { _ = nativeLn.Close() })
	nativeSrv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := ws.Accept(w, r, ws.AcceptOptions{})
		if err != nil {
			return
		}
		run.native <- conn
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var req struct {
				ID     string `json:"id"`
				Method string `json:"method"`
			}
			if json.Unmarshal(data, &req) == nil {
				script(conn, req.ID, req.Method)
			}
		}
	})}
	go func() { _ = nativeSrv.Serve(nativeLn) }()
	t.Cleanup(func() { _ = nativeSrv.Close() })

	events, err := NewVoiceEventRelay("gw-secret", 30*time.Second, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	status := &RelayStatus{Configured: relayConfigured, NativeOpenAI: true}
	if relayConfigured {
		status.Engines = &VoiceEngines{STT: "platform-stt", TTS: "platform-tts"}
	}
	router := ws.NewUpgradeRouter()
	RegisterVoiceWSRoute(router, VoiceRouteConfig{
		AllowOrigin: func(string, bool) bool { return true },
		RedeemTicket: func(context.Context, string) (*RedeemedVoiceTicket, int, error) {
			return &RedeemedVoiceTicket{
				UID: "uid-1", GatewayID: "gw-alice", ExpectedAgentID: "octogee-alice-coach", OwnerUID: "uid-1",
				WorkspaceSlug: "alice", ChannelID: fallbackChannelID, ThreadRootPostID: fallbackThreadID, SessionKey: "sk-1",
				VoiceGrant: strings.Repeat("a", 43), VoiceGrantExpiresAt: time.Now().Add(grantTTL).UnixMilli(),
			}, http.StatusOK, nil
		},
		EventSourceFor:     func(agentID string) AgentEventSource { return events.Source(agentID) },
		IsAgentReady:       func(string) bool { return broker.ready == nil || broker.ready() },
		AgentReadinessPoll: broker.poll,
		Log:                broker.log,
		ReadRelayStatus:    func(context.Context, string) (*RelayStatus, error) { return status, nil },
		CreateRelayClient:  func(string) VoiceRelayClient { return run.relay },
		CreateVAD:          func() SpeechProbabilityModel { return NewSpectralVad() },
		BrokerClient:       run.broker,
		MigrationRegistry:  broker.registry,
		ConversationCheck:  broker.check,
		NativeVoiceEnabled: &native,
		OpenNativeSocket: func(ctx context.Context, _ openclawrpc.NativeUserSocketOptions) (*openclawrpc.NativeUserSocket, error) {
			conn, _, err := ws.Dial(ctx, "ws://openclaw.test/", ws.DialOptions{DialContext: nativeLn.DialContext})
			if err != nil {
				return nil, err
			}
			return &openclawrpc.NativeUserSocket{Conn: conn, RPC: openclawrpc.AttachUpstreamRPCClient(conn, 5*time.Second)}, nil
		},
	})

	ln := ws.NewPipeListener()
	t.Cleanup(func() { _ = ln.Close() })
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !router.Dispatch(w, r) {
			http.NotFound(w, r)
		}
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	client, _, err := ws.Dial(ctx, "ws://edge/api/voice/ws/"+fallbackTicket, ws.DialOptions{DialContext: ln.DialContext})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	run.client = client
	go func() {
		for {
			op, data, err := client.ReadMessage()
			if err != nil {
				return
			}
			if op != ws.OpcodeText {
				continue
			}
			var ev map[string]any
			if json.Unmarshal(data, &ev) == nil {
				run.mu.Lock()
				run.events = append(run.events, ev)
				run.mu.Unlock()
			}
		}
	}()
	if err := client.WriteText(start); err != nil {
		t.Fatal(err)
	}
	return run
}

func sessionStart(extra string) string {
	return `{"type":"session.start","protocol":1,"mode":"converse","channelId":"` + fallbackChannelID + `","threadRootPostId":"` + fallbackThreadID + `"` + extra + `}`
}

func createdOK(conn *ws.Conn, reqID string) {
	_ = conn.WriteText(`{"type":"res","id":"` + reqID + `","ok":true,"payload":{"sessionId":"relay-1","relaySessionId":"relay-1"}}`)
}

func talkEvent(conn *ws.Conn, body string) {
	_ = conn.WriteText(`{"type":"event","event":"talk.event","payload":{"relaySessionId":"relay-1",` + body + `}}`)
}

func TestNativeVoiceFallsBackToPlatformVoiceWhenOpenAIVoiceIsUnavailable(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		run := startFallbackRun(t, true, func(conn *ws.Conn, reqID, method string) {
			if method == "talk.session.create" {
				_ = conn.WriteText(`{"type":"res","id":"` + reqID + `","ok":false,"error":{"code":"UNAVAILABLE","message":"provider unavailable"}}`)
			}
		}, sessionStart(`,"settings":{"voice":"marin"}`))
		ready := run.waitFor(t, isReadyWithEngine("platform-stt"))
		if settings, _ := ready["settings"].(map[string]any); settings["voice"] != "" {
			t.Fatalf("platform voice started with the OpenAI voice: %v", ready)
		}
		run.none(t, isFatalError)
		run.broker.mu.Lock()
		defer run.broker.mu.Unlock()
		if len(run.broker.bound) != 1 || run.broker.bound[0] != ready["sessionId"] {
			t.Fatalf("grant bound to %v, fallback session %v", run.broker.bound, ready["sessionId"])
		}
	})
}

func TestNativeVoiceFallsBackWhenOpenAIVoiceEndsBeforeItIsReady(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		run := startFallbackRun(t, true, func(conn *ws.Conn, reqID, method string) {
			if method == "talk.session.create" {
				createdOK(conn, reqID)
				go func() {
					time.Sleep(50 * time.Millisecond)
					talkEvent(conn, `"type":"error","message":"realtime provider failed"`)
				}()
			}
		}, sessionStart(""))
		ready := run.waitFor(t, isReadyWithEngine("platform-stt"))
		if ready["sessionId"] != "relay-1" {
			t.Fatalf("fallback session %v, want the native session id", ready["sessionId"])
		}
		run.none(t, isFatalError)
	})
}

func TestNativeVoiceClientCannotSelectPlatformVoice(t *testing.T) {
	withEachNative(t, func(t *testing.T, native nativeScript) {
		waitOutSilentNative(t)
		run := startFallbackRun(t, true, func(conn *ws.Conn, reqID, method string) {
			if method == "talk.session.create" {
				createdOK(conn, reqID)
				go func() {
					time.Sleep(50 * time.Millisecond)
					talkEvent(conn, `"type":"ready"`)
				}()
				return
			}
			native(conn, reqID, method)
		}, sessionStart(`,"provider":"octogee","engine":"platform","settings":{"voice":"alloy","endpointing":"patient"}`))
		run.waitFor(t, isReadyWithEngine("openai:gpt-live-1"))
		for _, frame := range []string{
			`{"type":"settings.update","settings":{"voice":"platform"}}`,
			`{"type":"listen.start"}`,
			`{"type":"speak.cancel"}`,
			`{"type":"replay"}`,
			`{"type":"session.start","protocol":1,"mode":"converse","channelId":"` + fallbackChannelID + `","threadRootPostId":"` + fallbackThreadID + `"}`,
		} {
			_ = run.client.WriteText(frame)
		}
		run.none(t, isReadyWithEngine("platform-stt"))
		run.relay.mu.Lock()
		defer run.relay.mu.Unlock()
		if run.relay.stt != 0 || run.relay.tts != 0 {
			t.Fatalf("platform voice used: stt %d tts %d", run.relay.stt, run.relay.tts)
		}
	})
}

func TestNativeVoiceDoesNotFallBackAfterOpenAIVoiceIsReady(t *testing.T) {
	withEachNative(t, func(t *testing.T, native nativeScript) {
		run := startFallbackRun(t, true, func(conn *ws.Conn, reqID, method string) {
			if method == "talk.session.create" {
				createdOK(conn, reqID)
				go func() {
					time.Sleep(50 * time.Millisecond)
					talkEvent(conn, `"type":"ready"`)
					time.Sleep(50 * time.Millisecond)
					talkEvent(conn, `"type":"error","message":"realtime provider failed"`)
				}()
				return
			}
			native(conn, reqID, method)
		}, sessionStart(""))
		waitOutSilentNative(t)
		run.waitFor(t, isReadyWithEngine("openai:gpt-live-1"))
		run.waitFor(t, isFatalError)
		time.Sleep(6 * time.Second)
		run.none(t, isReadyWithEngine("platform-stt"))
	})
}

func TestNativeVoiceDoesNotFallBackWithoutPlatformVoice(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		run := startFallbackRun(t, false, func(conn *ws.Conn, reqID, method string) {
			if method == "talk.session.create" {
				_ = conn.WriteText(`{"type":"res","id":"` + reqID + `","ok":false,"error":{"code":"UNAVAILABLE","message":"provider unavailable"}}`)
			}
		}, sessionStart(""))
		run.waitFor(t, isFatalError)
		run.none(t, func(ev map[string]any) bool { return ev["type"] == "session.ready" })
	})
}

func TestNativeVoiceExplicitHangupClosesClientAndEndsGrant(t *testing.T) {
	nativeEnded := make(chan struct{})
	run := startFallbackRun(t, true, func(conn *ws.Conn, reqID, method string) {
		switch method {
		case "talk.session.create":
			createdOK(conn, reqID)
			talkEvent(conn, `"type":"ready"`)
		case "talk.session.end":
			_ = conn.WriteText(`{"type":"res","id":"` + reqID + `","ok":true,"payload":{}}`)
			close(nativeEnded)
		}
	}, sessionStart(""))
	run.waitFor(t, isReadyWithEngine("openai:gpt-live-1"))
	closed := make(chan uint16, 1)
	run.client.OnClose(func(code uint16, _ string) { closed <- code })
	timeout := time.After(2 * time.Second)
	if err := run.client.WriteText(`{"type":"session.end"}`); err != nil {
		t.Fatal(err)
	}
	select {
	case <-nativeEnded:
	case <-timeout:
		t.Fatal("native hangup was not acknowledged")
	}
	select {
	case code := <-closed:
		if code != ws.CloseNormalClosure {
			t.Fatalf("unexpected client close code %d", code)
		}
	case <-timeout:
		t.Fatal("client remained open after native hangup")
	}
	select {
	case <-run.broker.ended:
	case <-timeout:
		t.Fatal("voice grant was not revoked after native hangup")
	}
}

func TestNativeVoiceFallbackRefusesABindingOutsideItsTicket(t *testing.T) {
	for name, rebind := range map[string]func(b *VoiceGrantBinding){
		"another user":         func(b *VoiceGrantBinding) { b.UID = "uid-2" },
		"another gateway":      func(b *VoiceGrantBinding) { b.GatewayID = "gw-bob" },
		"another agent":        func(b *VoiceGrantBinding) { b.AgentID = "octogee-bob-coach" },
		"another channel":      func(b *VoiceGrantBinding) { b.ChannelID = strings.Repeat("q", 26) },
		"another thread":       func(b *VoiceGrantBinding) { b.ThreadRootPostID = strings.Repeat("q", 26) },
		"another workspace":    func(b *VoiceGrantBinding) { b.WorkspaceSlug = "bob" },
		"another session key":  func(b *VoiceGrantBinding) { b.SessionKey = "sk-2" },
		"another session":      func(b *VoiceGrantBinding) { b.SessionID = "relay-2" },
		"expired":              func(b *VoiceGrantBinding) { b.ExpiresAt = time.Now().Add(-time.Second).UnixMilli() },
		"outlasting its grant": func(b *VoiceGrantBinding) { b.ExpiresAt = time.Now().Add(time.Hour).UnixMilli() },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				broker := newFallbackBroker()
				broker.rebind = rebind
				run := startFallbackRunWith(t, broker, true, true, func(conn *ws.Conn, reqID, method string) {
					if method == "talk.session.create" {
						_ = conn.WriteText(`{"type":"res","id":"` + reqID + `","ok":false,"error":{"code":"UNAVAILABLE","message":"provider unavailable"}}`)
					}
				}, sessionStart(""))
				run.waitFor(t, isFatalError)
				run.none(t, isReadyWithEngine("platform-stt"))
			})
		})
	}
}

func TestPlatformVoiceKeepsTheClientsVoiceWhenNativeVoiceIsOff(t *testing.T) {
	run := startFallbackRunWith(t, newFallbackBroker(), false, true, func(*ws.Conn, string, string) {}, sessionStart(`,"settings":{"voice":"marin"}`))
	ready := run.waitFor(t, isReadyWithEngine("platform-stt"))
	if settings, _ := ready["settings"].(map[string]any); settings["voice"] != "marin" {
		t.Fatalf("platform voice dropped the client's voice: %v", ready)
	}
	_ = run.client.WriteText(`{"type":"settings.update","settings":{"voice":"cedar"}}`)
	updated := run.waitFor(t, func(ev map[string]any) bool { return ev["type"] == "settings" })
	if settings, _ := updated["settings"].(map[string]any); settings["voice"] != "cedar" {
		t.Fatalf("settings update dropped the client's voice: %v", updated)
	}
}

func TestNativeVoiceFallbackAppliesSettingsSentWhileItStarts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		broker := newFallbackBroker()
		broker.binding = make(chan struct{}, 1)
		broker.hold = make(chan struct{})
		run := startFallbackRunWith(t, broker, true, true, func(conn *ws.Conn, reqID, method string) {
			if method == "talk.session.create" {
				_ = conn.WriteText(`{"type":"res","id":"` + reqID + `","ok":false,"error":{"code":"UNAVAILABLE","message":"provider unavailable"}}`)
			}
		}, sessionStart(""))
		select {
		case <-broker.binding:
		case <-time.After(3 * time.Second):
			t.Fatal("fallback never bound its grant")
		}
		_ = run.client.WriteText(`{"type":"settings.update","settings":{"speed":1.25,"voice":"cedar"}}`)
		time.Sleep(50 * time.Millisecond)
		close(broker.hold)
		run.waitFor(t, isReadyWithEngine("platform-stt"))
		updated := run.waitFor(t, func(ev map[string]any) bool { return ev["type"] == "settings" })
		if settings, _ := updated["settings"].(map[string]any); settings["speed"] != 1.25 || settings["voice"] != "" {
			t.Fatalf("settings after fallback: %v", updated)
		}
		run.none(t, func(ev map[string]any) bool { return ev["code"] == "session_not_started" })
	})
}

func refusedAtStart(t *testing.T, broker *fallbackBroker, native bool, script nativeScript) {
	t.Helper()
	run := startFallbackRunWith(t, broker, native, true, script, sessionStart(""))
	run.waitFor(t, isFatalError)
	run.none(t, func(ev map[string]any) bool { return ev["type"] == "session.ready" })
}

func TestVoiceRefusesAConversationOutsideItsTicket(t *testing.T) {
	for name, resolve := range map[string]func(c *VoiceConversation, call int){
		"another workspace":   func(c *VoiceConversation, _ int) { c.WorkspaceSlug = "bob" },
		"another session key": func(c *VoiceConversation, _ int) { c.SessionKey = "sk-2" },
	} {
		for _, native := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s native=%v", name, native), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					broker := newFallbackBroker()
					broker.resolve = resolve
					refusedAtStart(t, broker, native, func(*ws.Conn, string, string) {})
				})
			})
		}
	}
}

func TestVoiceRevokesAnUnboundSessionWhoseConversationLeavesItsTicket(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		broker := newFallbackBroker()
		broker.check = 30 * time.Millisecond
		broker.resolve = func(c *VoiceConversation, call int) {
			if call > 1 {
				c.WorkspaceSlug = "bob"
			}
		}
		run := startFallbackRunWith(t, broker, true, true, func(*ws.Conn, string, string) {}, sessionStart(""))
		run.waitFor(t, isFatalError)
	})
}

func TestNativeVoiceRefusesABindingThatChangedItsAuthority(t *testing.T) {
	for name, rebind := range map[string]func(b *VoiceGrantBinding){
		"native control withdrawn": func(b *VoiceGrantBinding) { b.NativeInterrupt = false },
		"another caller":           func(b *VoiceGrantBinding) { b.CallerMMUserID = strings.Repeat("q", 26) },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				broker := newFallbackBroker()
				broker.rebind = rebind
				refusedAtStart(t, broker, true, func(conn *ws.Conn, reqID, method string) {
					if method == "talk.session.create" {
						createdOK(conn, reqID)
					}
				})
			})
		})
	}
}

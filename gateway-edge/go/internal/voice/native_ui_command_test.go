package voice

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/openclawrpc"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/ws"
)

type nativeTalkFixture struct {
	mu       sync.Mutex
	sent     []map[string]any
	caps     []string
	upstream chan *ws.Conn
	session  *NativeTalkSession
}

func (f *nativeTalkFixture) events(kind string) []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []map[string]any
	for _, ev := range f.sent {
		if ev["type"] == kind {
			out = append(out, ev)
		}
	}
	return out
}

func startNativeTalkFixture(t *testing.T, agentID, sessionKey string, beforeCreate []string) (*nativeTalkFixture, *ws.Conn) {
	t.Helper()
	f := &nativeTalkFixture{upstream: make(chan *ws.Conn, 1)}
	ln := ws.NewPipeListener()
	t.Cleanup(func() { _ = ln.Close() })
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := ws.Accept(w, r, ws.AcceptOptions{})
		if err != nil {
			return
		}
		f.upstream <- conn
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var req struct {
				ID     string `json:"id"`
				Method string `json:"method"`
			}
			if json.Unmarshal(data, &req) == nil && req.Method == "talk.session.create" {
				for _, frame := range beforeCreate {
					_ = conn.WriteText(frame)
				}
				_ = conn.WriteText(`{"type":"res","id":"` + req.ID + `","ok":true,"payload":{"sessionId":"relay-1","relaySessionId":"relay-1"}}`)
			}
		}
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	f.session = NewNativeTalkSession(NativeTalkOptions{
		VoiceGrant:   "grant",
		Conversation: VoiceConversation{UID: "fixture-user", GatewayID: "fixture", AgentID: agentID, SessionKey: sessionKey},
		Send: func(ev map[string]any) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.sent = append(f.sent, ev)
		},
		SendAudio:   func([]byte) {},
		Reauthorize: func(context.Context) error { return nil },
		BindSession: func(_ context.Context, sessionID string) (*VoiceGrantBinding, error) {
			return &VoiceGrantBinding{SessionID: sessionID}, nil
		},
		OpenSocket: func(ctx context.Context, opts openclawrpc.NativeUserSocketOptions) (*openclawrpc.NativeUserSocket, error) {
			f.mu.Lock()
			f.caps = append([]string(nil), opts.Caps...)
			f.mu.Unlock()
			conn, _, err := ws.Dial(ctx, "ws://openclaw.test/", ws.DialOptions{DialContext: ln.DialContext})
			if err != nil {
				return nil, err
			}
			return &openclawrpc.NativeUserSocket{Conn: conn, RPC: openclawrpc.AttachUpstreamRPCClient(conn, 5*time.Second)}, nil
		},
	})
	t.Cleanup(f.session.Close)
	if err := f.session.HandleText(`{"type":"session.start","protocol":1,"mode":"converse","channelId":"abcdefghijklmnopqrstuvwxyz","threadRootPostId":"zyxwvutsrqponmlkjihgfedcba"}`); err != nil {
		t.Fatal(err)
	}
	select {
	case conn := <-f.upstream:
		return f, conn
	case <-time.After(3 * time.Second):
		t.Fatalf("native voice never connected; sent %v", f.events("error"))
		return nil, nil
	}
}

func uiCommandFrame(payload string) string {
	return `{"type":"event","event":"ui.command","payload":` + payload + `}`
}

func waitForNativeReady(t *testing.T, f *nativeTalkFixture, upstream *ws.Conn) {
	t.Helper()
	_ = upstream.WriteText(`{"type":"event","event":"talk.event","payload":{"relaySessionId":"relay-1","type":"ready"}}`)
	deadline := time.Now().Add(3 * time.Second)
	for len(f.events("session.ready")) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("native session never became ready")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestNativeVoiceForwardsUICommandsScopedToTheBoundCoachConversation(t *testing.T) {
	const key = "agent:octogee-alice-coach:mattermost:channel:conversation"
	f, upstream := startNativeTalkFixture(t, "octogee-alice-coach", key, []string{
		uiCommandFrame(`{"sessionKey":"` + key + `","command":{"kind":"before-binding"}}`),
	})
	if !reflect.DeepEqual(f.caps, []string{"ui-commands"}) {
		t.Fatalf("coach voice socket caps = %v", f.caps)
	}
	for _, payload := range []string{
		`{"sessionKey":"` + key + `","command":{"kind":"session-scoped"}}`,
		`{"command":{"kind":"command-scoped","sessionKey":"` + key + `"}}`,
		`{"agentId":"octogee-alice-coach","sessionKey":"` + key + `","command":{"kind":"agent-scoped"}}`,
		`{"command":{"kind":"unscoped"}}`,
		`{"sessionKey":"agent:octogee-alice-coach:mattermost:channel:other","command":{"kind":"other-session"}}`,
		`{"agentId":"octogee-bob-coach","sessionKey":"` + key + `","command":{"kind":"other-agent"}}`,
		`{"sessionKey":"` + key + `","command":{"kind":"mismatched-command","sessionKey":"agent:octogee-alice-coach:mattermost:channel:other"}}`,
	} {
		_ = upstream.WriteText(uiCommandFrame(payload))
	}
	waitForNativeReady(t, f, upstream)

	var kinds []string
	for _, ev := range f.events("ui.command") {
		kinds = append(kinds, ev["payload"].(map[string]any)["command"].(map[string]any)["kind"].(string))
	}
	if want := []string{"session-scoped", "command-scoped", "agent-scoped"}; !reflect.DeepEqual(kinds, want) {
		t.Fatalf("forwarded ui.command kinds %v, want %v", kinds, want)
	}
}

func TestNativeVoiceNeverForwardsUICommandsForAProjectAgent(t *testing.T) {
	const key = "agent:octogee-alice-proj-site-coach:mattermost:channel:conversation"
	f, upstream := startNativeTalkFixture(t, "octogee-alice-proj-site-coach", key, nil)
	if len(f.caps) != 0 {
		t.Fatalf("project voice socket requested caps %v", f.caps)
	}
	_ = upstream.WriteText(uiCommandFrame(`{"sessionKey":"` + key + `","command":{"kind":"open"}}`))
	waitForNativeReady(t, f, upstream)
	if got := f.events("ui.command"); len(got) != 0 {
		t.Fatalf("project voice forwarded %v", got)
	}
}

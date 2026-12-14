package chatproxy

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/ws"
)

type activityAccessBroker struct {
	fakeBroker
	mu      sync.Mutex
	current func() (*ActivityConversation, error)
	calls   []string
}

func (b *activityAccessBroker) GetActivityConversation(ctx context.Context, uid, channelID, threadRootPostID string) (*ActivityConversation, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.calls = append(b.calls, uid+"|"+channelID+"|"+threadRootPostID)
	return b.current()
}

func (b *activityAccessBroker) set(current func() (*ActivityConversation, error)) {
	b.mu.Lock()
	b.current = current
	b.mu.Unlock()
}

type activityUpstream struct {
	mu      sync.Mutex
	methods []string
	params  []map[string]any
	refuse  bool
	stream  string
}

func (u *activityUpstream) serve(t *testing.T, ln *ws.PipeListener) func() {
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := ws.Accept(w, r, ws.AcceptOptions{})
		if err != nil {
			return
		}
		defer c.Close()
		if u.stream != "" {
			stop := make(chan struct{})
			defer close(stop)
			go func() {
				frame := `{"type":"event","event":"agent","payload":{"sessionKey":"` + u.stream + `","stream":"lifecycle","runId":"r1","data":{"phase":"start"}}}`
				for {
					select {
					case <-stop:
						return
					case <-time.After(time.Millisecond):
						if c.WriteText(frame) != nil {
							return
						}
					}
				}
			}()
		}
		for {
			_, data, err := c.ReadMessage()
			if err != nil {
				return
			}
			var req struct {
				ID     string         `json:"id"`
				Method string         `json:"method"`
				Params map[string]any `json:"params"`
			}
			_ = json.Unmarshal(data, &req)
			u.mu.Lock()
			u.methods = append(u.methods, req.Method)
			u.params = append(u.params, req.Params)
			refuse := u.refuse
			u.mu.Unlock()
			if refuse {
				_ = c.WriteText(`{"type":"res","id":"` + req.ID + `","ok":false,"error":{"code":"denied","message":"denied"}}`)
				continue
			}
			_ = c.WriteText(`{"type":"res","id":"` + req.ID + `","ok":true,"payload":{"subscribed":true}}`)
		}
	})}
	go func() { _ = srv.Serve(ln) }()
	return func() { _ = srv.Close() }
}

func openActivitySocket(t *testing.T, broker *activityAccessBroker, upstream *activityUpstream, recheck time.Duration) *ws.Conn {
	t.Helper()
	upLn := ws.NewPipeListener()
	t.Cleanup(func() { _ = upLn.Close() })
	t.Cleanup(upstream.serve(t, upLn))
	proxy := NewChatProxy(ProxyConfig{
		GatewayID:               "gw-1",
		MMInternalURL:           "http://mm.internal",
		RuntimeBroker:           broker,
		ActivityRecheckInterval: recheck,
		OpenOCUpstream: func(ctx context.Context, gatewayID string) (*ws.Conn, bool, error) {
			c, _, err := ws.Dial(ctx, "ws://127.0.0.1:18789/", ws.DialOptions{DialContext: upLn.DialContext})
			return c, false, err
		},
		Getenv: func(k string) string {
			if k == "OCTOGEE_ALLOWED_WS_ORIGINS" {
				return "https://app.example.com"
			}
			return ""
		},
	})
	browserLn := ws.NewPipeListener()
	t.Cleanup(func() { _ = browserLn.Close() })
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !proxy.HandleWSUpgrade(w, r) {
			http.NotFound(w, r)
		}
	})}
	go func() { _ = srv.Serve(browserLn) }()
	t.Cleanup(func() { _ = srv.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	client, _, err := ws.Dial(ctx, "ws://pipe.local/api/g/gw-1/api/openclaw/ws/11111111-1111-4111-8111-111111111111", DialOpts(http.Header{"Origin": {"https://app.example.com"}}, browserLn))
	if err != nil {
		t.Fatalf("dial activity ws: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	_ = client.SetReadDeadline(time.Now().Add(5 * time.Second))
	return client
}

func activityScopeFixture() *ActivityConversation {
	channel := strings.Repeat("c", 26)
	return &ActivityConversation{
		GatewayID:        "gw-1",
		OwnerUID:         "owner",
		ChannelID:        channel,
		ThreadRootPostID: strings.Repeat("r", 26),
		ExpectedAgentID:  "octogee-alice-coach",
		SessionKey:       "agent:octogee-alice-coach:mattermost:group:" + channel,
	}
}

func activityBroker(scope *ActivityConversation) *activityAccessBroker {
	b := &activityAccessBroker{fakeBroker: fakeBroker{redeemed: &RedeemedOpenClawWS{
		UID: "member", GatewayID: "gw-1", ExpectedAgentID: scope.ExpectedAgentID, ActivityConversation: scope,
	}}}
	b.set(func() (*ActivityConversation, error) { c := *scope; return &c, nil })
	return b
}

func readActivityClose(t *testing.T, client *ws.Conn) *ws.CloseError {
	t.Helper()
	for {
		_, data, err := client.ReadMessage()
		if err != nil {
			var closed *ws.CloseError
			if !errors.As(err, &closed) {
				t.Fatalf("expected a close frame, got %v", err)
			}
			return closed
		}
		if strings.Contains(string(data), "activity.ready") || strings.Contains(string(data), `"runId":"r1"`) {
			continue
		}
		t.Fatalf("unexpected frame %s", data)
	}
}

func awaitActivityReady(t *testing.T, client *ws.Conn) {
	t.Helper()
	for {
		_, data, err := client.ReadMessage()
		if err != nil {
			t.Fatalf("expected activity.ready, got %v", err)
		}
		if strings.Contains(string(data), "activity.ready") {
			return
		}
		if !strings.Contains(string(data), `"runId":"r1"`) {
			t.Fatalf("unexpected frame %s", data)
		}
	}
}

func TestActivitySocketSubscribesToTheSelectedSessionBeforeReady(t *testing.T) {
	scope := activityScopeFixture()
	broker := activityBroker(scope)
	upstream := &activityUpstream{}
	client := openActivitySocket(t, broker, upstream, time.Hour)

	_, data, err := client.ReadMessage()
	if err != nil {
		t.Fatal(err)
	}
	var ready map[string]any
	_ = json.Unmarshal(data, &ready)
	if ready["event"] != "activity.ready" || ready["payload"].(map[string]any)["sessionKey"] != scope.SessionKey {
		t.Fatalf("expected activity.ready, got %s", data)
	}
	upstream.mu.Lock()
	defer upstream.mu.Unlock()
	if strings.Join(upstream.methods, ",") != "sessions.messages.subscribe,sessions.subscribe" {
		t.Fatalf("upstream methods %v", upstream.methods)
	}
	if upstream.params[0]["key"] != scope.SessionKey || upstream.params[0]["agentId"] != scope.ExpectedAgentID || len(upstream.params[1]) != 0 {
		t.Fatalf("upstream params %v", upstream.params)
	}
	broker.mu.Lock()
	defer broker.mu.Unlock()
	if len(broker.calls) != 1 || broker.calls[0] != "member|"+scope.ChannelID+"|"+scope.ThreadRootPostID {
		t.Fatalf("access checks %v", broker.calls)
	}
}

func TestActivitySocketNeverReportsAFailedSubscriptionReady(t *testing.T) {
	scope := activityScopeFixture()
	client := openActivitySocket(t, activityBroker(scope), &activityUpstream{refuse: true}, time.Hour)
	_, data, err := client.ReadMessage()
	var closed *ws.CloseError
	if !errors.As(err, &closed) || closed.Code != 1013 || closed.Reason != "activity-subscription-unavailable" {
		t.Fatalf("expected 1013 activity-subscription-unavailable, got %q %v", data, err)
	}
}

func TestActivitySocketClosesWhenAccessChanges(t *testing.T) {
	for _, tc := range []struct {
		name   string
		after  func(*ActivityConversation) (*ActivityConversation, error)
		code   uint16
		reason string
	}{
		{"revoked", func(*ActivityConversation) (*ActivityConversation, error) { return nil, nil }, 1008, "activity-access-changed"},
		{"rescoped", func(s *ActivityConversation) (*ActivityConversation, error) {
			c := *s
			c.SessionKey += ":thread:other"
			return &c, nil
		}, 1008, "activity-access-changed"},
		{"unavailable", func(*ActivityConversation) (*ActivityConversation, error) { return nil, errors.New("broker down") }, 1013, "activity-access-unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scope := activityScopeFixture()
			broker := activityBroker(scope)
			client := openActivitySocket(t, broker, &activityUpstream{stream: scope.SessionKey}, 20*time.Millisecond)
			awaitActivityReady(t, client)
			broker.set(func() (*ActivityConversation, error) { return tc.after(scope) })
			closed := readActivityClose(t, client)
			if closed.Code != tc.code || closed.Reason != tc.reason {
				t.Fatalf("close %d %q, want %d %q", closed.Code, closed.Reason, tc.code, tc.reason)
			}
		})
	}
}

func TestActivitySocketKeepsAccessThatStillMatches(t *testing.T) {
	scope := activityScopeFixture()
	broker := activityBroker(scope)
	client := openActivitySocket(t, broker, &activityUpstream{}, 10*time.Millisecond)
	if _, data, err := client.ReadMessage(); err != nil || !strings.Contains(string(data), "activity.ready") {
		t.Fatalf("expected activity.ready, got %q %v", data, err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		broker.mu.Lock()
		n := len(broker.calls)
		broker.mu.Unlock()
		if n >= 3 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("recheck did not run: %d checks", n)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err := client.WriteText(`{"type":"req","id":"1","method":"exec.eval","params":{}}`); err != nil {
		t.Fatalf("socket closed while access still matched: %v", err)
	}
}

func TestActivityRepliesNeverStallTheRelay(t *testing.T) {
	rpc := newActivityRPC(nil)
	rpc.pending[activityRPCPrefix+"1"] = make(chan error, 1)
	reply := []byte(`{"type":"res","id":"` + activityRPCPrefix + `1","ok":true,"payload":{}}`)
	late := []byte(`{"type":"res","id":"` + activityRPCPrefix + `9","ok":true,"payload":{}}`)
	relayed := make(chan bool, 1)
	go func() {
		relayed <- rpc.deliver(reply) && rpc.deliver(reply) && rpc.deliver(late)
	}()
	select {
	case ok := <-relayed:
		if !ok {
			t.Fatal("edge reply was not consumed")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("a duplicate reply blocked the upstream reader")
	}
	if rpc.deliver([]byte(`{"type":"res","id":"browser-1","ok":true}`)) {
		t.Fatal("consumed a reply the edge did not request")
	}
}

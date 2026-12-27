package chatproxy

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/ws"
)

type recordingUpstream struct {
	mu       sync.Mutex
	received []string
	arrived  chan struct{}
}

func openGatedOpenClawSocket(t *testing.T, outbound []string) (*ws.Conn, *recordingUpstream) {
	t.Helper()
	up := &recordingUpstream{arrived: make(chan struct{}, 64)}
	upLn := ws.NewPipeListener()
	t.Cleanup(func() { _ = upLn.Close() })
	upSrv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := ws.Accept(w, r, ws.AcceptOptions{})
		if err != nil {
			return
		}
		defer c.Close()
		for _, frame := range outbound {
			if c.WriteText(frame) != nil {
				return
			}
		}
		for {
			_, data, err := c.ReadMessage()
			if err != nil {
				return
			}
			up.mu.Lock()
			up.received = append(up.received, string(data))
			up.mu.Unlock()
			up.arrived <- struct{}{}
		}
	})}
	go func() { _ = upSrv.Serve(upLn) }()
	t.Cleanup(func() { _ = upSrv.Close() })

	proxy := NewChatProxy(ProxyConfig{
		GatewayID:     "gw-1",
		MMInternalURL: "http://mm.internal",
		RuntimeBroker: &fakeBroker{redeemed: &RedeemedOpenClawWS{UID: "u-alice", GatewayID: "gw-1", ExpectedAgentID: "octogee-alice-coach"}},
		OpenOCUpstream: func(ctx context.Context, _ string) (*ws.Conn, bool, error) {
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
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	client, _, err := ws.Dial(ctx, "ws://pipe.local/api/g/gw-1/api/openclaw/ws/11111111-1111-4111-8111-111111111111", DialOpts(http.Header{"Origin": {"https://app.example.com"}}, browserLn))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	_ = client.SetReadDeadline(time.Now().Add(10 * time.Second))
	return client, up
}

func agentFrame(event, session, idField, id string) string {
	return fmt.Sprintf(`{"type":"event","event":%q,"payload":{"sessionKey":%q,%q:%q}}`, event, session, idField, id)
}

func controlFrame(id, method string, params map[string]any) string {
	b, _ := json.Marshal(map[string]any{"type": "req", "id": id, "method": method, "params": params})
	return string(b)
}

func TestOpenClawSocketForwardsOnlyControlsForRunsAndApprovalsItHasSeen(t *testing.T) {
	const alice, other = "agent:octogee-alice-coach:main", "agent:octogee-other-coach:main"
	outbound := []string{
		agentFrame("agent", other, "runId", "r-other"),
		agentFrame("exec.approval.requested", other, "approvalId", "a-other"),
		agentFrame("exec.approval.requested", alice, "approvalId", "a-alice"),
		agentFrame("agent", alice, "runId", "r-old"),
	}
	for i := 0; i < MaxObservedIDs; i++ {
		outbound = append(outbound, agentFrame("agent", alice, "runId", fmt.Sprintf("r-%d", i)))
	}
	client, up := openGatedOpenClawSocket(t, outbound)
	last := fmt.Sprintf(`"r-%d"`, MaxObservedIDs-1)
	for {
		_, data, err := client.ReadMessage()
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), "other") {
			t.Fatalf("another agent's frame reached the browser: %s", data)
		}
		if strings.Contains(string(data), last) {
			break
		}
	}

	recent := fmt.Sprintf("r-%d", MaxObservedIDs-1)
	_ = client.WriteBinary([]byte(controlFrame("bin", "chat.abort", map[string]any{"runId": recent})))
	refused := []string{
		controlFrame("oversize", "chat.abort", map[string]any{"runId": recent, "pad": strings.Repeat("x", MaxInboundFrameBytes)}),
		`{"type":"req","id":"broken"`,
		`{"type":"event","id":"event","method":"chat.abort","params":{"runId":"` + recent + `"}}`,
	}
	for _, method := range []string{"config.get", "config.patch", "channels.status", "device.pair.approve", "node.pair.approve", "chat.send", "sessions.patch", "agents.files.set"} {
		refused = append(refused, controlFrame(method, method, map[string]any{"runId": recent}))
	}
	refused = append(refused,
		controlFrame("abort-missing", "chat.abort", map[string]any{}),
		controlFrame("abort-unseen", "chat.abort", map[string]any{"runId": "r-unseen"}),
		controlFrame("abort-other-agent-run", "chat.abort", map[string]any{"runId": "r-other"}),
		controlFrame("abort-evicted", "chat.abort", map[string]any{"runId": "r-old"}),
		controlFrame("abort-foreign-session", "chat.abort", map[string]any{"runId": recent, "sessionKey": other}),
		controlFrame("resolve-missing", "exec.approval.resolve", map[string]any{"decision": "allow-once"}),
		controlFrame("resolve-legacy-id", "exec.approval.resolve", map[string]any{"id": "a-alice", "decision": "allow-once"}),
		controlFrame("resolve-other-agent", "exec.approval.resolve", map[string]any{"approvalId": "a-other", "decision": "allow-once"}),
		controlFrame("resolve-foreign-session", "plugin.approval.resolve", map[string]any{"approvalId": "a-alice", "sessionKey": other}),
	)
	for _, frame := range refused {
		if err := client.WriteText(frame); err != nil {
			t.Fatal(err)
		}
	}
	accepted := []string{
		controlFrame("abort-ok", "chat.abort", map[string]any{"runId": recent, "sessionKey": alice}),
		controlFrame("resolve-ok", "exec.approval.resolve", map[string]any{"approvalId": "a-alice", "decision": "allow-once"}),
	}
	for _, frame := range accepted {
		if err := client.WriteText(frame); err != nil {
			t.Fatal(err)
		}
	}
	for range accepted {
		select {
		case <-up.arrived:
		case <-time.After(5 * time.Second):
			t.Fatal("an allowed control never reached the gateway")
		}
	}
	up.mu.Lock()
	defer up.mu.Unlock()
	if strings.Join(up.received, "\n") != strings.Join(accepted, "\n") {
		t.Fatalf("gateway received %v", up.received)
	}
}

func TestActivitySocketForwardsNoControlsEvenForItsOwnRuns(t *testing.T) {
	scope := activityScopeFixture()
	upstream := &activityUpstream{stream: scope.SessionKey}
	client := openActivitySocket(t, activityBroker(scope), upstream, time.Hour)
	awaitActivityReady(t, client)
	for {
		_, data, err := client.ReadMessage()
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), `"runId":"r1"`) {
			break
		}
	}
	for _, frame := range []string{
		controlFrame("abort", "chat.abort", map[string]any{"runId": "r1", "sessionKey": scope.SessionKey}),
		controlFrame("resolve", "exec.approval.resolve", map[string]any{"approvalId": "r1", "sessionKey": scope.SessionKey}),
		controlFrame("send", "chat.send", map[string]any{"sessionKey": scope.SessionKey, "message": "x"}),
	} {
		if err := client.WriteText(frame); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(200 * time.Millisecond)
	upstream.mu.Lock()
	defer upstream.mu.Unlock()
	for _, m := range upstream.methods {
		if m == "chat.abort" || m == "exec.approval.resolve" || m == "chat.send" {
			t.Fatalf("a read-only activity socket forwarded %s (all: %v)", m, upstream.methods)
		}
	}
}

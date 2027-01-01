package openclawcontrol

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/ws"
)

type fakeMobileTransport struct {
	mu           sync.Mutex
	role         string
	nonce        string
	rejectAuth   bool
	rejectHello  bool
	replaceHello bool
	writeTimeout time.Duration
	connectErr   error
	observed     []string
	notServing   bool
}

func (f *fakeMobileTransport) Role() string { return f.role }

func (f *fakeMobileTransport) PrepareConnect(_ context.Context, frame map[string]any, nonce string) (string, error) {
	f.mu.Lock()
	f.nonce = nonce
	f.mu.Unlock()
	if f.connectErr != nil {
		return "", f.connectErr
	}
	frame["prepared"] = true
	raw, _ := json.Marshal(frame)
	return string(raw), nil
}

func (f *fakeMobileTransport) AcceptFrame(_ context.Context, frame map[string]any) (map[string]any, error) {
	if f.rejectHello {
		return nil, errors.New("rejected")
	}
	if f.replaceHello && frame["type"] == "res" {
		return map[string]any{"type": "res", "id": frame["id"], "ok": false, "error": map[string]any{"code": "UNAVAILABLE"}}, nil
	}
	frame["accepted"] = true
	return frame, nil
}

func (f *fakeMobileTransport) PrepareRequest(_ context.Context, frame map[string]any) (map[string]any, error) {
	params, _ := frame["params"].(map[string]any)
	if params["sessionKey"] == "refused" {
		return nil, errors.New("refused")
	}
	if params["sessionKey"] == "main" {
		params["sessionKey"] = "agent:coach:canonical"
	}
	return frame, nil
}

func (f *fakeMobileTransport) ObserveRequest(frame map[string]any) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.observed = append(f.observed, frame["method"].(string))
	return nil
}

func (f *fakeMobileTransport) ProjectFrame(frame map[string]any) map[string]any {
	if payload, ok := frame["payload"].(map[string]any); ok && payload["sessionKey"] == "agent:coach:canonical" {
		payload["sessionKey"] = "main"
	}
	return frame
}

func (f *fakeMobileTransport) BasePath() string {
	return "/g/gw-1/openclaw/mobile/enrollment"
}

func (f *fakeMobileTransport) Authorize(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.rejectAuth {
		return errors.New("revoked")
	}
	return nil
}

type mobileBridgeFixture struct {
	upstreamClosed chan struct{}
	upstreamFrames chan string
	browser        *ws.Conn
}

func newMobileBridgeFixture(t *testing.T, transport *fakeMobileTransport) *mobileBridgeFixture {
	f := &mobileBridgeFixture{upstreamFrames: make(chan string, 16), upstreamClosed: make(chan struct{})}
	upLn := ws.NewPipeListener()
	t.Cleanup(func() { _ = upLn.Close() })
	upSrv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := ws.Accept(w, r, ws.AcceptOptions{MaxPayloadBytes: MaxUpstreamWSFrameBytes})
		if err != nil {
			return
		}
		defer close(f.upstreamClosed)
		defer c.Close()
		_ = c.WriteText(`{"type":"event","event":"connect.challenge","payload":{"nonce":"n1"}}`)
		_ = c.WriteText(`{"type":"event","event":"private-before-auth","payload":{"secret":"must-not-leak"}}`)
		for {
			_, data, err := c.ReadMessage()
			if err != nil {
				return
			}
			f.upstreamFrames <- string(data)
			var req struct {
				ID     string `json:"id"`
				Method string `json:"method"`
			}
			_ = json.Unmarshal(data, &req)
			switch req.Method {
			case "connect":
				_ = c.WriteText(`{"type":"res","id":"` + req.ID + `","ok":true,"payload":{"type":"hello-ok","auth":{"role":"operator","scopes":["operator.admin"],"deviceToken":"native-device-token"},"features":{"methods":["status","desktop.observe"]}}}`)
				if transport.replaceHello {
					_ = c.WriteText(`{"type":"event","event":"after-hello","payload":{"secret":"raw"}}`)
				}
			case "desktop.observe":
				_ = c.WriteText(`{"type":"res","id":"` + req.ID + `","ok":true,"payload":{"transport":"rfb","wsPath":"/desktop/observe?token=native","expiresAtMs":4102444800000}}`)
			default:
				var frame struct {
					Params map[string]any `json:"params"`
				}
				_ = json.Unmarshal(data, &frame)
				reply, _ := json.Marshal(map[string]any{"type": "res", "id": req.ID, "ok": true, "payload": map[string]any{"sessionKey": frame.Params["sessionKey"]}})
				_ = c.WriteText(string(reply))
			}
		}
	})}
	go func() { _ = upSrv.Serve(upLn) }()
	t.Cleanup(func() { _ = upSrv.Close() })

	env := map[string]string{"OPENCLAW_CONTROL_IDENTITY": "per-user", "OPENCLAW_GATEWAY_TOKEN": "gateway-token-secret"}
	surf, err := NewSurface(SurfaceOptions{
		GatewayID: "gw-1", RevisionID: "gw-1", GatewayClass: "isolated",
		AppOrigin: "https://app.example.com", APIOrigin: "https://api.example.com",
		UpstreamBase: &url.URL{Scheme: "http", Host: "127.0.0.1:18789"},
		Broker:       &fakeControlBroker{}, DialContext: upLn.DialContext,
		AuthInterval: 20 * time.Millisecond, MobileWriteTimeout: transport.writeTimeout,
		WorkspaceServing: func() WorkspaceServingState {
			if transport.notServing {
				return ServingStateNotServing
			}
			return ServingStateServing
		},
		Getenv: func(k string) string { return env[k] },
	})
	if err != nil {
		t.Fatal(err)
	}
	browserLn := ws.NewPipeListener()
	t.Cleanup(func() { _ = browserLn.Close() })
	browserSrv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := ws.Accept(w, r, ws.AcceptOptions{MaxPayloadBytes: MaxUpstreamWSFrameBytes})
		if err != nil {
			return
		}
		surf.BridgeMobileSocket(c, r, Session{SessionID: "enrollment", UID: "owner", GatewayID: "gw-1", RevisionID: "gw-1"}, transport)
	})}
	go func() { _ = browserSrv.Serve(browserLn) }()
	t.Cleanup(func() { _ = browserSrv.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	f.browser, _, err = ws.Dial(ctx, "ws://pipe.local/", ws.DialOptions{DialContext: browserLn.DialContext, MaxPayloadBytes: MaxUpstreamWSFrameBytes})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.browser.Close() })
	return f
}

func (f *mobileBridgeFixture) read(t *testing.T) map[string]any {
	t.Helper()
	_ = f.browser.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, data, err := f.browser.ReadMessage()
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	var frame map[string]any
	_ = json.Unmarshal(data, &frame)
	return frame
}

func (f *mobileBridgeFixture) upstream(t *testing.T) string {
	t.Helper()
	select {
	case frame := <-f.upstreamFrames:
		return frame
	case <-time.After(3 * time.Second):
		t.Fatal("no upstream frame")
		return ""
	}
}

func (f *mobileBridgeFixture) connect(t *testing.T) map[string]any {
	t.Helper()
	if challenge := f.read(t); challenge["event"] != "connect.challenge" {
		t.Fatalf("first frame %v", challenge)
	}
	_ = f.browser.WriteText(`{"type":"req","id":"c1","method":"connect","params":{"role":"operator"}}`)
	return f.read(t)
}

func closeReason(t *testing.T, c *ws.Conn) string {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	for {
		if _, _, err := c.ReadMessage(); err != nil {
			var ce *ws.CloseError
			if errors.As(err, &ce) {
				return ce.Reason
			}
			return err.Error()
		}
	}
}

func TestMobileBridgeForwardsThePhonesOwnConnectAndHello(t *testing.T) {
	transport := &fakeMobileTransport{role: "operator"}
	f := newMobileBridgeFixture(t, transport)
	hello := f.connect(t)
	var sent map[string]any
	_ = json.Unmarshal([]byte(f.upstream(t)), &sent)
	if sent["prepared"] != true || transport.nonce != "n1" || sent["params"].(map[string]any)["device"] != nil {
		t.Fatalf("upstream connect %v nonce %q", sent, transport.nonce)
	}
	auth := hello["payload"].(map[string]any)["auth"].(map[string]any)
	if hello["accepted"] != true || auth["deviceToken"] != "native-device-token" {
		t.Fatalf("hello %v", hello)
	}

	_ = f.browser.WriteText(`{"type":"req","id":"d1","method":"desktop.observe","params":{}}`)
	desktop := f.read(t)
	path, _ := desktop["payload"].(map[string]any)["wsPath"].(string)
	if !strings.HasPrefix(path, "/g/gw-1/openclaw/mobile/enrollment/desktop/observe?token=") || strings.Contains(path, "native") {
		t.Fatalf("desktop observer result %v", desktop)
	}

	transport.mu.Lock()
	transport.rejectAuth = true
	transport.mu.Unlock()
	if reason := closeReason(t, f.browser); reason != "capability-revoked" {
		t.Fatalf("close %q", reason)
	}
}

func TestMobileBridgeDropsGatewayEventsBeforeTheHandshake(t *testing.T) {
	f := newMobileBridgeFixture(t, &fakeMobileTransport{role: "operator"})
	hello := f.connect(t)
	if hello["event"] == "private-before-auth" || hello["id"] != "c1" {
		t.Fatalf("frame after connect %v", hello)
	}
}

func TestMobileBridgeRefusesARejectedConnect(t *testing.T) {
	f := newMobileBridgeFixture(t, &fakeMobileTransport{role: "node", connectErr: errors.New("mobile-key-mismatch")})
	reply := f.connect(t)
	details, _ := reply["error"].(map[string]any)["details"].(map[string]any)
	if reply["ok"] != false || details["code"] != "AUTH_BOOTSTRAP_TOKEN_INVALID" {
		t.Fatalf("reply %v", reply)
	}
	if reason := closeReason(t, f.browser); reason != "mobile-connect-rejected" {
		t.Fatalf("close %q", reason)
	}
	select {
	case frame := <-f.upstreamFrames:
		t.Fatalf("connect reached the gateway: %s", frame)
	default:
	}
}

func TestMobileBridgePassesANodesFramesThroughAfterTheHandshake(t *testing.T) {
	f := newMobileBridgeFixture(t, &fakeMobileTransport{role: "node"})
	f.connect(t)
	f.upstream(t)
	frame := `{"type":"event","event":"node.invoke.result","payload":{"id":"x"}}`
	_ = f.browser.WriteText(frame)
	if got := f.upstream(t); got != frame {
		t.Fatalf("node frame %s", got)
	}
}

func TestMobileBridgeClosesWhenTheTransportRejectsAFrame(t *testing.T) {
	f := newMobileBridgeFixture(t, &fakeMobileTransport{role: "operator", rejectHello: true})
	if challenge := f.read(t); challenge["event"] != "connect.challenge" {
		t.Fatalf("first frame %v", challenge)
	}
	_ = f.browser.WriteText(`{"type":"req","id":"c1","method":"connect","params":{}}`)
	if reason := closeReason(t, f.browser); !strings.Contains(reason, "transport-rejected") {
		t.Fatalf("close %q", reason)
	}
}

func TestMobileBridgeMapsThePhonesSessionKeysBothWays(t *testing.T) {
	transport := &fakeMobileTransport{role: "operator"}
	f := newMobileBridgeFixture(t, transport)
	f.connect(t)
	f.upstream(t)
	_ = f.browser.WriteText(`{"type":"req","id":"r1","method":"chat.history","params":{"sessionKey":"main"}}`)
	if sent := f.upstream(t); !strings.Contains(sent, `"sessionKey":"agent:coach:canonical"`) {
		t.Fatalf("gateway received %s", sent)
	}
	if reply := f.read(t); reply["payload"].(map[string]any)["sessionKey"] != "main" {
		t.Fatalf("phone received %v", reply)
	}
	_ = f.browser.WriteText(`{"type":"req","id":"r2","method":"chat.history","params":{"sessionKey":"refused"}}`)
	if reply := f.read(t); reply["ok"] != false || reply["id"] != "r2" {
		t.Fatalf("refused request reply %v", reply)
	}
	transport.mu.Lock()
	defer transport.mu.Unlock()
	if strings.Join(transport.observed, ",") != "chat.history" {
		t.Fatalf("observed %v", transport.observed)
	}
}

func TestMobileBridgeInstallsOnlyTheHelloTheTransportAccepted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		transport := &fakeMobileTransport{role: "operator", replaceHello: true}
		f := newMobileBridgeFixture(t, transport)
		reply := f.connect(t)
		if reply["ok"] != false {
			t.Fatalf("phone received %v", reply)
		}
		_ = f.browser.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
		if _, data, err := f.browser.ReadMessage(); err == nil {
			t.Fatalf("phone received %s after a replaced hello", data)
		}
	})
}

func TestMobileBridgeClosesAPhoneThatStopsReading(t *testing.T) {
	transport := &fakeMobileTransport{role: "operator", writeTimeout: 100 * time.Millisecond}
	f := newMobileBridgeFixture(t, transport)
	f.connect(t)
	_ = f.browser.WriteText(`{"type":"req","id":"d1","method":"desktop.observe","params":{}}`)
	select {
	case <-f.upstreamClosed:
	case <-time.After(2 * time.Second):
		t.Fatal("a phone that stopped reading kept its gateway connection open")
	}
}

func TestMobileBridgeRefusesAPhonesWritesWhileTheWorkspaceIsNotServing(t *testing.T) {
	transport := &fakeMobileTransport{role: "operator", notServing: true}
	f := newMobileBridgeFixture(t, transport)
	f.connect(t)
	f.upstream(t)
	_ = f.browser.WriteText(`{"type":"req","id":"w1","method":"chat.send","params":{"sessionKey":"main","message":"hi"}}`)
	reply := f.read(t)
	if reply["id"] != "w1" || reply["ok"] != false || !strings.Contains(fmt.Sprint(reply["error"]), "workspace-not-serving") {
		t.Fatalf("write while not serving: %v", reply)
	}
	_ = f.browser.WriteText(`{"type":"req","id":"r1","method":"status","params":{}}`)
	if sent := f.upstream(t); !strings.Contains(sent, `"id":"r1"`) {
		t.Fatalf("gateway received %s, want the read", sent)
	}
}

func TestMobileBridgeHoldsAnOperatorPhoneToTheBrowserFrameLimit(t *testing.T) {
	transport := &fakeMobileTransport{role: "operator"}
	f := newMobileBridgeFixture(t, transport)
	f.connect(t)
	f.upstream(t)
	pad := strings.Repeat("x", MaxBrowserWSFrameBytes)
	_ = f.browser.WriteText(`{"type":"req","id":"big","method":"status","params":{"pad":"` + pad + `"}}`)
	if reason := closeReason(t, f.browser); reason != "invalid-dashboard-frame" {
		t.Fatalf("close %q", reason)
	}
}

package webauthn

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/ws"
)

func TestPasskeyProtocolAndValidation(t *testing.T) {
	req := Request{
		Origin:  "https://example.com",
		RpID:    "example.com",
		Kind:    KindGet,
		Options: map[string]any{"challenge": "abc"},
	}
	text, err := EncodePasskeyMessage(LinkMessage{Type: "request", ID: 1, Request: &req})
	if err != nil {
		t.Fatalf("encode request: %v", err)
	}
	dec, err := DecodePasskeyMessage(text)
	if err != nil || dec.Type != "request" || dec.ID != 1 || dec.Request.RpID != "example.com" {
		t.Fatalf("decode request: %+v err=%v", dec, err)
	}

	fail := NewFailureResponse("NotAllowedError", "denied")
	failText, err := EncodePasskeyMessage(LinkMessage{Type: "response", ID: 1, Response: &fail})
	if err != nil {
		t.Fatalf("encode failure: %v", err)
	}
	decFail, err := DecodePasskeyMessage(failText)
	if err != nil || decFail.Response == nil || decFail.Response.OK || decFail.Response.Error.Name != "NotAllowedError" {
		t.Fatalf("decode failure: %+v err=%v", decFail, err)
	}

	builtReq, builtFail := BuildWebAuthnRequest("http://example.com", bindingPayload{Seq: 1, Kind: KindGet, Options: map[string]any{}})
	if builtReq != nil || builtFail == nil || builtFail.Error.Name != "NotAllowedError" {
		t.Fatalf("expected https rejection, got req=%v fail=%v", builtReq, builtFail)
	}

	builtReq, builtFail = BuildWebAuthnRequest("https://app.example.com:8443/login", bindingPayload{Seq: 1, Kind: KindCreate, Options: map[string]any{"rp": map[string]any{"id": "Example.COM"}}})
	if builtFail != nil || builtReq.Origin != "https://app.example.com:8443" || builtReq.RpID != "example.com" {
		t.Fatalf("unexpected build result: req=%+v fail=%+v", builtReq, builtFail)
	}

	if src := PageScriptSource(""); !strings.Contains(src, BindingName) || strings.Contains(src, "//") {
		t.Fatalf("unexpected page script source")
	}
}

func TestPasskeyLinkHostOverPipe(t *testing.T) {
	host := NewPasskeyLinkHost(PasskeyLinkHostOptions{MaxInFlight: 2, Timeout: time.Second})
	if resp := host.Request(context.Background(), Request{Origin: "https://example.com", RpID: "example.com", Kind: KindGet, Options: map[string]any{}}); resp.OK || resp.Error.Name != "NotAllowedError" {
		t.Fatalf("expected disconnected failure, got %+v", resp)
	}

	ln := ws.NewPipeListener()
	defer ln.Close()
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := ws.Accept(w, r, ws.AcceptOptions{})
		if err != nil {
			return
		}
		host.Attach(NewWSPasskeySocket(c))
	})}
	go srv.Serve(ln)
	defer srv.Close()

	client, _, err := ws.Dial(context.Background(), "ws://pipe.local/passkeys", ws.DialOptions{DialContext: ln.DialContext})
	if err != nil {
		t.Fatalf("dial ws: %v", err)
	}
	defer client.Close()

	hello, _ := EncodePasskeyMessage(LinkMessage{Type: "hello", PlatformAuthenticator: ptrBool(true)})
	_ = client.WriteText(hello)

	for i := 0; i < 40 && !host.PlatformAuthenticator(); i++ {
		time.Sleep(5 * time.Millisecond)
	}
	if !host.Connected() || !host.PlatformAuthenticator() {
		t.Fatalf("expected connected platform authenticator")
	}

	go func() {
		for {
			_, raw, err := client.ReadMessage()
			if err != nil {
				return
			}
			msg, err := DecodePasskeyMessage(string(raw))
			if err != nil {
				continue
			}
			if msg.Type == "request" {
				okResp := Response{OK: true, Credential: map[string]any{"id": "cred-1"}}
				out, _ := EncodePasskeyMessage(LinkMessage{Type: "response", ID: msg.ID, Response: &okResp})
				_ = client.WriteText(out)
			}
		}
	}()

	resp := host.Request(context.Background(), Request{
		Origin:  "https://example.com",
		RpID:    "example.com",
		Kind:    KindGet,
		Options: map[string]any{"challenge": "xyz"},
	})
	if !resp.OK || resp.Credential["id"] != "cred-1" {
		t.Fatalf("unexpected passkey response: %+v", resp)
	}
}

func ptrBool(v bool) *bool { return &v }

func TestWebAuthnCdpProxy(t *testing.T) {
	pipeLn := ws.NewPipeListener()
	defer pipeLn.Close()

	var cdpConn *ws.Conn
	var cdpMu sync.Mutex
	deliveredCh := make(chan string, 4)

	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/json/version":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"webSocketDebuggerUrl":"ws://pipe.local/devtools/browser/1"}`))
		case "/devtools/browser/1":
			c, err := ws.Accept(w, r, ws.AcceptOptions{})
			if err != nil {
				return
			}
			cdpMu.Lock()
			cdpConn = c
			cdpMu.Unlock()
			go func() {
				for {
					_, msg, err := c.ReadMessage()
					if err != nil {
						return
					}
					var cmd map[string]any
					if json.Unmarshal(msg, &cmd) != nil {
						continue
					}
					method, _ := cmd["method"].(string)
					id := cmd["id"]
					sid, _ := cmd["sessionId"].(string)
					switch method {
					case "Target.setAutoAttach":
						if sid == "" {
							ev1, _ := json.Marshal(map[string]any{
								"method": "Target.attachedToTarget",
								"params": map[string]any{
									"sessionId":  "sess-1",
									"targetInfo": map[string]any{"type": "page"},
								},
							})
							_ = c.WriteText(string(ev1))
							ev2, _ := json.Marshal(map[string]any{
								"sessionId": "sess-1",
								"method":    "Runtime.executionContextCreated",
								"params": map[string]any{
									"context": map[string]any{
										"id":     10,
										"origin": "https://login.example.com",
										"auxData": map[string]any{
											"isDefault": true,
											"frameId":   "frame-1",
										},
									},
								},
							})
							_ = c.WriteText(string(ev2))
						}
					case "Page.getPermissionsPolicyState":
						res, _ := json.Marshal(map[string]any{
							"id":     id,
							"result": map[string]any{"states": []map[string]any{{"feature": "publickey-credentials-get", "allowed": true}}},
						})
						_ = c.WriteText(string(res))
					case "Page.getFrameTree":
						res, _ := json.Marshal(map[string]any{
							"id": id,
							"result": map[string]any{
								"frameTree": map[string]any{
									"frame": map[string]any{"id": "frame-1", "securityOrigin": "https://login.example.com"},
								},
							},
						})
						_ = c.WriteText(string(res))
					case "Runtime.callFunctionOn":
						deliveredCh <- string(msg)
					}
				}
			}()
		}
	})}
	go srv.Serve(pipeLn)
	defer srv.Close()

	httpClient := &http.Client{Transport: &http.Transport{DialContext: pipeLn.DialContext}}
	proxy := NewCdpProxy(CdpProxyOptions{
		CdpURL:            "http://pipe.local",
		HTTPClient:        httpClient,
		PlatformAvailable: func() bool { return true },
		Connect: func(ctx context.Context, wsURL string) (CdpSocket, error) {
			return DialWSCdpSocket(ctx, wsURL, ws.DialOptions{DialContext: pipeLn.DialContext})
		},
		Handle: func(ctx context.Context, req Request) Response {
			return Response{OK: true, Credential: map[string]any{"id": "pk-1", "rpId": req.RpID}}
		},
	})
	proxy.Start()
	defer proxy.Stop()

	for i := 0; i < 40 && !proxy.Connected(); i++ {
		time.Sleep(5 * time.Millisecond)
	}
	if !proxy.Connected() {
		t.Fatalf("expected CDP proxy connected")
	}

	time.Sleep(25 * time.Millisecond)
	cdpMu.Lock()
	c := cdpConn
	cdpMu.Unlock()
	if c == nil {
		t.Fatalf("expected server cdp connection")
	}

	bindingCall, _ := json.Marshal(map[string]any{
		"sessionId": "sess-1",
		"method":    "Runtime.bindingCalled",
		"params": map[string]any{
			"name":               BindingName,
			"executionContextId": 10,
			"payload":            `{"seq":1,"kind":"get","options":{"challenge":"abc"}}`,
		},
	})
	_ = c.WriteText(string(bindingCall))

	select {
	case out := <-deliveredCh:
		if !strings.Contains(out, `"pk-1"`) || !strings.Contains(out, `"login.example.com"`) {
			t.Fatalf("unexpected delivered response: %s", out)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for Runtime.callFunctionOn delivery")
	}
}

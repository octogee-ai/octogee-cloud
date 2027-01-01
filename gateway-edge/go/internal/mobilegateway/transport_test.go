package mobilegateway

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/openclawcontrol"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/openclawrpc"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/ws"
)

const nativeNonce = "native-nonce"

type pairingBroker struct {
	mu            sync.Mutex
	binding       Binding
	ops           []string
	fields        map[string]map[string]any
	anyEnrollment bool
}

func (b *pairingBroker) Call(_ context.Context, op, id string, fields map[string]any) (*Binding, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.ops = append(b.ops, op)
	b.fields[op] = fields
	if op == "inspect" && b.anyEnrollment {
		out := b.binding
		out.ID = id
		return &out, nil
	}
	if id != b.binding.ID || b.binding.State == "revoked" {
		return nil, errors.New("mobile-broker-404")
	}
	switch op {
	case "reserve":
		b.binding.State, b.binding.DeviceID, b.binding.PublicKey = "reserved", fields["deviceId"].(string), fields["publicKey"].(string)
	case "commit":
		b.binding.State, b.binding.HTTPTokens, b.binding.NodeTokenIssuedAtMs = "awaiting-operator", fields["httpTokens"].([]HTTPToken), fields["nodeTokenIssuedAtMs"].(int64)
	case "active":
		b.binding.State = "active"
	case "revoke":
		b.binding.State = "revoked"
	case "tokens":
		if v, ok := fields["httpTokens"].([]HTTPToken); ok {
			b.binding.HTTPTokens = v
		}
		if v, ok := fields["nodeTokenIssuedAtMs"].(int64); ok {
			b.binding.NodeTokenIssuedAtMs = v
		}
	case "session":
		if !strings.HasPrefix(fields["agentId"].(string), "octogee-"+b.binding.WorkspaceSlug+"-") {
			return nil, errors.New("mobile-agent-forbidden")
		}
		out := b.binding
		out.ResolvedSessionKey = "agent:" + fields["agentId"].(string) + ":mattermost:group:" + strings.Repeat("c", 26)
		return &out, nil
	}
	out := b.binding
	return &out, nil
}

func (b *pairingBroker) calls() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.Join(b.ops, ",")
}

func (b *pairingBroker) callFields(op string) map[string]any {
	b.mu.Lock()
	defer b.mu.Unlock()
	return maps.Clone(b.fields[op])
}

type pairingFixture struct {
	t           *testing.T
	broker      *pairingBroker
	key         phoneKey
	mu          sync.Mutex
	paired      []any
	omitHandoff bool
	connects    chan map[string]any
	pairLists   int
	requests    chan map[string]any
	withhold    bool
	unanswered  atomic.Bool
	rotation    chan struct{}
	browserLn   *ws.PipeListener
}

func newPairingFixture(t *testing.T) *pairingFixture {
	return newPairingFixtureTimed(t, 20*time.Millisecond, 0)
}

func newPairingFixtureChecking(t *testing.T, every time.Duration) *pairingFixture {
	return newPairingFixtureTimed(t, every, 0)
}

func newPairingFixtureWith(t *testing.T, rpcTimeout time.Duration) *pairingFixture {
	return newPairingFixtureTimed(t, 20*time.Millisecond, rpcTimeout)
}

func newPairingFixtureTimed(t *testing.T, every, rpcTimeout time.Duration) *pairingFixture {
	enrollments := NewEnrollments()
	enrollments.checkEvery = every
	f := &pairingFixture{
		t:   t,
		key: newPhoneKey(t),
		broker: &pairingBroker{fields: map[string]map[string]any{}, binding: Binding{
			ID: enrollmentID, UID: "owner", GatewayID: "walter", WorkspaceSlug: "walter", State: "pending",
			BootstrapHash: Digest("bootstrap"), HTTPTokens: []HTTPToken{},
		}},
		connects: make(chan map[string]any, 8),
		requests: make(chan map[string]any, 8),
	}
	native := ws.NewPipeListener()
	t.Cleanup(func() { _ = native.Close() })
	nativeSrv := &http.Server{Handler: http.HandlerFunc(f.serveNative)}
	go func() { _ = nativeSrv.Serve(native) }()
	t.Cleanup(func() { _ = nativeSrv.Close() })

	env := map[string]string{
		"GATEWAY_CLASS": "isolated", "OPENCLAW_CONTROL_IDENTITY": "per-user", "API_PUBLIC_URL": "https://api.example.test",
		"OPENCLAW_GATEWAY_TOKEN": "gateway-token-secret",
	}
	surface, err := openclawcontrol.NewSurface(openclawcontrol.SurfaceOptions{
		GatewayID: "walter", RevisionID: "walter", GatewayClass: "isolated",
		AppOrigin: "https://app.example.test", APIOrigin: "https://api.example.test",
		UpstreamBase: &url.URL{Scheme: "http", Host: "127.0.0.1:18789"},
		DialContext:  native.DialContext, AuthInterval: every, RPCTimeout: rpcTimeout,
		Getenv: func(k string) string { return env[k] },
	})
	if err != nil {
		t.Fatal(err)
	}
	router := ws.NewUpgradeRouter()
	AttachSocket(router, SocketOptions{
		GatewayID: "walter", Getenv: func(k string) string { return env[k] }, Broker: f.broker, Surface: surface, Enrollments: enrollments,
		RPC: func(_ context.Context, method string, _ map[string]any) (json.RawMessage, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.pairLists++
			return json.Marshal(map[string]any{"paired": f.paired})
		},
	})
	f.browserLn = ws.NewPipeListener()
	t.Cleanup(func() { _ = f.browserLn.Close() })
	edge := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.URL.Path = strings.TrimPrefix(r.URL.Path, "/api/g/walter")
		if !router.Dispatch(w, r) {
			http.NotFound(w, r)
		}
	})}
	go func() { _ = edge.Serve(f.browserLn) }()
	t.Cleanup(func() { _ = edge.Close() })
	return f
}

func (f *pairingFixture) serveNative(w http.ResponseWriter, r *http.Request) {
	c, err := ws.Accept(w, r, ws.AcceptOptions{MaxPayloadBytes: openclawcontrol.MaxUpstreamWSFrameBytes})
	if err != nil {
		return
	}
	defer c.Close()
	if r.URL.Path == "/desktop/observe" {
		if r.URL.RawQuery != "token=native" {
			return
		}
		for {
			op, data, err := c.ReadMessage()
			if err != nil {
				return
			}
			if op == ws.OpcodeBinary {
				_ = c.WriteBinary(data)
			}
		}
	}
	_ = c.WriteText(`{"type":"event","event":"connect.challenge","payload":{"nonce":"` + nativeNonce + `"}}`)
	_ = c.WriteText(`{"type":"event","event":"private-before-auth","payload":{"secret":"must-not-leak"}}`)
	for {
		_, data, err := c.ReadMessage()
		if err != nil {
			return
		}
		var frame map[string]any
		_ = json.Unmarshal(data, &frame)
		if frame["method"] != "connect" {
			if f.unanswered.Load() {
				continue
			}
			f.answer(c, frame)
			continue
		}
		f.connects <- frame
		p := frame["params"].(map[string]any)
		d := p["device"].(map[string]any)
		auth := map[string]any{"role": p["role"], "issuedAtMs": 1, "scopes": []any{}}
		if p["role"] == "node" {
			f.mu.Lock()
			f.paired = []any{map[string]any{"deviceId": d["id"], "publicKey": d["publicKey"], "roles": []any{"node", "operator"},
				"tokens": []any{map[string]any{"role": "node", "createdAtMs": 1}, map[string]any{"role": "operator", "createdAtMs": 1}}}}
			f.mu.Unlock()
			auth["deviceToken"] = "node-token"
			if !f.omitHandoff {
				auth["deviceTokens"] = []any{map[string]any{"role": "operator", "deviceToken": "operator-token", "issuedAtMs": 1, "scopes": []any{"operator.admin"}}}
			}
		} else {
			auth["scopes"] = []any{"operator.admin"}
		}
		hello, _ := json.Marshal(map[string]any{"type": "res", "id": frame["id"], "ok": true, "payload": map[string]any{
			"type": "hello-ok", "protocol": 4, "auth": auth, "features": map[string]any{"methods": []any{"health", "chat.send"}},
		}})
		_ = c.WriteText(string(hello))
	}
}

func (f *pairingFixture) open(path string, header http.Header) (*ws.Conn, *http.Response, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	return ws.Dial(ctx, "ws://pipe.local"+path, ws.DialOptions{Headers: header, DialContext: f.browserLn.DialContext, MaxPayloadBytes: openclawcontrol.MaxUpstreamWSFrameBytes})
}

func phoneConnect(k phoneKey, role, nonce, credential, value string) map[string]any {
	mode := map[string]string{"node": "node", "operator": "ui"}[role]
	frame := connectFrame(k, role, nonce, time.Now())
	payload := openclawrpc.BuildDeviceAuthPayloadV3(openclawrpc.DeviceAuthPayloadV3Params{
		DeviceID: k.deviceID, ClientID: "openclaw-ios", ClientMode: mode, Role: role, SignedAtMs: int64(device(frame)["signedAt"].(float64)),
		Token: value, Nonce: nonce, Platform: "ios", DeviceFamily: "iPhone",
	})
	params(frame)["auth"] = map[string]any{credential: value}
	device(frame)["signature"] = k.sign(payload)
	return frame
}

func readFrame(t *testing.T, c *ws.Conn) map[string]any {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, data, err := c.ReadMessage()
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	var frame map[string]any
	_ = json.Unmarshal(data, &frame)
	return frame
}

func closedWith(t *testing.T, c *ws.Conn) string {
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

func (f *pairingFixture) connect(frame map[string]any) (*ws.Conn, map[string]any) {
	f.t.Helper()
	c, _, err := f.open("/api/g/walter/openclaw/mobile/"+enrollmentID, nil)
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { _ = c.Close() })
	if challenge := readFrame(f.t, c); challenge["event"] != "connect.challenge" {
		f.t.Fatalf("first frame %v", challenge)
	}
	raw, _ := json.Marshal(frame)
	_ = c.WriteText(string(raw))
	return c, readFrame(f.t, c)
}

func TestMobileSocketPairsAPhoneThroughItsNodeAndOperatorConnections(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newPairingFixture(t)
		nodeFrame := phoneConnect(f.key, "node", nativeNonce, "bootstrapToken", "bootstrap")
		_, hello := f.connect(nodeFrame)
		payload := hello["payload"].(map[string]any)
		if payload["controlUiBasePath"] != publicBase || payload["controlUiUrl"] != "https://api.example.test"+publicBase ||
			payload["auth"].(map[string]any)["deviceToken"] != "node-token" {
			t.Fatalf("node hello %v", hello)
		}
		forwarded := <-f.connects
		if device(forwarded)["signature"] != device(nodeFrame)["signature"] || params(forwarded)["auth"].(map[string]any)["bootstrapToken"] != "bootstrap" {
			t.Fatalf("gateway received %v", forwarded)
		}
		if ops := f.broker.calls(); ops != "inspect,authorize,reserve,commit" {
			t.Fatalf("broker calls %s", ops)
		}
		committed := f.broker.callFields("commit")
		if tokens := committed["httpTokens"].([]HTTPToken); len(tokens) != 1 || tokens[0].Hash != Digest("operator-token") || committed["nodeTokenIssuedAtMs"] != int64(1) {
			t.Fatalf("commit %v", committed)
		}

		operator, hello := f.connect(phoneConnect(f.key, "operator", nativeNonce, "deviceToken", "operator-token"))
		if state := f.state(); hello["ok"] != true || state != "active" {
			t.Fatalf("operator hello %v state %s", hello, state)
		}

		f.mu.Lock()
		f.paired = []any{}
		f.mu.Unlock()
		if reason := closedWith(t, operator); reason != "capability-revoked" && reason != "mobile-device-revoked" {
			t.Fatalf("close %q", reason)
		}
		if state := f.state(); state != "revoked" {
			t.Fatalf("state %s", state)
		}
	})
}

func TestMobileSocketRefusesAConnectThatDoesNotProveTheEnrollment(t *testing.T) {
	for name, tc := range map[string]struct {
		frame  func(f *pairingFixture) map[string]any
		mutate func(f *pairingFixture)
	}{
		"wrong bootstrap token": {frame: func(f *pairingFixture) map[string]any {
			return phoneConnect(f.key, "node", nativeNonce, "bootstrapToken", "another-bootstrap")
		}},
		"another device after reservation": {
			frame: func(f *pairingFixture) map[string]any {
				return phoneConnect(f.key, "node", nativeNonce, "bootstrapToken", "bootstrap")
			},
			mutate: func(f *pairingFixture) {
				other := newPhoneKey(f.t)
				f.broker.binding.State, f.broker.binding.DeviceID, f.broker.binding.PublicKey = "awaiting-operator", other.deviceID, other.public
				f.broker.binding.NodeTokenIssuedAtMs, f.broker.binding.HTTPTokens = 1, []HTTPToken{{Hash: Digest("operator-token"), IssuedAtMs: 1}}
				f.paired = []any{map[string]any{"deviceId": other.deviceID, "publicKey": other.public, "roles": []any{"node", "operator"},
					"tokens": []any{map[string]any{"role": "node", "createdAtMs": 1}, map[string]any{"role": "operator", "createdAtMs": 1}}}}
			},
		},
		"replayed challenge": {frame: func(f *pairingFixture) map[string]any {
			return phoneConnect(f.key, "node", "an-earlier-nonce", "bootstrapToken", "bootstrap")
		}},
		"forged signature": {frame: func(f *pairingFixture) map[string]any {
			frame := phoneConnect(f.key, "node", nativeNonce, "bootstrapToken", "bootstrap")
			device(frame)["signature"] = newPhoneKey(f.t).sign("forged")
			return frame
		}},
		"operator before pairing": {frame: func(f *pairingFixture) map[string]any {
			return phoneConnect(f.key, "operator", nativeNonce, "bootstrapToken", "bootstrap")
		}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPairingFixture(t)
			if tc.mutate != nil {
				tc.mutate(f)
			}
			c, reply := f.connect(tc.frame(f))
			details, _ := reply["error"].(map[string]any)["details"].(map[string]any)
			if reply["ok"] != false || details["code"] != "AUTH_BOOTSTRAP_TOKEN_INVALID" {
				t.Fatalf("reply %v", reply)
			}
			if reason := closedWith(t, c); reason != "mobile-connect-rejected" {
				t.Fatalf("close %q", reason)
			}
			if strings.Contains(f.broker.calls(), "reserve") || len(f.connects) != 0 {
				t.Fatalf("broker %s, gateway connects %d", f.broker.calls(), len(f.connects))
			}
		})
	}
}

func TestMobileSocketEndsAnInterruptedSetup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newPairingFixture(t)
		f.omitHandoff = true
		c, reply := f.connect(phoneConnect(f.key, "node", nativeNonce, "bootstrapToken", "bootstrap"))
		if reply["ok"] != false || !strings.Contains(reply["error"].(map[string]any)["message"].(string), "Create a new QR code") {
			t.Fatalf("reply %v", reply)
		}
		if reason := closedWith(t, c); reason != "mobile-setup-interrupted" {
			t.Fatalf("close %q", reason)
		}
		if strings.Contains(f.broker.calls(), "commit") {
			t.Fatalf("broker %s", f.broker.calls())
		}
	})
}

func TestMobileSocketRefusesUpgradesOutsideAnEnrollment(t *testing.T) {
	f := newPairingFixture(t)
	for name, tc := range map[string]struct {
		path   string
		header http.Header
		status int
	}{
		"another site":       {path: "/api/g/walter/openclaw/mobile/" + enrollmentID, header: http.Header{"Origin": {"https://elsewhere.test"}}, status: http.StatusForbidden},
		"unknown enrollment": {path: "/api/g/walter/openclaw/mobile/3b7d671e-180d-4dab-a486-5224ad783155", status: http.StatusUnauthorized},
		"malformed id":       {path: "/api/g/walter/openclaw/mobile/not-an-id", status: http.StatusUnauthorized},
	} {
		t.Run(name, func(t *testing.T) {
			_, resp, err := f.open(tc.path, tc.header)
			if err == nil || resp == nil || resp.StatusCode != tc.status {
				t.Fatalf("upgrade %v %v", resp, err)
			}
		})
	}
	c, _, err := f.open("/api/g/walter/openclaw/mobile/"+enrollmentID+"/status", nil)
	if err != nil {
		t.Fatal(err)
	}
	if reason := closedWith(t, c); reason != "invalid-mobile-path" {
		t.Fatalf("close %q", reason)
	}
}

func (f *pairingFixture) answer(c *ws.Conn, frame map[string]any) {
	f.requests <- frame
	p, _ := frame["params"].(map[string]any)
	payload := map[string]any{"ok": true}
	switch frame["method"] {
	case "desktop.observe":
		payload = map[string]any{"transport": "rfb", "wsPath": "/desktop/observe?token=native", "expiresAtMs": 4102444800000}
	case "chat.history":
		payload = map[string]any{"sessionKey": p["sessionKey"], "sessions": []any{map[string]any{"key": p["sessionKey"]}}}
	case "device.token.rotate":
		f.mu.Lock()
		for _, tok := range f.paired[0].(map[string]any)["tokens"].([]any) {
			if tok.(map[string]any)["role"] == p["role"] {
				tok.(map[string]any)["rotatedAtMs"] = 2
			}
		}
		f.mu.Unlock()
		if f.rotation != nil {
			<-f.rotation
		}
		payload = map[string]any{"token": "rotated-" + p["role"].(string), "role": p["role"], "rotatedAtMs": 2, "scopes": []any{"operator.admin"}}
		if f.withhold {
			payload = map[string]any{"role": p["role"], "tokenDelivery": "withheld-cross-device"}
		}
	}
	reply, _ := json.Marshal(map[string]any{"type": "res", "id": frame["id"], "ok": true, "payload": payload})
	_ = c.WriteText(string(reply))
}

package openclawrpc

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/ws"
)

func TestNativeUserSocketsWaitForThisBootsWorkspaceIdentities(t *testing.T) {
	errDialed := errors.New("dialed")
	for _, tc := range []struct {
		name       string
		boot       string
		ready      string
		wantDialed bool
	}{
		{name: "ready for this boot", boot: "boot-2", ready: "boot-2", wantDialed: true},
		{name: "ready from an earlier boot", boot: "boot-2", ready: "boot-1"},
		{name: "not ready", boot: "boot-2"},
		{name: "no boot recorded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if tc.boot != "" {
				if err := os.WriteFile(filepath.Join(dir, "workspace-identity-boot"), []byte(tc.boot), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if tc.ready != "" {
				if err := os.WriteFile(filepath.Join(dir, "workspace-identity-ready"), []byte(tc.ready), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			env := map[string]string{
				"GATEWAY_CLASS":             "isolated",
				"GATEWAY_ID":                "fixture",
				"OPENCLAW_CONTROL_IDENTITY": "per-user",
				"OPENCLAW_GATEWAY_TOKEN":    "fixture",
				"OPENCLAW_DIR":              dir,
				"API_PUBLIC_URL":            "https://app.example.test/",
			}
			dialed := false
			_, err := OpenNativeUserSocket(t.Context(), NativeUserSocketOptions{
				UID:       "fixture-user",
				GatewayID: "fixture",
				Getenv:    func(k string) string { return env[k] },
				DialContext: func(context.Context, string, string) (net.Conn, error) {
					dialed = true
					return nil, errDialed
				},
			})
			if dialed != tc.wantDialed {
				t.Fatalf("dialed = %v, want %v (err %v)", dialed, tc.wantDialed, err)
			}
			if err == nil {
				t.Fatal("expected an error from the fixture")
			}
		})
	}
}

func TestNativeUserSocketsDeclareRequestedClientCaps(t *testing.T) {
	for _, tc := range []struct {
		name string
		caps []string
		want any
	}{
		{name: "requested", caps: []string{"ui-commands"}, want: []any{"ui-commands"}},
		{name: "none"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for _, name := range []string{"workspace-identity-boot", "workspace-identity-ready"} {
				if err := os.WriteFile(filepath.Join(dir, name), []byte("boot-1"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			env := map[string]string{
				"GATEWAY_CLASS":             "isolated",
				"GATEWAY_ID":                "fixture",
				"OPENCLAW_CONTROL_IDENTITY": "per-user",
				"OPENCLAW_GATEWAY_TOKEN":    "fixture",
				"OPENCLAW_DIR":              dir,
				"API_PUBLIC_URL":            "https://app.example.test/",
			}
			ln := ws.NewPipeListener()
			defer ln.Close()
			connects := make(chan map[string]any, 1)
			srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := ws.Accept(w, r, ws.AcceptOptions{})
				if err != nil {
					return
				}
				defer conn.Close()
				_ = conn.WriteText(`{"type":"event","event":"connect.challenge","payload":{"nonce":"n1"}}`)
				for {
					_, data, err := conn.ReadMessage()
					if err != nil {
						return
					}
					var req struct {
						ID     string         `json:"id"`
						Method string         `json:"method"`
						Params map[string]any `json:"params"`
					}
					if json.Unmarshal(data, &req) == nil && req.Method == "connect" {
						connects <- req.Params
						_ = conn.WriteText(`{"type":"res","id":"` + req.ID + `","ok":true,"payload":{"type":"hello-ok","auth":{"scopes":["operator.read"]}}}`)
					}
				}
			})}
			go func() { _ = srv.Serve(ln) }()
			defer srv.Close()

			sock, err := OpenNativeUserSocket(t.Context(), NativeUserSocketOptions{
				UID:         "fixture-user",
				GatewayID:   "fixture",
				Getenv:      func(k string) string { return env[k] },
				DialContext: ln.DialContext,
				Caps:        tc.caps,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer sock.Close()
			params := <-connects
			if len(sock.Scopes) != 1 || !sock.Scopes["operator.read"] {
				t.Fatalf("expected only the granted read scope, got %v", sock.Scopes)
			}
			testNativeConnect(t, params)
			service, err := OpenUpstreamWithGatewayAuth(t.Context(), AuthenticatedUpstreamOptions{
				URL: "ws://localhost", ServiceClientIP: "10.1.1.1", DialContext: ln.DialContext,
				Getenv:   func(k string) string { return env[k] },
				Identity: mustFixtureIdentity(t),
			}, GatewayOpenClawAuth{Source: AuthSourceTrustedProxy})
			if err != nil {
				t.Fatal(err)
			}
			defer service.Close()
			for key := range <-connects {
				if key == "device" || key == "scopes" || key == "auth" {
					t.Fatalf("unexpected %s on service proxy", key)
				}
			}
			if got, ok := params["caps"]; tc.want == nil && ok || tc.want != nil && !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("connect caps = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestOpenNativeUserSocketRawConnDeliversResponsesDirectly(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"workspace-identity-boot", "workspace-identity-ready"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("boot-1"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	env := map[string]string{
		"GATEWAY_CLASS":             "isolated",
		"GATEWAY_ID":                "fixture",
		"OPENCLAW_CONTROL_IDENTITY": "per-user",
		"OPENCLAW_GATEWAY_TOKEN":    "fixture-token",
		"API_PUBLIC_URL":            "https://app.example.test/",
		"OPENCLAW_DIR":              dir,
	}
	ln := ws.NewPipeListener()
	defer ln.Close()
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := ws.Accept(w, r, ws.AcceptOptions{})
		if err != nil {
			return
		}
		defer conn.Terminate()
		_ = conn.WriteText(`{"type":"event","event":"connect.challenge","payload":{"nonce":"n1"}}`)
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
			switch req.Method {
			case "connect":
				_ = conn.WriteText(`{"type":"res","id":"` + req.ID + `","ok":true,"payload":{"type":"hello-ok","auth":{"scopes":["operator.admin"]}}}`)
			case "terminal.open":
				_ = conn.WriteText(`{"type":"res","id":"` + req.ID + `","ok":true,"payload":{"sessionId":"s1","agentId":"a1"}}`)
			}
		}
	})}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	sock, err := OpenNativeUserSocket(t.Context(), NativeUserSocketOptions{
		UID:         "fixture-user",
		GatewayID:   "fixture",
		Getenv:      func(k string) string { return env[k] },
		DialContext: ln.DialContext,
		RawConn:     true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sock.Close()
	if sock.RPC != nil {
		t.Fatalf("expected nil RPC for RawConn")
	}
	if err := sock.Conn.WriteText(`{"type":"req","id":"t-1","method":"terminal.open","params":{"cols":80,"rows":24}}`); err != nil {
		t.Fatal(err)
	}
	_, data, err := sock.Conn.ReadMessage()
	if err != nil {
		t.Fatalf("ReadMessage failed: %v", err)
	}
	if !strings.Contains(string(data), `"sessionId":"s1"`) {
		t.Fatalf("unexpected response frame: %s", string(data))
	}
}

func mustFixtureIdentity(t *testing.T) DeviceIdentity {
	t.Helper()
	identity, err := DeriveDeviceIdentity([]byte("fixture"), OpenClawDeviceSubject("fixture", "fixture-user"))
	if err != nil {
		t.Fatal(err)
	}
	return identity
}

func testNativeConnect(t *testing.T, params map[string]any) {
	t.Helper()
	if _, ok := params["auth"]; ok {
		t.Fatal("unexpected auth on native proxy")
	}
	wantScopes, _ := json.Marshal(FullOperatorScopes)
	gotScopes, _ := json.Marshal(params["scopes"])
	if string(wantScopes) != string(gotScopes) {
		t.Fatal("missing requested native scopes")
	}
	var device SignedDevicePayload
	b, _ := json.Marshal(params["device"])
	if json.Unmarshal(b, &device) != nil || device.SignedAt <= 0 {
		t.Fatal("missing signed device")
	}
	expected, err := SignConnectDevice(SignConnectDeviceParams{
		Identity: mustFixtureIdentity(t), ClientID: OpenClawControlUIClientID,
		ClientMode: "backend", Role: "operator", Scopes: FullOperatorScopes, Nonce: "n1",
		Platform: runtime.GOOS, SignedAtMs: device.SignedAt,
	})
	if err != nil || expected != device {
		t.Fatal("device does not match user, gateway and challenge")
	}
}

func TestEffectiveNativeScopes(t *testing.T) {
	for _, raw := range []string{`{}`, `{"auth":{}}`, `{"auth":{"scopes":null}}`, `{"auth":{"scopes":["operator.admin",null]}}`, `{"auth":{"scopes":[1]}}`} {
		if _, err := effectiveNativeScopes([]byte(raw)); err == nil {
			t.Fatalf("accepted malformed hello %s", raw)
		}
	}
	if scopes, err := effectiveNativeScopes([]byte(`{"auth":{"scopes":[]}}`)); err != nil || len(scopes) != 0 {
		t.Fatal("empty grant is valid")
	}
}

func TestDefaultDeviceIdentityReusedAcrossLocalRPCConnections(t *testing.T) {
	devTokenPath := filepath.Join(t.TempDir(), "device-token")
	env := map[string]string{
		"GATEWAY_ID":                         "gw-test",
		"OPENCLAW_GATEWAY_URL":               "http://127.0.0.1:18789",
		"OPENCLAW_GATEWAY_TOKEN":             "legacy-secret",
		"OPENCLAW_GATEWAY_DEVICE_TOKEN_PATH": devTokenPath,
	}
	var (
		mu             sync.Mutex
		pairedDeviceID string
		issuedToken    = "paired-device-token-1"
		mismatches     int
		deviceAuthHits int
		pairings       int
	)
	ln := ws.NewPipeListener()
	defer ln.Close()
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := ws.Accept(w, r, ws.AcceptOptions{})
		if err != nil {
			return
		}
		defer conn.Close()
		_ = conn.WriteText(`{"type":"event","event":"connect.challenge","payload":{"nonce":"n1"}}`)
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var req struct {
				ID     string         `json:"id"`
				Method string         `json:"method"`
				Params map[string]any `json:"params"`
			}
			if json.Unmarshal(data, &req) != nil {
				continue
			}
			switch req.Method {
			case "connect":
				authMap, _ := req.Params["auth"].(map[string]any)
				devMap, _ := req.Params["device"].(map[string]any)
				devID, _ := devMap["id"].(string)
				mu.Lock()
				switch {
				case authMap["deviceToken"] != nil:
					tok, _ := authMap["deviceToken"].(string)
					if tok != issuedToken || devID != pairedDeviceID {
						mismatches++
						mu.Unlock()
						_ = conn.WriteText(`{"type":"res","id":"` + req.ID + `","ok":false,"error":{"code":"UNAUTHORIZED","message":"device_token_mismatch"}}`)
						return
					}
					deviceAuthHits++
					mu.Unlock()
					_ = conn.WriteText(`{"type":"res","id":"` + req.ID + `","ok":true,"payload":{"type":"hello-ok"}}`)
				case authMap["bootstrapToken"] == "boot-1":
					pairedDeviceID = devID
					pairings++
					mu.Unlock()
					_ = conn.WriteText(`{"type":"res","id":"` + req.ID + `","ok":true,"payload":{"type":"hello-ok","auth":{"deviceToken":"` + issuedToken + `","role":"operator","scopes":["operator.admin"]}}}`)
				case authMap["token"] == "legacy-secret":
					mu.Unlock()
					_ = conn.WriteText(`{"type":"res","id":"` + req.ID + `","ok":true,"payload":{"type":"hello-ok"}}`)
				default:
					mu.Unlock()
					_ = conn.WriteText(`{"type":"res","id":"` + req.ID + `","ok":false,"error":{"code":"UNAUTHORIZED","message":"bad auth"}}`)
					return
				}
			case "device.pair.setupCode":
				setupPayload, _ := json.Marshal(map[string]any{
					"url":            "ws://127.0.0.1:18789",
					"bootstrapToken": "boot-1",
					"expiresAtMs":    time.Now().Add(time.Minute).UnixMilli(),
				})
				code := base64.RawURLEncoding.EncodeToString(setupPayload)
				_ = conn.WriteText(`{"type":"res","id":"` + req.ID + `","ok":true,"payload":{"setupCode":"` + code + `","access":"full"}}`)
			case "status":
				_ = conn.WriteText(`{"type":"res","id":"` + req.ID + `","ok":true,"payload":{"ok":true}}`)
			}
		}
	})}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	for i := range 2 {
		client, err := OpenLocalRPC(t.Context(), "gw-test", func(k string) string { return env[k] }, ln.DialContext, 5*time.Second)
		if err != nil {
			t.Fatalf("call %d OpenLocalRPC: %v", i, err)
		}
		if _, err := client.Call(t.Context(), "status", map[string]any{}); err != nil {
			client.Close()
			t.Fatalf("call %d status: %v", i, err)
		}
		client.Close()
	}

	mu.Lock()
	defer mu.Unlock()
	if mismatches != 0 {
		t.Fatalf("expected 0 device_token_mismatch errors across OpenLocalRPC calls, got %d", mismatches)
	}
	if pairings != 1 || deviceAuthHits != 1 {
		t.Fatalf("expected 1 initial pairing and 1 reused device-token auth, got pairings=%d deviceAuthHits=%d", pairings, deviceAuthHits)
	}
}

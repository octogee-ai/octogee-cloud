package openclawrpc

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/ws"
)

func TestDeriveDeviceIdentityDeterministicAndValid(t *testing.T) {
	id1, err := DeriveDeviceIdentity([]byte("secret-key"), OpenClawDeviceSubject("gw-1", "u1"))
	if err != nil {
		t.Fatal(err)
	}
	id2, err := DeriveDeviceIdentity([]byte("secret-key"), OpenClawDeviceSubject("gw-1", "u1"))
	if err != nil {
		t.Fatal(err)
	}
	if id1.DeviceID != id2.DeviceID || len(id1.DeviceID) != 64 {
		t.Fatalf("expected deterministic 64-char hex deviceId, got %q vs %q", id1.DeviceID, id2.DeviceID)
	}
	signed, err := SignConnectDevice(SignConnectDeviceParams{
		Identity:   id1,
		ClientID:   OpenClawControlUIClientID,
		ClientMode: OpenClawControlUIClientMode,
		Role:       "operator",
		Scopes:     FullOperatorScopes,
		Nonce:      "nonce-1",
		Platform:   "linux",
		SignedAtMs: 1700000000000,
	})
	if err != nil || signed.ID != id1.DeviceID || signed.Signature == "" || signed.PublicKey == "" {
		t.Fatalf("sign connect device failed: %+v err=%v", signed, err)
	}
}

func TestMultiplexClientConcurrentCallsAndEvents(t *testing.T) {
	ln := ws.NewPipeListener()
	defer ln.Close()

	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := ws.Accept(w, r, ws.AcceptOptions{})
			if err != nil {
				return
			}
			defer conn.Close()
			_ = conn.WriteText(`{"type":"event","event":"connect.challenge","payload":{"nonce":"n1"}}`)
			for {
				op, data, err := conn.ReadMessage()
				if err != nil {
					return
				}
				if op != ws.OpcodeText {
					continue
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
					_ = conn.WriteText(`{"type":"res","id":"` + req.ID + `","ok":true,"payload":{"type":"hello-ok","auth":{"deviceToken":"issued-dt"}}}`)
				case "config.get":
					_ = conn.WriteText(`{"type":"res","id":"` + req.ID + `","ok":true,"payload":{"config":{"a":1},"hash":"h1","configRevisionHash":"r1","appliedConfigHash":"r1"}}`)
				case "status":
					_ = conn.WriteText(`{"type":"res","id":"` + req.ID + `","ok":true,"payload":{"ok":true}}`)
				}
			}
		}),
	}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	id, err := GenerateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	devPath := filepath.Join(dir, "device-token")

	mc := NewMultiplexClient(MultiplexClientOptions{
		Dial: func(ctx context.Context) (*ws.Conn, error) {
			return OpenAuthenticatedUpstream(ctx, AuthenticatedUpstreamOptions{
				GatewayID:       "gw-1",
				URL:             "http://127.0.0.1:18789",
				DeviceTokenPath: devPath,
				Identity:        id,
				DialContext:     ln.DialContext,
				Getenv: func(k string) string {
					switch k {
					case "GATEWAY_ID":
						return "gw-1"
					case "OPENCLAW_GATEWAY_TOKEN":
						return "legacy-tok"
					}
					return ""
				},
			})
		},
	})
	defer mc.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cfg, err := mc.ConfigGet(ctx)
			if err != nil || cfg.Hash != "h1" {
				t.Errorf("concurrent ConfigGet failed: cfg=%+v err=%v", cfg, err)
			}
		}()
	}
	wg.Wait()
	if !mc.IsGatewayUp(ctx, time.Second) {
		t.Fatalf("expected gateway up")
	}
	if mc.ConnectionGeneration() != 1 {
		t.Fatalf("expected single multiplexed connection generation, got %d", mc.ConnectionGeneration())
	}
}

func TestOpenClawProxyIdentityHeadersAndOrigin(t *testing.T) {
	hdr, err := OpenClawProxyIdentityHeaders(" uid-Alice ", "10.4.2.9", "", "")
	if err != nil {
		t.Fatalf("OpenClawProxyIdentityHeaders failed: %v", err)
	}
	if hdr.Get(OpenClawProxyUserHeader) != "uid-Alice" ||
		hdr.Get(OpenClawProxyAttestHeader) != OpenClawProxyAttestValue ||
		hdr.Get("X-Forwarded-For") != "10.4.2.9" ||
		hdr.Get("X-Forwarded-Proto") != "https" ||
		hdr.Get("X-Forwarded-Host") != "" {
		t.Fatalf("unexpected proxy identity headers: %v", hdr)
	}
	withHost, err := OpenClawProxyIdentityHeaders("uid-Alice", "", "http", "edge.internal")
	if err != nil || withHost.Get("X-Forwarded-For") != "" || withHost.Get("X-Forwarded-Proto") != "http" || withHost.Get("X-Forwarded-Host") != "edge.internal" {
		t.Fatalf("unexpected host/proto headers: %v err=%v", withHost, err)
	}
	for _, bad := range []string{"", "   ", "uid\r\nx-octogee-proxy: 1", strings.Repeat("a", 257)} {
		if _, err := OpenClawProxyIdentityHeaders(bad, "10.0.0.1", "https", ""); err == nil {
			t.Fatalf("expected invalid proxy user %q to be rejected", bad)
		}
	}

	origin, err := OpenClawProxyOrigin(func(k string) string {
		if k == "API_PUBLIC_URL" {
			return " https://api.example.com/ "
		}
		return ""
	})
	if err != nil || origin != "https://api.example.com" {
		t.Fatalf("OpenClawProxyOrigin = %q err=%v", origin, err)
	}
	for _, badURL := range []string{"", "ftp://api.example.com", "https://user:pass@api.example.com", "https://api.example.com/path", "https://api.example.com/?q=1", "https://api.example.com/#frag", "not-a-url"} {
		if _, err := OpenClawProxyOrigin(func(k string) string {
			if k == "API_PUBLIC_URL" {
				return badURL
			}
			return ""
		}); err == nil {
			t.Fatalf("expected invalid API_PUBLIC_URL %q to be rejected", badURL)
		}
	}
}

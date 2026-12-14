package openclawrpc

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"testing"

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
			if got, ok := params["caps"]; tc.want == nil && ok || tc.want != nil && !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("connect caps = %v, want %v", got, tc.want)
			}
		})
	}
}

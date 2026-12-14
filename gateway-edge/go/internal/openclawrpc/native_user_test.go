package openclawrpc

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"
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

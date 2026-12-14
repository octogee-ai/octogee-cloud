package chatproxy

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/auth"
)

func TestAgentIdentityCarriesTheSidecarBrokerCredential(t *testing.T) {
	credentials := map[string]string{}
	broker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		credentials[r.URL.Path] = r.Header.Get(auth.SidecarBrokerTokenHeader)
		if r.URL.Path == "/internal/openclaw/activity/agent-identity" && r.Header.Get(auth.SidecarBrokerTokenHeader) != "sidecar-jwt" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_ = json.NewEncoder(w).Encode(fields{"identity": fields{"agentId": "octogee-alice-coach"}, "target": nil})
	}))
	defer broker.Close()

	tokenPath := filepath.Join(t.TempDir(), "sidecar")
	env := map[string]string{"OCTOGEE_SIDECAR_BROKER_TOKEN_PATH": tokenPath}
	b := NewHTTPRuntimeBroker(broker.URL, "gw1", nil, "", func(k string) string { return env[k] })

	if _, err := b.activityRecord(context.Background(), "agent-identity", fields{"agentId": "octogee-alice-coach"}, "identity"); err == nil {
		t.Fatal("agent identity resolved without a sidecar broker credential")
	}

	if err := os.WriteFile(tokenPath, []byte("sidecar-jwt\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	identity, err := b.activityRecord(context.Background(), "agent-identity", fields{"agentId": "octogee-alice-coach"}, "identity")
	if err != nil || identity["agentId"] != "octogee-alice-coach" {
		t.Fatalf("identity %v err %v", identity, err)
	}
	if _, err := b.activityRecord(context.Background(), "channel-target", fields{"channelId": "c"}, "target"); err != nil {
		t.Fatal(err)
	}
	if credentials["/internal/openclaw/activity/channel-target"] != "" {
		t.Fatal("sidecar broker credential sent beyond agent identity")
	}
}

func sidecarBrokerTokenFile(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "sidecar")
	if err := os.WriteFile(path, []byte("sidecar-jwt\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

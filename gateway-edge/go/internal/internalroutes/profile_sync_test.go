package internalroutes

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/modelconfig"
)

func TestGatewayProfileSync(t *testing.T) {
	for _, tc := range []struct{ signal, provider string }{{"openai-codex", "openai"}, {"google-plan", "google"}, {"claude-cli", "anthropic"}, {"openai", ""}, {"", ""}} {
		input := modelconfig.Input{Slug: "alice", Isolated: true, System: map[string]any{"modelCredential": map[string]any{"active": true, "provider": tc.signal}}}
		if input.SubscriptionProvider() != tc.provider {
			t.Fatalf("provider %q", tc.signal)
		}
		input.Isolated = false
		if input.SubscriptionProvider() != "" {
			t.Fatal("shared gateway subscription")
		}
	}
	for _, status := range []int{200, 403, 503} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body map[string]string
			if r.URL.Path != "/internal/byosub/reconcile" || r.Header.Get("X-Internal-Service-Key") != "fixture" || json.NewDecoder(r.Body).Decode(&body) != nil || body["username"] != "alice" || body["provider"] != "google" || len(body) != 2 {
				t.Error("invalid supervisor request")
			}
			w.WriteHeader(status)
			_, _ = io.WriteString(w, `{"ready":true}`)
		}))
		env := map[string]string{"FLEET_CONTROLLER_PORT": strings.TrimPrefix(server.URL, "http://127.0.0.1:"), "OPENCLAW_GATEWAY_TOKEN": "fixture"}
		err := reconcileGatewayProfiles(t.Context(), func(k string) string { return env[k] }, "alice", "google")
		server.Close()
		if (err == nil) != (status == 200) {
			t.Fatalf("status %d, err=%v", status, err)
		}
	}
}

package edgeroutes

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/openclawrpc"
)

func TestChatModelRequiresTheConversationModelAllowance(t *testing.T) {
	const channel = "abcdefghijklmnopqrstuvwxyz"
	scope := func(extra map[string]any) map[string]any {
		s := map[string]any{"ownerUid": "uid", "gatewayId": "gw-test", "channelId": channel, "sessionKey": "agent:octogee-alice-coach:mattermost:group:" + channel, "expectedAgentId": "octogee-alice-coach"}
		for k, v := range extra {
			s[k] = v
		}
		return s
	}
	for _, tc := range []struct {
		name   string
		scope  map[string]any
		status int
		opens  bool
	}{
		{"allowance omitted", scope(nil), http.StatusServiceUnavailable, false},
		{"allowance malformed", scope(map[string]any{"lockedModel": map[string]any{"ref": "openai/fixture"}}), http.StatusServiceUnavailable, false},
		{"unlocked", scope(map[string]any{"lockedModel": nil}), http.StatusServiceUnavailable, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			token := filepath.Join(t.TempDir(), "token")
			if err := os.WriteFile(token, []byte("projected"), 0o600); err != nil {
				t.Fatal(err)
			}
			broker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/internal/openclaw/activity/conversation-access" {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				_ = json.NewEncoder(w).Encode(tc.scope)
			}))
			defer broker.Close()
			opened := false
			cfg := ChatModelConfig{
				LocalGatewayID: func() string { return "gw-test" },
				AuthMW:         func(next http.Handler) http.Handler { return withAuthUID("uid", next) },
				Getenv:         func(k string) string { return map[string]string{"OPENCLAW_RUNTIME_BROKER_URL": broker.URL}[k] },
				TokenPath:      token,
				openRPC: func(context.Context, string) (*openclawrpc.MultiplexClient, error) {
					opened = true
					return nil, errors.New("gateway unavailable")
				},
			}
			rec := httptest.NewRecorder()
			NewChatModelHandler(cfg).ServeHTTP(rec, WithGatewayID(httptest.NewRequest(http.MethodGet, "/?channelId="+channel, nil), "gw-test"))
			if rec.Code != tc.status || opened != tc.opens {
				t.Fatalf("status %d opened %v, want %d opened %v: %s", rec.Code, opened, tc.status, tc.opens, rec.Body)
			}
		})
	}
}

package edgeroutes

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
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
		logged bool
	}{
		{"allowance omitted", scope(nil), http.StatusServiceUnavailable, false, true},
		{"allowance malformed", scope(map[string]any{"lockedModel": map[string]any{"ref": "openai/fixture"}}), http.StatusServiceUnavailable, false, true},
		{"allowance three-slash rejected", scope(map[string]any{"lockedModel": map[string]any{"ref": "platform-openrouter/a/b/c", "label": "Invalid"}}), http.StatusServiceUnavailable, false, true},
		{"allowance overlong rejected", scope(map[string]any{"lockedModel": map[string]any{"ref": "platform-openrouter/openai/" + strings.Repeat("a", 110), "label": "Too Long"}}), http.StatusServiceUnavailable, false, true},
		{"locked two-slash OpenRouter ref", scope(map[string]any{"lockedModel": map[string]any{"ref": "platform-openrouter/openai/gpt-6-luna", "label": "GPT-6 Luna"}}), http.StatusServiceUnavailable, true, true},
		{"unlocked", scope(map[string]any{"lockedModel": nil}), http.StatusServiceUnavailable, true, true},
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
			var loggedMsg string
			var loggedMeta map[string]any
			cfg := ChatModelConfig{
				LocalGatewayID: func() string { return "gw-test" },
				AuthMW:         func(next http.Handler) http.Handler { return withAuthUID("uid", next) },
				Getenv:         func(k string) string { return map[string]string{"OPENCLAW_RUNTIME_BROKER_URL": broker.URL}[k] },
				TokenPath:      token,
				Log: func(msg string, meta map[string]any) {
					loggedMsg = msg
					loggedMeta = meta
				},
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
			if tc.logged && (loggedMsg == "" || loggedMeta["error"] == nil || loggedMeta["gatewayId"] != "gw-test") {
				t.Fatalf("expected 503 failure to be logged with error cause, got msg=%q meta=%v", loggedMsg, loggedMeta)
			}
		})
	}
}

func TestChatModelLockedTwoSlashOpenRouterAllowanceSucceeds(t *testing.T) {
	const channel = "abcdefghijklmnopqrstuvwxyz"
	const lockedRef = "platform-openrouter/openai/gpt-6-luna"
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("projected"), 0o600); err != nil {
		t.Fatal(err)
	}
	broker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/internal/openclaw/activity/conversation-access" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ownerUid":        "uid",
			"gatewayId":       "gw-test",
			"channelId":       channel,
			"sessionKey":      "agent:octogee-alice-coach:mattermost:group:" + channel,
			"expectedAgentId": "octogee-alice-coach",
			"lockedModel":     map[string]any{"ref": lockedRef, "label": "GPT-6 Luna"},
		})
	}))
	defer broker.Close()

	var methods []string
	cfg := ChatModelConfig{
		LocalGatewayID: func() string { return "gw-test" },
		AuthMW:         func(next http.Handler) http.Handler { return withAuthUID("uid", next) },
		Getenv:         func(k string) string { return map[string]string{"OPENCLAW_RUNTIME_BROKER_URL": broker.URL}[k] },
		TokenPath:      token,
		Invoke: func(_ context.Context, method string, _ map[string]any) (any, error) {
			methods = append(methods, method)
			if method == "sessions.describe" {
				return map[string]any{
					"session": map[string]any{
						"modelProvider": "platform-openrouter",
						"model":         "openai/gpt-6-luna",
					},
				}, nil
			}
			return nil, errors.New("unexpected method " + method)
		},
	}

	rec := httptest.NewRecorder()
	NewChatModelHandler(cfg).ServeHTTP(rec, WithGatewayID(httptest.NewRequest(http.MethodGet, "/?channelId="+channel, nil), "gw-test"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d, want 200: %s", rec.Code, rec.Body)
	}
	var payload map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if payload["model"] != lockedRef || payload["locked"] != true || payload["freeAllowance"] != true {
		t.Fatalf("unexpected locked payload: %+v", payload)
	}
	opts, _ := payload["options"].([]any)
	if len(opts) != 1 {
		t.Fatalf("expected 1 locked option, got %+v", payload["options"])
	}
	opt, _ := opts[0].(map[string]any)
	if opt["value"] != lockedRef || opt["label"] != "GPT-6 Luna" {
		t.Fatalf("unexpected locked option: %+v", opt)
	}
	if len(methods) != 1 || methods[0] != "sessions.describe" {
		t.Fatalf("unexpected RPC methods: %v", methods)
	}
}

package edgeroutes

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/openclawrpc"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/ws"
)

func chatModelFixture() ChatModelConfig {
	return ChatModelConfig{
		LocalGatewayID: func() string { return "gw-test" },
		AuthMW:         func(next http.Handler) http.Handler { return withAuthUID("uid", next) },
		LookupConversation: func(_ context.Context, gatewayID, uid, channelID, threadRootPostID string) (*ChatModelAccess, error) {
			return &ChatModelAccess{AgentID: "octogee-alice-coach", SessionKey: "agent:octogee-alice-coach:mattermost:group:" + channelID}, nil
		},
	}
}

func TestChatModelRPC(t *testing.T) {
	for _, method := range []string{"GET", "POST"} {
		t.Run(method, func(t *testing.T) {
			cfg := chatModelFixture()
			opens := 0
			client, peer := net.Pipe()
			defer client.Close()
			defer peer.Close()
			_ = peer.SetDeadline(time.Now().Add(2 * time.Second))
			cfg.openRPC = func(_ context.Context, id string) (*openclawrpc.MultiplexClient, error) {
				opens++
				if opens != 1 || id != "gw-test" {
					t.Fatal("unexpected gateway connection")
				}
				return openclawrpc.AttachUpstreamRPCClient(ws.NewConn(client, false, 0), time.Second), nil
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				w := ws.NewConn(peer, true, 0)
				defer w.Terminate()
				// Hold replies until both reads arrive and then answer out of order.
				count := 2
				if method == "POST" {
					count = 1
				}
				var replies []string
				for range count {
					_, b, err := w.ReadMessage()
					if err != nil {
						t.Error(err)
						return
					}
					var call struct{ ID, Method string }
					if err := json.Unmarshal(b, &call); err != nil {
						t.Error(err)
						return
					}
					reply := map[string]any{"id": call.ID, "type": "res", "ok": true}
					switch call.Method {
					case "sessions.describe":
						reply["payload"] = map[string]any{"session": nil}
					case "models.list":
						reply["payload"] = map[string]any{"models": []any{map[string]any{"provider": "openai", "id": "fixture", "name": "Example"}}}
					case "sessions.patch":
						reply["ok"] = false
						reply["error"] = map[string]any{"code": "INVALID_REQUEST", "message": "fixture"}
					default:
						t.Errorf("unexpected method %s", call.Method)
						return
					}
					raw, _ := json.Marshal(reply)
					replies = append(replies, string(raw))
				}
				for i := len(replies) - 1; i >= 0; i-- {
					if err := w.WriteText(replies[i]); err != nil {
						t.Error(err)
						return
					}
				}
				_, _, _ = w.ReadMessage()
			}()
			req := httptest.NewRequest(method, "/?channelId=abcdefghijklmnopqrstuvwxyz", strings.NewReader(`{"model":"openai/fixture"}`))
			w := httptest.NewRecorder()
			NewChatModelHandler(cfg).ServeHTTP(w, WithGatewayID(req, "gw-test"))
			<-done
			if opens != 1 || (method == "GET" && (w.Code != 200 || !strings.Contains(w.Body.String(), "openai/fixture"))) || (method == "POST" && w.Code != 409) {
				t.Errorf("got %d using %d connections", w.Code, opens)
			}
		})
	}
}

func TestChatModelSupportsTwoSlashOpenRouterRefs(t *testing.T) {
	const channel = "abcdefghijklmnopqrstuvwxyz"
	const lunaRef = "platform-openrouter/openai/gpt-6-luna"
	const emberRef = "platform-openrouter/meta/muse-ember"

	t.Run("GET projects two-slash OpenRouter models and filters invalid refs", func(t *testing.T) {
		cfg := chatModelFixture()
		cfg.Invoke = func(_ context.Context, method string, _ map[string]any) (any, error) {
			switch method {
			case "sessions.describe":
				return map[string]any{
					"session": map[string]any{
						"modelProvider": "platform-openrouter",
						"model":         "openai/gpt-6-luna",
					},
				}, nil
			case "models.list":
				return map[string]any{
					"models": []any{
						map[string]any{"provider": "platform-openrouter", "id": "openai/gpt-6-luna", "name": "GPT-6 Luna"},
						map[string]any{"provider": "platform-openrouter", "id": "meta/muse-ember", "name": "Muse Ember"},
						map[string]any{"provider": "platform-openrouter", "id": "too/many/slashes", "name": "Bad"},
						map[string]any{"provider": "platform-openrouter", "id": "openai/" + strings.Repeat("x", 120), "name": "Too Long"},
					},
				}, nil
			default:
				t.Fatalf("unexpected RPC method %s", method)
				return nil, nil
			}
		}
		req := httptest.NewRequest(http.MethodGet, "/?channelId="+channel, nil)
		w := httptest.NewRecorder()
		NewChatModelHandler(cfg).ServeHTTP(w, WithGatewayID(req, "gw-test"))
		if w.Code != http.StatusOK {
			t.Fatalf("GET status %d, want 200: %s", w.Code, w.Body)
		}
		var payload struct {
			Model   string `json:"model"`
			Options []struct {
				Value string `json:"value"`
				Label string `json:"label"`
			} `json:"options"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
			t.Fatalf("decode GET response: %v", err)
		}
		if payload.Model != lunaRef {
			t.Fatalf("model = %q, want %q", payload.Model, lunaRef)
		}
		if len(payload.Options) != 2 || payload.Options[0].Value != lunaRef || payload.Options[1].Value != emberRef {
			t.Fatalf("unexpected options: %+v", payload.Options)
		}
	})

	for _, ref := range []string{lunaRef, emberRef} {
		t.Run("POST accepts "+ref, func(t *testing.T) {
			cfg := chatModelFixture()
			var patchedModel any
			prov, id, _ := strings.Cut(ref, "/")
			cfg.Invoke = func(_ context.Context, method string, params map[string]any) (any, error) {
				switch method {
				case "sessions.patch":
					patchedModel = params["model"]
					return map[string]any{"ok": true}, nil
				case "sessions.describe":
					return map[string]any{
						"session": map[string]any{
							"modelProvider":       prov,
							"model":               id,
							"modelOverrideSource": "user",
						},
					}, nil
				default:
					t.Fatalf("unexpected RPC method %s", method)
					return nil, nil
				}
			}
			req := httptest.NewRequest(http.MethodPost, "/?channelId="+channel, strings.NewReader(`{"model":"`+ref+`"}`))
			w := httptest.NewRecorder()
			NewChatModelHandler(cfg).ServeHTTP(w, WithGatewayID(req, "gw-test"))
			if w.Code != http.StatusOK {
				t.Fatalf("POST status %d, want 200: %s", w.Code, w.Body)
			}
			if patchedModel != ref {
				t.Fatalf("sessions.patch model = %v, want %q", patchedModel, ref)
			}
			if !strings.Contains(w.Body.String(), `"model":"`+ref+`"`) {
				t.Fatalf("POST response missing model %q: %s", ref, w.Body)
			}
		})
	}

	t.Run("POST rejects three-slash and overlong refs", func(t *testing.T) {
		cfg := chatModelFixture()
		for _, bad := range []string{"platform-openrouter/a/b/c", "platform-openrouter/openai/" + strings.Repeat("x", 110)} {
			req := httptest.NewRequest(http.MethodPost, "/?channelId="+channel, strings.NewReader(`{"model":"`+bad+`"}`))
			w := httptest.NewRecorder()
			NewChatModelHandler(cfg).ServeHTTP(w, WithGatewayID(req, "gw-test"))
			if w.Code != http.StatusBadRequest {
				t.Fatalf("POST %q status %d, want 400: %s", bad, w.Code, w.Body)
			}
		}
	})
}

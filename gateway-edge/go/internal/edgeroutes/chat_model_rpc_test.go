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

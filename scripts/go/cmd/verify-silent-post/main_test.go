package main

import (
	"context"
	"encoding/json"
	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestMissingSettings(t *testing.T) {
	complete := map[string]string{"MM_URL": "https://mattermost.example", "MM_SILENT_PROBE_CHANNEL_ID": "channel", "MM_SILENT_PROBE_OBSERVER_USER_ID": "user",
		"MM_SILENT_PROBE_OBSERVER_USERNAME": "name", "MM_BOT_TOKEN": "bot", "MM_HUMAN_TOKEN": "human", "MM_OBSERVER_TOKEN": "observer"}
	if _, err := settings(nil, func(name string) string { return complete[name] }); err != nil {
		t.Fatal(err)
	}
	for missing := range complete {
		if _, err := settings(nil, func(name string) string {
			if name == missing {
				return " "
			}
			return complete[name]
		}); err == nil {
			t.Errorf("accepted a probe without %s", missing)
		}
	}
}

// Exercise both transports against one observer. Delivery can precede the REST response.
func TestObserver(t *testing.T) {
	for _, tc := range []struct {
		name       string
		persistent int
		noisy      bool
	}{
		{"denied", 400, false}, {"auth", 401, false}, {"limited", 429, false}, {"outage", 503, false}, {"unsupported", 501, false}, {"silent post changed counts", 400, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			posts := make(chan string)
			mux := http.NewServeMux()
			mux.HandleFunc("GET /api/v4/websocket", func(w http.ResponseWriter, r *http.Request) {
				conn, err := websocket.Accept(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				defer conn.CloseNow()
				var challenge struct {
					Action string
					Data   struct{ Token string }
				}
				if err := wsjson.Read(ctx, conn, &challenge); err != nil || challenge.Action != "authentication_challenge" || challenge.Data.Token != "observer" {
					t.Error("wrong observer")
					return
				}
				if tc.name == "denied" {
					if err := wsjson.Write(ctx, conn, map[string]any{"event": "posted", "data": map[string]string{"post": strings.Repeat("x", 64000)}}); err != nil {
						return
					}
				}
				if err := wsjson.Write(ctx, conn, map[string]any{"seq_reply": 1, "status": "OK"}); err != nil {
					t.Error(err)
					return
				}
				for range 2 {
					select {
					case <-ctx.Done():
						return
					case id := <-posts:
						for _, post := range []string{"unrelated", id} {
							if err := wsjson.Write(ctx, conn, map[string]any{"event": "posted", "data": map[string]string{"post": `{"id":"` + post + `"}`}}); err != nil {
								t.Error(err)
								return
							}
						}
					}
				}
			})
			reads, calls := 0, 0
			mux.HandleFunc("GET /api/v4/users/user/channels/channel/unread", func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer observer" {
					t.Error("wrong reader")
				}
				reads++
				count := 4
				if reads == 3 || reads == 2 && tc.noisy {
					count++
				}
				json.NewEncoder(w).Encode(map[string]int{"msg_count": count, "mention_count": count})
			})
			mux.HandleFunc("POST /api/v4/posts", func(w http.ResponseWriter, r *http.Request) {
				calls++
				var input struct {
					Channel  string `json:"channel_id"`
					Message  string
					Metadata struct {
						Priority struct {
							Persistent bool `json:"persistent_notifications"`
						}
					}
				}
				if err := json.NewDecoder(r.Body).Decode(&input); err != nil || input.Channel != "channel" || len(input.Message) < 6 || input.Message[:6] != "@name " {
					t.Error("malformed post")
				}
				if (r.URL.Query().Get("silent") == "true") != (calls != 2) || input.Metadata.Priority.Persistent != (calls == 4) {
					t.Error("incorrect notification mode")
				}
				actor := "bot"
				if calls == 3 {
					actor = "human"
				}
				if r.Header.Get("Authorization") != "Bearer "+actor {
					t.Error("wrong author")
				}
				if calls == 3 {
					w.WriteHeader(403)
					return
				}
				if calls == 4 {
					w.WriteHeader(tc.persistent)
					return
				}
				id := "silent"
				if calls == 2 {
					id = "final"
				}
				select {
				case posts <- id:
				case <-ctx.Done():
					return
				}
				w.WriteHeader(201)
				json.NewEncoder(w).Encode(map[string]any{"id": id, "props": map[string]bool{"silent_notification": calls == 1}})
			})
			server := httptest.NewServer(mux)
			defer server.Close()
			vars := map[string]string{"MM_BOT_TOKEN": "bot", "MM_HUMAN_TOKEN": "human", "MM_OBSERVER_TOKEN": "observer"}
			cfg, err := settings([]string{"--base-url=" + server.URL + "/", "--channel-id=channel", "--observer-user-id=user", "--observer-username=name"}, func(k string) string { return vars[k] })
			if err != nil {
				t.Fatal(err)
			}
			result, err := probe(ctx, cfg)
			if err != nil {
				t.Fatal(err)
			}
			wantOK := tc.name == "denied" || tc.name == "unsupported"
			if result.ok() != wantOK || result.UnreadUnchanged == tc.noisy || result.MentionUnchanged == tc.noisy {
				t.Fatalf("unexpected result: %+v", result)
			}
		})
	}
}

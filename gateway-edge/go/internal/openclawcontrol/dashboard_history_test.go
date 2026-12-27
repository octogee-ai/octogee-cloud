package openclawcontrol

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/ws"
)

const dashboardHuman = "bbbbbbbbbbbbbbbbbbbbbbbbbb"
const dashboardAgent = "cccccccccccccccccccccccccc"

func fixtureDashboardPost(id, author, text string, when int) map[string]any {
	return map[string]any{"id": id, "user_id": author, "channel_id": dashboardChannel, "type": "", "root_id": "", "create_at": when, "update_at": when, "delete_at": 0, "edit_at": 0, "pending_post_id": "", "file_ids": []string{}, "message": text, "props": map[string]any{}}
}

func dashboardPosts(posts ...map[string]any) string {
	order := []string{}
	byID := map[string]any{}
	for _, p := range posts {
		id := p["id"].(string)
		order = append(order, id)
		byID[id] = p
	}
	b, _ := json.Marshal(map[string]any{"order": order, "posts": byID, "prev_post_id": ""})
	return string(b)
}

func TestDashboardHistoryRestoresOlderChannelPostsOnlyWithCurrentGrant(t *testing.T) {
	var grants, reads atomic.Int32
	var denied atomic.Bool
	body := dashboardPosts(fixtureDashboardPost(strings.Repeat("z", 26), dashboardHuman, "native duplicate", 40), fixtureDashboardPost(strings.Repeat("y", 26), dashboardAgent, "second", 30), fixtureDashboardPost(strings.Repeat("x", 26), dashboardHuman, "first", 10))
	client := &http.Client{Transport: brokerTransport(func(r *http.Request) (*http.Response, error) {
		status, result := 200, ""
		switch r.URL.Path {
		case "/internal/openclaw-control/mattermost/authorize":
			grants.Add(1)
			result = dashboardGrant
			if denied.Load() {
				status = 403
			}
		case "/internal/openclaw-control/profile":
			result = `{"author":{"username":"member","uid":"private-profile","mattermostUserId":"` + dashboardHuman + `"},"avatar":"must stay private"}`
		case "/api/v4/channels/" + dashboardChannel:
			result = dashboardMetadata
		case "/api/v4/channels/" + dashboardChannel + "/posts":
			reads.Add(1)
			if r.Header.Get("Authorization") != "Bearer fixture-only-token" || r.URL.Query().Get("per_page") != "50" {
				t.Error("unexpected history request")
			}
			result = body
		default:
			t.Error("unexpected route", r.URL.Path)
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(result))}, nil
	})}
	browser, read := startDashboardBrowser(t, client, func(c *ws.Conn) {
		for {
			_, raw, err := c.ReadMessage()
			if err != nil {
				return
			}
			var req struct {
				ID, Method string
				Params     struct{ SessionKey, Cursor string }
			}
			if json.Unmarshal(raw, &req) != nil || req.Method != "chat.history" || req.Params.Cursor != "" || req.Params.SessionKey != dashboardSession {
				t.Error("edge cursor forwarded to native history")
				return
			}
			_ = c.WriteText(`{"type":"res","id":"` + req.ID + `","ok":true,"payload":{"sessionId":"native-id","messages":[{"timestamp":40,"role":"user","content":"native"}],"hasMore":false,"completeSnapshot":true}}`)
		}
	})
	type reply struct {
		OK      bool
		Payload struct {
			HasMore, CompleteSnapshot bool
			OlderCursor, SessionID    string
			Messages                  []json.RawMessage
		}
	}
	fetch := func(id, key, cursor string) reply {
		t.Helper()
		p := map[string]any{"sessionKey": key, "limit": 1}
		if cursor != "" {
			p["cursor"] = cursor
			p["agentId"] = "octogee-alice-coach"
			p["maxBytes"] = 4096
			p["toolResultMaxChars"] = 2000
		}
		b, _ := json.Marshal(map[string]any{"id": id, "type": "req", "method": "chat.history", "params": p})
		if err := browser.WriteText(string(b)); err != nil {
			t.Fatal(err)
		}
		var out reply
		data := read()
		if err := json.Unmarshal(data, &out); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), "fixture-only-token") || strings.Contains(string(data), "private-profile") || strings.Contains(string(data), "must stay private") {
			t.Fatal("leaked channel grant")
		}
		return out
	}
	initial := fetch("initial", dashboardSession, "").Payload
	if !initial.HasMore || initial.OlderCursor == "" || initial.CompleteSnapshot || len(initial.Messages) != 1 {
		t.Fatal("native transcript stops before earlier Mattermost posts")
	}
	if fetch("cross", dashboardSession+"-other", initial.OlderCursor).OK || grants.Load() != 0 {
		t.Fatal("cursor was usable for a different session")
	}
	first := fetch("first", dashboardSession, initial.OlderCursor).Payload
	if first.SessionID != "native-id" || !first.HasMore || first.OlderCursor == "" || len(first.Messages) != 1 || !strings.Contains(string(first.Messages[0]), "second") {
		t.Fatal("failed to continue at the native boundary")
	}
	if strings.Contains(string(first.Messages[0]), `"seq"`) {
		t.Fatal("a restored post claimed a native transcript position, which reorders live messages")
	}
	denied.Store(true)
	if fetch("denied", dashboardSession, first.OlderCursor).OK || reads.Load() != 1 {
		t.Fatal("a revoked grant was reused")
	}
	denied.Store(false)
	last := fetch("last", dashboardSession, first.OlderCursor).Payload
	if last.HasMore || last.OlderCursor != "" || len(last.Messages) != 1 || !strings.Contains(string(last.Messages[0]), "first") || !strings.Contains(string(last.Messages[0]), `"senderName":"member"`) || grants.Load() != 3 || reads.Load() != 2 {
		t.Fatal("last page was missing or duplicated")
	}
}

func TestDashboardHistoryCursorRespectsNativePaginationAndScope(t *testing.T) {
	var h dashboardHistory
	req, _ := h.prepare("chat.history", map[string]any{"params": map[string]any{"sessionKey": dashboardSession}})
	native := map[string]any{"messages": []any{}, "hasMore": true, "olderCursor": "native-token"}
	h.attach(req, native)
	if native["olderCursor"] != "native-token" {
		t.Fatal("replaced native cursor")
	}
	req.subscription = true
	payload := map[string]any{"messages": []any{}, "sessionId": "native"}
	h.attach(req, map[string]any{"initialHistory": map[string]any{"ok": true, "payload": payload}})
	token, _ := payload["olderCursor"].(string)
	if token == "" {
		t.Fatal("missing subscription continuation")
	}
	frame := map[string]any{"params": map[string]any{"sessionKey": dashboardSession, "cursor": token}}
	var other dashboardHistory
	if _, ok := other.prepare("chat.history", frame); ok {
		t.Fatal("another socket accepted the cursor")
	}
	for i := 0; i < 64; i++ {
		h.remember(dashboardCursor{key: dashboardSession})
	}
	if _, ok := h.prepare("chat.history", frame); ok {
		t.Fatal("stale cursor accepted after eviction")
	}
}

func TestDashboardHistoryOnlyUsesVerifiedSender(t *testing.T) {
	client := &http.Client{Transport: brokerTransport(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"author":{"username":"someone","mattermostUserId":"cccccccccccccccccccccccccc"}}`))}, nil
	})}
	broker := NewHTTPBroker("https://broker.test", client, t.TempDir()+"/no-token", func(string) string { return "" })
	msgs := []dashboardMessage{{Role: "user", author: dashboardHuman}}
	if broker.labelDashboardAuthors(t.Context(), Session{}, dashboardChannel, msgs) == nil || msgs[0].Metadata.SenderName != "" {
		t.Fatal("profile mismatched post author")
	}
}

func TestDashboardHistoryDeadlineCancelsBrokerAndReleasesRequestID(t *testing.T) {
	canceled := make(chan struct{})
	client := &http.Client{Transport: brokerTransport(func(r *http.Request) (*http.Response, error) {
		<-r.Context().Done()
		close(canceled)
		return nil, r.Context().Err()
	})}
	browser, read := startDashboardBrowser(t, client, func(c *ws.Conn) {
		for {
			_, raw, err := c.ReadMessage()
			if err != nil {
				return
			}
			var req struct{ ID string }
			if json.Unmarshal(raw, &req) != nil {
				return
			}
			_ = c.WriteText(`{"type":"res","id":"` + req.ID + `","ok":true,"payload":{"messages":[],"hasMore":false}}`)
		}
	}, 300*time.Millisecond)
	send := func(cursor string) string {
		t.Helper()
		params := map[string]any{"sessionKey": dashboardSession}
		if cursor != "" {
			params["cursor"] = cursor
		}
		raw, _ := json.Marshal(map[string]any{"type": "req", "method": "chat.history", "id": "history", "params": params})
		if err := browser.WriteText(string(raw)); err != nil {
			t.Fatal(err)
		}
		return string(read())
	}
	var first struct{ Payload struct{ OlderCursor string } }
	if json.Unmarshal([]byte(send("")), &first) != nil || first.Payload.OlderCursor == "" {
		t.Fatal("missing cursor")
	}
	if !strings.Contains(send(first.Payload.OlderCursor), "UPSTREAM_TIMEOUT") {
		t.Fatal("missing RPC deadline")
	}
	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("broker continued reading after RPC deadline")
	}
	if !strings.Contains(send(""), "olderCursor") {
		t.Fatal("completed native request remained quarantined")
	}
}

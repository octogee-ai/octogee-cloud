package openclawcontrol

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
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

func fixtureDashboardHistory(t *testing.T) *dashboardHistoryRequest {
	t.Helper()
	r, ok := dashboardRoute(dashboardSession)
	if !ok {
		t.Fatal("invalid test route")
	}
	return &dashboardHistoryRequest{route: r, dashboardCursor: dashboardCursor{key: dashboardSession, before: 100}, limit: 100}
}

func TestDashboardHistoryCombinesCommittedAnswerAndSuppressesActivity(t *testing.T) {
	r := fixtureDashboardHistory(t)
	root, one, two, marker, activity := strings.Repeat("d", 26), strings.Repeat("e", 26), strings.Repeat("f", 26), strings.Repeat("g", 26), strings.Repeat("h", 26)
	human := fixtureDashboardPost(root, dashboardHuman, "question", 1)
	p1 := fixtureDashboardPost(one, dashboardAgent, "first", 2)
	p2 := fixtureDashboardPost(two, dashboardAgent, "second", 3)
	p2["file_ids"] = []string{strings.Repeat("i", 26)}
	receipt := fixtureDashboardPost(marker, dashboardAgent, "Answer committed", 4)
	receipt["props"] = map[string]any{"octogee": map[string]any{
		"schemaVersion": 3, "semanticVersion": 1, "ordinal": 4, "projectionKind": "run", "itemId": "octogee:answer-commit", "kind": "agent.answer-commit", "agentId": r.route.agent,
		"sessionKey": dashboardSession, "runId": "run-1", "conversationId": dashboardChannel, "mainChannelId": dashboardChannel, "mainRootPostId": root, "inputPostId": root, "turnId": root, "status": "completed",
		"answer": map[string]any{"terminalOutcome": "completed", "deliveryOutcome": "delivered", "postIds": []string{one, two}, "parts": []map[string]any{{"postId": one, "index": 0, "kind": "text"}, {"postId": two, "index": 1, "kind": "media"}}},
	}}
	tool := fixtureDashboardPost(activity, dashboardAgent, "internal tool", 4)
	tool["props"] = map[string]any{"octogee": map[string]any{"projectionKind": "activity"}}
	posts := map[string]dashboardPost{}
	for _, raw := range []map[string]any{human, p1, p2, receipt, tool} {
		id := raw["id"].(string)
		if id != root {
			raw["root_id"] = root
		}
		b, _ := json.Marshal(raw)
		p, err := decodeDashboardPost(b, id, dashboardChannel)
		if err != nil {
			t.Fatal(err)
		}
		posts[id] = p
	}
	got, ok := r.project(posts, dashboardAgent)
	if !ok || len(got) != 2 || got[0].Role != "user" || got[1].Metadata.ID != marker || got[1].Metadata.RunID != "run-1" || got[1].Timestamp != 3 || got[1].Content[0]["text"] != "first\n\nsecond\n\n[media attachment]" {
		t.Fatal("multipart answer was duplicated, lost or joined to an internal event")
	}
	delete(posts, one)
	if _, complete := r.project(posts, dashboardAgent); complete {
		t.Fatal("incomplete delivered answer was rendered")
	}
}

func TestDashboardHistoryCursorRespectsNativePaginationAndScope(t *testing.T) {
	var h dashboardHistory
	req := fixtureDashboardHistory(t)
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

func TestDashboardHistoryPagesThroughPostsAndRejectsLoopsAndForeignRows(t *testing.T) {
	for _, tc := range []string{"continue", "loop", "different channel", "duplicate post", "malformed timestamp", "oversized", "cancel"} {
		t.Run(tc, func(t *testing.T) {
			r := fixtureDashboardHistory(t)
			posts := []map[string]any{}
			for i := 0; i < 50; i++ {
				p := fixtureDashboardPost(fmt.Sprintf("%026d", i), dashboardHuman, "new", 200+i)
				posts = append(posts, p)
			}
			before := strings.Repeat("q", 26)
			calls := 0
			client := &http.Client{Transport: brokerTransport(func(req *http.Request) (*http.Response, error) {
				calls++
				if calls > 2 {
					t.Error("unbounded page loop")
					return nil, context.Canceled
				}
				if calls == 2 && req.URL.Query().Get("before") != before {
					t.Error("wrong history cursor")
				}
				switch tc {
				case "different channel":
					posts[0]["channel_id"] = dashboardNextChannel
				case "duplicate post":
					posts[1] = posts[0]
				case "malformed timestamp":
					delete(posts[0], "create_at")
				case "cancel":
					<-req.Context().Done()
					return nil, req.Context().Err()
				}
				response := strings.Replace(dashboardPosts(posts...), `"prev_post_id":""`, `"prev_post_id":"`+before+`"`, 1)
				if tc == "oversized" {
					response += strings.Repeat(" ", 8<<20)
				}
				if calls == 2 && tc == "continue" {
					response = dashboardPosts(fixtureDashboardPost(strings.Repeat("p", 26), dashboardHuman, "older", 1))
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(response))}, nil
			})}
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			if tc == "cancel" {
				cancel()
			}
			base, _ := url.Parse("http://mattermost.test.svc.cluster.local:8065")
			got, err := (&dashboardAccess{token: "fixture-only-token", agentMMID: dashboardAgent}).readEarlier(ctx, client, base, r)
			if tc == "continue" {
				if err != nil || calls != 2 || len(got) != 1 || got[0].Content[0]["text"] != "older" {
					t.Fatal("earlier page missing")
				}
			} else if err == nil || len(got) != 0 {
				t.Fatal("returned an incomplete or unauthorized transcript")
			}
		})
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

// The pinned 6384859d89 browser requests 1,000 older messages with a 3 MiB
// limit. Use a real page boundary plus equal timestamps and a native turn
// whose Mattermost clock precedes its canonical transcript timestamp.
func TestDashboardHistoryRecoversPinnedBrowserPageWithoutRepeatingNativeTurn(t *testing.T) {
	const sourceTurn = "channel-user:v1:891d4e69b7d0e309427690b7afa39e4ecab5e2b60e51ce005942d7f42e0d97cf"
	const prefix = "/api/v4/channels/" + dashboardChannel
	calls := 0
	client := &http.Client{Transport: brokerTransport(func(r *http.Request) (*http.Response, error) {
		var body string
		switch r.URL.Path {
		case "/internal/openclaw-control/mattermost/authorize":
			body = dashboardGrant
		case prefix:
			body = dashboardMetadata
		case prefix + "/posts":
			calls++
			start := 1022
			if before := r.URL.Query().Get("before"); before != "" {
				n, err := strconv.Atoi(before)
				if err != nil {
					t.Fatalf("invalid upstream cursor: %v", err)
				}
				start = n - 1
			}
			rows := []map[string]any{}
			for n := start; n >= 1 && len(rows) < 50; n-- {
				author := dashboardAgent
				if n == 1022 {
					author = dashboardHuman
				}
				rows = append(rows, fixtureDashboardPost(fmt.Sprintf("%026d", n), author, fmt.Sprintf("line %d", n), 1+n/3))
			}
			body = dashboardPosts(rows...)
			if len(rows) == 50 {
				body = strings.Replace(body, `"prev_post_id":""`, `"prev_post_id":"`+rows[49]["id"].(string)+`"`, 1)
			}
		default:
			t.Fatalf("unexpected route %s", r.URL.Path)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	b := NewHTTPBroker("https://broker.test", client, t.TempDir()+"/missing", func(k string) string {
		if k == "MM_INTERNAL_URL" {
			return "http://mattermost.test.svc.cluster.local:8065"
		}
		return ""
	})
	var h dashboardHistory
	initial := map[string]any{"messages": []any{map[string]any{"timestamp": float64(350), "role": "user", "__openclaw": map[string]any{"idempotencyKey": sourceTurn}}}}
	h.attach(fixtureDashboardHistory(t), initial)
	fetch := func(token any) map[string]any {
		t.Helper()
		frame := map[string]any{"params": map[string]any{"sessionKey": dashboardSession, "cursor": token, "limit": float64(1000), "maxBytes": float64(3 << 20), "toolResultMaxChars": float64(2000)}}
		req, ok := h.prepare("chat.history", frame)
		if !ok {
			t.Fatal("rejected browser page")
		}
		out := h.restore(t.Context(), b, Session{WorkspaceSlug: "alice"}, req, map[string]any{"payload": map[string]any{"messages": []any{}}})
		payload, ok := out["payload"].(map[string]any)
		if !ok {
			t.Fatal("missing page")
		}
		return payload
	}
	older := fetch(initial["olderCursor"])
	if older["hasMore"] != true || calls != 21 {
		t.Fatal("did not recover the complete first page")
	}
	last := fetch(older["olderCursor"])
	firstPage := older["messages"].([]dashboardMessage)
	lastPage := last["messages"].([]dashboardMessage)
	if len(firstPage) != 1000 || len(lastPage) != 21 || last["hasMore"] != false {
		t.Fatal("unexpected page size or duplicate native message")
	}
	for i, msg := range append(lastPage, firstPage...) {
		if msg.Metadata.ID != fmt.Sprintf("%026d", i+1) {
			t.Fatal("history order or equal-timestamp boundary was lost")
		}
	}
}

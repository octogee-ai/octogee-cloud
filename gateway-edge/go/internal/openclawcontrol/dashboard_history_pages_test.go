package openclawcontrol

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// mattermostPage follows GET /channels/{id}/posts in Mattermost 12.0: deleted
// posts are omitted, before selects strictly older create times, threads of the
// listed posts accompany them, and prev_post_id names the next older post.
func mattermostPage(rows []map[string]any, q url.Values) string {
	when := func(p map[string]any) int { return p["create_at"].(int) }
	live := slices.DeleteFunc(slices.Clone(rows), func(p map[string]any) bool { return p["delete_at"] != 0 })
	slices.SortStableFunc(live, func(a, b map[string]any) int { return when(b) - when(a) })
	listed := live
	if before := q.Get("before"); before != "" {
		anchor := slices.IndexFunc(rows, func(p map[string]any) bool { return p["id"] == before })
		listed = slices.DeleteFunc(slices.Clone(live), func(p map[string]any) bool { return anchor < 0 || when(p) >= when(rows[anchor]) })
	}
	size, _ := strconv.Atoi(q.Get("per_page"))
	page, _ := strconv.Atoi(q.Get("page"))
	listed = listed[min(len(listed), page*size):]
	listed = listed[:min(len(listed), size)]
	order, posts, previous := []string{}, map[string]any{}, ""
	roots := map[any]bool{}
	for _, p := range listed {
		order = append(order, p["id"].(string))
		posts[p["id"].(string)] = p
		if p["root_id"] != "" {
			roots[p["root_id"]] = true
		}
	}
	for _, p := range live {
		if q.Get("skipFetchThreads") != "true" && (roots[p["id"]] || roots[p["root_id"]]) {
			posts[p["id"].(string)] = p
		}
		if previous == "" && len(listed) > 0 && when(p) < when(listed[len(listed)-1]) {
			previous = p["id"].(string)
		}
	}
	raw, _ := json.Marshal(map[string]any{"order": order, "posts": posts, "prev_post_id": previous})
	return string(raw)
}

type historyChannel struct {
	t             *testing.T
	ctx           context.Context
	posts         []map[string]any
	native        []any
	id            string
	grant         func()
	budget        int
	reads         int
	bytes         int
	activityBytes int
	patience      time.Duration
	reply         func(url.Values) string
	socket        dashboardHistory
	broker        *HTTPBroker
}

func newHistoryChannel(t *testing.T, posts ...map[string]any) *historyChannel {
	c := &historyChannel{t: t, ctx: t.Context(), posts: posts, budget: 3 << 20}
	c.reply = func(q url.Values) string { return mattermostPage(c.posts, q) }
	client := &http.Client{Transport: brokerTransport(func(r *http.Request) (*http.Response, error) {
		status, body := http.StatusOK, ""
		switch r.URL.Path {
		case "/internal/openclaw-control/mattermost/authorize":
			body = dashboardGrant
			if c.grant != nil {
				c.grant()
			}
		case "/api/v4/posts/ids":
			var ids []string
			_ = json.NewDecoder(r.Body).Decode(&ids)
			found := slices.DeleteFunc(slices.Clone(c.posts), func(p map[string]any) bool { return !slices.Contains(ids, p["id"].(string)) })
			raw, _ := json.Marshal(found)
			body = string(raw)
			if len(found) == 0 {
				status = http.StatusNotFound
			}
		case "/internal/openclaw-control/profile":
			status = http.StatusNoContent
		case "/api/v4/channels/" + dashboardChannel:
			body = dashboardMetadata
		case "/api/v4/channels/" + dashboardChannel + "/posts":
			c.reads++
			body = c.reply(r.URL.Query())
			body += strings.Repeat(" ", strings.Count(body, `"projectionKind":"activity"`)*c.activityBytes)
			c.bytes += len(body)
		default:
			t.Errorf("unexpected route %s", r.URL.Path)
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	c.broker = NewHTTPBroker("https://broker.test", client, t.TempDir()+"/missing", func(k string) string {
		if k == "MM_INTERNAL_URL" {
			return "http://mattermost.test.svc.cluster.local:8065"
		}
		return ""
	})
	return c
}

// addActivity appends hidden replies that Mattermost would send as 40 KB each.
func (c *historyChannel) addActivity(count, firstID int, root string, when int) {
	for i := range count {
		p := fixtureReply(fmt.Sprintf("%026d", firstID+i), root, dashboardAgent, "tool", when+i)
		p["props"] = map[string]any{"octogee": map[string]any{"projectionKind": "activity"}}
		c.posts = append(c.posts, p)
	}
	c.activityBytes = 40 << 10
}

func nativeTurn(when int, digest string) any {
	return map[string]any{"timestamp": float64(when), "role": "user", "__openclaw": map[string]any{"idempotencyKey": "channel-user:v1:" + digest}}
}

func (c *historyChannel) open(native ...any) any {
	c.t.Helper()
	req, ok := c.socket.prepare("chat.history", map[string]any{"params": map[string]any{"sessionKey": dashboardSession}})
	payload := map[string]any{"sessionId": c.id, "messages": native}
	if ok {
		c.socket.attach(req, payload)
	}
	if payload["olderCursor"] == nil {
		c.t.Fatal("the native transcript ended without a continuation")
	}
	return payload["olderCursor"]
}

func (c *historyChannel) older(cursor any, limit int) ([]dashboardMessage, any, bool) {
	c.t.Helper()
	frame := map[string]any{"params": map[string]any{"sessionKey": dashboardSession, "cursor": cursor, "limit": float64(limit), "maxBytes": float64(c.budget), "toolResultMaxChars": float64(2000)}}
	req, ok := c.socket.prepare("chat.history", frame)
	if !ok {
		c.t.Fatal("rejected its own cursor")
	}
	refreshLimit := frame["params"].(map[string]any)["limit"].(int)
	fresh := c.native[max(0, len(c.native)-refreshLimit):]
	payloadIn := map[string]any{"sessionId": c.id, "messages": append([]any{}, fresh...)}
	if len(c.native) > refreshLimit {
		payloadIn["hasMore"] = true
	}
	ctx := c.ctx
	if c.patience != 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.patience)
		defer cancel()
	}
	out := c.socket.restore(ctx, c.broker, Session{WorkspaceSlug: "alice"}, req, map[string]any{"payload": payloadIn})
	if out["ok"] != true {
		return nil, nil, false
	}
	payload := out["payload"].(map[string]any)
	return payload["messages"].([]dashboardMessage), payload["olderCursor"], true
}

func (c *historyChannel) all(cursor any, limit int) []dashboardMessage {
	c.t.Helper()
	var out []dashboardMessage
	for pages := 0; cursor != nil; pages++ {
		page, next, ok := c.older(cursor, limit)
		if !ok || pages > 200 {
			c.t.Fatalf("earlier history became unavailable after %d pages", pages)
		}
		out, cursor = append(page, out...), next
	}
	return out
}

func historyTexts(messages []dashboardMessage) []string {
	out := []string{}
	for _, m := range messages {
		out = append(out, m.Content[0]["text"])
	}
	return out
}

func (c *historyChannel) expect(got []dashboardMessage, want ...string) {
	c.t.Helper()
	if texts := historyTexts(got); !slices.Equal(texts, want) {
		c.t.Fatalf("restored %q, want %q", texts, want)
	}
}

func postID(letter string) string { return strings.Repeat(letter, 26) }

func fixtureReply(id, root, author, text string, when int) map[string]any {
	p := fixtureDashboardPost(id, author, text, when)
	p["root_id"] = root
	return p
}

func fixtureReceipt(id, root, input, run string, when int, parts ...string) map[string]any {
	entries := []map[string]any{}
	for i, part := range parts {
		entries = append(entries, map[string]any{"postId": part, "index": i, "kind": "text"})
	}
	p := fixtureReply(id, root, dashboardAgent, "Answer committed", when)
	p["props"] = map[string]any{"octogee": map[string]any{
		"schemaVersion": 3, "semanticVersion": 1, "ordinal": 4, "projectionKind": "run", "itemId": "octogee:answer-commit", "kind": "agent.answer-commit", "agentId": "octogee-alice-coach",
		"sessionKey": dashboardSession, "runId": run, "conversationId": dashboardChannel, "mainChannelId": dashboardChannel, "mainRootPostId": root, "inputPostId": input, "turnId": root, "status": "completed",
		"answer": map[string]any{"terminalOutcome": "completed", "deliveryOutcome": "delivered", "postIds": parts, "parts": entries},
	}}
	return p
}

func TestDashboardHistoryJoinsAnswerPartsAndHidesActivity(t *testing.T) {
	two := fixtureReply(postID("f"), postID("d"), dashboardAgent, "second", 3)
	two["file_ids"] = []string{postID("i")}
	receipt := fixtureReceipt(postID("g"), postID("d"), postID("d"), "run-1", 4, postID("e"), postID("f"))
	receipt["props"].(map[string]any)["octogee"].(map[string]any)["answer"].(map[string]any)["parts"].([]map[string]any)[1]["kind"] = "media"
	tool := fixtureReply(postID("h"), postID("d"), dashboardAgent, "internal tool", 4)
	tool["props"] = map[string]any{"octogee": map[string]any{"projectionKind": "activity"}}
	c := newHistoryChannel(t, fixtureDashboardPost(postID("d"), dashboardHuman, "question", 1), fixtureReply(postID("e"), postID("d"), dashboardAgent, "first", 2), two, receipt, tool)
	got := c.all(c.open(nativeTurn(100, "")), 100)
	c.expect(got, "question", "first\n\nsecond\n\n[media attachment]")
	if got[0].Role != "user" || got[1].Metadata.ID != postID("g") || got[1].Metadata.RunID != "run-1" || got[1].Timestamp != 3 {
		t.Fatalf("lost answer identity: %+v", got)
	}
}

func TestDashboardHistoryRestoresTextAndBlankCardAnswerParts(t *testing.T) {
	root := postID("d")
	card := fixtureReply(postID("f"), root, dashboardAgent, "", 3)
	receipt := fixtureReceipt(postID("g"), root, root, "run-1", 4, postID("e"), postID("f"))
	receipt["props"].(map[string]any)["octogee"].(map[string]any)["answer"].(map[string]any)["parts"].([]map[string]any)[1]["kind"] = "card"
	c := newHistoryChannel(t, fixtureDashboardPost(root, dashboardHuman, "question", 1), fixtureReply(postID("e"), root, dashboardAgent, "summary", 2), card, receipt)
	c.expect(c.all(c.open(nativeTurn(100, "")), 100), "question", "summary\n\n[card]")
}

func TestDashboardHistoryWithholdsOnlyTheAnswerThatNoLongerMatchesItsReceipt(t *testing.T) {
	for _, tc := range []struct {
		name, post, field string
		want              []string
	}{
		{"deleted input", postID("e"), "delete_at", []string{"earlier", "question", "later"}},
		{"deleted part", postID("f"), "delete_at", []string{"earlier", "question", "follow-up", "later"}},
		{"edited part", postID("g"), "edit_at", []string{"earlier", "question", "follow-up", "later"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := postID("d")
			c := newHistoryChannel(t,
				fixtureDashboardPost(postID("i"), dashboardHuman, "earlier", 1),
				fixtureDashboardPost(root, dashboardHuman, "question", 10),
				fixtureReply(postID("e"), root, dashboardHuman, "follow-up", 20),
				fixtureReply(postID("f"), root, dashboardAgent, "part one", 21),
				fixtureReply(postID("g"), root, dashboardAgent, "part two", 22),
				fixtureReceipt(postID("h"), root, postID("e"), "run-1", 23, postID("f"), postID("g")),
				fixtureDashboardPost(postID("j"), dashboardHuman, "later", 30),
			)
			for _, p := range c.posts {
				if p["id"] == tc.post {
					p[tc.field], p["update_at"] = 90, 90
				}
			}
			c.expect(c.all(c.open(nativeTurn(100, "")), 100), tc.want...)
		})
	}
}

func TestDashboardHistoryContinuesAfterARetryReplacesTheLastRestoredAnswer(t *testing.T) {
	root := postID("d")
	c := newHistoryChannel(t,
		fixtureDashboardPost(postID("i"), dashboardHuman, "earlier", 1),
		fixtureDashboardPost(root, dashboardHuman, "question", 10),
		fixtureReply(postID("f"), root, dashboardAgent, "first try", 20),
		fixtureReceipt(postID("g"), root, root, "run-1", 21, postID("f")),
	)
	page, next, _ := c.older(c.open(nativeTurn(100, "")), 1)
	c.expect(page, "first try")
	c.posts = append(c.posts, fixtureReply(postID("h"), root, dashboardAgent, "second try", 30), fixtureReceipt(postID("j"), root, root, "run-2", 31, postID("h")))
	c.expect(c.all(next, 100), "earlier", "question")
}

func TestDashboardHistoryExcludesEveryNativeTurnQueuedBeforeTheFirstWasRecorded(t *testing.T) {
	c := newHistoryChannel(t,
		fixtureDashboardPost(postID("i"), dashboardHuman, "earlier", 90),
		fixtureDashboardPost(postID("g"), dashboardHuman, "first queued", 100),
		fixtureDashboardPost(postID("j"), dashboardHuman, "never recorded", 105),
		fixtureDashboardPost(postID("h"), dashboardHuman, "second queued", 110),
	)
	cursor := c.open(nativeTurn(120, "57e3630fdaf49a6cbf09661b1703ecfa4454d5c4928673b908d3733963b556bd"), nativeTurn(130, "41fcfe614207849474e812e3743f8b3a5f6e9357eaebf69f532aa9973926c596"))
	c.expect(c.all(cursor, 1), "earlier", "never recorded")
}

func TestDashboardHistoryExcludesATurnRecordedOnANewerNativePage(t *testing.T) {
	c := newHistoryChannel(t,
		fixtureDashboardPost(postID("i"), dashboardHuman, "earlier", 90),
		fixtureDashboardPost(postID("g"), dashboardHuman, "first queued", 100),
		fixtureDashboardPost(postID("h"), dashboardHuman, "second queued", 110),
	)
	newest, _ := c.socket.prepare("chat.history", map[string]any{"params": map[string]any{"sessionKey": dashboardSession}})
	c.socket.attach(newest, map[string]any{"messages": []any{nativeTurn(130, "41fcfe614207849474e812e3743f8b3a5f6e9357eaebf69f532aa9973926c596")}, "hasMore": true, "olderCursor": "native"})
	c.expect(c.all(c.open(nativeTurn(120, "57e3630fdaf49a6cbf09661b1703ecfa4454d5c4928673b908d3733963b556bd")), 100), "earlier")
}

func TestDashboardHistoryKeepsTheNativeBoundaryWhenTheLastNativePageIsEmpty(t *testing.T) {
	c := newHistoryChannel(t,
		fixtureDashboardPost(postID("i"), dashboardHuman, "earlier", 90),
		fixtureDashboardPost(postID("g"), dashboardAgent, "already shown", 130),
	)
	newest, _ := c.socket.prepare("chat.history", map[string]any{"params": map[string]any{"sessionKey": dashboardSession}})
	c.socket.attach(newest, map[string]any{"messages": []any{nativeTurn(120, "")}, "hasMore": true, "olderCursor": "native"})
	c.socket.attach(newest, map[string]any{"messages": []any{nativeTurn(140, "")}, "hasMore": true, "olderCursor": "refreshed"})
	last, _ := c.socket.prepare("chat.history", map[string]any{"params": map[string]any{"sessionKey": dashboardSession, "cursor": "native"}})
	payload := map[string]any{"messages": []any{}}
	c.socket.attach(last, payload)
	c.expect(c.all(payload["olderCursor"], 100), "earlier")
}

func TestDashboardHistoryExcludesATurnRecordedAfterTheCursorWasIssued(t *testing.T) {
	c := newHistoryChannel(t,
		fixtureDashboardPost(postID("i"), dashboardHuman, "earlier", 90),
		fixtureDashboardPost(postID("h"), dashboardHuman, "still queued", 110),
	)
	cursor := c.open(nativeTurn(120, ""))
	c.native = []any{nativeTurn(130, "41fcfe614207849474e812e3743f8b3a5f6e9357eaebf69f532aa9973926c596"), map[string]any{"timestamp": float64(140), "role": "assistant"}}
	c.expect(c.all(cursor, 100), "earlier")
}

func TestDashboardHistoryExcludesATurnRecordedBetweenRestoredPages(t *testing.T) {
	c := newHistoryChannel(t,
		fixtureDashboardPost(postID("i"), dashboardHuman, "earlier", 90),
		fixtureDashboardPost(postID("h"), dashboardHuman, "still queued", 110),
		fixtureDashboardPost(postID("k"), dashboardAgent, "update", 115),
	)
	page, next, _ := c.older(c.open(nativeTurn(120, "")), 1)
	c.expect(page, "update")
	c.native = []any{nativeTurn(130, "41fcfe614207849474e812e3743f8b3a5f6e9357eaebf69f532aa9973926c596"), map[string]any{"timestamp": float64(140), "role": "assistant"}}
	c.expect(c.all(next, 1), "earlier")
}

func TestDashboardHistoryRefusesRestoreWhenNativeRefreshDoesNotOverlap(t *testing.T) {
	t.Run("direct refresh", func(t *testing.T) {
		c := newHistoryChannel(t,
			fixtureDashboardPost(postID("i"), dashboardHuman, "earlier", 90),
			fixtureDashboardPost(postID("h"), dashboardHuman, "still queued", 110),
		)
		cursor := c.open(nativeTurn(120, ""))
		c.native = []any{nativeTurn(130, "41fcfe614207849474e812e3743f8b3a5f6e9357eaebf69f532aa9973926c596")}
		for i := range 101 {
			c.native = append(c.native, map[string]any{"timestamp": float64(131 + i), "role": "assistant"})
		}
		if _, _, ok := c.older(cursor, 100); ok {
			t.Fatal("restored history even though more than 100 native messages hid the queued turn")
		}
	})
	t.Run("disjoint first-page refresh before cursor use", func(t *testing.T) {
		c := newHistoryChannel(t,
			fixtureDashboardPost(postID("i"), dashboardHuman, "earlier", 90),
			fixtureDashboardPost(postID("h"), dashboardHuman, "still queued", 110),
		)
		cursor := c.open(nativeTurn(120, ""))
		c.native = []any{nativeTurn(130, "41fcfe614207849474e812e3743f8b3a5f6e9357eaebf69f532aa9973926c596")}
		for i := range 101 {
			c.native = append(c.native, map[string]any{"timestamp": float64(131 + i), "role": "assistant"})
		}
		refresh, _ := c.socket.prepare("chat.history", map[string]any{"params": map[string]any{"sessionKey": dashboardSession}})
		c.socket.attach(refresh, map[string]any{"sessionId": c.id, "messages": append([]any{}, c.native[len(c.native)-100:]...), "hasMore": true, "olderCursor": "native"})
		if _, _, ok := c.older(cursor, 100); ok {
			t.Fatal("a disjoint first-page refresh hid the native gap")
		}
	})
	t.Run("recovers after native pagination bridges the gap", func(t *testing.T) {
		c := newHistoryChannel(t,
			fixtureDashboardPost(postID("i"), dashboardHuman, "earlier", 90),
			fixtureDashboardPost(postID("h"), dashboardHuman, "still queued", 110),
		)
		cursor := c.open(nativeTurn(120, ""))
		c.native = []any{nativeTurn(130, "41fcfe614207849474e812e3743f8b3a5f6e9357eaebf69f532aa9973926c596")}
		for i := range 101 {
			c.native = append(c.native, map[string]any{"timestamp": float64(131 + i), "role": "assistant"})
		}
		refresh, _ := c.socket.prepare("chat.history", map[string]any{"params": map[string]any{"sessionKey": dashboardSession}})
		c.socket.attach(refresh, map[string]any{"sessionId": c.id, "messages": append([]any{}, c.native[len(c.native)-100:]...), "hasMore": true, "olderCursor": "bridge-tok"})
		bridge, _ := c.socket.prepare("chat.history", map[string]any{"params": map[string]any{"sessionKey": dashboardSession, "cursor": "bridge-tok"}})
		c.socket.attach(bridge, map[string]any{"sessionId": c.id, "messages": []any{nativeTurn(115, ""), c.native[0], c.native[1]}, "hasMore": true, "olderCursor": "older-tok"})
		c.expect(c.all(cursor, 100), "earlier")
	})
}

func TestDashboardHistoryReplacesAMessageLargerThanTheResponseBudget(t *testing.T) {
	c := newHistoryChannel(t, fixtureDashboardPost(postID("i"), dashboardHuman, "earlier", 90), fixtureDashboardPost(postID("k"), dashboardAgent, strings.Repeat("a", 4000), 100))
	c.budget = 1000
	c.expect(c.all(c.open(nativeTurn(120, "")), 100), "earlier", "[chat.history omitted: message too large]")
}

func TestDashboardHistoryDropsAnAnswerWhosePartIsDeletedDuringTheScan(t *testing.T) {
	for name, activityBytes := range map[string]int{"small thread": 0, "large thread": 40 << 10} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				root := postID("d")
				c := newHistoryChannel(t, fixtureDashboardPost(root, dashboardHuman, "question", 1),
					fixtureReply(postID("f"), root, dashboardAgent, "answer", 80), fixtureReceipt(postID("g"), root, root, "run-1", 81, postID("f")))
				c.addActivity(60, 0, root, 2)
				c.activityBytes = activityBytes
				cursor := c.open(nativeTurn(100, ""))
				c.reply = func(q url.Values) string {
					page := mattermostPage(c.posts, q)
					if q.Get("per_page") == "50" {
						c.posts[1]["delete_at"] = 90
					}
					return page
				}
				c.expect(c.all(cursor, 100), "question")
			})
		})
	}
}

func TestDashboardHistoryPassesAThreadLargerThanTheReadBudget(t *testing.T) {
	for _, tc := range []struct {
		name, deleted string
		want          []string
	}{
		{"live", "", []string{"earlier", "root", "question", "first\n\nsecond"}},
		{"retried", "", []string{"earlier", "root", "question", "first\n\nsecond"}},
		{"deleted input", postID("e"), []string{"earlier", "root"}},
		{"deleted part", postID("f"), []string{"earlier", "root", "question"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				root := postID("d")
				c := newHistoryChannel(t, fixtureDashboardPost(postID("i"), dashboardHuman, "earlier", 1), fixtureDashboardPost(root, dashboardHuman, "root", 2),
					fixtureReply(postID("e"), root, dashboardHuman, "question", 3), fixtureReply(postID("f"), root, dashboardAgent, "first", 4))
				c.addActivity(220, 0, root, 10)
				c.posts = append(c.posts, fixtureReply(postID("g"), root, dashboardAgent, "second", 400), fixtureReceipt(postID("h"), root, postID("e"), "run-1", 401, postID("f"), postID("g")))
				if tc.name == "retried" {
					c.posts = append(c.posts, fixtureReply(postID("j"), root, dashboardAgent, "abandoned", 5), fixtureReceipt(postID("k"), root, postID("e"), "run-0", 6, postID("j")))
				}
				for _, p := range c.posts {
					if p["id"] == tc.deleted {
						p["delete_at"] = 500
					}
				}
				c.expect(c.all(c.open(nativeTurn(1000, "")), 1), tc.want...)
			})
		})
	}
}

func TestDashboardHistoryPassesAnOversizedThreadBehindAPageTheNativeTranscriptCovers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root := postID("d")
		c := newHistoryChannel(t, fixtureDashboardPost(root, dashboardHuman, "question", 1))
		c.addActivity(220, 0, root, 10)
		for i := range 50 {
			c.posts = append(c.posts, fixtureDashboardPost(fmt.Sprintf("%026d", 1000+i), dashboardHuman, "covered", 1000+i))
		}
		c.expect(c.all(c.open(nativeTurn(900, "")), 100), "question")
	})
}

func TestDashboardHistoryWithholdsSplitAnswerPartWhenReceiptIsAboveSeekAnchorInOversizedThread(t *testing.T) {
	for _, tc := range []struct {
		name  string
		field string
	}{
		{"live split across native boundary", ""},
		{"edited second part", "edit_at"},
		{"deleted second part", "delete_at"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				root := postID("d")
				second := fixtureReply(postID("g"), root, dashboardAgent, "second", 400)
				if tc.field != "" {
					second[tc.field], second["update_at"] = 600, 600
				}
				c := newHistoryChannel(t,
					fixtureDashboardPost(root, dashboardHuman, "question", 1),
					fixtureReply(postID("f"), root, dashboardAgent, "first", 2),
					second,
					fixtureReceipt(postID("h"), root, root, "run-1", 500, postID("f"), postID("g")),
				)
				c.addActivity(220, 0, root, 10)
				for i := range 60 {
					c.posts = append(c.posts, fixtureDashboardPost(fmt.Sprintf("%026d", 1000+i), dashboardHuman, "covered", 401+i))
				}
				c.expect(c.all(c.open(nativeTurn(300, "")), 100), "question")
			})
		})
	}
}

func TestDashboardHistoryResumesReceiptCollectionAcrossOverEightMebibytesOfCoveredThreadReplies(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root := postID("d")
		c := newHistoryChannel(t,
			fixtureDashboardPost(root, dashboardHuman, "question", 1),
			fixtureReply(postID("f"), root, dashboardAgent, "first", 2),
			fixtureReply(postID("g"), root, dashboardAgent, "second", 700),
			fixtureReceipt(postID("h"), root, root, "run-1", 701, postID("f"), postID("g")),
		)
		c.addActivity(220, 0, root, 400)
		c.expect(c.all(c.open(nativeTurn(300, "")), 100), "question")
	})
}

func TestDashboardHistoryContinuesAfterRunningOutOfTimeInAnOversizedThread(t *testing.T) {
	for name, pageTime := range map[string]time.Duration{
		"while collecting receipts": 300 * time.Millisecond,
		"after collecting receipts": 200 * time.Millisecond,
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				root := postID("d")
				c := newHistoryChannel(t,
					fixtureDashboardPost(root, dashboardHuman, "question", 1),
					fixtureDashboardPost(postID("e"), dashboardHuman, "at boundary", 300),
					fixtureReply(postID("f"), root, dashboardAgent, "first", 2),
					fixtureReply(postID("g"), root, dashboardAgent, "second", 700),
					fixtureReceipt(postID("h"), root, root, "run-1", 701, postID("f"), postID("g")),
				)
				c.addActivity(100, 0, root, 400)
				c.addActivity(120, 200, root, 10)
				for i := range 49 {
					c.posts = append(c.posts, fixtureDashboardPost(fmt.Sprintf("%026d", 1000+i), dashboardHuman, "covered", 301+i))
				}
				c.patience = 2 * time.Second
				c.reply = func(q url.Values) string {
					if q.Get("per_page") == "50" {
						time.Sleep(pageTime)
					}
					return mattermostPage(c.posts, q)
				}
				cursor := c.open(nativeTurn(300, ""))
				started := time.Now()
				page, next, ok := c.older(cursor, 100)
				if !ok || next == nil || len(page) != 0 {
					t.Fatalf("expected partial continuation before context deadline, got ok=%v next=%v len=%d", ok, next, len(page))
				}
				if took := time.Since(started); took > c.patience/2+pageTime {
					t.Fatalf("read for %s of a %s request", took, c.patience)
				}
				c.patience = 0
				c.reply = func(q url.Values) string { return mattermostPage(c.posts, q) }
				c.expect(c.all(next, 100), "question")
			})
		})
	}
}

func TestDashboardHistoryKeepsAnAnswerWholeWhenALaterPageMeetsAnOversizedThread(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root, busy := postID("d"), postID("b")
		c := newHistoryChannel(t,
			fixtureDashboardPost(busy, dashboardHuman, "other", 8), fixtureDashboardPost(root, dashboardHuman, "question", 9),
			fixtureReply(postID("f"), root, dashboardAgent, "first", 10), fixtureReply(postID("g"), root, dashboardAgent, "second", 400),
			fixtureReceipt(postID("h"), root, root, "run-1", 401, postID("f"), postID("g")),
		)
		want := []string{"other", "question"}
		for i := range 60 {
			c.posts = append(c.posts, fixtureDashboardPost(fmt.Sprintf("%026d", 1000+i), dashboardHuman, strconv.Itoa(i), 330+i))
			want = append(want, strconv.Itoa(i))
		}
		c.addActivity(220, 0, busy, 100)
		c.expect(c.all(c.open(nativeTurn(1000, "")), 40), append(want, "first\n\nsecond")...)
	})
}

func TestDashboardHistorySendsAnEmptyListWhenAPageHoldsOnlyActivity(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root := postID("d")
		c := newHistoryChannel(t, fixtureDashboardPost(root, dashboardAgent, "Answer committed", 1))
		c.addActivity(400, 0, root, 10)
		page, next, ok := c.older(c.open(nativeTurn(1000, "")), 100)
		raw, _ := json.Marshal(page)
		if !ok || next == nil || string(raw) != "[]" {
			t.Fatalf("activity page sent %s, continuation %v", raw, next)
		}
	})
}

func TestDashboardHistoryRefusesAPageWhoseNativeTranscriptWasReplaced(t *testing.T) {
	posts := []map[string]any{fixtureDashboardPost(postID("i"), dashboardHuman, "earlier", 90), fixtureDashboardPost(postID("h"), dashboardHuman, "queued", 110)}
	t.Run("by a new session", func(t *testing.T) {
		c := newHistoryChannel(t, posts...)
		c.id = "first"
		stale := c.open(nativeTurn(120, ""))
		var current any
		c.grant = func() {
			c.grant, c.id = nil, "second"
			current = c.open(nativeTurn(130, "41fcfe614207849474e812e3743f8b3a5f6e9357eaebf69f532aa9973926c596"))
		}
		if _, _, ok := c.older(stale, 100); ok {
			t.Fatal("restored history for a superseded session")
		}
		c.expect(c.all(current, 100), "earlier")
	})
	t.Run("while posts load", func(t *testing.T) {
		c := newHistoryChannel(t, posts...)
		c.id = "first"
		stale := c.open(nativeTurn(120, ""))
		c.reply = func(q url.Values) string {
			c.id = "second"
			c.open(nativeTurn(130, ""))
			return mattermostPage(c.posts, q)
		}
		if _, _, ok := c.older(stale, 100); ok {
			t.Fatal("restored history for a superseded session")
		}
	})
	t.Run("by eviction", func(t *testing.T) {
		c := newHistoryChannel(t, posts...)
		stale := c.open(nativeTurn(120, ""))
		c.grant = func() {
			for i := range 64 {
				req, _ := c.socket.prepare("chat.history", map[string]any{"params": map[string]any{"sessionKey": fmt.Sprintf("agent:octogee-alice-coach:mattermost:group:%026d", i)}})
				c.socket.attach(req, map[string]any{"messages": []any{nativeTurn(130, "")}})
			}
		}
		if _, _, ok := c.older(stale, 100); ok {
			t.Fatal("restored history without the recorded turns")
		}
	})
}

func TestDashboardHistoryRestoresAnswersInThreadsTheAgentStarted(t *testing.T) {
	root := postID("d")
	c := newHistoryChannel(t,
		fixtureDashboardPost(root, dashboardAgent, "update", 10),
		fixtureReply(postID("e"), root, dashboardHuman, "question", 20),
		fixtureReply(postID("f"), root, dashboardAgent, "answer", 21),
		fixtureReceipt(postID("g"), root, postID("e"), "run-1", 22, postID("f")),
	)
	got := c.all(c.open(nativeTurn(100, "")), 100)
	c.expect(got, "update", "question", "answer")
	if got[2].Metadata.ID != postID("g") {
		t.Fatalf("the answer lost its receipt: %+v", got[2])
	}
}

func TestDashboardHistoryReachesPostsBehindMoreActivityThanOneRequestMayRead(t *testing.T) {
	var posts []map[string]any
	for i := range 3 {
		posts = append(posts, fixtureDashboardPost(fmt.Sprintf("%026d", i), dashboardHuman, strconv.Itoa(i), i+1))
	}
	for i := range 300 {
		p := fixtureDashboardPost(fmt.Sprintf("%026d", 100+i), dashboardAgent, strings.Repeat("a", 40<<10), 100+i)
		p["props"] = map[string]any{"octogee": map[string]any{"projectionKind": "activity"}}
		posts = append(posts, p)
	}
	for name, native := range map[string]int{"newer than the native transcript start": 50, "older than the native transcript start": 1000} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := newHistoryChannel(t, posts...)
				c.expect(c.all(c.open(nativeTurn(native, "")), 1000), "0", "1", "2")
				if native == 50 && c.bytes > 4<<20 {
					t.Fatalf("read %d bytes of posts the native transcript already covers", c.bytes)
				}
			})
		})
	}
}

func TestDashboardHistoryIgnoresTurnIdentityClaimedByAChannelMember(t *testing.T) {
	c := newHistoryChannel(t)
	for i, id := range []string{postID("g"), postID("h")} {
		p := fixtureDashboardPost(id, dashboardHuman, "claim", i+1)
		p["pending_post_id"] = "run-1"
		p["props"] = map[string]any{"octogeeControlSubmission": map[string]any{"id": "run-1", "userId": dashboardHuman}}
		c.posts = append(c.posts, p)
	}
	for _, m := range c.all(c.open(nativeTurn(100, "")), 100) {
		if m.Metadata.RunID != m.Metadata.ID || m.Metadata.IdempotencyKey != m.Metadata.ID+":user" {
			t.Fatalf("a member chose the turn identity %q (%q)", m.Metadata.RunID, m.Metadata.IdempotencyKey)
		}
	}
}

func TestDashboardHistoryKeepsPostsThatShareATimestampAcrossPages(t *testing.T) {
	var mixed, burst []map[string]any
	for i := range 48 {
		mixed = append(mixed, fixtureDashboardPost(fmt.Sprintf("%026d", 900-i), dashboardAgent, "line", 100-i))
	}
	mixed = append(mixed,
		fixtureDashboardPost(postID("g"), dashboardHuman, "line", 5), fixtureDashboardPost(postID("h"), dashboardHuman, "line", 5),
		fixtureDashboardPost(postID("i"), dashboardAgent, "line", 5), fixtureDashboardPost(postID("j"), dashboardHuman, "line", 1),
	)
	for i := range 120 {
		burst = append(burst, fixtureDashboardPost(fmt.Sprintf("%026d", i), dashboardHuman, "line", 7))
	}
	burst = append(burst, fixtureDashboardPost(postID("g"), dashboardHuman, "line", 1))
	for name, posts := range map[string][]map[string]any{"mixed roles at a page boundary": mixed, "more than a page at once": burst} {
		t.Run(name, func(t *testing.T) {
			for _, limit := range []int{49, 1000} {
				c := newHistoryChannel(t, posts...)
				seen := map[string]bool{}
				for _, m := range c.all(c.open(nativeTurn(1000, "")), limit) {
					if seen[m.Metadata.ID] {
						t.Fatalf("limit %d repeated %s", limit, m.Metadata.ID)
					}
					seen[m.Metadata.ID] = true
				}
				if len(seen) != len(posts) {
					t.Fatalf("limit %d restored %d of %d posts", limit, len(seen), len(posts))
				}
			}
		})
	}
}

// The pinned browser requests 1,000 older messages with a 3 MiB limit.
func TestDashboardHistoryRecoversPinnedBrowserPageWithoutRepeatingNativeTurn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newHistoryChannel(t)
		c.patience = time.Minute
		for n := 1; n <= 1022; n++ {
			author := dashboardAgent
			if n == 1022 {
				author = dashboardHuman
			}
			c.posts = append(c.posts, fixtureDashboardPost(fmt.Sprintf("%026d", n), author, strconv.Itoa(n), 1+n/3))
		}
		page, next, ok := c.older(c.open(nativeTurn(350, "891d4e69b7d0e309427690b7afa39e4ecab5e2b60e51ce005942d7f42e0d97cf")), 1000)
		if !ok || len(page) != 1000 || next == nil || c.reads > 24 {
			t.Fatalf("first page restored %d messages in %d reads", len(page), c.reads)
		}
		last, end, ok := c.older(next, 1000)
		if !ok || len(last) != 21 || end != nil {
			t.Fatalf("last page restored %d messages", len(last))
		}
		for i, m := range append(last, page...) {
			if m.Metadata.ID != fmt.Sprintf("%026d", i+1) {
				t.Fatalf("position %d holds %s", i, m.Metadata.ID)
			}
		}
	})
}

func TestDashboardHistoryRejectsUnusableUpstreamPages(t *testing.T) {
	for name, damage := range map[string]func(*historyChannel){
		"repeated page": func(c *historyChannel) {
			first := mattermostPage(c.posts, url.Values{"per_page": {"50"}})
			c.reply = func(url.Values) string { return first }
		},
		"different channel":   func(c *historyChannel) { c.posts[59]["channel_id"] = dashboardNextChannel },
		"malformed timestamp": func(c *historyChannel) { c.posts[59]["edit_at"] = nil },
		"duplicate post": func(c *historyChannel) {
			page := mattermostPage(c.posts, url.Values{"per_page": {"50"}})
			c.reply = func(url.Values) string {
				return strings.Replace(page, fmt.Sprintf("%026d", 58), fmt.Sprintf("%026d", 59), 1)
			}
		},
		"oversized": func(c *historyChannel) {
			c.reply = func(q url.Values) string { return mattermostPage(c.posts, q) + strings.Repeat(" ", 8<<20) }
		},
		"out of time": func(c *historyChannel) { c.patience = -time.Second },
		"out of time now": func(c *historyChannel) {
			ctx, cancel := context.WithTimeout(c.ctx, 0)
			c.t.Cleanup(cancel)
			c.ctx = ctx
		},
		"canceled": func(c *historyChannel) {
			ctx, cancel := context.WithCancel(c.ctx)
			cancel()
			c.ctx = ctx
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := newHistoryChannel(t)
				for i := range 60 {
					c.posts = append(c.posts, fixtureDashboardPost(fmt.Sprintf("%026d", i), dashboardHuman, "line", i+1))
				}
				cursor := c.open(nativeTurn(1000, ""))
				damage(c)
				if page, _, ok := c.older(cursor, 1000); ok {
					t.Fatalf("returned %d messages from an unusable page", len(page))
				}
				if c.reads > 4 {
					t.Fatalf("continued for %d reads", c.reads)
				}
			})
		})
	}
}

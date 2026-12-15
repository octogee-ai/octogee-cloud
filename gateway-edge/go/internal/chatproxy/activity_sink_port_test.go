package chatproxy

import (
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

const (
	nestedID = "gggggggggggggggggggggggggg"
	otherID  = "hhhhhhhhhhhhhhhhhhhhhhhhhh"
)

func newActivitySink(t *testing.T, extra fields) (*ChatProxy, *countingActivityFixture, *atomic.Bool) {
	t.Helper()
	f := &countingActivityFixture{activityFixture: &activityFixture{t: t, receipts: fields{}, posts: fields{mainID: fields{"id": mainID, "channel_id": ch, "user_id": "user", "root_id": ""}}, order: []string{mainID}}}
	maps.Copy(f.posts, extra)
	var failCommit atomic.Bool
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failCommit.Load() && strings.HasSuffix(r.URL.Path, "/write-receipts/commit") {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		f.ServeHTTP(w, r)
	}))
	t.Cleanup(s.Close)
	sidecar := sidecarBrokerTokenFile(t)
	env := func(k string) string {
		switch k {
		case "OPENCLAW_GATEWAY_TOKEN":
			return "test-token"
		case "OCTOGEE_SIDECAR_BROKER_TOKEN_PATH":
			return sidecar
		}
		return ""
	}
	return NewChatProxy(ProxyConfig{MMInternalURL: s.URL, Getenv: env, RuntimeBroker: NewHTTPRuntimeBroker(s.URL, "gw", nil, "", env)}), f, &failCommit
}

func sendActivity(t *testing.T, proxy *ChatProxy, event fields) (int, fields) {
	t.Helper()
	w := httptest.NewRecorder()
	if !proxy.HandleHTTP(w, activityRequest(t, canonical(event), "")) {
		t.Fatal("activity intake not handled")
	}
	var body fields
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	return w.Code, body
}

func createdPosts(f *countingActivityFixture) int {
	n := 0
	for _, path := range f.seen() {
		if path == "/api/v4/posts" {
			n++
		}
	}
	return n
}

func subagentStart() fields {
	e := testEvent(started, rootItem, 0)
	r := object(e, "ref")
	r["origin"], r["parentRunId"], r["sessionKey"] = "subagent", "parent-run", "agent:"+activityAgent+":subagent:child"
	return e
}

func TestActivitySinkVerifiesTheTurnRootAndHumanInputBeforeWriting(t *testing.T) {
	post := func(id, root, user string) fields {
		return fields{"id": id, "channel_id": ch, "root_id": root, "user_id": user}
	}
	for _, tc := range []struct {
		name  string
		root  fields
		input fields
		ok    bool
	}{
		{"an exact nested human input under the turn root", nil, post(nestedID, mainID, "user"), true},
		{"a nested input that does not exist", nil, nil, false},
		{"a nested input under another root", nil, post(nestedID, otherID, "user"), false},
		{"a nested input authored by the agent account", nil, post(nestedID, mainID, coachID), false},
		{"a turn root authored by the agent account", post(mainID, "", coachID), post(nestedID, mainID, "user"), false},
		{"a turn root without an author", fields{"id": mainID, "channel_id": ch, "root_id": ""}, post(nestedID, mainID, "user"), false},
		{"a deleted turn root", fields{"id": mainID, "channel_id": ch, "root_id": "", "user_id": "user", "delete_at": 9}, post(nestedID, mainID, "user"), false},
		{"a turn root in another channel", fields{"id": mainID, "channel_id": otherID, "root_id": "", "user_id": "user"}, post(nestedID, mainID, "user"), false},
		{"a turn root that is itself a reply", post(mainID, otherID, "user"), post(nestedID, mainID, "user"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			extra := fields{}
			if tc.root != nil {
				extra[mainID] = tc.root
			}
			if tc.input != nil {
				extra[nestedID] = tc.input
			}
			proxy, f, _ := newActivitySink(t, extra)
			event := testEvent(started, rootItem, 0)
			object(event, "ref")["inputPostId"] = nestedID
			status, body := sendActivity(t, proxy, event)
			if tc.ok {
				if status != http.StatusCreated || createdPosts(f) != 1 {
					t.Fatalf("%d %v posts=%d", status, body, createdPosts(f))
				}
				return
			}
			if status != http.StatusServiceUnavailable || body["error"] != "activity_integrity_failure" || createdPosts(f) != 0 {
				t.Fatalf("%d %v posts=%d", status, body, createdPosts(f))
			}
			for _, path := range f.seen() {
				if strings.HasSuffix(path, "/claim") {
					t.Fatalf("claimed a receipt for an unverified turn")
				}
			}
		})
	}
}

func TestActivitySinkReplayRefusesAJournalPostThatNoLongerMatches(t *testing.T) {
	for _, tc := range []struct {
		name   string
		event  func() fields
		change func(post fields)
	}{
		{"a changed parent run", subagentStart, func(p fields) { object(object(p, "props"), "octogee")["parentRunId"] = "foreign-parent" }},
		{"a removed parent run", subagentStart, func(p fields) { delete(object(object(p, "props"), "octogee"), "parentRunId") }},
		{"a deleted post", func() fields { return testEvent(started, rootItem, 0) }, func(p fields) { p["delete_at"] = 9 }},
		{"a post moved under another root", func() fields { return testEvent(started, rootItem, 0) }, func(p fields) { p["root_id"] = otherID }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proxy, f, _ := newActivitySink(t, nil)
			event := tc.event()
			status, body := sendActivity(t, proxy, event)
			if status != http.StatusCreated {
				t.Fatalf("%d %v", status, body)
			}
			f.Lock()
			tc.change(object(f.posts, field(body, "activityRootPostId")))
			f.Unlock()
			status, body = sendActivity(t, proxy, event)
			if status != http.StatusServiceUnavailable || body["error"] != "activity_integrity_failure" || createdPosts(f) != 1 {
				t.Fatalf("%d %v posts=%d", status, body, createdPosts(f))
			}
		})
	}
}

func TestActivitySinkRecoversAWriteInterruptedBeforeItsReceiptCommitted(t *testing.T) {
	proxy, f, failCommit := newActivitySink(t, nil)
	event := testEvent(started, rootItem, 0)
	failCommit.Store(true)
	if status, body := sendActivity(t, proxy, event); status != http.StatusServiceUnavailable {
		t.Fatalf("%d %v", status, body)
	}
	f.Lock()
	receipt := object(f.receipts, field(event, "eventKey"))
	posted := field(receipt, "postId")
	if receipt["state"] != "posted" || posted == "" {
		f.Unlock()
		t.Fatalf("receipt %v", receipt)
	}
	f.Unlock()
	failCommit.Store(false)
	status, body := sendActivity(t, proxy, event)
	if status != http.StatusOK || body["outcome"] != "duplicate" || body["activityRootPostId"] != posted || createdPosts(f) != 1 {
		t.Fatalf("%d %v posts=%d", status, body, createdPosts(f))
	}
	f.Lock()
	defer f.Unlock()
	if object(f.receipts, field(event, "eventKey"))["state"] != "committed" {
		t.Fatal("recovered write was not committed")
	}
}

func TestActivitySinkRecoveryFailsWhenItsHistoryAnchorIsGone(t *testing.T) {
	proxy, f, _ := newActivitySink(t, nil)
	if status, body := sendActivity(t, proxy, testEvent(started, rootItem, 0)); status != http.StatusCreated {
		t.Fatalf("%d %v", status, body)
	}
	step := testEvent(completed, "step", 1)
	step["item"] = fields{"status": "completed", "kind": "tool", "summary": "Ran inspection"}
	status, body := sendActivity(t, proxy, step)
	if status != http.StatusCreated {
		t.Fatalf("%d %v", status, body)
	}
	f.Lock()
	receipt := object(f.receipts, field(step, "eventKey"))
	id := field(receipt, "postId")
	receipt["state"], receipt["historyAnchorPostId"] = "claimed", "zzzzzzzzzzzzzzzzzzzzzzzzzz"
	delete(receipt, "postId")
	delete(f.posts, id)
	f.order = f.order[1:]
	f.Unlock()
	status, body = sendActivity(t, proxy, step)
	if status != http.StatusServiceUnavailable || body["error"] != "activity_integrity_failure" || createdPosts(f) != 2 {
		t.Fatalf("%d %v posts=%d", status, body, createdPosts(f))
	}
}

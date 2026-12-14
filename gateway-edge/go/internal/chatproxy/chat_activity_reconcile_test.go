package chatproxy

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/auth"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/ws"
)

func wiredConfig(slugs ...string) map[string]any {
	var list, bindings []any
	accounts := map[string]any{}
	for _, slug := range slugs {
		list = append(list, map[string]any{"id": "octogee-" + slug + "-coach"})
		accounts[slug+"-coach"] = map[string]any{}
		bindings = append(bindings, map[string]any{"agentId": "octogee-" + slug + "-coach", "match": map[string]any{"channel": "mattermost", "accountId": slug + "-coach"}})
	}
	return map[string]any{"agents": map[string]any{"list": list}, "channels": map[string]any{"mattermost": map[string]any{"accounts": accounts}}, "bindings": bindings}
}

func writeMounted(t *testing.T, config map[string]any, dirs ...string) (string, string) {
	t.Helper()
	root := t.TempDir()
	users := filepath.Join(root, "customers")
	for _, dir := range dirs {
		if err := os.MkdirAll(filepath.Join(users, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	raw, _ := json.Marshal(config)
	path := filepath.Join(root, "openclaw.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return users, path
}

func TestWiredDefaultAgentSlugsNeedsAgentAccountAndBinding(t *testing.T) {
	config := wiredConfig("alice", "bob", "carol", "dave")
	config["agents"].(map[string]any)["list"] = config["agents"].(map[string]any)["list"].([]any)[:3]
	delete(config["channels"].(map[string]any)["mattermost"].(map[string]any)["accounts"].(map[string]any), "bob-coach")
	config["bindings"] = config["bindings"].([]any)[:2]
	users, path := writeMounted(t, config, "alice", "bob", "carol", "dave", "Not_A_Slug", "erin")
	if err := os.WriteFile(filepath.Join(users, "frank"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	slugs, ok := WiredDefaultAgentSlugs(users, path)
	if !ok || !reflect.DeepEqual(slugs, []string{"alice"}) {
		t.Fatalf("slugs %v ok %v", slugs, ok)
	}

	keyed := wiredConfig("alice")
	keyed["agents"] = map[string]any{"entries": map[string]any{"octogee-alice-coach": map[string]any{}}, "list": []any{}}
	users, path = writeMounted(t, keyed, "alice")
	if slugs, ok := WiredDefaultAgentSlugs(users, path); !ok || !reflect.DeepEqual(slugs, []string{"alice"}) {
		t.Fatalf("keyed entries: slugs %v ok %v", slugs, ok)
	}

	if _, ok := WiredDefaultAgentSlugs(filepath.Join(t.TempDir(), "absent"), path); ok {
		t.Fatal("missing users directory reported a mounted set")
	}
	if _, ok := WiredDefaultAgentSlugs(users, filepath.Join(t.TempDir(), "absent.json")); ok {
		t.Fatal("missing config reported a mounted set")
	}
}

type fakeAgents struct {
	mu    sync.Mutex
	adds  []string
	gone  []string
	needs map[string]bool
}

func (f *fakeAgents) Add(id, token string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.adds = append(f.adds, id+"/"+token)
}
func (f *fakeAgents) Remove(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gone = append(f.gone, id)
}
func (f *fakeAgents) NeedsIdentity(id string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.needs[id]
}

func TestChatActivityReconcileMakesNoBrokerCallsForAHealthyIdleUser(t *testing.T) {
	users, path := writeMounted(t, wiredConfig("alice", "bob"), "alice", "bob")
	agents := &fakeAgents{needs: map[string]bool{}}
	var resolved []string
	r := &ChatActivityReconciler{
		UsersDir: users, ConfigPath: path, Agents: agents, Log: func(string, string) {},
		Resolve: func(_ context.Context, agentID string) (ChatActivityIdentity, bool, error) {
			resolved = append(resolved, agentID)
			return ChatActivityIdentity{MMUserID: "mm-" + agentID, Token: "pat-" + agentID}, true, nil
		},
	}
	for range 100 {
		r.Reconcile(context.Background())
	}
	if !reflect.DeepEqual(resolved, []string{"octogee-alice-coach", "octogee-bob-coach"}) || len(agents.adds) != 2 || len(agents.gone) != 0 {
		t.Fatalf("resolved %d identities, added %d agents, removed %v", len(resolved), len(agents.adds), agents.gone)
	}

	agents.needs["mm-octogee-bob-coach"] = true
	r.Reconcile(context.Background())
	if !reflect.DeepEqual(resolved[2:], []string{"octogee-bob-coach"}) {
		t.Fatalf("lost socket resolved %v", resolved[2:])
	}
}

func TestChatActivityReconcileRemovesUnmountedAgentsAndKeepsAgentsOnLookupFailure(t *testing.T) {
	users, path := writeMounted(t, wiredConfig("alice", "bob"), "alice", "bob")
	agents := &fakeAgents{needs: map[string]bool{}}
	fail := false
	r := &ChatActivityReconciler{
		UsersDir: users, ConfigPath: path, Agents: agents, Log: func(string, string) {},
		Resolve: func(_ context.Context, agentID string) (ChatActivityIdentity, bool, error) {
			if fail {
				return ChatActivityIdentity{}, false, errors.New("broker HTTP 503")
			}
			if agentID == "octogee-bob-coach" {
				return ChatActivityIdentity{}, false, nil
			}
			return ChatActivityIdentity{MMUserID: "mm-alice", Token: "pat-alice"}, true, nil
		},
	}
	r.Reconcile(context.Background())
	if !reflect.DeepEqual(agents.adds, []string{"mm-alice/pat-alice"}) {
		t.Fatalf("adds %v", agents.adds)
	}
	fail = true
	agents.needs["mm-alice"] = true
	r.Reconcile(context.Background())
	if len(agents.gone) != 0 {
		t.Fatalf("lookup failure removed %v", agents.gone)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	r.Reconcile(context.Background())
	if len(agents.gone) != 0 {
		t.Fatalf("unreadable config removed %v", agents.gone)
	}
	if err := os.WriteFile(path, mustJSON(wiredConfig("bob")), 0o600); err != nil {
		t.Fatal(err)
	}
	r.Reconcile(context.Background())
	if !reflect.DeepEqual(agents.gone, []string{"mm-alice"}) {
		t.Fatalf("removed %v", agents.gone)
	}
}

func mustJSON(v any) []byte {
	raw, _ := json.Marshal(v)
	return raw
}

func TestChatActivityReconcileResolvesAgainAfterARejectedLogin(t *testing.T) {
	users, path := writeMounted(t, wiredConfig("alice"), "alice")
	h := newListenerHarness(t)
	tokens := []string{"pat-old", "pat-new"}
	var resolved int
	r := &ChatActivityReconciler{
		UsersDir: users, ConfigPath: path, Agents: h.listeners, Log: func(string, string) {},
		Resolve: func(context.Context, string) (ChatActivityIdentity, bool, error) {
			token := tokens[min(resolved, len(tokens)-1)]
			resolved++
			return ChatActivityIdentity{MMUserID: "coach-1", Token: token}, true, nil
		},
	}
	r.Reconcile(context.Background())
	first := h.nextSocket(t)
	first.send(t, map[string]any{"status": "FAIL", "seq_reply": 1})
	waitFor(t, func() bool { return h.listeners.NeedsIdentity("coach-1") })
	r.Reconcile(context.Background())
	if resolved != 2 {
		t.Fatalf("resolved %d times, want 2", resolved)
	}
	var replaced *fakeChatSocket
	for replaced == nil {
		s := h.nextSocket(t)
		waitFor(t, func() bool { return len(s.written()) == 1 })
		if strings.Contains(s.written()[0], `"pat-new"`) {
			replaced = s
		} else {
			_ = s.Close()
		}
	}
	replaced.send(t, map[string]any{"status": "OK", "seq_reply": 1})
	waitFor(t, func() bool { return !h.listeners.NeedsIdentity("coach-1") })
	for range 10 {
		r.Reconcile(context.Background())
	}
	if resolved != 2 {
		t.Fatalf("healthy socket resolved again: %d", resolved)
	}
}

func TestStartChatActivityDemandReportsAMountedUsersChat(t *testing.T) {
	tokenPath := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenPath, []byte("synthetic-gateway"), 0o600); err != nil {
		t.Fatal(err)
	}
	demands := make(chan map[string]any, 4)
	broker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		switch r.URL.Path {
		case agentIdentityBrokerPath:
			if r.Header.Get(auth.SidecarBrokerTokenHeader) != "synthetic-gateway" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"identity": map[string]any{"agentId": body["agentId"], "coachMmUserId": "coach-1", "coachToken": "pat-alice"}})
		case ChatDemandPath:
			demands <- body
			_ = json.NewEncoder(w).Encode(map[string]any{"recorded": true})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer broker.Close()
	mm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := ws.Accept(w, r, ws.AcceptOptions{})
		if err != nil {
			return
		}
		_, challenge, err := c.ReadMessage()
		if err != nil || !strings.Contains(string(challenge), `"pat-alice"`) {
			_ = c.Close()
			return
		}
		_ = c.WriteText(`{"status":"OK","seq_reply":1}`)
		post, _ := json.Marshal(map[string]any{"id": "post-1", "channel_id": "channel-1", "user_id": "guest-1"})
		frame, _ := json.Marshal(map[string]any{"event": "posted", "data": map[string]any{"post": string(post)}})
		_ = c.WriteText(string(frame))
		for {
			if _, _, err := c.ReadMessage(); err != nil {
				return
			}
		}
	}))
	defer mm.Close()
	users, path := writeMounted(t, wiredConfig("alice"), "alice")
	env := map[string]string{"MM_INTERNAL_URL": mm.URL, "CUSTOMERS_DIR": users, "OPENCLAW_CONFIG": path, "OPENCLAW_RUNTIME_BROKER_URL": broker.URL, "OCTOGEE_SIDECAR_BROKER_TOKEN_PATH": tokenPath}
	getenv := func(k string) string { return env[k] }
	stop := StartChatActivityDemand(context.Background(), NewHTTPRuntimeBroker(broker.URL, "gateway-alice", broker.Client(), tokenPath, getenv), getenv, func(level, msg string) { t.Log(level, msg) })
	defer stop()
	select {
	case body := <-demands:
		want := map[string]any{"gatewayId": "gateway-alice", "kind": "post", "channelId": "channel-1", "postId": "post-1", "mmUserId": "guest-1"}
		if !reflect.DeepEqual(body, want) {
			t.Fatalf("demand %v", body)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no chat demand reported")
	}
}

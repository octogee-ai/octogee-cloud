package chatproxy

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	coreturncap "github.com/octogee-ai/octogee-cloud/core/go/turncap"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/turncap"
)

const (
	ownerID      = "oooooooooooooooooooooooooo"
	foreignID    = "iiiiiiiiiiiiiiiiiiiiiiiiii"
	childAgent   = "octogee-alice-research-coach"
	grandchild   = "octogee-alice-writer-coach"
	directThread = "agent:" + activityAgent + ":mattermost:direct:" + ownerID + ":thread:" + mainID
)

type directChannel struct {
	target  string
	members []string
}

type bindingCalls struct {
	mu    sync.Mutex
	calls []fields
}

func (b *bindingCalls) to(path string) []fields {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []fields
	for _, c := range b.calls {
		if c["path"] == path {
			out = append(out, c)
		}
	}
	return out
}

func newActivityBindingProxy(t *testing.T, dm *directChannel) (*ChatProxy, *countingActivityFixture, *bindingCalls) {
	t.Helper()
	f := &countingActivityFixture{activityFixture: &activityFixture{t: t, receipts: fields{}, posts: fields{mainID: fields{"id": mainID, "channel_id": ch, "user_id": "user", "root_id": ""}}, order: []string{mainID}}}
	calls := &bindingCalls{}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		if strings.HasPrefix(path, "/internal/openclaw/activity/") && !strings.Contains(path, "/write-receipts/") {
			raw, _ := io.ReadAll(r.Body)
			var body fields
			_ = json.Unmarshal(raw, &body)
			body["path"] = strings.TrimPrefix(path, "/internal/openclaw/activity/")
			calls.mu.Lock()
			calls.calls = append(calls.calls, body)
			calls.mu.Unlock()
			r.Body = io.NopCloser(bytes.NewReader(raw))
		}
		if dm != nil {
			var out any
			switch path {
			case "/internal/openclaw/activity/direct-conversation-target":
				out = fields{"target": fields{"primaryChannelId": dm.target, "expectedChannelType": "D", "channelDocPath": doc, "expectedMemberIds": []string{coachID, ownerID}}}
			case "/api/v4/channels/" + ch:
				out = fields{"id": ch, "type": "D", "create_at": 1, "delete_at": 0}
			case "/api/v4/channels/" + ch + "/members":
				members := []fields{}
				for _, id := range dm.members {
					members = append(members, fields{"channel_id": ch, "user_id": id})
				}
				out = members
			}
			if out != nil {
				_ = json.NewEncoder(w).Encode(out)
				return
			}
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
	return NewChatProxy(ProxyConfig{MMInternalURL: s.URL, Getenv: env, RuntimeBroker: NewHTTPRuntimeBroker(s.URL, "gw", nil, "", env)}), f, calls
}

func startWith(change fields) fields {
	e := testEvent(started, rootItem, 0)
	r := object(e, "ref")
	maps.Copy(r, change)
	e["eventKey"] = eventKey(r, rootItem, 1)
	return e
}

func postActivity(t *testing.T, proxy *ChatProxy, event fields) (int, fields) {
	t.Helper()
	w := httptest.NewRecorder()
	if !proxy.HandleHTTP(w, activityRequest(t, canonical(event), "")) {
		t.Fatal("activity intake not handled")
	}
	var body fields
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	return w.Code, body
}

func TestActivityBindingResolvesEachRouteThroughItsAuthoritativeConversation(t *testing.T) {
	owner := &directChannel{target: ch, members: []string{ownerID, coachID}}
	child := func(agent, run, parent string) fields {
		return fields{"origin": "subagent", "agentId": agent, "runId": run, "parentRunId": parent, "sessionKey": "agent:" + agent + ":subagent:" + run, "requesterSessionKey": directThread}
	}
	for _, tc := range []struct {
		name   string
		dm     *directChannel
		change fields
	}{
		{"a direct thread with the owner", owner, fields{"sessionKey": directThread}},
		{"a subagent launched from a direct thread", owner, child(activityAgent, "child", "run")},
		{"another agent's child launched from a direct thread", owner, child(childAgent, "child", "run")},
		{"a grandchild of another agent launched from a direct thread", owner, child(grandchild, "grandchild", "child")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proxy, f, calls := newActivityBindingProxy(t, tc.dm)
			status, body := postActivity(t, proxy, startWith(tc.change))
			if status != http.StatusCreated || createdJournalPosts(f) != 1 {
				t.Fatalf("%d %v", status, body)
			}
			identities, direct := calls.to("agent-identity"), calls.to("direct-conversation-target")
			if len(identities) != 1 || identities[0]["agentId"] != activityAgent || len(calls.to("conversation-target")) != 0 {
				t.Fatalf("identity %v calls %v", identities, calls.calls)
			}
			if len(direct) != 1 || direct[0]["agentId"] != activityAgent || direct[0]["conversationId"] != ch || direct[0]["ownerUserId"] != ownerID {
				t.Fatalf("direct target %v", direct)
			}
		})
	}
}

func TestActivityBindingRefusesRoutesOutsideTheAuthorizedConversation(t *testing.T) {
	for _, tc := range []struct {
		name     string
		dm       *directChannel
		change   fields
		resolves bool
	}{
		{"a session routed to another channel", nil, fields{"sessionKey": "agent:" + activityAgent + ":mattermost:channel:" + foreignID + ":thread:" + mainID}, false},
		{"a subagent without a parent run", nil, fields{"origin": "subagent", "sessionKey": "agent:" + activityAgent + ":subagent:child"}, false},
		{"a subagent that is its own parent", nil, fields{"origin": "subagent", "parentRunId": "run", "sessionKey": "agent:" + activityAgent + ":subagent:child"}, false},
		{"requester routing on a run that is not a subagent", nil, fields{"requesterSessionKey": directThread}, false},
		{"a direct thread mapped to a channel the agent account does not hold", &directChannel{target: foreignID, members: []string{ownerID, coachID}}, fields{"sessionKey": directThread}, true},
		{"a direct channel with an extra member", &directChannel{target: ch, members: []string{ownerID, coachID, foreignID}}, fields{"sessionKey": directThread}, true},
		{"a direct channel without the owner", &directChannel{target: ch, members: []string{coachID, foreignID}}, fields{"sessionKey": directThread}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proxy, f, calls := newActivityBindingProxy(t, tc.dm)
			status, body := postActivity(t, proxy, startWith(tc.change))
			if status != http.StatusForbidden || body["error"] != "binding_mismatch" || createdJournalPosts(f) != 0 {
				t.Fatalf("%d %v posts=%d", status, body, createdJournalPosts(f))
			}
			if resolved := len(calls.to("agent-identity")) > 0; resolved != tc.resolves {
				t.Fatalf("identity resolved=%v calls %v", resolved, calls.calls)
			}
			for _, path := range f.seen() {
				if strings.Contains(path, "/write-receipts/") {
					t.Fatalf("touched receipts at %s", path)
				}
			}
		})
	}
}

func TestActivityRunBindingsStayBounded(t *testing.T) {
	var cache activityCache
	for i := range 1100 {
		cache.store(fmt.Sprint(i), &activityBinding{})
	}
	if len(cache.entries) > 1024 || cache.get("1099") == nil {
		t.Fatalf("%d bindings", len(cache.entries))
	}
}

func createdJournalPosts(f *countingActivityFixture) int {
	n := 0
	for _, path := range f.seen() {
		if path == "/api/v4/posts" {
			n++
		}
	}
	return n
}

func TestActivityBindingRecordsAttestedTurnInRegistry(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := coreturncap.NewSigner(priv)
	if err != nil {
		t.Fatal(err)
	}
	verifier, err := coreturncap.NewVerifier(map[string]ed25519.PublicKey{"": pub})
	if err != nil {
		t.Fatal(err)
	}
	reg := turncap.NewRegistry(turncap.RegistryConfig{GatewayID: "gw", Signer: signer})

	f := &countingActivityFixture{activityFixture: &activityFixture{
		t:        t,
		receipts: fields{},
		posts: fields{
			mainID:   fields{"id": mainID, "channel_id": ch, "user_id": ownerID, "root_id": ""},
			answerID: fields{"id": answerID, "channel_id": ch, "user_id": coachID, "root_id": mainID, "create_at": 1, "edit_at": 0, "delete_at": 0},
		},
		order: []string{mainID, answerID},
	}}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/internal/openclaw/activity/agent-identity" {
			_ = json.NewEncoder(w).Encode(fields{"identity": fields{
				"agentId":       activityAgent,
				"uid":           "u-owner",
				"ownerMmUserId": ownerID,
				"workspaceSlug": "alice",
				"coachMmUserId": coachID,
				"coachToken":    "test",
			}})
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
	proxy := NewChatProxy(ProxyConfig{
		GatewayID:     "gw",
		MMInternalURL: s.URL,
		Getenv:        env,
		RuntimeBroker: NewHTTPRuntimeBroker(s.URL, "gw", nil, "", env),
		TurnRegistry:  reg,
	})
	status, body := postActivity(t, proxy, startWith(fields{}))
	if status != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %v", status, body)
	}
	token, _, err := reg.MintForTurn(activityAgent, ch, mainID)
	if err != nil {
		t.Fatalf("MintForTurn after activity binding: %v", err)
	}
	claims, err := verifier.Verify(token, "gw")
	if err != nil {
		t.Fatalf("Verify minted token: %v", err)
	}
	if claims.WorkspaceID != "alice" || claims.ActorUID != "u-owner" || !claims.IsOwner || claims.TaintClass != coreturncap.TaintTrustedOwner {
		t.Fatalf("unexpected recorded turn claims: %+v", claims)
	}
}

func TestActivityLifecycleRenewsTurnPast16mAndRemovesOnFinalized(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 24, 15, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	signer, err := coreturncap.NewSigner(priv, coreturncap.WithSignerClock(clock), coreturncap.WithTTL(5*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	verifier, err := coreturncap.NewVerifier(map[string]ed25519.PublicKey{"": pub}, coreturncap.WithVerifierClock(clock))
	if err != nil {
		t.Fatal(err)
	}
	reg := turncap.NewRegistry(turncap.RegistryConfig{GatewayID: "gw", Signer: signer, Now: clock})

	f := &countingActivityFixture{activityFixture: &activityFixture{
		t:        t,
		receipts: fields{},
		posts: fields{
			mainID:   fields{"id": mainID, "channel_id": ch, "user_id": ownerID, "root_id": ""},
			answerID: fields{"id": answerID, "channel_id": ch, "user_id": coachID, "root_id": mainID, "create_at": 1, "edit_at": 0, "delete_at": 0},
		},
		order: []string{mainID, answerID},
	}}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/internal/openclaw/activity/agent-identity" {
			_ = json.NewEncoder(w).Encode(fields{"identity": fields{
				"agentId":       activityAgent,
				"uid":           "u-owner",
				"ownerMmUserId": ownerID,
				"workspaceSlug": "alice",
				"coachMmUserId": coachID,
				"coachToken":    "test",
			}})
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
	proxy := NewChatProxy(ProxyConfig{
		GatewayID:     "gw",
		MMInternalURL: s.URL,
		Getenv:        env,
		RuntimeBroker: NewHTTPRuntimeBroker(s.URL, "gw", nil, "", env),
		TurnRegistry:  reg,
	})

	// T0: turn started
	if status, body := postActivity(t, proxy, startWith(fields{})); status != http.StatusCreated {
		t.Fatalf("start expected 201, got %d: %v", status, body)
	}

	// T0+10m: intermediate verified activity renews turn expiry.
	now = now.Add(10 * time.Minute)
	progress := testEvent(completed, "step", 1)
	progress["item"] = fields{"status": "completed", "kind": "tool", "summary": "working"}
	if status, body := postActivity(t, proxy, progress); status != http.StatusCreated {
		t.Fatalf("item expected 201, got %d: %v", status, body)
	}

	// T0+17m: past 15m from T0, minting still succeeds.
	now = now.Add(7 * time.Minute)
	tok, _, err := reg.MintForTurn(activityAgent, ch, mainID)
	if err != nil {
		t.Fatalf("MintForTurn at T0+17m failed: %v", err)
	}
	if _, err := verifier.Verify(tok, "gw"); err != nil {
		t.Fatalf("Verify at T0+17m failed: %v", err)
	}

	// Commit answer then send terminal finalized event, which removes the turn from the registry.
	marker := testEvent(committed, answerItem, 2)
	marker["answer"] = fields{"terminalOutcome": "completed", "deliveryOutcome": "delivered", "postIds": []string{answerID}, "parts": []fields{{"index": 0, "kind": "text", "postId": answerID}}}
	if status, body := postActivity(t, proxy, marker); status != http.StatusCreated {
		t.Fatalf("committed expected 201, got %d: %v", status, body)
	}
	end := testEvent(finalized, finalizedItem, 3)
	end["outcome"] = "completed"
	if status, body := postActivity(t, proxy, end); status != http.StatusCreated {
		t.Fatalf("finalized expected 201, got %d: %v", status, body)
	}
	if _, _, err := reg.MintForTurn(activityAgent, ch, mainID); err != turncap.ErrTurnNotFound {
		t.Fatalf("expected ErrTurnNotFound after finalized event, got %v", err)
	}
}

func TestActivityBindingRefusesSpoofedScheduledOriginForCollaboratorPost(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := coreturncap.NewSigner(priv)
	if err != nil {
		t.Fatal(err)
	}
	verifier, err := coreturncap.NewVerifier(map[string]ed25519.PublicKey{"": pub})
	if err != nil {
		t.Fatal(err)
	}

	newProxyWithPostAuthor := func(postAuthor string) (*ChatProxy, *turncap.Registry) {
		reg := turncap.NewRegistry(turncap.RegistryConfig{GatewayID: "gw", Signer: signer})
		f := &countingActivityFixture{activityFixture: &activityFixture{
			t:        t,
			receipts: fields{},
			posts:    fields{mainID: fields{"id": mainID, "channel_id": ch, "user_id": postAuthor, "root_id": ""}},
			order:    []string{mainID},
		}}
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/internal/openclaw/activity/agent-identity" {
				_ = json.NewEncoder(w).Encode(fields{"identity": fields{
					"agentId":       activityAgent,
					"uid":           "u-owner",
					"ownerMmUserId": ownerID,
					"workspaceSlug": "alice",
					"coachMmUserId": coachID,
					"coachToken":    "test",
				}})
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
		return NewChatProxy(ProxyConfig{
			GatewayID:     "gw",
			MMInternalURL: s.URL,
			Getenv:        env,
			RuntimeBroker: NewHTTPRuntimeBroker(s.URL, "gw", nil, "", env),
			TurnRegistry:  reg,
		}), reg
	}

	// Spoofed origin="scheduled" on a collaborator-authored post MUST NOT record an owner turn.
	collabProxy, collabReg := newProxyWithPostAuthor(foreignID)
	spoofed := startWith(fields{
		"origin":     "scheduled",
		"sessionKey": "agent:" + activityAgent + ":cron:spoofed",
	})
	if status, body := postActivity(t, collabProxy, spoofed); status != http.StatusCreated {
		t.Fatalf("expected 201 for activity intake, got %d: %v", status, body)
	}
	if _, _, err := collabReg.MintForTurn(activityAgent, ch, mainID); err != turncap.ErrTurnNotFound {
		t.Fatalf("expected ErrTurnNotFound when scheduled origin spoofs collaborator post, got %v", err)
	}

	// Legitimate scheduled turn whose post is authored by the workspace owner records IsOwner=true with TaintScheduled.
	ownerProxy, ownerReg := newProxyWithPostAuthor(ownerID)
	legit := startWith(fields{
		"origin":     "scheduled",
		"sessionKey": "agent:" + activityAgent + ":cron:daily",
	})
	if status, body := postActivity(t, ownerProxy, legit); status != http.StatusCreated {
		t.Fatalf("expected 201 for owner scheduled intake, got %d: %v", status, body)
	}
	tok, _, err := ownerReg.MintForTurn(activityAgent, ch, mainID)
	if err != nil {
		t.Fatalf("MintForTurn for owner scheduled turn failed: %v", err)
	}
	claims, err := verifier.Verify(tok, "gw")
	if err != nil || !claims.IsOwner || claims.TaintClass != coreturncap.TaintScheduled {
		t.Fatalf("unexpected scheduled turn claims: %+v err=%v", claims, err)
	}
}

func TestActivityReplayOfStartedAfterFinalizedDoesNotResurrectTurn(t *testing.T) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := coreturncap.NewSigner(priv)
	if err != nil {
		t.Fatal(err)
	}
	reg := turncap.NewRegistry(turncap.RegistryConfig{GatewayID: "gw", Signer: signer})

	f := &countingActivityFixture{activityFixture: &activityFixture{
		t:        t,
		receipts: fields{},
		posts: fields{
			mainID:   fields{"id": mainID, "channel_id": ch, "user_id": ownerID, "root_id": ""},
			answerID: fields{"id": answerID, "channel_id": ch, "user_id": coachID, "root_id": mainID, "create_at": 1, "edit_at": 0, "delete_at": 0},
		},
		order: []string{mainID, answerID},
	}}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/internal/openclaw/activity/agent-identity" {
			_ = json.NewEncoder(w).Encode(fields{"identity": fields{
				"agentId":       activityAgent,
				"uid":           "u-owner",
				"ownerMmUserId": ownerID,
				"workspaceSlug": "alice",
				"coachMmUserId": coachID,
				"coachToken":    "test",
			}})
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
	proxy := NewChatProxy(ProxyConfig{
		GatewayID:     "gw",
		MMInternalURL: s.URL,
		Getenv:        env,
		RuntimeBroker: NewHTTPRuntimeBroker(s.URL, "gw", nil, "", env),
		TurnRegistry:  reg,
	})
	loopback := turncap.NewLoopbackHandler(turncap.HandlerDeps{
		Registry:     reg,
		GatewayToken: "test-token",
	})

	startEvt := startWith(fields{})
	if status, body := postActivity(t, proxy, startEvt); status != http.StatusCreated {
		t.Fatalf("start expected 201, got %d: %v", status, body)
	}
	if _, _, err := reg.MintForTurn(activityAgent, ch, mainID); err != nil {
		t.Fatalf("expected active turn before finalized, got %v", err)
	}

	marker := testEvent(committed, answerItem, 1)
	marker["answer"] = fields{"terminalOutcome": "completed", "deliveryOutcome": "delivered", "postIds": []string{answerID}, "parts": []fields{{"index": 0, "kind": "text", "postId": answerID}}}
	if status, body := postActivity(t, proxy, marker); status != http.StatusCreated {
		t.Fatalf("committed expected 201, got %d: %v", status, body)
	}
	end := testEvent(finalized, finalizedItem, 2)
	end["outcome"] = "completed"
	if status, body := postActivity(t, proxy, end); status != http.StatusCreated {
		t.Fatalf("finalized expected 201, got %d: %v", status, body)
	}

	// Replay started after finalized (duplicate 200) MUST NOT resurrect the turn.
	if status, body := postActivity(t, proxy, startEvt); status != http.StatusOK {
		t.Fatalf("replayed start expected 200 duplicate, got %d: %v", status, body)
	}
	if _, _, err := reg.MintForTurn(activityAgent, ch, mainID); err != turncap.ErrTurnNotFound {
		t.Fatalf("replayed start resurrected finalized turn: err=%v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/token", strings.NewReader(`{"agentId":"`+activityAgent+`","channelId":"`+ch+`","turnId":"`+mainID+`"}`))
	req.RemoteAddr = "127.0.0.1:4444"
	req.Header.Set("Authorization", "Bearer test-token")
	rec := httptest.NewRecorder()
	loopback.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("loopback /token after replayed start expected 403, got %d: %s", rec.Code, rec.Body.String())
	}

	// Late intermediate event after finalized MUST NOT revive or touch the turn.
	lateItem := testEvent(completed, "late-step", 3)
	lateItem["item"] = fields{"status": "completed", "kind": "tool", "summary": "late"}
	_, _ = postActivity(t, proxy, lateItem)
	if _, _, err := reg.MintForTurn(activityAgent, ch, mainID); err != turncap.ErrTurnNotFound {
		t.Fatalf("late item after finalized resurrected turn: err=%v", err)
	}
}

func TestActivityBindingRefusesOwnerAttributionOnCollaboratorReplyInOwnerThread(t *testing.T) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := coreturncap.NewSigner(priv)
	if err != nil {
		t.Fatal(err)
	}
	replyID := "rrrrrrrrrrrrrrrrrrrrrrrrrr"

	for name, change := range map[string]fields{
		"subagent on collaborator reply": {
			"origin":      "subagent",
			"runId":       "sub-run",
			"parentRunId": "parent-run",
			"sessionKey":  "agent:" + activityAgent + ":subagent:sub-run",
			"inputPostId": replyID,
		},
		"scheduled on collaborator reply": {
			"origin":      "scheduled",
			"runId":       "sched-run",
			"sessionKey":  "agent:" + activityAgent + ":cron:spoofed",
			"inputPostId": replyID,
		},
	} {
		t.Run(name, func(t *testing.T) {
			reg := turncap.NewRegistry(turncap.RegistryConfig{GatewayID: "gw", Signer: signer})
			f := &countingActivityFixture{activityFixture: &activityFixture{
				t:        t,
				receipts: fields{},
				posts: fields{
					mainID:  fields{"id": mainID, "channel_id": ch, "user_id": ownerID, "root_id": ""},
					replyID: fields{"id": replyID, "channel_id": ch, "user_id": foreignID, "root_id": mainID},
				},
				order: []string{mainID, replyID},
			}}
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/internal/openclaw/activity/agent-identity" {
					_ = json.NewEncoder(w).Encode(fields{"identity": fields{
						"agentId":       activityAgent,
						"uid":           "u-owner",
						"ownerMmUserId": ownerID,
						"workspaceSlug": "alice",
						"coachMmUserId": coachID,
						"coachToken":    "test",
					}})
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
			proxy := NewChatProxy(ProxyConfig{
				GatewayID:     "gw",
				MMInternalURL: s.URL,
				Getenv:        env,
				RuntimeBroker: NewHTTPRuntimeBroker(s.URL, "gw", nil, "", env),
				TurnRegistry:  reg,
			})

			if status, body := postActivity(t, proxy, startWith(change)); status != http.StatusCreated {
				t.Fatalf("expected 201 for activity intake, got %d: %v", status, body)
			}
			if _, _, err := reg.MintForTurn(activityAgent, ch, mainID); err != turncap.ErrTurnNotFound {
				t.Fatalf("%s: expected ErrTurnNotFound (no owner attribution recorded), got %v", name, err)
			}
		})
	}
}

func TestActivityFinalizedAtHigherSequenceBlocksNonDuplicateResurrection(t *testing.T) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := coreturncap.NewSigner(priv)
	if err != nil {
		t.Fatal(err)
	}
	reg := turncap.NewRegistry(turncap.RegistryConfig{GatewayID: "gw", Signer: signer})

	f := &countingActivityFixture{activityFixture: &activityFixture{
		t:        t,
		receipts: fields{},
		posts: fields{
			mainID:   fields{"id": mainID, "channel_id": ch, "user_id": ownerID, "root_id": ""},
			answerID: fields{"id": answerID, "channel_id": ch, "user_id": coachID, "root_id": mainID, "create_at": 1, "edit_at": 0, "delete_at": 0},
		},
		order: []string{mainID, answerID},
	}}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/internal/openclaw/activity/agent-identity" {
			_ = json.NewEncoder(w).Encode(fields{"identity": fields{
				"agentId":       activityAgent,
				"uid":           "u-owner",
				"ownerMmUserId": ownerID,
				"workspaceSlug": "alice",
				"coachMmUserId": coachID,
				"coachToken":    "test",
			}})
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
	proxy := NewChatProxy(ProxyConfig{
		GatewayID:     "gw",
		MMInternalURL: s.URL,
		Getenv:        env,
		RuntimeBroker: NewHTTPRuntimeBroker(s.URL, "gw", nil, "", env),
		TurnRegistry:  reg,
	})

	// 1. Normal start -> step (seq 1) -> committed (seq 2) -> finalized at sequence/ordinal 3.
	if status, body := postActivity(t, proxy, startWith(fields{})); status != http.StatusCreated {
		t.Fatalf("start expected 201, got %d: %v", status, body)
	}
	step := testEvent(completed, "step", 1)
	step["item"] = fields{"status": "completed", "kind": "tool", "summary": "ran tool"}
	if status, body := postActivity(t, proxy, step); status != http.StatusCreated {
		t.Fatalf("step expected 201, got %d: %v", status, body)
	}
	marker := testEvent(committed, answerItem, 2)
	marker["answer"] = fields{"terminalOutcome": "completed", "deliveryOutcome": "delivered", "postIds": []string{answerID}, "parts": []fields{{"index": 0, "kind": "text", "postId": answerID}}}
	if status, body := postActivity(t, proxy, marker); status != http.StatusCreated {
		t.Fatalf("committed expected 201, got %d: %v", status, body)
	}
	end := testEvent(finalized, finalizedItem, 3)
	end["outcome"] = "completed"
	if status, body := postActivity(t, proxy, end); status != http.StatusCreated {
		t.Fatalf("finalized expected 201, got %d: %v", status, body)
	}
	if _, _, err := reg.MintForTurn(activityAgent, ch, mainID); err != turncap.ErrTurnNotFound {
		t.Fatalf("expected ErrTurnNotFound after finalized at sequence 3, got %v", err)
	}

	// 2. Subsequent non-duplicate started (fresh runId for the same turnId) MUST NOT resurrect the finalized turn.
	freshStart := startWith(fields{"runId": "run-late-replay"})
	if status, body := postActivity(t, proxy, freshStart); status != http.StatusCreated {
		t.Fatalf("non-duplicate start intake expected 201, got %d: %v", status, body)
	}
	if _, _, err := reg.MintForTurn(activityAgent, ch, mainID); err != turncap.ErrTurnNotFound {
		t.Fatalf("non-duplicate started after finalized at sequence 3 resurrected turn: err=%v", err)
	}

	// 3. Subsequent non-duplicate intermediate item MUST NOT touch/resurrect the finalized turn.
	lateStep := testEvent(completed, "step-after-finalized", 4)
	lateStep["item"] = fields{"status": "completed", "kind": "tool", "summary": "late"}
	if status, body := postActivity(t, proxy, lateStep); status != http.StatusCreated {
		t.Fatalf("non-duplicate late item expected 201, got %d: %v", status, body)
	}
	if _, _, err := reg.MintForTurn(activityAgent, ch, mainID); err != turncap.ErrTurnNotFound {
		t.Fatalf("non-duplicate late item resurrected finalized turn: err=%v", err)
	}
}

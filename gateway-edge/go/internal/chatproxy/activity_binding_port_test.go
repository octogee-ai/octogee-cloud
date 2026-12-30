package chatproxy

import (
	"bytes"
	"context"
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
			switch body["path"] {
			case "agent-identity":
				_ = json.NewEncoder(w).Encode(fields{"identity": fields{"agentId": activityAgent, "uid": "u-owner", "ownerMmUserId": ownerID, "workspaceSlug": "alice", "coachMmUserId": coachID, "coachToken": "test"}})
				return
			case "user-by-mm":
				_ = json.NewEncoder(w).Encode(fields{"uid": "u-collab"})
				return
			}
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
		switch r.URL.Path {
		case "/internal/openclaw/activity/agent-identity":
			_ = json.NewEncoder(w).Encode(fields{"identity": fields{
				"agentId":       activityAgent,
				"uid":           "u-owner",
				"ownerMmUserId": ownerID,
				"workspaceSlug": "alice",
				"coachMmUserId": coachID,
				"coachToken":    "test",
			}})
			return
		case "/internal/openclaw/activity/user-by-mm":
			_ = json.NewEncoder(w).Encode(fields{"uid": "u-collab"})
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
		switch r.URL.Path {
		case "/internal/openclaw/activity/agent-identity":
			_ = json.NewEncoder(w).Encode(fields{"identity": fields{
				"agentId":       activityAgent,
				"uid":           "u-owner",
				"ownerMmUserId": ownerID,
				"workspaceSlug": "alice",
				"coachMmUserId": coachID,
				"coachToken":    "test",
			}})
			return
		case "/internal/openclaw/activity/user-by-mm":
			_ = json.NewEncoder(w).Encode(fields{"uid": "u-collab"})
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
		switch r.URL.Path {
		case "/internal/openclaw/activity/agent-identity":
			_ = json.NewEncoder(w).Encode(fields{"identity": fields{
				"agentId":       activityAgent,
				"uid":           "u-owner",
				"ownerMmUserId": ownerID,
				"workspaceSlug": "alice",
				"coachMmUserId": coachID,
				"coachToken":    "test",
			}})
			return
		case "/internal/openclaw/activity/user-by-mm":
			_ = json.NewEncoder(w).Encode(fields{"uid": "u-collab"})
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
		switch r.URL.Path {
		case "/internal/openclaw/activity/agent-identity":
			_ = json.NewEncoder(w).Encode(fields{"identity": fields{
				"agentId":       activityAgent,
				"uid":           "u-owner",
				"ownerMmUserId": ownerID,
				"workspaceSlug": "alice",
				"coachMmUserId": coachID,
				"coachToken":    "test",
			}})
			return
		case "/internal/openclaw/activity/user-by-mm":
			_ = json.NewEncoder(w).Encode(fields{"uid": "u-collab"})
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

	// 1. Complete a full lifecycle for run-1: started -> step (1) -> committed (2) -> finalized (3).
	if status, body := postActivity(t, proxy, startWith(fields{"runId": "run-1"})); status != http.StatusCreated {
		t.Fatalf("start expected 201, got %d: %v", status, body)
	}
	step := testEvent(completed, "step", 1)
	object(step, "ref")["runId"] = "run-1"
	step["eventKey"] = eventKey(object(step, "ref"), "step", 1)
	step["item"] = fields{"status": "completed", "kind": "tool", "summary": "ran tool"}
	if status, body := postActivity(t, proxy, step); status != http.StatusCreated {
		t.Fatalf("step expected 201, got %d: %v", status, body)
	}
	marker := testEvent(committed, answerItem, 2)
	object(marker, "ref")["runId"] = "run-1"
	marker["eventKey"] = eventKey(object(marker, "ref"), answerItem, 1)
	marker["answer"] = fields{"terminalOutcome": "completed", "deliveryOutcome": "delivered", "postIds": []string{answerID}, "parts": []fields{{"index": 0, "kind": "text", "postId": answerID}}}
	if status, body := postActivity(t, proxy, marker); status != http.StatusCreated {
		t.Fatalf("committed expected 201, got %d: %v", status, body)
	}
	end := testEvent(finalized, finalizedItem, 3)
	object(end, "ref")["runId"] = "run-1"
	end["eventKey"] = eventKey(object(end, "ref"), finalizedItem, 1)
	end["outcome"] = "completed"
	if status, body := postActivity(t, proxy, end); status != http.StatusCreated {
		t.Fatalf("finalized expected 201, got %d: %v", status, body)
	}
	if _, _, err := reg.MintForTurn(activityAgent, ch, mainID); err != turncap.ErrTurnNotFound {
		t.Fatalf("expected ErrTurnNotFound after finalized at sequence 3, got %v", err)
	}

	// 2. Simulate process restart by clearing in-memory caches and swapping to a fresh TurnRegistry.
	// Replaying started or sending a brand-new non-duplicate intermediate item for run-1 MUST still
	// be blocked by the persisted finalized receipt.
	restartedReg := turncap.NewRegistry(turncap.RegistryConfig{GatewayID: "gw", Signer: signer})
	proxy.cfg.TurnRegistry = restartedReg
	proxy.activityRuns = activityCache{}

	lateStart := startWith(fields{"runId": "run-1"})
	if status, body := postActivity(t, proxy, lateStart); status != http.StatusOK {
		t.Fatalf("replayed start after restart expected 200 duplicate, got %d: %v", status, body)
	}
	if _, _, err := restartedReg.MintForTurn(activityAgent, ch, mainID); err != turncap.ErrTurnNotFound {
		t.Fatalf("replayed started after restart resurrected finalized run: err=%v", err)
	}

	// 3. Subsequent non-duplicate intermediate item (semanticVersion 2) for run-1 MUST NOT touch/resurrect it.
	lateStep := testEvent(completed, "step-after-finalized", 4)
	object(lateStep, "ref")["runId"] = "run-1"
	object(lateStep, "ref")["semanticVersion"] = 2
	lateStep["eventKey"] = eventKey(object(lateStep, "ref"), "step-after-finalized", 2)
	lateStep["item"] = fields{"status": "completed", "kind": "tool", "summary": "late"}
	if status, body := postActivity(t, proxy, lateStep); status != http.StatusCreated {
		t.Fatalf("non-duplicate late item expected 201, got %d: %v", status, body)
	}
	if _, _, err := restartedReg.MintForTurn(activityAgent, ch, mainID); err != turncap.ErrTurnNotFound {
		t.Fatalf("non-duplicate late item resurrected finalized run: err=%v", err)
	}
}

func TestActivityFollowUpReplyInSameThreadSucceedsAfterFinalizedAndDuringConcurrentRun(t *testing.T) {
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
	reply1ID := "pppppppppppppppppppppppppp"
	reply2ID := "qqqqqqqqqqqqqqqqqqqqqqqqqq"

	f := &countingActivityFixture{activityFixture: &activityFixture{
		t:        t,
		receipts: fields{},
		posts: fields{
			mainID:   fields{"id": mainID, "channel_id": ch, "user_id": ownerID, "root_id": ""},
			answerID: fields{"id": answerID, "channel_id": ch, "user_id": coachID, "root_id": mainID, "create_at": 1, "edit_at": 0, "delete_at": 0},
			reply1ID: fields{"id": reply1ID, "channel_id": ch, "user_id": ownerID, "root_id": mainID},
			reply2ID: fields{"id": reply2ID, "channel_id": ch, "user_id": ownerID, "root_id": mainID},
		},
		order: []string{mainID, answerID, reply1ID, reply2ID},
	}}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal/openclaw/activity/agent-identity":
			_ = json.NewEncoder(w).Encode(fields{"identity": fields{
				"agentId":       activityAgent,
				"uid":           "u-owner",
				"ownerMmUserId": ownerID,
				"workspaceSlug": "alice",
				"coachMmUserId": coachID,
				"coachToken":    "test",
			}})
			return
		case "/internal/openclaw/activity/user-by-mm":
			_ = json.NewEncoder(w).Encode(fields{"uid": "u-collab"})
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

	// 1. Run 1 starts on mainID, commits answer, and finalizes.
	if status, body := postActivity(t, proxy, startWith(fields{"runId": "run-1"})); status != http.StatusCreated {
		t.Fatalf("run-1 start expected 201, got %d: %v", status, body)
	}
	marker1 := testEvent(committed, answerItem, 1)
	object(marker1, "ref")["runId"] = "run-1"
	marker1["eventKey"] = eventKey(object(marker1, "ref"), answerItem, 1)
	marker1["answer"] = fields{"terminalOutcome": "completed", "deliveryOutcome": "delivered", "postIds": []string{answerID}, "parts": []fields{{"index": 0, "kind": "text", "postId": answerID}}}
	if status, body := postActivity(t, proxy, marker1); status != http.StatusCreated {
		t.Fatalf("run-1 committed expected 201, got %d: %v", status, body)
	}
	end1 := testEvent(finalized, finalizedItem, 2)
	object(end1, "ref")["runId"] = "run-1"
	end1["eventKey"] = eventKey(object(end1, "ref"), finalizedItem, 1)
	end1["outcome"] = "completed"
	if status, body := postActivity(t, proxy, end1); status != http.StatusCreated {
		t.Fatalf("run-1 finalized expected 201, got %d: %v", status, body)
	}
	if _, _, err := reg.MintForTurn(activityAgent, ch, mainID); err != turncap.ErrTurnNotFound {
		t.Fatalf("expected ErrTurnNotFound after run-1 finalized, got %v", err)
	}

	// 2. Follow-up human reply in the SAME thread (new runId, new inputPostId, same turnId=mainID) MUST mint cleanly.
	if status, body := postActivity(t, proxy, startWith(fields{"runId": "run-2", "inputPostId": reply1ID})); status != http.StatusCreated {
		t.Fatalf("run-2 start expected 201, got %d: %v", status, body)
	}
	tok2, _, err := reg.MintForTurn(activityAgent, ch, mainID)
	if err != nil {
		t.Fatalf("MintForTurn for follow-up run-2 in same thread failed: %v", err)
	}
	if claims, err := verifier.Verify(tok2, "gw"); err != nil || !claims.IsOwner {
		t.Fatalf("Verify follow-up run-2 token failed: claims=%+v err=%v", claims, err)
	}

	// 3. Run 3 starts in the same thread while run 2 is still active; finalizing run 2 MUST NOT kill run 3.
	if status, body := postActivity(t, proxy, startWith(fields{"runId": "run-3", "inputPostId": reply2ID})); status != http.StatusCreated {
		t.Fatalf("run-3 start expected 201, got %d: %v", status, body)
	}
	marker2 := testEvent(committed, answerItem, 1)
	object(marker2, "ref")["runId"] = "run-2"
	object(marker2, "ref")["inputPostId"] = reply1ID
	marker2["eventKey"] = eventKey(object(marker2, "ref"), answerItem, 1)
	marker2["answer"] = fields{"terminalOutcome": "completed", "deliveryOutcome": "delivered", "postIds": []string{answerID}, "parts": []fields{{"index": 0, "kind": "text", "postId": answerID}}}
	if status, body := postActivity(t, proxy, marker2); status != http.StatusCreated {
		t.Fatalf("run-2 committed expected 201, got %d: %v", status, body)
	}
	end2 := testEvent(finalized, finalizedItem, 2)
	object(end2, "ref")["runId"] = "run-2"
	object(end2, "ref")["inputPostId"] = reply1ID
	end2["eventKey"] = eventKey(object(end2, "ref"), finalizedItem, 1)
	end2["outcome"] = "completed"
	if status, body := postActivity(t, proxy, end2); status != http.StatusCreated {
		t.Fatalf("run-2 finalized expected 201, got %d: %v", status, body)
	}
	if _, _, err := reg.MintForTurn(activityAgent, ch, mainID); err != nil {
		t.Fatalf("finalizing run-2 unexpectedly killed active run-3 in same thread: %v", err)
	}
}

func TestActivityCacheFinalizedRunsUsesFIFOAndSkipsExistingKey(t *testing.T) {
	var cache activityCache
	for i := range maxFinalizedRunEntries {
		cache.markFinalized("conv", fmt.Sprintf("run-%d", i))
	}
	// Re-marking an existing entry at capacity MUST NOT evict run-0.
	cache.markFinalized("conv", "run-10")
	if !cache.isFinalized("conv", "run-0") {
		t.Fatal("re-marking existing key unexpectedly evicted oldest entry run-0")
	}
	// Marking a brand-new key at capacity MUST evict oldest entry run-0 and retain newest entries.
	cache.markFinalized("conv", "run-overflow")
	if cache.isFinalized("conv", "run-0") {
		t.Fatal("expected oldest entry run-0 to be evicted on overflow")
	}
	if !cache.isFinalized("conv", "run-1") || !cache.isFinalized("conv", "run-overflow") {
		t.Fatal("expected run-1 and run-overflow to remain in FIFO finalizedRuns cache")
	}
}

func TestActivitySubagentItemsRenewParentTurnPastIdleTTL(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 24, 16, 0, 0, 0, time.UTC)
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
			mainID: fields{"id": mainID, "channel_id": ch, "user_id": ownerID, "root_id": ""},
		},
		order: []string{mainID},
	}}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal/openclaw/activity/agent-identity":
			_ = json.NewEncoder(w).Encode(fields{"identity": fields{
				"agentId":       activityAgent,
				"uid":           "u-owner",
				"ownerMmUserId": ownerID,
				"workspaceSlug": "alice",
				"coachMmUserId": coachID,
				"coachToken":    "test",
			}})
			return
		case "/internal/openclaw/activity/user-by-mm":
			_ = json.NewEncoder(w).Encode(fields{"uid": "u-collab"})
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

	// T0: parent run starts.
	if status, body := postActivity(t, proxy, startWith(fields{"runId": "parent-run"})); status != http.StatusCreated {
		t.Fatalf("parent start expected 201, got %d: %v", status, body)
	}
	// T0+2m: subagent starts under parent-run.
	now = now.Add(2 * time.Minute)
	subStart := startWith(fields{
		"origin":      "subagent",
		"runId":       "sub-run",
		"parentRunId": "parent-run",
		"sessionKey":  "agent:" + activityAgent + ":subagent:sub-run",
	})
	if status, body := postActivity(t, proxy, subStart); status != http.StatusCreated {
		t.Fatalf("subagent start expected 201, got %d: %v", status, body)
	}

	// T0+11m: only subagent intermediate item arrives, renewing parent-run's idle TTL via parentRunId.
	now = now.Add(9 * time.Minute)
	subStep := testEvent(completed, "sub-step", 1)
	r := object(subStep, "ref")
	r["origin"] = "subagent"
	r["runId"] = "sub-run"
	r["parentRunId"] = "parent-run"
	r["sessionKey"] = "agent:" + activityAgent + ":subagent:sub-run"
	subStep["eventKey"] = eventKey(r, "sub-step", 1)
	subStep["item"] = fields{"status": "completed", "kind": "tool", "summary": "subagent work"}
	if status, body := postActivity(t, proxy, subStep); status != http.StatusCreated {
		t.Fatalf("subagent item expected 201, got %d: %v", status, body)
	}

	// T0+18m (past 15m TTL from T0): parent turn MUST still mint because subagent activity renewed it.
	now = now.Add(7 * time.Minute)
	tok, _, err := reg.MintForTurnRun(activityAgent, ch, mainID, "parent-run")
	if err != nil {
		t.Fatalf("MintForTurnRun at T0+18m after subagent renewal failed: %v", err)
	}
	if _, err := verifier.Verify(tok, "gw"); err != nil {
		t.Fatalf("Verify minted token after subagent renewal failed: %v", err)
	}

	// T0+20m: second-level nested subagent (grandchild -> sub-run -> parent-run) starts and emits items.
	now = now.Add(2 * time.Minute)
	grandStart := startWith(fields{
		"origin":      "subagent",
		"runId":       "grandchild-run",
		"parentRunId": "sub-run",
		"sessionKey":  "agent:" + activityAgent + ":subagent:grandchild-run",
	})
	if status, body := postActivity(t, proxy, grandStart); status != http.StatusCreated {
		t.Fatalf("grandchild start expected 201, got %d: %v", status, body)
	}
	// T0+30m: only grandchild intermediate item arrives, renewing parent-run through the 2-level chain.
	now = now.Add(10 * time.Minute)
	grandStep := testEvent(completed, "grand-step", 1)
	gr := object(grandStep, "ref")
	gr["origin"] = "subagent"
	gr["runId"] = "grandchild-run"
	gr["parentRunId"] = "sub-run"
	gr["sessionKey"] = "agent:" + activityAgent + ":subagent:grandchild-run"
	grandStep["eventKey"] = eventKey(gr, "grand-step", 1)
	grandStep["item"] = fields{"status": "completed", "kind": "tool", "summary": "nested subagent work"}
	if status, body := postActivity(t, proxy, grandStep); status != http.StatusCreated {
		t.Fatalf("grandchild item expected 201, got %d: %v", status, body)
	}

	// T0+38m (20m past T0+18m): parent turn and grandchild run MUST still mint cleanly.
	now = now.Add(8 * time.Minute)
	tokGrand, _, err := reg.MintForTurnRun(activityAgent, ch, mainID, "grandchild-run")
	if err != nil {
		t.Fatalf("MintForTurnRun(grandchild-run) at T0+38m failed: %v", err)
	}
	if _, err := verifier.Verify(tokGrand, "gw"); err != nil {
		t.Fatalf("Verify grandchild token at T0+38m failed: %v", err)
	}
}

func TestActivityConcurrentCollaboratorAndOwnerRunsInSameThreadNeverMintOwnerToken(t *testing.T) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := coreturncap.NewSigner(priv)
	if err != nil {
		t.Fatal(err)
	}
	reg := turncap.NewRegistry(turncap.RegistryConfig{GatewayID: "gw", Signer: signer})
	collabReplyID := "rrrrrrrrrrrrrrrrrrrrrrrrrr"

	f := &countingActivityFixture{activityFixture: &activityFixture{
		t:        t,
		receipts: fields{},
		posts: fields{
			mainID:        fields{"id": mainID, "channel_id": ch, "user_id": ownerID, "root_id": ""},
			collabReplyID: fields{"id": collabReplyID, "channel_id": ch, "user_id": foreignID, "root_id": mainID},
		},
		order: []string{mainID, collabReplyID},
	}}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal/openclaw/activity/agent-identity":
			_ = json.NewEncoder(w).Encode(fields{"identity": fields{
				"agentId":       activityAgent,
				"uid":           "u-owner",
				"ownerMmUserId": ownerID,
				"workspaceSlug": "alice",
				"coachMmUserId": coachID,
				"coachToken":    "test",
			}})
			return
		case "/internal/openclaw/activity/user-by-mm":
			_ = json.NewEncoder(w).Encode(fields{"uid": "u-collab"})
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

	// 1. Collaborator reply run starts in thread mainID.
	if status, body := postActivity(t, proxy, startWith(fields{"runId": "collab-run", "inputPostId": collabReplyID})); status != http.StatusCreated {
		t.Fatalf("collab start expected 201, got %d: %v", status, body)
	}
	// 2. Owner run starts concurrently in the same thread mainID.
	if status, body := postActivity(t, proxy, startWith(fields{"runId": "owner-run"})); status != http.StatusCreated {
		t.Fatalf("owner start expected 201, got %d: %v", status, body)
	}
	// 3. Overlapping collaborator + owner runs MUST refuse minting (ErrTurnConflict) so collaborator never gets owner claims.
	if _, _, err := reg.MintForTurn(activityAgent, ch, mainID); err != turncap.ErrTurnConflict {
		t.Fatalf("expected ErrTurnConflict while collaborator and owner runs overlap, got %v", err)
	}
}

func TestActivityCollaboratorSubagentCannotBindOrRenewActiveOwnerParentRun(t *testing.T) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 24, 17, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	signer, err := coreturncap.NewSigner(priv, coreturncap.WithSignerClock(clock))
	if err != nil {
		t.Fatal(err)
	}
	reg := turncap.NewRegistry(turncap.RegistryConfig{GatewayID: "gw", Signer: signer, Now: clock})
	collabReplyID := "rrrrrrrrrrrrrrrrrrrrrrrrrr"

	f := &countingActivityFixture{activityFixture: &activityFixture{
		t:        t,
		receipts: fields{},
		posts: fields{
			mainID:        fields{"id": mainID, "channel_id": ch, "user_id": ownerID, "root_id": ""},
			collabReplyID: fields{"id": collabReplyID, "channel_id": ch, "user_id": foreignID, "root_id": mainID},
		},
		order: []string{mainID, collabReplyID},
	}}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal/openclaw/activity/agent-identity":
			_ = json.NewEncoder(w).Encode(fields{"identity": fields{
				"agentId":       activityAgent,
				"uid":           "u-owner",
				"ownerMmUserId": ownerID,
				"workspaceSlug": "alice",
				"coachMmUserId": coachID,
				"coachToken":    "test",
			}})
			return
		case "/internal/openclaw/activity/user-by-mm":
			_ = json.NewEncoder(w).Encode(fields{"uid": "u-collab"})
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

	// T0: active owner parent-run starts.
	if status, body := postActivity(t, proxy, startWith(fields{"runId": "parent-run"})); status != http.StatusCreated {
		t.Fatalf("owner start expected 201, got %d: %v", status, body)
	}

	// T0+10m: collaborator-reply subagent starts AND emits an intermediate item claiming parentRunId="parent-run".
	now = now.Add(10 * time.Minute)
	collabSubStart := startWith(fields{
		"origin":      "subagent",
		"runId":       "collab-sub",
		"parentRunId": "parent-run",
		"sessionKey":  "agent:" + activityAgent + ":subagent:collab-sub",
		"inputPostId": collabReplyID,
	})
	if status, body := postActivity(t, proxy, collabSubStart); status != http.StatusCreated {
		t.Fatalf("collab subagent start expected 201, got %d: %v", status, body)
	}
	collabSubItem := testEvent(completed, "collab-step", 1)
	cr := object(collabSubItem, "ref")
	cr["origin"] = "subagent"
	cr["runId"] = "collab-sub"
	cr["parentRunId"] = "parent-run"
	cr["sessionKey"] = "agent:" + activityAgent + ":subagent:collab-sub"
	cr["inputPostId"] = collabReplyID
	collabSubItem["eventKey"] = eventKey(cr, "collab-step", 1)
	collabSubItem["item"] = fields{"status": "completed", "kind": "tool", "summary": "collab step"}
	if status, body := postActivity(t, proxy, collabSubItem); status != http.StatusCreated {
		t.Fatalf("collab subagent item expected 201, got %d: %v", status, body)
	}

	// Collaborator subagent MUST NOT bind to parent-run or mint owner tokens.
	if _, _, err := reg.MintForTurnRun(activityAgent, ch, mainID, "collab-sub"); err != turncap.ErrTurnNotFound {
		t.Fatalf("expected ErrTurnNotFound for collaborator subagent claiming owner parent-run, got %v", err)
	}

	// T0+16m (past 15m TTL from T0): parent-run MUST have expired because collaborator subagent
	// activity at T0+10m was refused from renewing it.
	now = now.Add(6 * time.Minute)
	if _, _, err := reg.MintForTurnRun(activityAgent, ch, mainID, "parent-run"); err != turncap.ErrTurnNotFound {
		t.Fatalf("expected parent-run to expire unrenewed at T0+16m, got %v", err)
	}
}

func TestNativeTurnAttestsOnlyTheCurrentMattermostRun(t *testing.T) {
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := coreturncap.NewSigner(private)
	if err != nil {
		t.Fatal(err)
	}
	verifier, err := coreturncap.NewVerifier(map[string]ed25519.PublicKey{"": public})
	if err != nil {
		t.Fatal(err)
	}
	for _, route := range []string{"channel", "group", "direct"} {
		t.Run(route, func(t *testing.T) {
			var dm *directChannel
			peer := ch
			if route == "direct" {
				peer = ownerID
				dm = &directChannel{target: ch, members: []string{ownerID, coachID}}
			}
			proxy, f, _ := newActivityBindingProxy(t, dm)
			now := time.Now()
			cfg := turncap.RegistryConfig{GatewayID: "gw", Signer: signer, Now: func() time.Time { return now }}
			reg := turncap.NewRegistry(cfg)
			proxy.cfg.TurnRegistry = reg
			f.posts[mainID] = fields{"id": mainID, "channel_id": ch, "user_id": ownerID, "root_id": ""}
			f.posts[answerID] = fields{"id": answerID, "channel_id": ch, "user_id": foreignID, "root_id": mainID}
			session := "agent:" + activityAgent + ":mattermost:" + route + ":" + peer
			if route == "channel" {
				session += ":thread:" + mainID
			}
			start := fields{"schemaVersion": 1, "phase": "started", "agentId": activityAgent, "runId": "native-run", "sessionKey": session, "mainChannelId": ch, "mainRootPostId": mainID, "inputPostId": mainID, "senderId": ownerID}
			postContext := func(ctx context.Context, change fields, token string) int {
				t.Helper()
				body := maps.Clone(start)
				maps.Copy(body, change)
				req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/internal/openclaw/activity/v1/native-turn", bytes.NewReader(canonical(body)))
				req.RemoteAddr = "127.0.0.1:5522"
				req.Header.Set("Authorization", "Bearer "+token)
				w := httptest.NewRecorder()
				if !proxy.HandleHTTP(w, req) {
					t.Fatal("native turn was not handled")
				}
				return w.Code
			}
			post := func(change fields, token string) int { t.Helper(); return postContext(t.Context(), change, token) }
			send := func(change fields) {
				t.Helper()
				if status := post(change, "test-token"); status != http.StatusNoContent {
					t.Fatalf("native turn %v returned %d", change, status)
				}
			}
			missing := func(run string) {
				t.Helper()
				if _, _, err := reg.MintForTurnRun(activityAgent, ch, mainID, run); err == nil {
					t.Fatalf("minted for %q", run)
				}
			}
			if got := post(nil, "wrong"); got != http.StatusUnauthorized {
				t.Fatalf("wrong token returned %d", got)
			}
			for _, bad := range []fields{
				{"senderId": foreignID}, {"inputPostId": answerID}, {"mainChannelId": foreignID}, {"mainRootPostId": answerID},
				{"agentId": childAgent}, {"isOwner": true}, {"origin": "scheduled"}, {"runId": ""}, {"sessionKey": session + ":other"},
			} {
				if got := post(bad, "test-token"); got < 400 {
					t.Fatalf("accepted invalid binding %v", bad)
				}
				missing("native-run")
			}
			lookup := func(change fields) (coreturncap.Claims, bool) {
				t.Helper()
				body := fields{"agentId": activityAgent, "sessionKey": session, "runId": "native-run", "channelId": ch, "senderId": ownerID}
				maps.Copy(body, change)
				req := httptest.NewRequest(http.MethodPost, "/token", bytes.NewReader(canonical(body)))
				req.RemoteAddr = "127.0.0.1:5522"
				req.Header.Set("Authorization", "Bearer test-token")
				w := httptest.NewRecorder()
				turncap.NewLoopbackHandler(turncap.HandlerDeps{Registry: reg, GatewayToken: "test-token"}).ServeHTTP(w, req)
				if w.Code == http.StatusForbidden {
					return coreturncap.Claims{}, false
				}
				var out fields
				if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &out) != nil {
					t.Fatalf("token response %d", w.Code)
				}
				claims, err := verifier.Verify(field(out, "token"), "gw")
				if err != nil {
					t.Fatal(err)
				}
				return *claims, true
			}
			if route == "group" {
				// Each lifecycle scenario owns a fresh broker ledger, proxy and
				// registry. In particular a surviving conventional turn must not
				// authorize the unkeyed lookup in the native-only scenario below.
				isolate := func(t *testing.T) *countingActivityFixture {
					originalProxy, originalRegistry := proxy, reg
					t.Cleanup(func() { proxy, reg = originalProxy, originalRegistry })
					isolatedProxy, fixture, _ := newActivityBindingProxy(t, nil)
					fixture.posts[mainID] = f.posts[mainID]
					fixture.posts[answerID] = f.posts[answerID]
					proxy, reg = isolatedProxy, turncap.NewRegistry(cfg)
					proxy.cfg.TurnRegistry = reg
					return fixture
				}
				t.Run("lost acknowledgement", func(t *testing.T) {
					isolate(t)
					before := now
					defer func() { now = before }()
					run := fields{"runId": "unacknowledged"}
					// The relay lost the first response after Edge had recorded the grant.
					_ = post(run, "test-token")
					if _, ok := lookup(run); !ok {
						t.Fatal("missing original grant")
					}
					now = now.Add(10 * time.Minute)
					if status := post(run, "test-token"); status != http.StatusNoContent {
						t.Fatalf("identical live retry: %d", status)
					}
					if got := post(fields{"runId": run["runId"], "inputPostId": answerID, "senderId": foreignID}, "test-token"); got < 400 {
						t.Fatal("acknowledged a different sender and input")
					}
					now = now.Add(6 * time.Minute)
					if _, ok := lookup(run); ok {
						t.Fatal("duplicate extended grant")
					}
					if status := post(run, "test-token"); status != http.StatusConflict {
						t.Fatalf("expired retry: %d", status)
					}
				})
				t.Run("escalated lost acknowledgement", func(t *testing.T) {
					isolate(t)
					send(fields{"runId": "first"})
					body := fields{"agentId": activityAgent, "turnId": mainID, "taintClass": coreturncap.TaintUntrustedExternal}
					req := httptest.NewRequest(http.MethodPost, "/taint", bytes.NewReader(canonical(body)))
					req.RemoteAddr = "127.0.0.1:5522"
					req.Header.Set("Authorization", "Bearer test-token")
					w := httptest.NewRecorder()
					turncap.NewLoopbackHandler(turncap.HandlerDeps{Registry: reg, GatewayToken: "test-token"}).ServeHTTP(w, req)
					if w.Code != http.StatusOK {
						t.Fatalf("taint status %d", w.Code)
					}
					run := fields{"runId": "second"}
					_ = post(run, "test-token")
					for attempt := 0; attempt < 2; attempt++ {
						if attempt > 0 {
							if status := post(run, "test-token"); status != http.StatusNoContent {
								t.Fatalf("retry after escalation: %d", status)
							}
						}
						if claims, ok := lookup(run); !ok || claims.ActorUID != "u-owner" || claims.TaintClass != coreturncap.TaintUntrustedExternal {
							t.Fatalf("attempt %d lost inherited taint: %+v", attempt, claims)
						}
					}
				})
				userLookupResponse := func(status int) *http.Client {
					return &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
						if strings.HasSuffix(req.URL.Path, "/activity/user-by-mm") {
							return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader("{}"))}, nil
						}
						return http.DefaultTransport.RoundTrip(req)
					})}
				}
				for _, tc := range []struct {
					name                               string
					status                             int
					nativeFirst, wrongSession, allowed bool
				}{
					{"native first", http.StatusServiceUnavailable, true, false, true},
					{"conventional first", http.StatusServiceUnavailable, false, false, true},
					{"different session", http.StatusServiceUnavailable, false, true, false},
					{"confirmed external", http.StatusNotFound, false, false, false},
					{"denied", http.StatusForbidden, false, false, false},
				} {
					t.Run("mixed "+tc.name, func(t *testing.T) {
						isolate(t)
						broker := proxy.cfg.RuntimeBroker.(*HTTPRuntimeBroker)
						run := fields{"runId": "mixed", "senderId": foreignID, "inputPostId": answerID}
						if tc.nativeFirst {
							send(run)
						}
						broker.client = userLookupResponse(tc.status)
						if !tc.nativeFirst && tc.allowed {
							if got := post(run, "test-token"); got != http.StatusServiceUnavailable {
								t.Fatalf("native during outage: %d", got)
							}
						}
						ref := fields{"runId": "mixed", "inputPostId": answerID}
						if tc.wrongSession {
							ref["sessionKey"] = session + ":thread:" + mainID
						}
						if status, body := postActivity(t, proxy, startWith(ref)); status != http.StatusCreated {
							t.Fatalf("conventional start: %d %v", status, body)
						}
						broker.client = nil
						if !tc.nativeFirst {
							code := post(run, "test-token")
							if (code == http.StatusNoContent) != tc.allowed {
								t.Fatalf("native after lookup recovered: %d", code)
							}
						}
						expected := "mm:" + foreignID
						if tc.allowed {
							expected = "u-collab"
							if got := post(run, "test-token"); got != http.StatusNoContent {
								t.Fatalf("lost acknowledgement: %d", got)
							}
						}
						claims, ok := lookup(fields{"runId": "mixed", "senderId": foreignID})
						if ok != tc.allowed || ok && (claims.ActorUID != expected || claims.IsOwner || claims.TaintClass != coreturncap.TaintUntrustedExternal) {
							t.Fatalf("native authorization: %+v %t", claims, ok)
						}
						if _, claims, err := reg.MintForTurnRun(activityAgent, ch, mainID, "mixed"); err != nil || claims.ActorUID != expected || claims.IsOwner || claims.TaintClass != coreturncap.TaintUntrustedExternal {
							t.Fatalf("conventional authorization: %+v %v", claims, err)
						}
					})
				}
				t.Run("actor lookup", func(t *testing.T) {
					fixture := isolate(t)
					broker := proxy.cfg.RuntimeBroker.(*HTTPRuntimeBroker)
					reply := fields{"runId": "uid-lookup", "inputPostId": answerID, "senderId": foreignID}
					for _, status := range []int{http.StatusServiceUnavailable, http.StatusOK, http.StatusNotFound} {
						broker.client = userLookupResponse(status)
						if status == http.StatusNotFound {
							external := maps.Clone(reply)
							external["runId"] = "external"
							send(external)
							claims, ok := lookup(fields{"runId": "external", "senderId": foreignID})
							if !ok || claims.ActorUID != "mm:"+foreignID || claims.TaintClass != coreturncap.TaintUntrustedExternal || claims.IsOwner {
								t.Fatalf("not-found fallback %+v", claims)
							}
							continue
						}
						if code := post(reply, "test-token"); code != http.StatusServiceUnavailable {
							t.Fatalf("lookup status %d returned %d", status, code)
						}
						if _, ok := lookup(fields{"runId": "uid-lookup", "senderId": foreignID}); ok {
							t.Fatal("failed lookup granted access")
						}
						for _, path := range fixture.seen() {
							if strings.HasSuffix(path, "/write-receipts/claim") {
								t.Fatal("failed lookup claimed a receipt")
							}
						}
					}
					// The conventional activity path historically permits only an
					// external identity during an outage, without a native grant.
					broker.client = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
						if strings.HasSuffix(req.URL.Path, "/activity/user-by-mm") {
							return nil, context.DeadlineExceeded
						}
						return http.DefaultTransport.RoundTrip(req)
					})}
					if status, body := postActivity(t, proxy, startWith(fields{"runId": "conventional-outage", "inputPostId": answerID})); status != http.StatusCreated {
						t.Fatalf("conventional start: %d %v", status, body)
					}
					if _, claims, err := reg.MintForTurnRun(activityAgent, ch, mainID, "conventional-outage"); err != nil || claims.ActorUID != "mm:"+foreignID || claims.IsOwner || claims.TaintClass != coreturncap.TaintUntrustedExternal {
						t.Fatalf("conventional fallback: %+v %v", claims, err)
					}
					if _, ok := lookup(fields{"runId": "conventional-outage", "senderId": foreignID}); ok {
						t.Fatal("conventional outage issued native access")
					}
					broker.client = nil
					if status, body := postActivity(t, proxy, startWith(fields{"runId": "uid-lookup", "inputPostId": answerID})); status != http.StatusCreated {
						t.Fatalf("conventional start: %d %v", status, body)
					}
					if _, claims, err := reg.MintForTurnRun(activityAgent, ch, mainID, "uid-lookup"); err != nil || claims.ActorUID != "u-collab" {
						t.Fatalf("conventional retry: %+v %v", claims, err)
					}
					send(reply)
					if claims, ok := lookup(fields{"runId": "uid-lookup", "senderId": foreignID}); !ok || claims.ActorUID != "u-collab" || claims.TaintClass != coreturncap.TaintCollaborator {
						t.Fatalf("native retry: %+v", claims)
					}
				})
				t.Run("conventional start before native finish", func(t *testing.T) {
					isolate(t)
					run := "early"
					status, body := postActivity(t, proxy, startWith(fields{"runId": run}))
					if status != http.StatusCreated {
						t.Fatalf("activity start: %d %v", status, body)
					}
					if code := post(fields{"phase": "finished", "runId": run}, "test-token"); code != http.StatusNoContent {
						t.Fatalf("finish returned %d", code)
					}
					if code := post(fields{"runId": run}, "test-token"); code != http.StatusConflict {
						t.Fatalf("delayed start returned %d", code)
					}
					if _, ok := lookup(fields{"runId": run}); ok {
						t.Fatal("finished native grant reopened")
					}
					if _, _, err := reg.MintForTurnRun(activityAgent, ch, mainID, run); err != nil {
						t.Fatalf("lost conventional grant: %v", err)
					}
				})
				t.Run("cancel after commit", func(t *testing.T) {
					isolate(t)
					broker := proxy.cfg.RuntimeBroker.(*HTTPRuntimeBroker)
					for _, interruption := range []string{"finish", "restart", "retry"} {
						ctx, cancel := context.WithCancel(t.Context())
						broker.client = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
							resp, err := http.DefaultTransport.RoundTrip(req)
							if err == nil && strings.HasSuffix(req.URL.Path, "/write-receipts/commit") && resp.StatusCode == http.StatusNoContent {
								cancel()
							}
							return resp, err
						})}
						run := fields{"runId": interruption}
						status := postContext(ctx, run, "test-token")
						broker.client = nil
						if ctx.Err() == nil || status < 400 {
							t.Fatalf("start not interrupted at commit: %d", status)
						}
						if _, ok := lookup(run); ok {
							t.Fatal("interrupted start granted before retry")
						}
						switch interruption {
						case "finish":
							send(fields{"phase": "finished", "runId": interruption})
						case "restart":
							reg = turncap.NewRegistry(cfg)
							proxy.cfg.TurnRegistry = reg
							proxy = NewChatProxy(proxy.cfg)
						}
						code := post(run, "test-token")
						_, ok := lookup(run)
						if ok != (interruption == "retry") || ok != (code == http.StatusNoContent) {
							t.Fatalf("after %s: retry status %d, granted %t", interruption, code, ok)
						}
					}
				})
			}
			journalPosts := createdJournalPosts(f)
			send(nil)
			for _, bad := range []fields{{"senderId": foreignID}, {"runId": "other"}, {"runId": ""}, {"sessionKey": session + ":other"}, {"channelId": foreignID}, {"agentId": childAgent}} {
				if _, ok := lookup(bad); ok {
					t.Fatalf("native lookup accepted %v", bad)
				}
			}
			checkOwner := func() {
				t.Helper()
				claims, ok := lookup(nil)
				if !ok || claims.ActorUID != "u-owner" || !claims.IsOwner || claims.TaintClass != coreturncap.TaintTrustedOwner || claims.TurnID != mainID || claims.ChannelID != ch {
					t.Fatalf("unexpected owner claims %+v", claims)
				}
			}
			checkOwner()
			// A native-only grant is never available via the legacy token path.
			missing("")
			missing("native-run")
			missing("other")
			reply := fields{"runId": "reply", "senderId": foreignID, "inputPostId": answerID}
			if route == "direct" {
				if got := post(reply, "test-token"); got < 400 {
					t.Fatal("accepted a non-peer direct sender")
				}
			} else {
				send(reply)
				claims, ok := lookup(fields{"runId": "reply", "senderId": foreignID})
				if !ok || claims.ActorUID != "u-collab" || claims.IsOwner || claims.TaintClass != coreturncap.TaintCollaborator {
					t.Fatalf("reply inherited root author %+v", claims)
				}
				reply["phase"] = "finished"
				send(reply)
				if _, ok := lookup(fields{"runId": "reply", "senderId": foreignID}); ok {
					t.Fatal("finished reply still authorized")
				}
				checkOwner()
			}
			if got := post(fields{"phase": "finished", "senderId": foreignID}, "test-token"); got < 400 {
				t.Fatal("accepted a mismatched finish")
			}
			checkOwner()
			send(fields{"phase": "finished"})
			if _, ok := lookup(nil); ok {
				t.Fatal("finished run still authorized")
			}
			missing("native-run")
			post(nil, "test-token")
			if _, ok := lookup(nil); ok {
				t.Fatal("duplicate start reopened finished native run")
			}
			if got := post(fields{"phase": "touch"}, "test-token"); got < 400 {
				t.Fatal("touch renewed a finished run")
			}
			reg = turncap.NewRegistry(cfg)
			proxy.cfg.TurnRegistry = reg
			proxy = NewChatProxy(proxy.cfg)
			post(nil, "test-token")
			missing("native-run")
			if _, ok := lookup(nil); ok {
				t.Fatal("native replay after restart")
			}
			send(fields{"runId": "late", "phase": "finished"})
			post(fields{"runId": "late"}, "test-token")
			if _, ok := lookup(fields{"runId": "late"}); ok {
				t.Fatal("start reopened an earlier finish")
			}
			send(fields{"runId": "long"})
			send(fields{"runId": "idle"})
			now = now.Add(10 * time.Minute)
			send(fields{"runId": "long", "phase": "touch"})
			if _, ok := lookup(fields{"runId": "idle"}); !ok {
				t.Fatal("expected idle grant at 10 minutes")
			}
			if got := post(fields{"runId": "idle", "phase": "touch", "inputPostId": answerID}, "test-token"); got < 400 {
				t.Fatal("mismatched touch accepted")
			}
			now = now.Add(6 * time.Minute)
			if _, ok := lookup(fields{"runId": "long"}); !ok {
				t.Fatal("verified activity failed to keep long run alive")
			}
			if _, ok := lookup(fields{"runId": "idle"}); ok {
				t.Fatal("token lookup or mismatched touch renewed idle grant")
			}
			if got := post(fields{"runId": "idle", "phase": "touch"}, "test-token"); got < 400 {
				t.Fatal("touch revived expired grant")
			}
			if createdJournalPosts(f) != journalPosts {
				t.Fatal("native turn published a journal post")
			}
		})
	}
}

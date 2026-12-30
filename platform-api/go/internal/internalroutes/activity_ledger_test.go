package internalroutes

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/turncap"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/brokers"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/publicroutes"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/voice"
)

func exerciseActivityLedger(t *testing.T, db *platformstate.Store) {
	ctx := t.Context()
	if err := db.Workspaces.PutChannel(ctx, platformstate.WorkspaceChannelScope{WorkspaceSlug: "alice"}, map[string]any{"channelId": "general", "kind": "general", "mattermostChannelId": strings.Repeat("b", 26)}); err != nil {
		t.Fatal(err)
	}
	h := brokers.NewOpenClawRuntimeHandler(brokers.OpenClawRuntimeDeps{DB: db})
	call := func(gw, action string, extra map[string]any) *httptest.ResponseRecorder {
		body := map[string]any{"channelDocPath": "workspaces/alice/channels/general"}
		for k, v := range extra {
			body[k] = v
		}
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest("POST", "/activity/write-receipts/"+action, bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(middleware.WithBoundTenant(ctx, middleware.BoundTenant{Kind: "gateway", GatewayID: gw}))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	check := func(action string, body map[string]any, code int, needle string) {
		t.Helper()
		r := call("gw1", action, body)
		if r.Code != code || !strings.Contains(r.Body.String(), needle) {
			t.Fatalf("%s: %d %s", action, r.Code, r.Body)
		}
	}
	key := strings.Repeat("a", 64)
	read := map[string]any{"eventKey": key}
	if call("gw2", "read", read).Code != 403 {
		t.Fatal("unassigned gateway")
	}
	// Shared-gateway receipt calls MUST fail closed (403) for both unassigned users (no gateway_assignments row)
	// and non-serving assignments (e.g., quiescing while users.gateway_id still mirrors gw1).
	if err := db.Users.Create(ctx, platformstate.NewUserRecord{UID: "u-unassigned", CreatedAt: 1000}); err != nil {
		t.Fatal(err)
	}
	if err := db.Users.Admit(ctx, "u-unassigned", platformstate.AdmitUserInput{Slug: "unassigned", Persona: map[string]any{"name": "Unassigned"}, CreatedAt: 1000, ProvisioningStartedAt: 1000}); err != nil {
		t.Fatal(err)
	}
	if err := db.Workspaces.Put(ctx, map[string]any{"slug": "unassigned", "id": "ws-unassigned", "ownerUid": "u-unassigned", "ownerActive": true}); err != nil {
		t.Fatal(err)
	}
	if err := db.Workspaces.PutChannel(ctx, platformstate.WorkspaceChannelScope{WorkspaceSlug: "unassigned"}, map[string]any{"channelId": "general", "kind": "general", "mattermostChannelId": strings.Repeat("c", 26)}); err != nil {
		t.Fatal(err)
	}
	if err := db.Users.Create(ctx, platformstate.NewUserRecord{UID: "u-quiescing", CreatedAt: 1000}); err != nil {
		t.Fatal(err)
	}
	if err := db.Users.Admit(ctx, "u-quiescing", platformstate.AdmitUserInput{Slug: "quiescing", Persona: map[string]any{"name": "Quiescing"}, CreatedAt: 1000, ProvisioningStartedAt: 1000}); err != nil {
		t.Fatal(err)
	}
	err := db.Transaction(ctx, platformstate.TransactionOptions{Label: "quiescing-receipt-fixture"}, func(tx *platformstate.Store) error {
		if err := tx.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{UID: "u-quiescing", Slug: "quiescing", GatewayID: "gw1", State: "quiescing", Source: "onboarding", Epoch: 1, CreatedAt: 1000, UpdatedAt: 1000}); err != nil {
			return err
		}
		return tx.Users.SetGatewayMirror(ctx, "u-quiescing", map[string]any{"gatewayId": "gw1", "gatewayAssignedAt": 1000}, nil)
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Workspaces.Put(ctx, map[string]any{"slug": "quiescing", "id": "ws-quiescing", "ownerUid": "u-quiescing", "ownerActive": true}); err != nil {
		t.Fatal(err)
	}
	if err := db.Workspaces.PutChannel(ctx, platformstate.WorkspaceChannelScope{WorkspaceSlug: "quiescing"}, map[string]any{"channelId": "general", "kind": "general", "mattermostChannelId": strings.Repeat("d", 26)}); err != nil {
		t.Fatal(err)
	}
	for _, slug := range []string{"unassigned", "quiescing"} {
		for _, action := range []string{"read", "claim"} {
			payload := map[string]any{"channelDocPath": "workspaces/" + slug + "/channels/general", "eventKey": key}
			if action == "claim" {
				payload["input"] = map[string]any{"eventKey": key, "historyAnchorPostId": "root", "payloadDigest": strings.Repeat("b", 64), "now": 1000, "leaseMs": 30000, "leaseOwner": "gw1"}
			}
			rawBody, _ := json.Marshal(payload)
			req := httptest.NewRequest("POST", "/activity/write-receipts/"+action, bytes.NewReader(rawBody))
			req.Header.Set("Content-Type", "application/json")
			req = req.WithContext(middleware.WithBoundTenant(ctx, middleware.BoundTenant{Kind: "gateway", GatewayID: "gw1"}))
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != 403 {
				t.Fatalf("expected 403 for %s shared-gateway user on %s, got %d %s", slug, action, rec.Code, rec.Body.String())
			}
		}
	}
	check("read", read, 404, "not_found")
	input := map[string]any{"eventKey": key, "historyAnchorPostId": "root", "payloadDigest": strings.Repeat("b", 64), "now": 1000, "leaseMs": 30000, "leaseOwner": "gw1"}
	claim := map[string]any{"input": input}
	results := make(chan *httptest.ResponseRecorder, 2)
	for range 2 {
		go func() { results <- call("gw1", "claim", claim) }()
	}
	var lease string
	for range 2 {
		r := <-results
		if r.Code == 409 && strings.Contains(r.Body.String(), "receipt_leased") {
			continue
		}
		var result struct{ Receipt struct{ LeaseToken string } }
		if r.Code != 200 || lease != "" || json.Unmarshal(r.Body.Bytes(), &result) != nil || result.Receipt.LeaseToken == "" {
			t.Fatalf("unexpected claim %d %s", r.Code, r.Body)
		}
		lease = result.Receipt.LeaseToken
	}
	update := map[string]any{"eventKey": key, "leaseToken": "wrong", "now": 1001}
	check("commit", update, 409, "receipt_leased")
	input["now"] = 31000
	recovered := call("gw1", "claim", claim)
	var again struct {
		Recovered bool
		Receipt   struct{ LeaseToken string }
	}
	if recovered.Code != 200 || json.Unmarshal(recovered.Body.Bytes(), &again) != nil || !again.Recovered || again.Receipt.LeaseToken == lease {
		t.Fatalf("claim after the lease expired: %d %s", recovered.Code, recovered.Body)
	}
	update["leaseToken"] = lease
	check("commit", update, 409, "receipt_leased")
	lease = again.Receipt.LeaseToken
	update["leaseToken"] = lease
	update["attachment"] = map[string]any{"state": "uploaded", "fileId": "file", "filename": "a.txt", "uploadId": "upload", "sha256": key, "byteLength": 4}
	check("attachment", update, 204, "")
	update["postId"] = "post"
	check("mark-posted", update, 204, "")
	check("commit", update, 204, "")
	check("read", read, 200, `"state":"committed"`)
	check("claim", claim, 200, `"outcome":"duplicate"`)
	input["payloadDigest"] = strings.Repeat("f", 64)
	check("claim", claim, 409, "receipt_conflict")
}

func exerciseActivityAccess(t *testing.T, db *platformstate.Store) {
	type obj = map[string]any
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	workspace, err := db.Workspaces.Get(ctx, "alice")
	must(err)
	must(db.Workspaces.Patch(ctx, "alice", obj{"mattermostTeamId": "team"}, workspace.Revision))
	caller, agent, ch, thread, post := strings.Repeat("u", 26), strings.Repeat("a", 26), strings.Repeat("b", 26), strings.Repeat("t", 26), strings.Repeat("p", 26)
	must(db.Users.Patch(ctx, "u1", obj{"mattermostUserId": caller, "workspaceId": "alice"}, nil))
	for id, mm := range map[string]string{"coachMattermost": agent, "mattermost": caller} {
		must(db.Secrets.Put(ctx, "u1", platformstate.UserSecret{Kind: platformstate.SecretKindOf(id), SecretID: id, MattermostUserID: &mm, PersonalToken: "fixture"}))
	}
	must(db.Gateways.PatchRoot(ctx, "gw1", obj{"liveRelease": 1, "builderAccess": obj{"controlIdentity": "per-user", "controlUiEnabled": true}}, nil))
	must(db.FleetRegistry.Patch(ctx, "gw1", obj{"heartbeat": obj{"internalUrl": "ws://gateway:18789"}}, nil))
	var posts atomic.Int32
	bound, err := db.Workspaces.GetAgentIdentity(ctx, "u1")
	must(err)
	bot, shown := bound["mattermostUserId"].(string), ""
	mm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fixture" {
			w.WriteHeader(403)
			return
		}
		var v obj
		switch strings.TrimPrefix(r.URL.Path, "/api/v4/") {
		case "teams/name/alice":
			v = obj{"id": strings.Repeat("x", 26)}
		case "users/ids":
			json.NewEncoder(w).Encode([]obj{{"id": agent, "username": "alice-coach"}})
			return
		case "bots/" + bot:
			var b obj
			if r.Method != "PUT" || json.NewDecoder(r.Body).Decode(&b) != nil {
				w.WriteHeader(400)
				return
			}
			shown, _ = b["display_name"].(string)
			v = obj{}
		case "teams/" + strings.Repeat("x", 26) + "/posts/search", "channels/" + ch + "/posts", "users/" + agent + "/channels/" + ch + "/posts/unread":
			v = obj{"order": []string{post, thread}, "posts": obj{post: obj{"id": post, "channel_id": ch, "user_id": agent, "message": "canonical", "create_at": 1000}, thread: obj{"id": thread, "channel_id": thread, "user_id": agent, "message": "unresolved", "create_at": 2000}}}
		case "channels/" + ch:
			v = obj{"id": ch, "name": "alice-general", "type": "P", "team_id": "team", "delete_at": 0}
		case "channels/" + ch + "/members/" + caller, "channels/" + ch + "/members/" + agent:
			v = obj{"user_id": r.URL.Path[len(r.URL.Path)-26:], "channel_id": ch}
		case "posts":
			var b obj
			if r.Method != "POST" || json.NewDecoder(r.Body).Decode(&b) != nil || b["channel_id"] != ch {
				w.WriteHeader(400)
				return
			}
			if b["message"] == "/model platform-openai/gpt-6-luna" {
				v = obj{"id": thread, "channel_id": ch, "user_id": caller, "create_at": 100}
				break
			}
			posts.Add(1)
			if b["root_id"] == "" {
				v = obj{"id": thread, "channel_id": ch, "root_id": "", "user_id": agent}
			} else if b["message"] == "🎙 fixture" && b["root_id"] == thread {
				v = obj{"id": post, "channel_id": ch, "root_id": thread, "user_id": caller}
			} else {
				w.WriteHeader(400)
				return
			}
			w.WriteHeader(201)
		case "posts/" + thread + "/thread":
			v = obj{"posts": obj{post: obj{"id": post, "root_id": thread, "user_id": agent, "channel_id": ch, "create_at": 110, "message": "Model set to platform-openai/gpt-6-luna"}}}
		case "posts/" + thread:
			v = obj{"id": thread, "channel_id": ch, "delete_at": 0, "root_id": ""}
		case "posts/" + post:
			v = obj{"id": post, "channel_id": ch, "user_id": agent, "message": "fixture", "file_ids": nil, "delete_at": 0, "root_id": thread}
		default:
			w.WriteHeader(404)
			return
		}
		json.NewEncoder(w).Encode(v)
	}))
	defer mm.Close()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	must(err)
	turnSigner, err := turncap.NewSigner(priv)
	must(err)
	coreTurnVerifier, err := turncap.NewVerifier(map[string]ed25519.PublicKey{"": pub})
	must(err)
	turnVerifier := brokers.NewTurnVerifier(coreTurnVerifier)

	sent := 0
	deps := brokers.OpenClawRuntimeDeps{Store: &brokers.RuntimeStore{DB: db}, DB: db, MMInternalURL: mm.URL,
		TurnVerifier:    turnVerifier,
		ReadModelAccess: func(context.Context, string) (string, error) { return "house_only", nil },
		NotifyFinalReply: func(_ context.Context, gw, uid string, signal obj) error {
			if uid != "u1" || gw != "gw1" || signal["message"] != "fixture" || signal["postId"] != post || signal["channelId"] != ch || signal["defaultAgentMmUserId"] != agent {
				t.Fatal("wrong notification")
			}
			sent++
			return nil
		}}
	var h http.Handler = brokers.NewOpenClawRuntimeHandler(deps)
	callWithToken := func(path string, body obj, turnToken string, code int, want string) obj {
		t.Helper()
		raw, err := json.Marshal(body)
		must(err)
		req := httptest.NewRequest("POST", path, bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		if turnToken != "" {
			req.Header.Set(turncap.HeaderName, turnToken)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req.WithContext(middleware.WithBoundTenant(ctx, middleware.BoundTenant{Kind: "gateway", GatewayID: "gw1", OwnerUID: "u1"})))
		if rec.Code != code || !strings.Contains(rec.Body.String(), want) {
			t.Fatalf("%s: %d %s", path, rec.Code, rec.Body)
		}
		var data obj
		must(json.Unmarshal(rec.Body.Bytes(), &data))
		return data
	}
	call := func(path string, body obj, code int, want string) obj {
		t.Helper()
		return callWithToken(path, body, "", code, want)
	}
	agentID := "octogee-alice-coach"
	ownerTurnTok, _, err := turnSigner.Mint(turncap.Claims{
		GatewayID:             "gw1",
		WorkspaceID:           "alice",
		AgentID:               agentID,
		ActorUID:              "u1",
		ActorMattermostUserID: caller,
		IsOwner:               true,
		ChannelID:             ch,
		TurnID:                "turn-ledger-1",
		TaintClass:            turncap.TaintTrustedOwner,
	})
	must(err)
	oldHandler := h
	profile, saves := obj{}, http.StatusOK
	product := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b struct {
			UID, Action string
			Identity    obj
		}
		if json.NewDecoder(r.Body).Decode(&b) != nil || r.URL.Path != "/model-access/agent-identity" || b.UID != "u1" || b.Action != "sync" {
			t.Errorf("unexpected product call %s %+v", r.URL.Path, b)
		}
		if saves == http.StatusOK {
			maps.Copy(profile, b.Identity)
		}
		w.WriteHeader(saves)
		json.NewEncoder(w).Encode(obj{"ok": true})
	}))
	defer product.Close()
	projected := filepath.Join(t.TempDir(), "projected")
	must(os.WriteFile(projected, []byte("fixture"), 0600))
	agentChat := brokers.AgentChat{Runtime: deps, Host: hosts.NewMattermostChatHost(hosts.ChatHostConfig{BaseURL: mm.URL, AdminToken: "fixture"}),
		Product: &brokers.HTTPProductModelAccess{Endpoint: product.URL + "/model-access", TokenPath: projected, Client: product.Client()}}
	h = fleetbroker.NewHandler(fleetbroker.FleetDeps{Store: &fleetbroker.PlatformStateFleetStore{Store: db}, AgentChat: agentChat})
	chat := obj{"workspaceSlug": "alice", "agentId": agentID, "siteUrl": "https://chat.example", "query": "canonical", "currentChannelId": ch}
	// Missing turn token MUST fail closed with 403.
	call("/agent/chat-search", chat, 403, "forbidden")
	result := callWithToken("/agent/chat-search", chat, ownerTurnTok, 200, "canonical")
	if len(result["results"].([]any)) != 1 {
		t.Fatal("unresolved channel escaped authorization")
	}
	callWithToken("/agent/chat-history", chat, ownerTurnTok, 200, `"self":true`)
	chat["direction"] = "unread"
	callWithToken("/agent/chat-history", chat, ownerTurnTok, 200, `"author":{"display_name":"alice-coach"`)
	chat["currentChannelId"] = thread
	callWithToken("/agent/chat-history", chat, ownerTurnTok, 403, "channel-forbidden")
	chat["workspaceSlug"] = "bob"
	callWithToken("/agent/chat-search", chat, ownerTurnTok, 403, "forbidden")
	identity := func(change obj, code int, want string) {
		t.Helper()
		maps.Copy(change, obj{"workspaceSlug": "alice", "agentId": agentID})
		callWithToken("/agent/set-coach-identity", change, ownerTurnTok, code, want)
	}
	identity(obj{"vibe": "warm"}, 200, `"updated":["persona"]`)
	identity(obj{"name": " Nova ", "emoji": "✨"}, 200, `"updated":["name","emoji"]`)
	if want := (obj{"name": "Nova", "persona": "warm", "emoji": "✨"}); !maps.Equal(profile, want) || shown != "Nova" {
		t.Errorf("the product keeps %v and chat shows %q", profile, shown)
	}
	saves = http.StatusServiceUnavailable
	identity(obj{"name": "Rex"}, 503, "identity_unavailable")
	if shown != "Nova" {
		t.Errorf("chat shows %q, which the product did not save", shown)
	}
	callWithToken("/agent/set-coach-identity", obj{"workspaceSlug": "alice", "agentId": agentID, "emoji": ""}, ownerTurnTok, 400, "invalid_emoji")
	h = oldHandler
	key := "agent:" + agentID + ":mattermost:group:" + ch
	call("/activity/agent-identity", obj{"agentId": agentID}, 200, agent)
	call("/activity/conversation-target", obj{"agentId": agentID, "conversationId": ch}, 200, "alice-general")
	call("/activity/dispatch-context", obj{"accountId": "alice-coach", "agentId": agentID, "conversationId": ch, "senderId": caller, "sessionKey": key}, 200, "authorized")
	call("/activity/run-control-access", obj{"channelId": ch, "senderId": caller}, 200, `"isOwner":true`)
	call("/activity/conversation-access", obj{"channelId": ch, "uid": "u1", "includeModelAccess": true}, 200, "GPT-6 Luna")
	call("/activity/conversation-access", obj{"channelId": ch, "uid": "unknown"}, 403, "forbidden")
	reply := obj{"accountId": "alice-coach", "messageId": post, "schemaVersion": 1, "sessionKey": key, "to": "channel:" + ch}
	call("/notifications/final-reply", reply, 202, "accepted")
	reply["to"] = "channel:" + thread
	call("/notifications/final-reply", reply, 403, "reply_binding_denied")
	if sent != 1 {
		t.Fatalf("sent %d notifications", sent)
	}
	scope, err := deps.ActivityScope(ctx, "u1", ch, thread)
	must(err)
	if scope == nil {
		t.Fatal("missing activity scope")
	}
	delete(scope, "gatewayId")
	create := func(id, purpose string) {
		must(db.Access.CreateGatewayTicket(ctx, platformstate.GatewayTicket{TicketID: id, UID: "u1", GatewayID: "gw1", ExpiresAt: time.Now().Add(time.Minute).UnixMilli(), Grant: obj{"purpose": purpose, "payload": scope}}))
	}
	create("ws", "openclaw-ws")
	call("/ws/redeem", obj{"ticketId": "ws", "purpose": "voice-ws"}, 401, "unauthorized")
	call("/ws/redeem", obj{"ticketId": "ws"}, 200, "activityConversation")
	call("/ws/redeem", obj{"ticketId": "ws"}, 401, "unauthorized")
	scope["sessionKey"] = "stale"
	create("invalid", "openclaw-ws")
	call("/ws/redeem", obj{"ticketId": "invalid"}, 403, "forbidden")
	delete(scope, "expectedAgentId")
	scope["workspaceSlug"] = "alice"
	scope["sessionKey"] = key
	vs := &voice.PlatformStateVoiceStore{Store: db}
	for _, id := range []string{"voice", "v1", "v2", "v3", "v4", "v5"} {
		err := vs.CreateGatewayTicket(ctx, platformstate.GatewayTicket{TicketID: id, UID: "u1", GatewayID: "gw1", ExpiresAt: time.Now().Add(30 * time.Second).UnixMilli(), Grant: obj{"purpose": "voice-ws", "payload": scope}})
		if id == "v5" && err == nil {
			t.Fatal("voice ticket cap not applied")
		}
		if id != "v5" {
			must(err)
		}
	}
	claim := publicroutes.ToolConversationClaim{UID: "u1", GatewayID: "gw1", ChannelID: ch, Purpose: "conversation", ThreadRootPostID: thread}
	tool, err := deps.ToolConversation(ctx, claim)
	must(err)
	if tool != nil {
		t.Fatalf("unapproved workspace access %v", tool)
	}
	deps.ReadSizingKey = func(context.Context, string) (string, error) { return "paid", nil }
	tool, err = deps.ToolConversation(ctx, claim)
	must(err)
	if tool["sessionKey"] != key || tool["threadRootPostId"] != thread {
		t.Fatalf("wrong tool conversation %v", tool)
	}
	started, err := deps.StartVoiceConversation(ctx, "u1", ch, "")
	must(err)
	if started == nil || !started.NativeInterrupt || started.ThreadRootPostID != thread {
		t.Fatalf("start voice: %+v", started)
	}
	reply = call("/ws/redeem", obj{"ticketId": "voice", "purpose": "voice-ws"}, 200, "voiceGrantExpiresAt")
	grant := reply["voiceGrant"]
	h = voice.NewVoiceConversationHandler(voice.VoiceConversationDeps{Store: &voice.PlatformStateVoiceStore{Store: db}, ResolveConversation: deps.VoiceConversation})
	call("/conversation", obj{"uid": "u1", "gatewayId": "gw1", "channelId": ch, "threadRootPostId": thread}, 200, key)
	binding := obj{"voiceGrant": grant, "sessionId": "session1"}
	call("/bind", binding, 200, caller)
	call("/bind", obj{"voiceGrant": grant, "sessionId": "session2"}, 403, "forbidden")
	turn := obj{"voiceGrant": grant, "sessionId": "session1", "turnId": "t1", "text": "fixture"}
	call("/turn", turn, 200, post)
	call("/turn", turn, 200, caller)
	call("/end", binding, 200, "revoked")
	call("/turn", turn, 403, "forbidden")
	if posts.Load() != 2 {
		t.Fatal("duplicate post")
	}
	role := "house_only"
	deps.ReadModelAccess = func(context.Context, string) (string, error) { return role, nil }
	syncs := 0
	h = brokers.ModelPicker{Runtime: deps, TriggerCredentialSync: func(_ context.Context, uid string) error {
		if uid != "u1" {
			t.Fatal("wrong owner")
		}
		syncs++
		return nil
	}, VerifyToken: func(context.Context, string) (middleware.AuthUser, error) { return middleware.AuthUser{UID: "u1"}, nil }}.Handler()
	picker := func(method, path string, b obj, code int, needle string) {
		t.Helper()
		data, err := json.Marshal(b)
		must(err)
		req := httptest.NewRequest(method, path, bytes.NewReader(data))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer fixture")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != code || !strings.Contains(rec.Body.String(), needle) {
			t.Fatalf("%s %s: %d %s", method, path, rec.Code, rec.Body.String()[:min(180, rec.Body.Len())])
		}
	}
	base := "/api/agent-models"
	selection := obj{"primary": "platform-openai/gpt-6-luna", "fallbacks": []string{"anthropic/claude-opus-5"}}
	picker("GET", base, nil, 200, "lockedModel")
	picker("PUT", base+"/"+agentID, selection, 402, "locked")
	role = "catalog"
	picker("PUT", base+"/octogee-bob-coach", selection, 403, "yours")
	picker("PUT", base+"/"+agentID, obj{"primary": "unknown/model"}, 400, "catalog")
	picker("PUT", base+"/"+agentID, selection, 200, "claude-opus-5")
	picker("GET", "/api/channel-session-models/"+ch, nil, 200, "claude-opus-5")
	picker("POST", "/api/channel-session-models/"+ch, obj{"operation": "setSessionModel", "agentId": agentID, "modelRef": "platform-openai/gpt-6-luna"}, 200, `"outcome":"applied"`)
	picker("DELETE", base+"/"+agentID, nil, 200, agentID)
	if syncs != 2 {
		t.Fatalf("unexpected sync count %d", syncs)
	}
	byok := &brokers.PlatformStateByokStore{Store: db}
	h = brokers.NewByokBrokerHandler(brokers.ByokBrokerDeps{Store: byok})
	call("/byosub-flow", obj{"flowId": "flow-test", "agentId": agentID, "provider": "anthropic"}, 200, "ok")
	flow, err := byok.GetSubscriptionFlow(ctx, "flow-test")
	must(err)
	if flow == nil || flow.GatewayID != "gw1" || flow.UID != "u1" || flow.ModelCredentialProvider == nil || *flow.ModelCredentialProvider != "claude-cli" || flow.ExpireAt-flow.CreatedAt != time.Hour.Milliseconds() {
		t.Fatal("wrong flow binding")
	}
}

func TestPostgresSharedGatewayReceiptFailsClosedWithoutAssignment(t *testing.T) {
	if os.Getenv("OCTOGEE_TEST_POSTGRES_DSN") == "" {
		t.Skip("OCTOGEE_TEST_POSTGRES_DSN not set")
	}
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	settings, err := platformstate.SettingsFromOS()
	must(err)
	pool, err := platformstate.NewPool(ctx, settings, "go-receipt-missing-assignment-test")
	must(err)
	defer pool.Close()

	schema := randomPlatformID("receipt_assign_")
	defer func() {
		if _, err := pool.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+schema+" CASCADE"); err != nil {
			t.Error(err)
		}
	}()
	_, err = platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema, DeploymentTargetID: "go-ci-target"})
	must(err)

	db := platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema})
	must(db.Gateways.CreateRoot(ctx, map[string]any{
		"gatewayId": "shared-gw", "gatewayClass": "shared",
		"createdAt": 1000, "createdBy": "op", "updatedAt": 1000, "updatedBy": "op",
		"latestRelease": 1, "desiredRelease": 1, "desiredStatus": "running",
		"configSchemaVersion": 1, "imageProfile": "standard",
	}))
	must(db.Users.Create(ctx, platformstate.NewUserRecord{UID: "u-orphan-mirror", CreatedAt: 1000}))
	must(db.Users.Admit(ctx, "u-orphan-mirror", platformstate.AdmitUserInput{
		Slug: "orphanmirror", Persona: map[string]any{"name": "Orphan"},
		CreatedAt: 1000, ProvisioningStartedAt: 1000,
	}))
	// Drop the mirror constraint in this isolated throwaway schema to simulate a corrupted/stale
	// users.gateway_id mirror with zero gateway_assignments rows.
	_, err = pool.Exec(ctx, "ALTER TABLE "+schema+".users DROP CONSTRAINT users_assignment_fk")
	must(err)
	must(db.Users.SetGatewayMirror(ctx, "u-orphan-mirror", map[string]any{"gatewayId": "shared-gw", "gatewayAssignedAt": 1000}, nil))
	must(db.Workspaces.Put(ctx, map[string]any{"slug": "orphanmirror", "id": "ws-orphan", "ownerUid": "u-orphan-mirror", "ownerActive": true}))
	must(db.Workspaces.PutChannel(ctx, platformstate.WorkspaceChannelScope{WorkspaceSlug: "orphanmirror"}, map[string]any{
		"channelId": "general", "kind": "general", "mattermostChannelId": strings.Repeat("e", 26),
	}))

	h := brokers.NewOpenClawRuntimeHandler(brokers.OpenClawRuntimeDeps{DB: db})
	key := strings.Repeat("a", 64)
	callReceipt := func(action string) *httptest.ResponseRecorder {
		payload := map[string]any{"channelDocPath": "workspaces/orphanmirror/channels/general", "eventKey": key}
		if action == "claim" {
			payload["input"] = map[string]any{
				"eventKey": key, "historyAnchorPostId": "root",
				"payloadDigest": strings.Repeat("b", 64), "now": 1000, "leaseMs": 30000, "leaseOwner": "shared-gw",
			}
		}
		raw, _ := json.Marshal(payload)
		req := httptest.NewRequest("POST", "/activity/write-receipts/"+action, bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(middleware.WithBoundTenant(ctx, middleware.BoundTenant{Kind: "gateway", GatewayID: "shared-gw"}))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	for _, action := range []string{"read", "claim"} {
		if rec := callReceipt(action); rec.Code != http.StatusForbidden {
			t.Fatalf("expected 403 on %s when gateway_assignments row is missing despite stale mirror, got %d %s", action, rec.Code, rec.Body.String())
		}
	}

	must(db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{
		UID: "u-orphan-mirror", Slug: "orphanmirror", GatewayID: "shared-gw",
		State: "serving", Source: "onboarding", Epoch: 1, CreatedAt: 1000, UpdatedAt: 1000,
	}))
	if rec := callReceipt("read"); rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 not_found once serving assignment exists, got %d %s", rec.Code, rec.Body.String())
	}
}

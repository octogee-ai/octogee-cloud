package internalroutes

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/secretstore"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/brokers"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
)

func TestPostgresProductBroker(t *testing.T) {
	if os.Getenv("OCTOGEE_TEST_POSTGRES_DSN") == "" {
		t.Skip("OCTOGEE_TEST_POSTGRES_DSN not set")
	}
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	settings, err := platformstate.SettingsFromOS()
	must(err)
	pool, err := platformstate.NewPool(ctx, settings, "go-product-broker-test")
	must(err)
	defer pool.Close()
	schema := randomPlatformID("broker_test_")
	defer func() {
		_, err := pool.Exec(ctx, "DROP SCHEMA IF EXISTS "+schema+" CASCADE")
		if err != nil {
			t.Error(err)
		}
	}()
	_, err = platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema, DeploymentTargetID: "go-ci-target"})
	must(err)
	enc, err := secretstore.NewRootKeyEncryptor("AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8=")
	must(err)
	db := platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema, Encryptor: enc})
	s := &FullPlatformStateAdapter{Store: db}
	h := NewPlatformStateAPIHandler(PlatformStateAPIDeps{Store: s})
	check := func(method, path, body string, code int, contains string) {
		t.Helper()
		r := productCall(h, method, path, body)
		if r.Code != code || !strings.Contains(r.Body.String(), contains) {
			t.Fatalf("%s %s returned %d %s", method, path, r.Code, r.Body)
		}
	}
	check("PUT", "/users/u1/account", `{"name":"Alice","email":"account@example.test"}`, 201, `"uid":"u1"`)
	check("PATCH", "/users/u1/account", `{"displayName":"Builder"}`, 200, `"displayName":"Builder"`)
	check("POST", "/users/u1/activation-lease", `{"leaseId":"abc","generation":1,"status":"active","lastActiveAt":100}`, 200, `"generation":1`)
	check("POST", "/users/u1/runtime-activity", `{"source":"chat","activeAt":900}`, 200, `"activeAt":900`)
	check("POST", "/users/u1/activation-lease", `{"expectedGeneration":9}`, 409, "fence_mismatch")
	check("GET", "/users/u1", "", 200, `"lastActivitySource":"chat"`)
	intent := strings.NewReplacer("19", "1", `"lease"`, `"abc"`).Replace(adminReturnBody)
	check("POST", "/users/u1/activation-lease", intent, 200, `"adopted":false`)
	check("POST", "/users/u1/activation-lease", intent, 200, `"adopted":true`)
	check("POST", "/users/u1/activation-lease", strings.Replace(intent, `["active"]`, `["parked"]`, 1), 409, "fence_mismatch")
	user, err := db.Users.Get(ctx, "u1")
	must(err)
	if l := user.ActivationLease; l["status"] != "active" || agentNumber(l["lastActiveAt"]) != 900 ||
		agentNumber(l["returnRequestedAt"]) != 1234 || l["returnRequestedBy"] != "admin" || l["returnOperationId"] != nil {
		t.Fatalf("return intent: %v", l)
	}
	check("PUT", "/users/u1/connectors/obsidian", `{"status":"connected","captureMethod":"local-pairing","scopes":[],"detail":{"vault":"fixture"}}`, 200, `"status":"connected"`)
	check("PUT", "/users/u1/secrets/obsidian", `{"kind":"connector","detail":{"vault":"private-fixture"}}`, 200, `"ok":true`)
	check("GET", "/users/u1/connectors/obsidian", "", 200, `"vault":"fixture"`)
	check("GET", "/users/u1/secrets/obsidian", "", 200, `"vault":"private-fixture"`)
	check("DELETE", "/users/u1/connectors/obsidian", "", 204, "")
	check("GET", "/users/u1/connectors", "", 200, `"status":"disconnected"`)
	check("GET", "/users/u1/secrets/obsidian", "", 404, "")
	check("POST", "/users/u1/connect-flows", `{"flowId":"current","connectorId":"obsidian","kind":"local-pairing","expireAt":12345678}`, 201, `"flowId":"current"`)
	check("GET", "/connect-flows/current", "", 200, `"uid":"u1"`)
	check("PATCH", "/connect-flows/current", `{"consumedAt":333,"outcome":"connected"}`, 200, `"outcome":"connected"`)
	check("GET", "/connect-flows/current", "", 200, `"consumedAt":333`)
	access, err := enc.Encrypt(ctx, "before", "")
	must(err)
	refresh, err := enc.Encrypt(ctx, "refresh", "")
	must(err)
	must(db.Secrets.Put(ctx, "u1", platformstate.UserSecret{Kind: "connector", SecretID: "github", EncryptedAccessToken: &access, EncryptedRefreshToken: &refresh}))
	original, err := db.Secrets.Get(ctx, "u1", "github")
	must(err)
	after, err := enc.Encrypt(ctx, "after", "")
	must(err)
	must(db.Secrets.UpdateConnectorTokens(ctx, "u1", *original, after, refresh, map[string]any{"updatedAt": 100}))
	var conflict *platformstate.FenceMismatchError
	if err := db.Secrets.UpdateConnectorTokens(ctx, "u1", *original, access, refresh, nil); !errors.As(err, &conflict) {
		t.Fatalf("stale refresh update: %v", err)
	}
	must(db.Users.Admit(ctx, "u1", platformstate.AdmitUserInput{Slug: "alice", Persona: map[string]any{"name": "Alice"}, CreatedAt: int64(1000), ProvisioningStartedAt: int64(1000)}))
	t.Run("vm-reports", func(t *testing.T) { exerciseVmReports(t, db) })
	must(db.Users.AddAgents(ctx, "u1", []string{"octogee-alice-coach"}))
	check("GET", "/users/by-agent/octogee-alice-coach", "", 200, `"uid":"u1"`)
	check("PUT", "/users/u1/agent-identity", `{"mattermostUserId":"abcdefghijklmnopqrstuvwxyz","syncMattermost":false}`, 200, `"mattermostUserId":"abcdefghijklmnopqrstuvwxyz"`)
	check("POST", "/workspaces", `{"slug":"alice"}`, 400, "invalid_workspace_input")
	check("POST", "/workspaces", `{"slug":"alice","id":"ws1","ownerUid":"u1","ownerActive":true}`, 201, `"ownerUid":"u1"`)
	check("POST", "/workspaces", `{"slug":"alice","ownerUid":"u2"}`, 409, "workspace_taken")
	check("GET", "/workspaces/alice", "", 200, `"ownerUid":"u1"`)
	check("PATCH", "/workspaces/alice/channels/general", `{"kind":"public"}`, 200, `"channelId":"general"`)
	must(db.Workspaces.ReserveProject(ctx, map[string]any{"workspaceSlug": "alice", "projectSlug": "app", "ownerUid": "u1", "agent": map[string]any{"status": "ready"}}))
	check("PUT", "/workspaces/alice/projects/app/members/u1", `{"role":"owner","joinedAt":500}`, 200, `"uid":"u1"`)
	check("GET", "/projects?ownerUid=u1", "", 200, `"projectSlug":"app"`)
	check("GET", "/workspaces/alice?include=members,projects,agentIdentity", "", 200, `"mattermostUserId":"abcdefghijklmnopqrstuvwxyz"`)
	t.Run("project enrollment during a move", func(t *testing.T) {
		exerciseProjectEnrollment(t, db)
	})
	t.Run("project-lifecycle", func(t *testing.T) { exerciseProjectLifecycle(t, db) })
	must(s.PutScheduleTicket(ctx, platformstate.GatewayTicket{TicketID: "schedule-1", UID: "u1", GatewayID: "gw1", Grant: map[string]any{"jobId": "daily"}, ExpiresAt: 9999}))
	ticket, err := s.GetGatewayTicket(ctx, "schedule-1")
	must(err)
	if ticket == nil || ticket.Grant["jobId"] != "daily" {
		t.Fatal("schedule ticket missing")
	}
	must(s.CreateControlTicket(ctx, platformstate.ControlTicket{TicketHash: "dummy", UID: "u1", GatewayID: "gw1", Grant: map[string]any{}, CreatedAt: 1, ExpiresAt: 9999}))
	results := make(chan error, 2)
	for i := 0; i < 2; i++ {
		go func() { results <- s.MarkControlTicketRedeemed(ctx, "dummy", 1000) }()
	}
	var redeemed, refused int
	for i := 0; i < 2; i++ {
		err := <-results
		var conflict *platformstate.FenceMismatchError
		switch {
		case err == nil:
			redeemed++
		case errors.As(err, &conflict):
			refused++
		default:
			t.Fatal(err)
		}
	}
	if redeemed != 1 || refused != 1 {
		t.Fatalf("redemptions %d refused %d", redeemed, refused)
	}
	session := `{"sessionHash":"session","gatewayId":"gw1","uid":"u1","grant":{},"expiresAt":9999,"attachmentId":"attachment"}`
	check("POST", "/control-sessions", `{"sessionHash":"session"}`, 400, "invalid_control_session")
	for range 2 {
		check("POST", "/control-sessions", session, 201, `"attachmentId":"attachment"`)
	}
	current, err := db.Access.GetControlSession(ctx, "session")
	must(err)
	if current == nil || current.CreatedAt == nil || current.ExpiresAt != 9999 {
		t.Fatal("control session timestamps missing")
	}
	for range 2 {
		check("DELETE", "/control-sessions/by-attachment/attachment", "", 204, "")
	}
	current, err = db.Access.GetControlSession(ctx, "session")
	must(err)
	if current != nil {
		t.Fatal("attachment session survived revocation")
	}
	assignForActivity(t, db)
	t.Run("activity-ledger", func(t *testing.T) { exerciseActivityLedger(t, db) })
	t.Run("activity-access", func(t *testing.T) { exerciseActivityAccess(t, db) })
	t.Run("workspace-sessions", func(t *testing.T) { exerciseWorkspaceSessions(t, db) })
	t.Run("agent-anchors", func(t *testing.T) { exerciseAgentAnchors(t, db) })
	t.Run("termination-after-return", func(t *testing.T) {
		ctx := t.Context()
		const uid = "u-lease"
		if rec := productCall(h, "PUT", "/users/"+uid+"/account", `{"name":"Lease","email":"lease@example.test"}`); rec.Code != 201 {
			t.Fatal(rec.Body)
		}
		if err := db.Users.Admit(ctx, uid, platformstate.AdmitUserInput{Slug: "leaseowner", Persona: map[string]any{"name": "Lease"}, CreatedAt: 1000, ProvisioningStartedAt: 1000}); err != nil {
			t.Fatal(err)
		}
		for id, class := range map[string]string{"shared-a": "shared", "vm-a": "isolated"} {
			root := map[string]any{"gatewayId": id, "gatewayClass": class, "createdAt": 1000, "createdBy": "op", "updatedAt": 1000, "updatedBy": "op", "latestRelease": 1, "desiredRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "imageProfile": "standard"}
			if class == "isolated" {
				root["ownerUid"], root["builderSlug"] = uid, "leaseowner"
				root["allocation"] = map[string]any{"leaseId": "lease", "generation": 19, "claimedByUid": uid}
			}
			if err := db.Gateways.CreateRoot(ctx, root); err != nil {
				t.Fatal(err)
			}
		}
		err := db.Transaction(ctx, platformstate.TransactionOptions{Label: "lease-intent-fixture"}, func(tx *platformstate.Store) error {
			if err := tx.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{UID: uid, Slug: "leaseowner", GatewayID: "shared-a", State: "serving", Source: "onboarding", Epoch: 1, CreatedAt: 1000, UpdatedAt: 1000}); err != nil {
				return err
			}
			return tx.Users.SetGatewayMirror(ctx, uid, map[string]any{"gatewayId": "shared-a", "gatewayAssignedAt": 1000}, nil)
		})
		if err != nil {
			t.Fatal(err)
		}
		checkTerminationAfterReturn(t, h)
	})
	t.Run("self-deletion", func(t *testing.T) { exerciseSelfDeletion(t, db) })

}

func exerciseVmReports(t *testing.T, db *platformstate.Store) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(db.Gateways.CreateRoot(ctx, map[string]any{"gatewayId": "gw1", "createdAt": 1000, "createdBy": "op", "updatedAt": 1000, "updatedBy": "op", "latestRelease": 1, "desiredRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "isolated", "imageProfile": "standard", "ownerUid": "u1", "builderSlug": "alice"}))
	empty := map[string]any{}
	must(db.FleetRegistry.Create(ctx, map[string]any{"gatewayId": "gw1", "release": 1, "lifecycle": "serving", "createdAt": 1000, "runtime": "gce-vm", "vm": map[string]any{"instanceId": "123"}, "helm": empty, "heartbeat": empty, "lastError": empty}))
	must(db.Gateways.PutVMRuntime(ctx, "gw1", map[string]any{"gatewayId": "gw1", "version": "v1"}))
	h := fleetbroker.NewHandler(fleetbroker.FleetDeps{Store: &fleetbroker.PlatformStateFleetStore{Store: db}, VmHome: guestCheckpointStore{}})
	b := middleware.BoundTenant{Kind: "gateway", GatewayID: "gw1", OwnerUID: "u1", PodName: "octogee-gateway-gw1-vm-123", PodUID: "123"}
	call := func(path, body, cursor string, code int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest("POST", path, strings.NewReader(body)).WithContext(middleware.WithBoundTenant(ctx, b))
		r.Header.Set("Content-Type", "application/json")
		if cursor != "" {
			r.Header.Set("X-Octogee-Checkpoint-Cursor", cursor)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != code {
			t.Fatalf("%s returned %d %s", path, w.Code, w.Body)
		}
		return w
	}
	sha := strings.Repeat("a", 40)
	call("/openclaw-boot/healthy", `{"revisionId":"gw1","releaseKey":"r1","openclawBuild":"`+sha+`"}`, "", http.StatusNoContent)
	r := call("/vm-runtime", `{"images":{"containers":[{"name":"gateway","running":true,"imageReference":"repo:latest","digests":[]},{"name":"gateway-edge","running":false,"imageReference":"","digests":[]}]}}`, "", 200)
	cursor := r.Header().Get("X-Octogee-Checkpoint-Cursor")
	rt, err := db.FleetRegistry.Get(ctx, "gw1")
	must(err)
	if rt.OpenClawHealthyBuild != sha || rt.VMImages["instanceId"] != "123" || cursor == "" {
		t.Fatalf("build, images or cursor missing")
	}
	must(db.FleetRegistry.Patch(ctx, "gw1", map[string]any{"vmHome": map[string]any{"checkpointRequestedAt": 400}}, nil))
	changed := call("/vm-runtime", "{}", cursor, 200)
	if changed.Body.Len() != 0 || changed.Header().Get("X-Octogee-Checkpoint-Cursor") != cursor || ctx.Err() != nil {
		t.Fatal("checkpoint watch did not receive the update")
	}
	call("/computer-home/commit", `{"slug":"alice","name":"20261213T120000Z.tar.gz","size":12,"sha256":"`+strings.Repeat("a", 64)+`","coverage":"builder-home-v2","writerProtocol":2,"requestedAt":400}`, "", 200)
	rt, err = db.FleetRegistry.Get(ctx, "gw1")
	must(err)
	user, err := db.Users.Get(ctx, "u1")
	must(err)
	if fmt.Sprint(rt.VMHome["checkpointRequestedAt"]) != "400" || fmt.Sprint(rt.VMHome["checkpointAcknowledgedAt"]) != "400" || fmt.Sprint(user.Home.HomeCheckpoint["writerProtocol"]) != "2" || user.Home.HomeCheckpoint["generation"] != "1001" || user.Home.HomeCheckpoint["instanceId"] != "123" {
		t.Fatalf("missing checkpoint %v %v", rt.VMHome, user.Home.HomeCheckpoint)
	}
}

func exerciseProjectLifecycle(t *testing.T, db *platformstate.Store) {
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	_, err := db.Pool().Exec(ctx, "UPDATE "+db.Schema()+".workspaces SET channel_host_team_id='team1' WHERE slug='alice'")
	must(err)
	_, err = db.Pool().Exec(ctx, "INSERT INTO "+db.Schema()+".project_membership_teams(team_id,chat_user_id,manage_team) VALUES('team1','user1',false)")
	must(err)
	_, err = db.Pool().Exec(ctx, "INSERT INTO "+db.Schema()+".project_membership_grants(workspace_slug,project_slug,uid,id,chat_user_id,team_id,channel_id,repo,repo_id,git_username,manage_chat,manage_git) VALUES('alice','app','u2','grant','user1','team1','channel1','app','8','ws-bob',true,true)")
	must(err)
	pid, bot := "app", "bot1"
	scope := platformstate.WorkspaceChannelScope{WorkspaceSlug: "alice", ProjectSlug: &pid}
	must(db.Workspaces.PutChannel(ctx, scope, map[string]any{"channelId": "general", "kind": "general", "mattermostChannelId": "channel1"}))
	must(db.Secrets.Put(ctx, "u1", platformstate.UserSecret{SecretID: platformstate.ProjectAgentSecretPrefix + pid, PersonalToken: "fixture", MattermostUserID: &bot}))
	archived, removed, revoked, chatRevoked, gitRevoked := false, false, false, false, false
	name := "alice-proj-app-general"
	transport := rtFunc(func(r *http.Request) (*http.Response, error) {
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v4/channels/channel1":
			deleted := 0
			if archived {
				deleted = 1
			}
			return projectResponse(200, fmt.Sprintf(`{"name":%q,"team_id":"team1","id":"channel1","type":"P","delete_at":%d}`, name, deleted)), nil
		case "GET /api/v1/repos/alice/app":
			if removed {
				return projectResponse(404, ""), nil
			}
			return projectResponse(200, `{"name":"app","id":8,"owner":{"login":"alice"},"full_name":"alice/app"}`), nil
		case "GET /api/v1/repos/alice/app/collaborators/ws-bob":
			return projectResponse(204, ""), nil
		case "GET /api/v1/repos/alice/app/collaborators/ws-bob/permission":
			return projectResponse(200, `{"permission":"write"}`), nil
		case "DELETE /api/v1/repos/alice/app/collaborators/ws-bob":
			gitRevoked = true
		case "DELETE /api/v4/channels/channel1/members/user1":
			chatRevoked = true
		case "GET /api/v4/users/bot1/tokens":
			return projectResponse(200, `[{"id":"fixture"}]`), nil
		case "POST /api/v4/users/tokens/revoke":
			revoked = true
		case "DELETE /api/v4/users/bot1", "PATCH /api/v1/repos/alice/app":
		case "DELETE /api/v4/channels/channel1":
			archived = true
		case "POST /api/v4/channels/channel1/restore":
			archived = false
		case "PUT /api/v4/channels/channel1/patch":
			name = "retired"
		case "DELETE /api/v1/repos/alice/app":
			removed = true
		default:
			t.Errorf("unexpected lifecycle %s %s", r.Method, r.URL)
			return projectResponse(502, ""), nil
		}
		return projectResponse(200, "{}"), nil
	})
	_, d := projectFixture(t, transport)
	d.ChatHost = hosts.NewMattermostChatHost(hosts.ChatHostConfig{BaseURL: "https://chat.test", AdminToken: "fixture", HTTPClient: &http.Client{Transport: transport}})
	d.Store = &FullPlatformStateAdapter{Store: db}
	h := NewPlatformStateAPIHandler(d)
	check := func(method, path string, status int) {
		t.Helper()
		r := productCall(h, method, "/workspaces/alice/projects/app"+path, "")
		if r.Code != status {
			t.Fatalf("%s %s returned %d %s", method, path, r.Code, r.Body)
		}
	}
	agent := "octogee-alice-proj-app-coach"
	must(db.Users.AddAgents(ctx, "u1", []string{agent}))
	broker := brokers.NewByokBrokerHandler(brokers.ByokBrokerDeps{Store: &brokers.PlatformStateByokStore{Store: db}, TokenStore: &brokers.PlatformStateTokenStore{Store: db}})
	modelToken := func(want int, when string) {
		t.Helper()
		req := httptest.NewRequest("POST", "/agent-model-token", strings.NewReader(`{"agentId":"`+agent+`"}`))
		req = req.WithContext(middleware.WithBoundTenant(req.Context(), middleware.BoundTenant{Kind: "gateway", GatewayID: "gw1", OwnerUID: "u1", PodName: "octogee-gateway-gw1-vm-123", PodUID: "123"}))
		rec := httptest.NewRecorder()
		broker.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("project agent model token %s: got %d %s, want %d", when, rec.Code, rec.Body, want)
		}
	}
	modelToken(200, "before archive")
	for _, action := range []string{"/archive", "/restore"} {
		check("POST", action, 200)
		if action == "/archive" {
			must(db.Users.RemoveAgents(ctx, "u1", []string{agent}))
			modelToken(403, "while archived and dropped by a Shared rebuild")
			fence := map[string]any{"operationId": "move", "state": "preparing"}
			must(db.Users.SetFence(ctx, "u1", "migration", fence, "absent"))
			check("POST", "/restore", 409)
			if !archived {
				t.Fatal("blocked restore touched the channel")
			}
			must(db.Users.SetFence(ctx, "u1", "migration", platformstate.Clear, fence))
		} else {
			modelToken(200, "after restore")
		}
		channel, err := db.Workspaces.GetChannel(ctx, scope, "general")
		must(err)
		if channel == nil || (channel.ArchivedAt != nil) != archived || archived != (action == "/archive") {
			t.Errorf("archive state mismatch: %v", channel)
		}
	}
	must(db.Workspaces.PutProject(ctx, map[string]any{"workspaceSlug": "alice", "projectSlug": "tide", "ownerUid": "u1", "ownerActive": true, "giteaRepoName": "tide", "visibility": "private", "provisioningState": "active"}))
	_, err = db.Pool().Exec(ctx, "INSERT INTO "+db.Schema()+".project_membership_grants(workspace_slug,project_slug,uid,id,chat_user_id,team_id,channel_id,repo,repo_id,git_username,manage_chat,manage_git) VALUES('alice','tide','u2','sibling-grant','user1','team1','channel2','tide','9','ws-bob',true,true)")
	must(err)
	check("DELETE", "", 204)
	check("DELETE", "", 404)
	var siblingGrants int
	must(db.Pool().QueryRow(ctx, "SELECT count(*) FROM "+db.Schema()+".project_membership_grants WHERE workspace_slug='alice' AND project_slug='tide'").Scan(&siblingGrants))
	if siblingGrants != 1 {
		t.Fatalf("deleting a project drained a sibling project's grant: %d left", siblingGrants)
	}
	channels, err := db.Workspaces.ListChannels(ctx, scope)
	must(err)
	members, err := db.Workspaces.ListProjectMembers(ctx, "alice", pid, "")
	must(err)
	if !revoked || !removed || !archived || !chatRevoked || !gitRevoked || len(channels) != 0 || len(members) != 0 {
		t.Fatalf("cleanup incomplete: bot %t repo %t channel %t chat %t git %t", revoked, removed, archived, chatRevoked, gitRevoked)
	}
}

type observedDeletions struct {
	*FullPlatformStateAdapter
	t *testing.T
}

func (s observedDeletions) ScheduleDeletion(ctx context.Context, uid string, product map[string]any, now int64) (deletionResult, error) {
	out, err := s.FullPlatformStateAdapter.ScheduleDeletion(ctx, uid, product, now)
	if err != nil {
		s.t.Log(err)
	}
	return out, err
}

func assignForActivity(t *testing.T, db *platformstate.Store) {
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(db.Transaction(ctx, platformstate.TransactionOptions{Label: "self-deletion-fixture"}, func(tx *platformstate.Store) error {
		if err := tx.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{UID: "u1", Slug: "alice", GatewayID: "gw1", State: "serving", Source: "onboarding", Epoch: 1, CreatedAt: 1000, UpdatedAt: 1000}); err != nil {
			return err
		}
		return tx.Users.SetGatewayMirror(ctx, "u1", map[string]any{"gatewayId": "gw1", "gatewayAssignedAt": 1000}, nil)
	}))
}

func exerciseSelfDeletion(t *testing.T, db *platformstate.Store) {
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ctx := t.Context()
	var revoked atomic.Int32
	h := NewPlatformStateAPIHandler(PlatformStateAPIDeps{Store: observedDeletions{&FullPlatformStateAdapter{Store: db}, t}, Now: func() time.Time { return time.UnixMilli(2000) }, RevokeConnectorGrants: func(ctx context.Context, uid string) error {
		if uid != "u1" {
			t.Error(uid)
		}
		revoked.Add(1)
		return nil
	}})
	move := map[string]any{"id": "move-u1", "kind": "migrate-user", "status": "running", "createdBy": "fixture", "createdAt": 1000, "startedAt": 1000, "inputUid": "u1", "gatewayId": "gw2", "input": map[string]any{"uid": "u1", "fromGatewayId": "gw1", "toGatewayId": "gw2"}, "steps": []any{}}
	must(db.Journal.CreateOperation(ctx, move))
	if r := productCall(h, "POST", "/users/u1/self-deletion", `{}`); r.Code != 409 || !strings.Contains(r.Body.String(), "workspace_busy") {
		t.Fatalf("deletion admitted during a running move: %d %s", r.Code, r.Body.String())
	}
	running, err := db.Journal.GetOperation(ctx, "move-u1")
	must(err)
	must(db.Journal.PatchOperation(ctx, running.ID, map[string]any{"status": "succeeded", "completedAt": 1500}, &platformstate.OperationFence{Revision: running.Revision}))
	queued := map[string]any{"id": "queued-u1", "kind": "migrate-user", "status": "pending", "createdBy": "fixture", "createdAt": 1600, "inputUid": "u1", "gatewayId": "gw2", "input": map[string]any{"uid": "u1", "fromGatewayId": "gw1", "toGatewayId": "gw2"}, "steps": []any{}}
	must(db.Journal.CreateOperation(ctx, queued))
	results := make(chan *httptest.ResponseRecorder, 2)
	for range 2 {
		go func() {
			results <- productCall(h, "POST", "/users/u1/self-deletion", `{"uid":"other","eraseAfter":1,"eraseNow":true,"productContext":{"test":true}}`)
		}()
	}
	wins := 0
	for range 2 {
		r := <-results
		switch r.Code {
		case 409:
			continue
		case 200:
			if !strings.Contains(r.Body.String(), `"status":"scheduled"`) {
				t.Error(r.Body.String())
			}
			wins++
		default:
			t.Fatalf("%d %s", r.Code, r.Body.String())
		}
	}
	if wins != 1 || revoked.Load() != 1 {
		t.Fatal(wins, revoked.Load())
	}
	u, err := db.Users.Get(ctx, "u1")
	must(err)
	if u.AccountLifecycle == nil || u.AccountLifecycle.Status != "deletion_scheduled" || u.Gateway != nil {
		t.Fatal("lifecycle not suspended or assignment retained")
	}
	assignment, err := db.Gateways.GetAssignment(ctx, "gw1", "u1")
	must(err)
	if assignment != nil {
		t.Fatal("still assigned")
	}
	job, err := db.Jobs.GetDeletion(ctx, u.AccountLifecycle.DeletionID)
	must(err)
	if job == nil || job.ProductContext["test"] != true || job.EraseAfter != 2000+retentionMs || job.Status != "suspension_pending" || job.CurrentGatewayID == nil || *job.CurrentGatewayID != "gw1" {
		t.Fatalf("bad job %+v", job)
	}
	if move, err := db.Journal.GetOperation(ctx, "queued-u1"); err != nil || move.Status != "failed" || move.CancelledByDeletionID == nil || *move.CancelledByDeletionID != job.DeletionID {
		t.Fatalf("deletion left the queued move: %v", err)
	}
	audit, err := db.Journal.GetAuditByIdempotencyKey(ctx, "self-deletion:"+job.DeletionID)
	must(err)
	if audit["action_claim_id"] != job.DeletionID || audit["action_started_at"] != job.RequestedAt ||
		audit["action_recovery_count"] != int32(0) || audit["expire_at"] != job.RequestedAt+int64(30*24*time.Hour/time.Millisecond) {
		t.Fatal("incomplete self deletion audit")
	}
	ops, err := db.Journal.ListOperationsForUID(ctx, "u1", "", []string{"pending"})
	must(err)
	if len(ops) != 2 {
		t.Fatal("missing operations", ops)
	}
	for _, op := range ops {
		if op.Input["deletionId"] != job.DeletionID || op.Kind == "erase-user" && (op.NextAttemptAt == nil || *op.NextAttemptAt != job.EraseAfter) {
			t.Fatal(op)
		}
	}
}

type guestCheckpointStore struct{ fleetbroker.VmHomeStore }

func (guestCheckpointStore) Commit(_ context.Context, _, _ string, cp fleetbroker.VmHomeCheckpoint) (fleetbroker.VmHomeCheckpoint, error) {
	cp.Generation = "1001"
	return cp, nil
}

func exerciseAgentAnchors(t *testing.T, db *platformstate.Store) {
	if err := db.FleetRegistry.Patch(t.Context(), "gw1", map[string]any{"vm": map[string]any{"status": "RUNNING", "instanceId": "123"}}, nil); err != nil {
		t.Fatal(err)
	}
	h := fleetbroker.NewHandler(fleetbroker.FleetDeps{Store: &fleetbroker.PlatformStateFleetStore{Store: db}})
	b := middleware.BoundTenant{Kind: "gateway", GatewayID: "gw1", OwnerUID: "u1", PodName: "octogee-gateway-gw1-vm-123", PodUID: "123"}
	call := func(path, payload string, status int) string {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/agent-anchors/"+path, strings.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req.WithContext(middleware.WithBoundTenant(req.Context(), b)))
		if w.Code != status {
			t.Fatalf("anchor %s %d %s", path, w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	const base = `{"revisionId":"gw1","slug":"alice"`
	const report = base + `,"anchors":[{"agentId":"octogee-alice-coach","schema":"store_a","storeId":"11111111-aaaa-bbbb-cccc-dddddddddddd"}],"state":{"schema":"state_a","storeId":"22222222-aaaa-bbbb-cccc-dddddddddddd"},"auxiliary":[{"family":"logbook","schema":"log_a","storeId":"33333333-aaaa-bbbb-cccc-dddddddddddd"}],"configuredAgentIds":["octogee-alice-coach"]}`
	call("report", report, 204)
	call("report", report, 204)
	call("report", strings.Replace(report, "store_a", "store_b", 1), 409)
	raw := call("read", base+"}", 200)
	for _, fragment := range []string{"store_a", "state_a", "log_a", "logbook"} {
		if !strings.Contains(raw, fragment) {
			t.Fatal(raw)
		}
	}
	rows, err := db.AgentStores.List(t.Context(), "u1")
	if err != nil || len(rows) != 3 {
		t.Fatalf("missing records %d %v", len(rows), err)
	}
	for _, row := range rows {
		if row.AssignmentEpoch == nil || *row.AssignmentEpoch != 1 || row.GatewayID == nil || *row.GatewayID != "gw1" || row.Generation != nil {
			t.Fatal(row)
		}
	}
}

func exerciseProjectEnrollment(t *testing.T, db *platformstate.Store) {
	ctx := t.Context()
	adapter := &FullPlatformStateAdapter{Store: db}
	deps := PlatformStateAPIDeps{Store: adapter}
	const agentID = "octogee-alice-proj-app-coach"
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	before, err := db.Workspaces.GetProject(ctx, "alice", "app")
	must(err)
	fence := map[string]any{"operationId": "move", "state": "preparing", "startedAt": int64(123)}
	// Begin with an unfenced snapshot, then commit a move from another
	// connection before enrollment. The losing transaction must retry.
	attempts := 0
	err = db.Transaction(ctx, platformstate.TransactionOptions{Label: "test.project.enrollment"}, func(tx *platformstate.Store) error {
		attempts++
		if _, err := tx.Users.Get(ctx, "u1"); err != nil {
			return err
		}
		if attempts == 1 {
			if err := db.Users.SetFence(ctx, "u1", "migration", fence, "absent"); err != nil {
				return err
			}
		}
		return tx.Users.EnrollAgents(ctx, "u1", []string{agentID})
	})
	if !errors.Is(err, errOwnerMoving) || attempts < 2 {
		t.Fatalf("concurrent move: attempts=%d err=%v", attempts, err)
	}
	assertUnchanged := func() {
		t.Helper()
		after, err := db.Workspaces.GetProject(ctx, "alice", "app")
		must(err)
		owner, err := db.Users.Get(ctx, "u1")
		must(err)
		if before.Revision != after.Revision || owner.Fences.Migration["operationId"] != "move" || slices.Contains(owner.Agents.AgentIDs, agentID) {
			t.Fatal("a moving owner changed project or roster")
		}
	}
	for _, tc := range []struct {
		name string
		run  func() error
	}{
		{"gateway enrollment", func() error {
			return (&fleetbroker.PlatformStateFleetStore{Store: db}).AddAgents(ctx, "u1", []string{"octogee-alice-coach", agentID})
		}},
		{"provision", func() error { return deps.ProvisionProjectAgent(ctx, "u1", "alice", "app") }},
		{"unarchive", func() error { return adapter.ArchiveProject(ctx, before, nil, map[string]any{"archived": false}) }},
	} {
		if err := tc.run(); !errors.Is(err, errOwnerMoving) {
			t.Fatalf("%s: expected retryable owner conflict, got %v", tc.name, err)
		}
		assertUnchanged()
	}
	resp := productCall(NewPlatformStateAPIHandler(deps), "POST", "/workspaces/alice/projects/app/agent/sync", `{"provision":true}`)
	if resp.Code != http.StatusConflict || !strings.Contains(resp.Body.String(), "owner_moving") {
		t.Fatalf("agent sync: %d %s", resp.Code, resp.Body)
	}
	assertUnchanged()
	// The workspace coach may contain the same discriminator as project IDs.
	const slug = "foo-proj-bar"
	must(db.Users.Create(ctx, platformstate.NewUserRecord{UID: "other-owner", CreatedAt: 1}))
	must(db.Users.Admit(ctx, "other-owner", platformstate.AdmitUserInput{Slug: slug, Persona: map[string]any{"name": "Foo"}, CreatedAt: 2, ProvisioningStartedAt: 2}))
	must(db.Users.SetFence(ctx, "other-owner", "migration", fence, "absent"))
	broker := &fleetbroker.PlatformStateFleetStore{Store: db}
	root := "octogee-" + slug + "-coach"
	if err := broker.AddAgents(ctx, "other-owner", []string{root}); err != nil {
		t.Errorf("workspace coach was blocked: %v", err)
	}
	if err := broker.AddAgents(ctx, "other-owner", []string{"octogee-" + slug + "-proj-app-coach"}); !errors.Is(err, errOwnerMoving) {
		t.Fatalf("project agent was accepted: %v", err)
	}
	must(db.Users.SetFence(ctx, "other-owner", "migration", platformstate.Clear, fence))

	// A move that starts after project creation must not hide Retry setup.
	must(db.Workspaces.ReserveProject(ctx, map[string]any{"workspaceSlug": "alice", "projectSlug": "late", "ownerUid": "u1", "agent": map[string]any{"status": "provisioning", "requestedName": "Nova"}}))
	if err := deps.ProvisionProjectAgent(ctx, "u1", "alice", "late"); !errors.Is(err, errOwnerMoving) {
		t.Fatal(err)
	}
	late, err := db.Workspaces.GetProject(ctx, "alice", "late")
	must(err)
	if late.Agent["status"] != "error" || late.Agent["requestedName"] != "Nova" || late.Agent["lastError"] == nil {
		t.Fatalf("late reservation cannot retry from settings: %v", late.Agent)
	}
	must(db.Users.SetFence(ctx, "u1", "migration", platformstate.Clear, fence))
	must(adapter.BeginProjectAgent(ctx, late, map[string]any{"agent": map[string]any{"status": "provisioning", "lastError": nil}}))
	retried, err := db.Workspaces.GetProject(ctx, "alice", "late")
	must(err)
	if retried.Agent["status"] != "provisioning" || retried.Agent["lastError"] != nil {
		t.Fatalf("late retry failed: %v", retried.Agent)
	}
	must(db.Users.RemoveAgents(ctx, "u1", []string{"octogee-alice-proj-late-coach"}))
	must(db.Workspaces.DeleteProject(ctx, "alice", "late"))
	stale := *before
	stale.Revision = "1"
	patch := map[string]any{"agent": map[string]any{"status": "provisioning"}}
	var conflict *platformstate.FenceMismatchError
	if err := adapter.BeginProjectAgent(ctx, &stale, patch); !errors.As(err, &conflict) {
		t.Fatalf("expected stale project refusal: %v", err)
	}
	owner, err := db.Users.Get(ctx, "u1")
	must(err)
	if slices.Contains(owner.Agents.AgentIDs, agentID) {
		t.Fatal("stale project leaked an agent into the roster")
	}
	for range 2 {
		p, err := db.Workspaces.GetProject(ctx, "alice", "app")
		must(err)
		must(adapter.BeginProjectAgent(ctx, p, patch))
	}
	owner, err = db.Users.Get(ctx, "u1")
	must(err)
	if !slices.Contains(owner.Agents.AgentIDs, agentID) {
		t.Fatal("enrollment did not resume after rollback")
	}
	must(db.Users.RemoveAgents(ctx, "u1", []string{agentID}))
}

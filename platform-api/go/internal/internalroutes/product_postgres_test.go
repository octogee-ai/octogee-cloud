package internalroutes

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/secretstore"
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
	t.Run("vm-reports", func(t *testing.T) { exerciseVmReports(t, db) })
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
	must(s.AddAgents(ctx, "u1", []string{"octogee-alice-coach"}))
	check("GET", "/users/by-agent/octogee-alice-coach", "", 200, `"uid":"u1"`)
	check("PUT", "/users/u1/agent-identity", `{"mattermostUserId":"abcdefghijklmnopqrstuvwxyz","syncMattermost":false}`, 200, `"mattermostUserId":"abcdefghijklmnopqrstuvwxyz"`)
	must(s.PutWorkspace(ctx, map[string]any{"slug": "alice", "id": "ws1", "ownerUid": "u1", "ownerActive": true}))
	must(db.Workspaces.ReserveProject(ctx, map[string]any{"workspaceSlug": "alice", "projectSlug": "app", "ownerUid": "u1", "agent": map[string]any{"status": "ready"}}))
	check("PUT", "/workspaces/alice/projects/app/members/u1", `{"role":"owner","joinedAt":500}`, 200, `"uid":"u1"`)
	check("GET", "/projects?ownerUid=u1", "", 200, `"projectSlug":"app"`)
	check("GET", "/workspaces/alice?include=members,projects,agentIdentity", "", 200, `"mattermostUserId":"abcdefghijklmnopqrstuvwxyz"`)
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
	attachment := "attachment"
	must(s.PutControlSession(ctx, platformstate.ControlSession{SessionHash: "session", GatewayID: "gw1", UID: "u1", Grant: map[string]any{}, ExpiresAt: 9999, AttachmentID: &attachment}))
	check("DELETE", "/control-sessions/by-attachment/attachment", "", 200, `"deleted":1`)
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
	h := fleetbroker.NewHandler(fleetbroker.FleetDeps{Store: &fleetbroker.PlatformStateFleetStore{Store: db}})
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
}

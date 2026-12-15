package adminapi

import (
	"context"
	"fmt"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func postgresAdminFixture(t *testing.T) *platformstate.Store {
	t.Helper()
	dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("requires disposable PostgreSQL")
	}
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	settings, err := platformstate.SettingsFromEnv(map[string]string{"OCTOGEE_TEST_POSTGRES_DSN": dsn})
	check(err)
	pool, err := platformstate.NewPool(ctx, settings, "fleet-admin-contract")
	check(err)
	t.Cleanup(pool.Close)
	schema := fmt.Sprintf("admin_contract_%d", time.Now().UnixNano())
	_, err = platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema, DeploymentTargetID: "admin-fixture"})
	check(err)
	t.Cleanup(func() { _, err := pool.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE"); check(err) })
	db := platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema})
	check(db.Users.Admit(ctx, "u1", platformstate.AdmitUserInput{Slug: "alice", CreatedAt: int64(1000), ProvisioningStartedAt: int64(1000)}))
	check(db.UserAccounts.Create(ctx, platformstate.UserAccountRecord{UID: "u1", Name: "alice", Email: "alice@example.test", CreatedAt: 1000}))
	check(db.Users.Patch(ctx, "u1", map[string]any{"role": "admin"}, nil))
	return db
}

func TestPostgresPlatformAdminContract(t *testing.T) {
	ctx := t.Context()
	db := postgresAdminFixture(t)
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	t.Run("history", func(t *testing.T) { testOperationHistory(t, db) })
	t.Run("scheduler-retirement", func(t *testing.T) { testSchedulerRetirement(t, db) })
	t.Run("held-return", func(t *testing.T) { testHeldReturn(t, db) })
	prepares := 0
	srv := NewServer(ServerDeps{
		Store: db, GatewayServiceAccount: "test-sa", PlatformArtifact: map[string]any{"imageTag": "v1"},
		Identity: IdentityProviderFunc{Fn: func(ctx context.Context, token string) (VerifiedIdentity, error) {
			return VerifiedIdentity{OwnerID: token, Operator: token == "operator", OperatorOnly: token != "u1"}, nil
		}},
		ProvisionGatewayAuthSecret: func(_ context.Context, gw, sa string) error {
			if gw != "shared-contract" || sa != "test-sa" {
				return fmt.Errorf("unexpected gateway binding")
			}
			prepares++
			return nil
		},
	})
	defer srv.Shutdown(ctx)
	request := func(token, method, path, body string, want int, fragment string) {
		t.Helper()
		req := httptest.NewRequest(method, "/api/admin"+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != want || !strings.Contains(rec.Body.String(), fragment) {
			t.Fatalf("%s %s: status %d body %s", method, path, rec.Code, rec.Body.String())
		}
	}
	for _, path := range []string{"/fleet/state", "/placement-automation", "/users", "/gateways", "/sizing-profiles"} {
		request("", "GET", path, "", 401, "")
		request("member", "GET", path, "", 403, "")
	}
	for _, token := range []string{"operator", "u1"} {
		request(token, "GET", "/placement-automation", "", 200, `"owner"`)
		request(token, "GET", "/fleet/state", "", 200, `"gateways"`)
		request(token, "GET", "/gateway-releases/bad", "", 400, "")
		request(token, "POST", "/placement-automation/owner", "{}", 400, "")
		request(token, "POST", "/shared-gateways", "{}", 400, "")
	}
	request("operator", "GET", "/users?search=ali", "", 200, `"uid":"u1"`)

	for _, id := range []string{"gw-test-1", "shared-bad-id", "shared-" + strings.Repeat("a", 26)} {
		request("operator", "POST", "/gateways", fmt.Sprintf(`{"gatewayId":"%s"}`, id), 400, "")
	}
	create := `{"gatewayId":"shared-contract"}`
	request("operator", "POST", "/gateways?dryRun=true", create, 200, `"dryRun":true`)
	root, err := db.Gateways.GetRoot(ctx, "shared-contract")
	check(err)
	if root != nil || prepares != 0 {
		t.Fatal("dry run changed state")
	}
	request("operator", "POST", "/gateways", create, 202, `"operationId"`)
	root, err = db.Gateways.GetRoot(ctx, "shared-contract")
	check(err)
	if root == nil || root.GatewayClass != "shared" || prepares != 1 {
		t.Fatal("missing gateway")
	}
	request("operator", "POST", "/gateways", create, 409, "already exists")
	for _, body := range []string{`{"gatewayId":"isolated-contract","gatewayClass":"isolated"}`, `{"gatewayId":"isolated-contract","gatewayClass":"isolated","imageProfile":"isolated"}`} {
		request("operator", "POST", "/gateways", body, 400, "created by activation")
	}
	if root, err := db.Gateways.GetRoot(ctx, "isolated-contract"); err != nil || root != nil || prepares != 1 {
		t.Fatalf("refused isolated create left state: root %v err %v", root, err)
	}
	for _, field := range []string{`"ownerUid":"u1"`, `"builderSlug":"alice"`, `"userSlug":"alice"`, `"profile":"standard"`} {
		request("operator", "POST", "/gateways", `{"gatewayId":"shared-owned",`+field+`}`, 400, "not accepted")
	}
	if root, err := db.Gateways.GetRoot(ctx, "shared-owned"); err != nil || root != nil || prepares != 1 {
		t.Fatalf("refused owner fields left state: root %v err %v", root, err)
	}
	if prepares != 1 {
		t.Fatal("duplicate touched gateway credentials")
	}
	request("operator", "PUT", "/sizing-profiles/builder-1", `{"isolation":"isolated","sizingTier":"standard","computer":{"runtime":"cluster","homeSizeGiB":4},"fallbackStorageGb":null}`, 200, "")
	request("operator", "GET", "/sizing-profiles/builder-1", "", 200, `"sizingTier":"standard"`)
	t.Run("isolated-repairs", func(t *testing.T) { testIsolatedRepairs(t, db) })
	t.Run("stranded-source", func(t *testing.T) { testStrandedSource(t, db) })
	t.Run("recovered-reset", func(t *testing.T) { testRecoveredReset(t, db) })
	t.Run("user-sign-in", func(t *testing.T) { testUserSignIn(t, db) })
}

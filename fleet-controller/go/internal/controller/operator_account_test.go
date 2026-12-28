package controller

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/k8sauth"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/leader"
)

func TestPostgresOperatorAdmission(t *testing.T) {
	t.Parallel()
	dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("OCTOGEE_TEST_POSTGRES_DSN not set")
	}
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	settings, err := platformstate.SettingsFromEnv(map[string]string{"OCTOGEE_TEST_POSTGRES_DSN": dsn})
	check(err)
	pool, err := platformstate.NewPool(ctx, settings, "go-operator-admission-test")
	check(err)
	defer pool.Close()
	schema := fmt.Sprintf("operator_%d", time.Now().UnixNano())
	_, err = platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema, DeploymentTargetID: "operator-fixture"})
	check(err)
	defer func() { _, err := pool.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE"); check(err) }()
	db := platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema})
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	check(err)
	der, err := x509.MarshalPKIXPublicKey(pub)
	check(err)
	private, err := x509.MarshalPKCS8PrivateKey(priv)
	check(err)
	audience := "fixture"
	token, err := k8sauth.SignOperatorToken(k8sauth.SignOperatorTokenOptions{
		PrivateKeyPEM: string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: private})), Subject: "fixture", Audience: &audience,
	})
	check(err)
	// Exercise the production dependency graph and the signed user add request.
	env := map[string]string{"NAMESPACE": "octogee-ns", "POD_NAME": "fleet", "PLATFORM_STATE_SCHEMA": schema,
		"FLEET_OPERATOR_PUBLIC_KEY":     string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})),
		"FLEET_OPERATOR_TOKEN_AUDIENCE": audience,
	}
	start := func(t *testing.T) func(string, string, string, int) map[string]any {
		app, cancel := context.WithCancel(ctx)
		// Keep background reconciliation idle while exercising the Admin API.
		env["LEADER_ELECTION_ENABLED"] = "true"
		lease := &leader.Lease{Spec: leader.LeaseSpec{HolderIdentity: "other", LeaseDurationSeconds: 60, RenewTime: time.Now().UTC().Format(time.RFC3339Nano)}}
		rt, err := Start(app, Options{Env: env, Store: db, K8sClient: kube.NewClient("octogee-ns", &mockKubeTransport{lease: lease}), DisableListening: true, Log: func(string) {}})
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		t.Cleanup(func() { cancel(); rt.Wait() })
		return func(method, path, body string, want int) map[string]any {
			t.Helper()
			req := httptest.NewRequest(method, "/api/admin"+path, strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			rt.Server().Handler().ServeHTTP(rec, req)
			if rec.Code != want {
				t.Fatalf("%s %s: got %d want %d: %s", method, path, rec.Code, want, rec.Body.String())
			}
			var out map[string]any
			if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
				t.Fatal(err)
			}
			return out
		}
	}
	t.Run("kind", func(t *testing.T) {
		req := start(t)
		body := `{"name":"lin","email":" Lin@Example.com "}`
		req("POST", "/users?dryRun=true", body, 200)
		if ws, err := db.Workspaces.Get(ctx, "lin"); err != nil || ws != nil {
			t.Fatal("dry run reserved a workspace", err)
		}
		res := req("POST", "/users", body, 201)
		uid, _ := res["userId"].(string)
		id, _ := res["operationId"].(string)
		if len(uid) != 28 || id == "" || len(res) != 2 {
			t.Fatal("missing operator receipt")
		}
		audit, err := db.Journal.GetAudit(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if audit["status"] != "completed" || audit["what"] != "add user" {
			t.Fatal("missing completed audit", audit)
		}
		u, err := db.Users.Get(ctx, uid)
		if err != nil {
			t.Fatal(err)
		}
		acc, err := db.UserAccounts.Get(ctx, uid)
		if err != nil {
			t.Fatal(err)
		}
		ws, err := db.Workspaces.Get(ctx, "lin")
		if err != nil {
			t.Fatal(err)
		}
		if u == nil || !u.Admitted || u.Slug == nil || *u.Slug != "lin" || u.AgentStoreShardID != nil || u.Provisioning.Status != "in_progress" ||
			acc == nil || acc.Name != "lin" || acc.Email != "lin@example.com" ||
			ws == nil || ws.OwnerUID != uid || ws.OwnerActive == nil || !*ws.OwnerActive || value(ws.GiteaOrgName) != "lin" || value(ws.GiteaRepoName) != "workspace" {
			t.Fatal("partial operator admission", u, ws, acc)
		}
		placement := func() map[string]any {
			t.Helper()
			listed := req("GET", "/placement", "", 200)
			users, ok := listed["users"].([]any)
			if !ok || len(users) != 1 {
				t.Fatal("operator cannot resolve admitted user", listed)
			}
			user, _ := users[0].(map[string]any)
			if user["name"] != "lin" || user["id"] != uid {
				t.Fatal("wrong operator identity", user)
			}
			return user
		}
		placement()
		if err := db.Gateways.CreateRoot(ctx, map[string]any{"gatewayId": "shared-a", "createdAt": 100, "createdBy": "fixture", "updatedAt": 100, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard"}); err != nil {
			t.Fatal(err)
		}
		req("POST", "/users/"+uid+"/assign", `{"gatewayId":"shared-a"}`, 202)
		if placement()["assignedGatewayId"] != "shared-a" {
			t.Fatal("missing operator assignment")
		}
		req("POST", "/users?dryRun=true", body, 409)
		req("POST", "/users", body, 409)
		req("POST", "/users", `{"name":"linn","email":"lin@example.com"}`, 409)
		req("POST", "/users", `{"name":"admin","email":"admin@example.com"}`, 400)
		if ws, err := db.Workspaces.Get(ctx, "linn"); err != nil || ws != nil {
			t.Fatal("duplicate email leaked reservation", err)
		}
		if u, err := db.Users.FindBySlug(ctx, "linn"); err != nil || u != nil {
			t.Fatal("duplicate email leaked admission", err)
		}
		journal, err := json.Marshal(req("GET", "/operations?limit=100", "", 200))
		if err != nil {
			t.Fatal(err)
		}
		if text := strings.ToLower(string(journal)); !strings.Contains(text, `"add-user"`) || strings.Contains(text, "lin@example.com") {
			t.Fatalf("the journal must record the addition without the email address: %s", journal)
		}
	})

	t.Run("configured cells", func(t *testing.T) {
		env["AGENT_STORE_CELL_DSNS"] = `{"agent_store_02":"postgres://fixture/two","agent_store_03":"postgres://fixture/three"}`
		env["AGENT_STORE_ACTIVE_CELLS"] = "agent_store_03,agent_store_02,agent_store_03"
		env["AGENT_STORE_MAX_USERS_PER_CELL"] = "1"
		req := start(t)
		res := req("POST", "/users", `{"name":"bea","email":"bea@example.com"}`, 201)
		u, err := db.Users.Get(ctx, res["userId"].(string))
		if err != nil || u == nil || value(u.AgentStoreShardID) != "agent_store_02" {
			t.Fatal("cell selection did not use stable ordering", err)
		}
		// Concurrent claims for the last slot cannot both commit.
		cells, err := operatorCells(env)
		if err != nil {
			t.Fatal(err)
		}
		backend := operatorAccounts{store: db, cells: cells, now: time.Now}
		done := make(chan error, 2)
		for _, name := range []string{"charlie", "dana"} {
			go func() { done <- backend.create(ctx, name, name, name+"@example.org") }()
		}
		succeeded := 0
		for range 2 {
			err := <-done
			if err == nil {
				succeeded++
				continue
			}
			var refusal *adminapi.HTTPRefusalError
			if !errors.As(err, &refusal) || refusal.Body["error"] != "agent_store_capacity_exhausted" {
				t.Fatal(err)
			}
		}
		if succeeded != 1 {
			t.Fatal("last slot admitted", succeeded)
		}
		failure := req("POST", "/users", `{"name":"max","email":"max@example.com"}`, 503)
		if failure["error"] != "agent_store_capacity_exhausted" {
			t.Fatal(failure)
		}
		if ws, err := db.Workspaces.Get(ctx, "max"); err != nil || ws != nil {
			t.Fatal("exhausted cell leaked workspace", err)
		}
	})

	t.Run("signup", func(t *testing.T) {
		env["AGENT_STORE_CELL_DSNS"] = `{"agent_store_04":"postgres://fixture/four"}`
		env["AGENT_STORE_ACTIVE_CELLS"] = "agent_store_04"
		env["AGENT_STORE_MAX_USERS_PER_CELL"] = "1"
		req := start(t)
		// Product reserves the workspace and writes a user stub before the
		// signup worker requests admission through the Fleet API.
		reserve := func(name, uid string) {
			check(db.Workspaces.ReserveWorkspace(ctx, map[string]any{"slug": name, "id": name, "ownerUid": uid, "ownerActive": true, "mattermostTeamId": ""}))
		}
		const path = "/users/signup/account"
		const body = `{"slug":"signup","admit":true,"email":"signup@example.org","displayName":"Signup","persona":{"timeZone":"UTC"}}`
		reserve("missing", "missing")
		req("PUT", "/users/missing/account", `{"slug":"missing","admit":true}`, 400)
		if u, err := db.Users.Get(ctx, "missing"); err != nil || u != nil {
			t.Fatal("admitted user without an account for provisioning", err)
		}
		check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: "signup", CreatedAt: int64(10)}))
		check(db.UserAccounts.Create(ctx, platformstate.UserAccountRecord{UID: "signup", Name: "signup", Email: "signup@example.org", CreatedAt: 10}))
		reserve("signup", "signup")
		for _, input := range []string{body, `{"slug":"signup","admit":true}`} {
			result := req("PUT", path, input, 200)
			if result["uid"] != "signup" || result["slug"] != "signup" || result["admitted"] != true {
				t.Fatal("invalid signup receipt")
			}
			u, err := db.Users.Get(ctx, "signup")
			check(err)
			if !u.Admitted || value(u.AgentStoreShardID) != "agent_store_04" || u.Provisioning.Status != "in_progress" || u.Persona["timeZone"] != "UTC" {
				t.Error("admission failed to persist configured cell, status and persona")
			}
		}
		req("PUT", "/users/signup/desired-placement", `{"desiredMode":"shared","sizingProfile":null,"generation":1}`, 202)
		req("PUT", path, `{"slug":"unreserved","admit":true}`, 409)
		reserve("other", "owner")
		req("PUT", "/users/outsider/account", `{"slug":"other","admit":true,"email":"other@example.org"}`, 409)
		reserve("full", "full")
		refusal := req("PUT", "/users/full/account", `{"slug":"full","admit":true,"email":"full@example.org"}`, 503)
		if refusal["error"] != "agent_store_capacity_exhausted" {
			t.Fatal(refusal)
		}
		for _, uid := range []string{"full", "outsider"} {
			if u, err := db.Users.Get(ctx, uid); err != nil || u != nil {
				t.Fatal("refused admission wrote user", uid, err)
			}
		}
	})
}

func TestOperatorCellConfiguration(t *testing.T) {
	for _, env := range []map[string]string{
		{"AGENT_STORE_ACTIVE_CELLS": "agent_store_02"},
		{"AGENT_STORE_MAX_USERS_PER_CELL": "0"},
		{"AGENT_STORE_CELL_DSNS": `{"wrong":"postgres://fixture/db"}`},
		{"AGENT_STORE_ACTIVE_CELLS": "["},
	} {
		if _, err := operatorCells(env); err == nil {
			t.Fatal("invalid cell configuration accepted")
		}
	}
	for _, active := range []string{"[]", `["agent_store_01"]`} {
		cells, err := operatorCells(map[string]string{"AGENT_STORE_ACTIVE_CELLS": active})
		if err != nil || cells.limit != 1750 || (len(cells.active) == 0) != (active == "[]") {
			t.Fatal("wrong cell defaults", cells, err)
		}
	}
}

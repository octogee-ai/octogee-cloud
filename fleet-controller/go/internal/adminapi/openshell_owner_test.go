package adminapi

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/k8sauth"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
)

func TestBuilderOwnerOpenShellReview(t *testing.T) {
	tokenPath := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenPath, []byte("reviewer"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name      string
		username  string
		audiences []any
		want      bool
	}{
		{"product service account", "system:serviceaccount:octogee:octogee-product-api", []any{DefaultBuilderOwnerOpenShellAudience}, true},
		{"other namespace", "system:serviceaccount:other:octogee-product-api", []any{DefaultBuilderOwnerOpenShellAudience}, false},
		{"other audience", "system:serviceaccount:octogee:octogee-product-api", []any{"octogee-api"}, false},
		{"other service account", "system:serviceaccount:octogee:gateway", []any{DefaultBuilderOwnerOpenShellAudience}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reviewer := k8sauth.NewKubernetesTokenReviewer(k8sauth.KubernetesTokenReviewerOptions{
				Audience:          DefaultBuilderOwnerOpenShellAudience,
				ReviewerTokenPath: tokenPath,
				Transport: func(context.Context, k8sauth.TokenReviewHTTPRequest) (k8sauth.TokenReviewHTTPResponse, error) {
					return k8sauth.TokenReviewHTTPResponse{Status: 201, Body: map[string]any{"status": map[string]any{
						"authenticated": true, "audiences": tc.audiences, "user": map[string]any{"username": tc.username},
					}}}, nil
				},
			})
			got, err := NewBuilderOwnerOpenShellReview("octogee", DefaultBuilderOwnerOpenShellAudience, reviewer)(context.Background(), "projected")
			if err != nil || got != tc.want {
				t.Fatalf("got (%v, %v), want (%v, nil)", got, err, tc.want)
			}
		})
	}
	if _, err := NewBuilderOwnerOpenShellReview("octogee", DefaultBuilderOwnerOpenShellAudience, nil)(context.Background(), "projected"); err == nil {
		t.Fatal("expected missing reviewer to fail closed")
	}
}

func TestOwnerOpenShellAuthAndValidation(t *testing.T) {
	now := time.UnixMilli(1700000000000)
	srv := NewServer(ServerDeps{
		ReviewBuilderOwnerOpenShell: func(_ context.Context, token string) (bool, error) {
			return token == "valid-sa", nil
		},
		Identity: IdentityProviderFunc{Fn: func(_ context.Context, token string) (VerifiedIdentity, error) {
			switch token {
			case "owner-jwt":
				return VerifiedIdentity{OwnerID: "u-alice", Email: "alice@example.test"}, nil
			case "admin-jwt":
				return VerifiedIdentity{OwnerID: "u-admin", Operator: true}, nil
			case "operator-only-jwt":
				return VerifiedIdentity{OwnerID: "u-op", OperatorOnly: true}, nil
			default:
				return VerifiedIdentity{}, http.ErrAbortHandler
			}
		}},
		Now: func() time.Time { return now },
	})

	req := httptest.NewRequest(http.MethodGet, "/internal/builder-owner-openshell/status", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without headers, got %d", rec.Code)
	}

	req = httptest.NewRequest(http.MethodGet, "/internal/builder-owner-openshell/status", nil)
	req.Header.Set("X-Octogee-Owner-OpenShell-Service", "bad-sa")
	req.Header.Set("Authorization", "Bearer owner-jwt")
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for bad SA token, got %d", rec.Code)
	}

	for _, tok := range []string{"admin-jwt", "operator-only-jwt"} {
		req = httptest.NewRequest(http.MethodGet, "/internal/builder-owner-openshell/status", nil)
		req.Header.Set("X-Octogee-Owner-OpenShell-Service", "valid-sa")
		req.Header.Set("Authorization", "Bearer "+tok)
		rec = httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for operator token %s, got %d", tok, rec.Code)
		}
	}

	req = httptest.NewRequest(http.MethodGet, "/internal/builder-owner-openshell/status", nil)
	req.Header.Set("X-Octogee-Owner-OpenShell-Service", "valid-sa")
	req.Header.Set("Authorization", "Bearer owner-jwt")
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 with nil store after passing owner auth, got %d %s", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodPost, "/internal/builder-owner-openshell/agent-auto-apply", strings.NewReader(`{}`))
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on agent-auto-apply without SA token, got %d", rec.Code)
	}

	req = httptest.NewRequest(http.MethodPost, "/internal/builder-owner-openshell/agent-auto-apply", strings.NewReader(`{}`))
	req.Header.Set("X-Octogee-Owner-OpenShell-Service", "valid-sa")
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 on agent-auto-apply with nil store after SA auth (no Bearer required), got %d", rec.Code)
	}

	for _, p := range []string{"/config", "/rules", "/agent-auto-apply"} {
		loops := loopsForWritePath(p)
		if len(loops) == 0 || loops[0] != "convergence-reconcile" {
			t.Fatalf("expected convergence-reconcile wakeup for %s, got %#v", p, loops)
		}
	}
}

func TestOwnerOpenShellRoutesPostgres(t *testing.T) {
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
	pool, err := platformstate.NewPool(ctx, settings, "openshell-owner-test")
	check(err)
	t.Cleanup(pool.Close)
	schema := fmt.Sprintf("openshell_owner_%d", time.Now().UnixNano())
	_, err = platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema, DeploymentTargetID: "openshell-fixture"})
	check(err)
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE") })
	db := platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema})

	check(db.Users.Admit(ctx, "u-shared", platformstate.AdmitUserInput{Slug: "shareduser", CreatedAt: 1000, ProvisioningStartedAt: 1000}))
	check(db.Gateways.CreateRoot(ctx, map[string]any{
		"gatewayId": "gw-shared", "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture",
		"configSchemaVersion": 1, "latestRelease": 1, "desiredRelease": 1, "desiredStatus": "running",
		"gatewayClass": "shared", "imageProfile": "shared",
	}))
	check(db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{
		GatewayID: "gw-shared", UID: "u-shared", Slug: "shareduser", Source: "fixture", State: "serving", Epoch: 1, CreatedAt: 1, UpdatedAt: 1,
	}))

	check(db.Users.Admit(ctx, "u-alice", platformstate.AdmitUserInput{Slug: "alice", CreatedAt: 1000, ProvisioningStartedAt: 1000}))
	check(db.Gateways.CreateRoot(ctx, map[string]any{
		"gatewayId": "gw-alice", "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture",
		"configSchemaVersion": 1, "latestRelease": 1, "desiredRelease": 1, "desiredStatus": "running",
		"gatewayClass": "isolated", "imageProfile": "isolated", "ownerUid": "u-alice", "builderSlug": "alice",
	}))
	check(db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{
		GatewayID: "gw-alice", UID: "u-alice", Slug: "alice", Source: "fixture", State: "serving", Epoch: 1, CreatedAt: 1, UpdatedAt: 1,
	}))
	check(db.FleetRegistry.Create(ctx, map[string]any{
		"gatewayId": "gw-alice", "runtime": "gce-vm", "lifecycle": "serving", "release": 1, "createdAt": 1,
		"helm": map[string]any{}, "lastError": map[string]any{}, "heartbeat": map[string]any{"status": "ready"},
		"vmSpec": map[string]any{"desktop": "omarchy"},
	}))

	now := time.UnixMilli(1700000000000)
	var woke []string
	defaultImg := "registry/octogee-openshell:v1@sha256:" + strings.Repeat("a", 64)
	srv := NewServer(ServerDeps{
		Store:                 db,
		OpenShellDefaultImage: defaultImg,
		ReviewBuilderOwnerOpenShell: func(_ context.Context, token string) (bool, error) {
			return token == "valid-sa", nil
		},
		Identity: IdentityProviderFunc{Fn: func(_ context.Context, token string) (VerifiedIdentity, error) {
			return VerifiedIdentity{OwnerID: token}, nil
		}},
		Now:      func() time.Time { return now },
		WakeLoop: func(name string) { woke = append(woke, name) },
	})

	call := func(method, path, bearer, body string, headers map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("X-Octogee-Owner-OpenShell-Service", "valid-sa")
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}

	// Shared gateway returns supported: false.
	rec := call(http.MethodGet, "/internal/builder-owner-openshell/status", "u-shared", "", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"supported":false`) {
		t.Fatalf("expected shared status supported:false, got %d %s", rec.Code, rec.Body.String())
	}

	// Enable isolated gateway.
	rec = call(http.MethodPut, "/internal/builder-owner-openshell/config", "u-alice", `{"enabled":true}`, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"enabled":true`) {
		t.Fatalf("expected enable 200, got %d %s", rec.Code, rec.Body.String())
	}

	// Hard ceiling violation returns 400 approvalBypassDenied.
	rec = call(http.MethodPost, "/internal/builder-owner-openshell/rules", "u-alice",
		`{"approvalId":"bad-1","scope":"session","rule":{"host":"169.254.169.254","port":80,"methods":["GET"],"path":"/**","binaries":["/usr/bin/curl"]}}`, nil)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "approvalBypassDenied") {
		t.Fatalf("expected 400 approvalBypassDenied, got %d %s", rec.Code, rec.Body.String())
	}

	// agent-auto-apply refuses when approvalMode is restricted.
	rec = call(http.MethodPost, "/internal/builder-owner-openshell/agent-auto-apply", "",
		`{"uid":"u-alice","gatewayId":"gw-alice","ruleId":"auto-1","rule":{"host":"api.github.com","port":443,"methods":["GET"],"path":"/**","binaries":["/usr/bin/curl"]}}`, nil)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "manual-approval-required") {
		t.Fatalf("expected 409 manual-approval-required, got %d %s", rec.Code, rec.Body.String())
	}

	// Non-owner rejected on agent-auto-apply.
	rec = call(http.MethodPost, "/internal/builder-owner-openshell/agent-auto-apply", "",
		`{"uid":"u-bob","gatewayId":"gw-alice","ruleId":"auto-1","rule":{"host":"api.github.com","port":443,"methods":["GET"],"path":"/**","binaries":["/usr/bin/curl"]}}`, nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for non-owner agent-auto-apply, got %d %s", rec.Code, rec.Body.String())
	}

	// Idempotent session rule apply + always-allow promotion.
	ruleBody := `{"approvalId":"aprv-1","scope":"session","ttlSeconds":3600,"rule":{"host":"api.example.com","port":443,"methods":["GET"],"path":"/**","binaries":["/usr/bin/curl"]}}`
	rec1 := call(http.MethodPost, "/internal/builder-owner-openshell/rules", "u-alice", ruleBody, map[string]string{"Idempotency-Key": "aprv-1"})
	rec2 := call(http.MethodPost, "/internal/builder-owner-openshell/rules", "u-alice", ruleBody, map[string]string{"Idempotency-Key": "aprv-1"})
	if rec1.Code != http.StatusOK || rec2.Code != http.StatusOK {
		t.Fatalf("expected 200 idempotent rule apply, got %d / %d", rec1.Code, rec2.Code)
	}
	rt, err := db.FleetRegistry.Get(ctx, "gw-alice")
	check(err)
	stored, err := decodeStoredOpenShell(rt.VMSpec)
	check(err)
	if len(stored.ApprovedRules) != 1 {
		t.Fatalf("expected 1 deduplicated rule, got %#v", stored.ApprovedRules)
	}

	rec = call(http.MethodPost, "/internal/builder-owner-openshell/rules", "u-alice",
		`{"approvalId":"aprv-yolo","scope":"always-allow","rule":{"host":"registry.npmjs.org","port":443,"methods":["GET"],"path":"/**","binaries":["/usr/local/bin/node"]}}`, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"approvalMode":"always-allow"`) {
		t.Fatalf("expected always-allow mode promotion, got %d %s", rec.Code, rec.Body.String())
	}

	// Now agent-auto-apply succeeds.
	rec = call(http.MethodPost, "/internal/builder-owner-openshell/agent-auto-apply", "",
		`{"uid":"u-alice","gatewayId":"gw-alice","ruleId":"auto-1","rule":{"host":"api.github.com","port":443,"methods":["GET"],"path":"/**","binaries":["/usr/bin/curl"]}}`, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"autoApproved":true`) {
		t.Fatalf("expected 200 autoApproved:true, got %d %s", rec.Code, rec.Body.String())
	}

	// Opt-out writes {"enabled": false}.
	rec = call(http.MethodPut, "/internal/builder-owner-openshell/config", "u-alice", `{"enabled":false}`, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"enabled":false`) {
		t.Fatalf("expected opt-out 200, got %d %s", rec.Code, rec.Body.String())
	}
	rt, err = db.FleetRegistry.Get(ctx, "gw-alice")
	check(err)
	stored, err = decodeStoredOpenShell(rt.VMSpec)
	check(err)
	if stored == nil || stored.Enabled == nil || *stored.Enabled {
		t.Fatalf("expected stored enabled:false, got %#v", stored)
	}
	if len(woke) == 0 {
		t.Fatal("expected convergence-reconcile wakeups on OpenShell writes")
	}
	_ = helm.OpenShellBackend
}

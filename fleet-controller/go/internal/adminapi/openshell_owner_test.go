package adminapi

import (
	"context"
	"errors"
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

func TestOwnerOpenShellErrorMappingAndRuleUpsert(t *testing.T) {
	var logged []string
	deps := &ServerDeps{Log: func(msg string) { logged = append(logged, msg) }}

	// Fence mismatch maps to 409 conflict without leaking internal details.
	fenceRec := httptest.NewRecorder()
	fenceErr := fmt.Errorf("patch failed: %w", &platformstate.FenceMismatchError{
		Record:   platformstate.RecordKey{Aggregate: "fleet-registry", Key: "gw-1"},
		Fence:    "revision",
		Expected: "1",
		Actual:   "2",
	})
	writeOpenShellTxError(fenceRec, deps, "owner.openshell.config", fenceErr)
	if fenceRec.Code != http.StatusConflict || !strings.Contains(fenceRec.Body.String(), `"conflict"`) {
		t.Fatalf("expected 409 conflict for FenceMismatchError, got %d %s", fenceRec.Code, fenceRec.Body.String())
	}

	// Internal store error returns generic 500 and logs raw error server-side.
	internalRec := httptest.NewRecorder()
	writeOpenShellTxError(internalRec, deps, "owner.openshell.rules", errors.New("pq: secret_db_detail leaked"))
	if internalRec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 for internal error, got %d %s", internalRec.Code, internalRec.Body.String())
	}
	if strings.Contains(internalRec.Body.String(), "secret_db_detail") {
		t.Fatalf("500 response leaked internal error details: %s", internalRec.Body.String())
	}
	if len(logged) != 1 || !strings.Contains(logged[0], "secret_db_detail") {
		t.Fatalf("expected server log to record underlying error, got %#v", logged)
	}

	baseRule := helm.OpenShellApprovedRule{
		ID:           "aprv-1",
		Scope:        "gateway",
		Host:         "api.example.com",
		Port:         443,
		Protocol:     "rest",
		Methods:      []string{"GET", "POST"},
		Path:         "/v1/**",
		Binaries:     []string{"/usr/bin/curl"},
		ApprovedAtMs: 1000,
	}

	// Idempotent retry (same ID, same spec ignoring method order) keeps existing rule.
	retrySame := baseRule
	retrySame.Methods = []string{"POST", "GET"}
	retrySame.ApprovedAtMs = 2000
	rules, applied, conflict := upsertApprovedRule([]helm.OpenShellApprovedRule{baseRule}, retrySame)
	if conflict || len(rules) != 1 || applied.ApprovedAtMs != 1000 {
		t.Fatalf("expected idempotent retry to preserve original rule, got rules=%#v applied=%#v conflict=%v", rules, applied, conflict)
	}

	// Same ID with different host or path returns conflict.
	for _, mut := range []func(*helm.OpenShellApprovedRule){
		func(r *helm.OpenShellApprovedRule) { r.Host = "other.example.com" },
		func(r *helm.OpenShellApprovedRule) { r.Path = "/v2/**" },
	} {
		diff := baseRule
		mut(&diff)
		if _, _, conflict := upsertApprovedRule([]helm.OpenShellApprovedRule{baseRule}, diff); !conflict {
			t.Fatalf("expected idempotency conflict for %#v", diff)
		}
	}

	// Auto-apply deduplicates identical spec under a different ruleId and rejects conflicting same ID.
	dupOtherID := baseRule
	dupOtherID.ID = "auto-other"
	autoRules, duplicate, conflict := upsertAutoApplyRule([]helm.OpenShellApprovedRule{baseRule}, dupOtherID)
	if conflict || !duplicate || len(autoRules) != 1 {
		t.Fatalf("expected auto-apply to skip duplicate spec, got rules=%#v dup=%v conflict=%v", autoRules, duplicate, conflict)
	}
	diffSameID := baseRule
	diffSameID.Host = "other.example.com"
	if _, _, conflict := upsertAutoApplyRule([]helm.OpenShellApprovedRule{baseRule}, diffSameID); !conflict {
		t.Fatal("expected auto-apply conflict for same ruleId with different spec")
	}

	// Owner PUT /config must reject owner-supplied sandboxImage.
	if _, err := decodeOpenShellConfigPutRequest(map[string]any{
		"enabled":      true,
		"sandboxImage": "evil.example/sandbox@sha256:" + strings.Repeat("f", 64),
	}); err == nil {
		t.Fatal("expected sandboxImage to be rejected by strict PUT /config decoder")
	}
	defaultImg := "registry.example/default@sha256:" + strings.Repeat("a", 64)
	existingImg := "registry.example/existing@sha256:" + strings.Repeat("b", 64)
	if got := openShellDefaultImage(&ServerDeps{OpenShellDefaultImage: defaultImg}, nil); got != defaultImg {
		t.Fatalf("expected platform default image %q, got %q", defaultImg, got)
	}
	if got := openShellDefaultImage(&ServerDeps{OpenShellDefaultImage: defaultImg}, &helm.OpenShellConfig{Image: existingImg}); got != existingImg {
		t.Fatalf("expected existing gateway image %q, got %q", existingImg, got)
	}

	// Disable-then-decode round trip preserves operator settings and active approved rules.
	enabledTrue := true
	fullCfg := &helm.OpenShellConfig{
		Enabled:        &enabledTrue,
		ApprovalMode:   helm.OpenShellApprovalModeAlwaysAllow,
		Backend:        helm.OpenShellBackend,
		Image:          existingImg,
		GPU:            true,
		TimeoutSeconds: 420,
		Policy: &helm.OpenShellPolicyConfig{
			LandlockMode: helm.OpenShellHardRequirementLandlock,
			NetworkPolicies: []helm.OpenShellNetworkPolicy{
				{Key: "baseline_npm", Host: "registry.npmjs.org", Port: 443, Protocol: "rest", Binaries: []string{"/usr/local/bin/node"}},
				{Key: helm.SanitizeOpenShellRuleKey("aprv-1"), Host: "api.example.com", Port: 443, Protocol: "rest", Binaries: []string{"/usr/bin/curl"}},
			},
		},
		ApprovedRules: []helm.OpenShellApprovedRule{
			baseRule,
			{
				ID:          "expired-session",
				Scope:       "session",
				Host:        "expired.example.com",
				Port:        443,
				Methods:     []string{"GET"},
				Path:        "/**",
				Binaries:    []string{"/usr/bin/curl"},
				ExpiresAtMs: 500,
			},
		},
	}
	disabled := disableOpenShellConfig(fullCfg, 1000)
	encoded, err := encodeOpenShellToMap(&disabled)
	if err != nil {
		t.Fatalf("encodeOpenShellToMap: %v", err)
	}
	decoded, err := decodeStoredOpenShell(map[string]any{"openshell": encoded})
	if err != nil {
		t.Fatalf("decodeStoredOpenShell: %v", err)
	}
	if decoded == nil || decoded.Enabled == nil || *decoded.Enabled {
		t.Fatalf("expected disabled flag preserved, got %#v", decoded)
	}
	if !decoded.GPU || decoded.TimeoutSeconds != 420 || decoded.Image != existingImg || decoded.ApprovalMode != helm.OpenShellApprovalModeRestricted {
		t.Fatalf("expected operator settings preserved and approvalMode reset to restricted on disable, got %#v", decoded)
	}
	if decoded.Policy == nil || len(decoded.Policy.NetworkPolicies) != 1 || decoded.Policy.NetworkPolicies[0].Key != "baseline_npm" {
		t.Fatalf("expected baseline policy preserved with approved_* stripped, got %#v", decoded.Policy)
	}
	if len(decoded.ApprovedRules) != 1 || decoded.ApprovedRules[0].ID != "aprv-1" {
		t.Fatalf("expected active approved gateway rule preserved (and expired pruned), got %#v", decoded.ApprovedRules)
	}
	// Re-normalizing on re-enable cleanly re-merges approved rules into policy.
	decoded.Enabled = ptrBool(true)
	renorm, err := helm.NormalizeOpenShellConfigAt(decoded, 1000)
	if err != nil {
		t.Fatalf("re-enable NormalizeOpenShellConfigAt: %v", err)
	}
	if len(renorm.Policy.NetworkPolicies) != 2 {
		t.Fatalf("expected baseline + approved policy restored on re-enable, got %#v", renorm.Policy.NetworkPolicies)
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
		"gatewayId": "shared-alice", "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture",
		"configSchemaVersion": 1, "latestRelease": 1, "desiredRelease": 1, "desiredStatus": "running",
		"gatewayClass": "shared", "imageProfile": "standard",
	}))
	check(db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{
		GatewayID: "shared-alice", UID: "u-shared", Slug: "shareduser", Source: "onboarding", State: "serving", Epoch: 1, CreatedAt: 1, UpdatedAt: 1,
	}))

	check(db.Users.Admit(ctx, "u-alice", platformstate.AdmitUserInput{Slug: "alice", CreatedAt: 1000, ProvisioningStartedAt: 1000}))
	check(db.Gateways.CreateRoot(ctx, map[string]any{
		"gatewayId": "gw-alice", "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture",
		"configSchemaVersion": 1, "latestRelease": 1, "desiredRelease": 1, "desiredStatus": "running",
		"gatewayClass": "isolated", "imageProfile": "isolated", "ownerUid": "u-alice", "builderSlug": "alice",
	}))
	check(db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{
		GatewayID: "gw-alice", UID: "u-alice", Slug: "alice", Source: "onboarding", State: "serving", Epoch: 1, CreatedAt: 1, UpdatedAt: 1,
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
		ResolveOwnerOpenShell: func(id string, spec map[string]any, ms int64) (*helm.OpenShellConfig, bool) {
			cfg, err := decodeStoredOpenShell(spec)
			if err != nil || id != "gw-alice" {
				return nil, false
			}
			if cfg == nil || cfg.Enabled != nil && !*cfg.Enabled {
				return nil, true
			}
			normalized, err := helm.NormalizeOpenShellConfigAt(cfg, ms)
			return normalized, err == nil
		},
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

	// Updating approvalMode before enabling must fail closed with 409 openshell-disabled.
	rec = call(http.MethodPut, "/internal/builder-owner-openshell/config", "u-alice", `{"approvalMode":"always-allow"}`, nil)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "openshell-disabled") {
		t.Fatalf("expected 409 openshell-disabled on implicit enable, got %d %s", rec.Code, rec.Body.String())
	}
	rec = call(http.MethodGet, "/internal/builder-owner-openshell/status", "u-alice", "", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"enabled":false`) {
		t.Fatalf("expected status enabled:false after rejected implicit enable, got %d %s", rec.Code, rec.Body.String())
	}

	// Owner-supplied sandboxImage must be rejected with 400.
	rec = call(http.MethodPut, "/internal/builder-owner-openshell/config", "u-alice", `{"enabled":true,"sandboxImage":"evil.example/img@sha256:`+strings.Repeat("b", 64)+`"}`, nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 rejecting owner sandboxImage, got %d %s", rec.Code, rec.Body.String())
	}

	// A pinned sandbox image alone does not establish host capability.
	rec = call(http.MethodPut, "/internal/builder-owner-openshell/config", "u-alice", `{"enabled":true}`, nil)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "openshell-unavailable") {
		t.Fatalf("unverified host admitted: %d %s", rec.Code, rec.Body.String())
	}
	report := func(enabled bool) {
		t.Helper()
		current, err := db.FleetRegistry.Get(ctx, "gw-alice")
		check(err)
		bundle := map[string]any{"gatewayId": "gw-alice", "version": "v1", "renderedAt": now.UnixMilli() - 1}
		if enabled {
			cfg, err := decodeStoredOpenShell(current.VMSpec)
			check(err)
			if cfg.Gateway != "openshell" || cfg.GatewayEndpoint != "https://127.0.0.1:17670" {
				t.Fatal("missing local gateway client configuration")
			}
			bundle["openshell"], err = helm.NormalizeOpenShellConfigAt(cfg, now.UnixMilli())
			check(err)
			bundle["version"] = "v2"
		}
		check(db.Gateways.PutVMRuntime(ctx, "gw-alice", bundle))
		check(db.FleetRegistry.Patch(ctx, "gw-alice", map[string]any{
			"vm": map[string]any{"instanceId": "123", "startedAt": now.UnixMilli() - 100, "status": "RUNNING"},
			"vmImages": map[string]any{"observedAt": now.UnixMilli(), "instanceId": "123", "openShell": map[string]any{
				"bundleVersion": bundle["version"], "ready": true, "available": true, "enabled": enabled}},
		}, &platformstate.FleetRegistryFence{Revision: current.Revision}))
	}
	report(false)
	// Enable isolated gateway.
	rec = call(http.MethodPut, "/internal/builder-owner-openshell/config", "u-alice", `{"enabled":true}`, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"requestedEnabled":true`) || !strings.Contains(rec.Body.String(), `"enabled":false`) {
		t.Fatalf("expected enable pending, got %d %s", rec.Code, rec.Body.String())
	}

	report(true)
	rec = call(http.MethodGet, "/internal/builder-owner-openshell/status", "u-alice", "", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"enabled":true`) {
		t.Fatalf("missing confirmed enable: %s", rec.Body.String())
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
	report(true)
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

	// Reusing approvalId with different host/path returns 409 idempotency_conflict.
	conflictRule := `{"approvalId":"aprv-1","scope":"session","ttlSeconds":3600,"rule":{"host":"other.example.com","port":443,"methods":["GET"],"path":"/**","binaries":["/usr/bin/curl"]}}`
	rec = call(http.MethodPost, "/internal/builder-owner-openshell/rules", "u-alice", conflictRule, map[string]string{"Idempotency-Key": "aprv-1"})
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "idempotency_conflict") {
		t.Fatalf("expected 409 idempotency_conflict, got %d %s", rec.Code, rec.Body.String())
	}

	rec = call(http.MethodPost, "/internal/builder-owner-openshell/rules", "u-alice",
		`{"approvalId":"aprv-yolo","scope":"always-allow","rule":{"host":"registry.npmjs.org","port":443,"methods":["GET"],"path":"/**","binaries":["/usr/local/bin/node"]}}`, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"approvalMode":"always-allow"`) {
		t.Fatalf("expected always-allow mode promotion, got %d %s", rec.Code, rec.Body.String())
	}

	report(true)
	// Now agent-auto-apply succeeds.
	rec = call(http.MethodPost, "/internal/builder-owner-openshell/agent-auto-apply", "",
		`{"uid":"u-alice","gatewayId":"gw-alice","ruleId":"auto-1","rule":{"host":"api.github.com","port":443,"methods":["GET"],"path":"/**","binaries":["/usr/bin/curl"]}}`, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"autoApproved":true`) {
		t.Fatalf("expected 200 autoApproved:true, got %d %s", rec.Code, rec.Body.String())
	}

	report(true)
	// Identical rule spec under a new ruleId deduplicates cleanly.
	rt, err = db.FleetRegistry.Get(ctx, "gw-alice")
	check(err)
	beforeAutoDup, err := decodeStoredOpenShell(rt.VMSpec)
	check(err)
	rec = call(http.MethodPost, "/internal/builder-owner-openshell/agent-auto-apply", "",
		`{"uid":"u-alice","gatewayId":"gw-alice","ruleId":"auto-2","rule":{"host":"api.github.com","port":443,"methods":["GET"],"path":"/**","binaries":["/usr/bin/curl"]}}`, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"autoApproved":true`) {
		t.Fatalf("expected 200 autoApproved:true for duplicate spec, got %d %s", rec.Code, rec.Body.String())
	}
	rt, err = db.FleetRegistry.Get(ctx, "gw-alice")
	check(err)
	afterAutoDup, err := decodeStoredOpenShell(rt.VMSpec)
	check(err)
	if len(afterAutoDup.ApprovedRules) != len(beforeAutoDup.ApprovedRules) {
		t.Fatalf("expected duplicate auto-apply rule to be skipped: %d vs %d", len(afterAutoDup.ApprovedRules), len(beforeAutoDup.ApprovedRules))
	}

	now = now.Add(4 * time.Minute)
	rec = call(http.MethodGet, "/internal/builder-owner-openshell/status", "u-alice", "", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"enabled":false`) {
		t.Fatalf("stale enable: %s", rec.Body.String())
	}
	// Opt-out writes {"enabled": false} while preserving operator settings and active rules.
	rt, err = db.FleetRegistry.Get(ctx, "gw-alice")
	check(err)
	beforeDisable, err := decodeStoredOpenShell(rt.VMSpec)
	check(err)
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
	if stored.Image != beforeDisable.Image || len(stored.ApprovedRules) != len(beforeDisable.ApprovedRules) {
		t.Fatalf("expected image and approved rules preserved on disable: before=%#v after=%#v", beforeDisable, stored)
	}
	report(false)
	// Re-enable restores approved rules while resetting approvalMode to restricted unless re-selected.
	rec = call(http.MethodPut, "/internal/builder-owner-openshell/config", "u-alice", `{"enabled":true}`, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"requestedEnabled":true`) || !strings.Contains(rec.Body.String(), `"approvalMode":"restricted"`) {
		t.Fatalf("expected re-enable 200 resetting approvalMode to restricted, got %d %s", rec.Code, rec.Body.String())
	}
	if len(woke) == 0 {
		t.Fatal("expected convergence-reconcile wakeups on OpenShell writes")
	}
	_ = helm.OpenShellBackend
}

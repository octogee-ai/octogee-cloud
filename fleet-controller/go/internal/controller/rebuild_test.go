package controller

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
)

func testRebuild(t *testing.T, d *deploymentReconciler, payload map[string]any, checks []any) {
	ctx, db := t.Context(), d.store
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	const uid = "u-rebuild"
	const slug = "rebuild"
	const id = "gw-rebuild"
	build := payload["openclawSourceSha"].(string)
	target := adminapi.ResolvedGatewayRelease{SourceSHA: strings.Repeat("b", 40), ManifestDigest: "sha256:" + strings.Repeat("c", 64), PayloadHash: helm.CanonicalFingerprint(payload), OpenClawUpstreamRef: "refs/heads/fixture", OpenClawSourceSHA: build, Payload: payload, Artifact: payload}
	at := time.UnixMilli(10000000)
	check(db.Config.PatchOrchestrator(ctx, map[string]any{"sizingProfiles": map[string]any{"test-rebuild": map[string]any{"sizingTier": "s", "isolation": "isolated", "computer": map[string]any{"runtime": "gce-vm", "machineType": "shape", "provisioningModel": "STANDARD", "bootDisk": map[string]any{"sizeGb": 60, "type": "pd-ssd"}}}}}, ""))
	check(db.Gateways.CreateRoot(ctx, map[string]any{"gatewayId": id, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture", "configSchemaVersion": 1, "latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running", "gatewayClass": "isolated", "imageProfile": "isolated", "ownerUid": uid, "builderSlug": slug, "sizingTier": "s", "sizingProfile": "test-rebuild", "allocation": map[string]any{"leaseId": "active", "generation": 2, "claimedByUid": uid}}))
	check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{GatewayID: id, Release: 1, CreatedAt: 1, CreatedBy: "fixture", Payload: payload, PayloadHash: target.PayloadHash}))
	check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: uid, CreatedAt: 1}))
	check(db.Users.Admit(ctx, uid, platformstate.AdmitUserInput{Slug: slug, Persona: map[string]any{"name": "Rebuild"}, CreatedAt: 1, ProvisioningStartedAt: 2}))
	check(db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: id, UID: uid, Slug: slug, Source: "migrate-user", State: "serving", Epoch: 3, CreatedAt: 1, UpdatedAt: 1}))
	check(db.Users.Patch(ctx, uid, map[string]any{"gateway": map[string]any{"gatewayId": id, "gatewayAssignedAt": 1}, "openclaw": map[string]any{"status": "complete"}, "home": map[string]any{"homeDisk": map[string]any{"id": "456"}}}, nil))
	check(db.Users.SetActivationLease(ctx, uid, map[string]any{"leaseId": "active", "generation": 2, "targetGatewayId": id, "status": "active"}, platformstate.ActivationLeaseFence{HasLeaseID: true}))
	check(db.FleetRegistry.Create(ctx, map[string]any{"gatewayId": id, "runtime": "gce-vm", "lifecycle": "serving", "release": 1, "createdAt": 1, "helm": map[string]any{}, "lastError": map[string]any{}, "heartbeat": map[string]any{"status": "ready", "lastHeartbeatAt": at.UnixMilli()}, "vm": map[string]any{"status": "RUNNING", "instanceId": "767654", "startedAt": 100, "instanceName": "original"}, "vmImages": map[string]any{"instanceId": "767654", "containers": checks, "observedAt": at.UnixMilli()}, "openclawHealthyBuild": build}))
	handler := adminapi.NewServer(adminapi.ServerDeps{Store: db, Now: func() time.Time { return at }, InternalServiceKey: "fixture", ReleaseAuthority: fixtureAuthority{target}, ReviewBuilderOwnerProduct: func(context.Context, string) (bool, error) { return true, nil }, Identity: adminapi.IdentityProviderFunc{Fn: func(context.Context, string) (adminapi.VerifiedIdentity, error) {
		return adminapi.VerifiedIdentity{OwnerID: uid}, nil
	}}}).Handler()
	api := func(method, suffix string, body map[string]any, want int) map[string]any {
		t.Helper()
		raw, err := json.Marshal(body)
		check(err)
		req := httptest.NewRequest(method, "/internal/builder-owner-rebuild/"+suffix, strings.NewReader(string(raw)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer fixture")
		req.Header.Set("X-Octogee-Owner-Rebuild-Service", "fixture")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		var result map[string]any
		if rec.Code != want || json.Unmarshal(rec.Body.Bytes(), &result) != nil {
			t.Fatalf("%s expected %d, got %d %s", suffix, want, rec.Code, rec.Body.String())
		}
		return result
	}
	source := api(http.MethodGet, "source", nil, 200)
	running := nestedMap(source, "running")
	if running["payloadHash"] != target.PayloadHash || running["openclawVersion"] != "2026.12.13" || source["sourceGatewayId"] != id || source["sourceAssignmentEpoch"] != float64(3) {
		t.Fatalf("wrong source %+v", source)
	}
	body := map[string]any{"sourceSha": target.SourceSHA, "manifestDigest": target.ManifestDigest, "sourceGatewayId": id, "sourceAssignmentEpoch": 2, "sourcePayloadHash": target.PayloadHash}
	api("POST", "prepare", body, 409)
	body["sourceAssignmentEpoch"] = 3
	body["sourcePayloadHash"] = strings.Repeat("f", 64)
	api("POST", "prepare", body, 409)
	body["sourcePayloadHash"] = target.PayloadHash
	first := api("POST", "prepare", body, 202)
	second := api("POST", "prepare", body, 202)
	candidate := textField(first, "toGatewayId")
	if candidate == "" || candidate == id || second["toGatewayId"] != candidate {
		t.Fatal("candidate changed", first, second)
	}
	rt, err := db.FleetRegistry.Get(ctx, candidate)
	check(err)
	u, err := db.Users.Get(ctx, uid)
	check(err)
	if nestedMap(rt.VMHome, "durableRebuildCandidate")["phase"] != "preparing" || u.Home.HomeDisk["id"] != "456" || u.Gateway.GatewayID != id {
		t.Fatal("source custody changed")
	}
	at = at.Add(31 * time.Minute)
	api(http.MethodGet, "source", nil, 409)
	api("POST", "prepare", body, 409)
}

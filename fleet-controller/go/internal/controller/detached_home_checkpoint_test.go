package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
)

// These describe the release, plan and chart that rebind a retained computer.
func rebindPayload() map[string]any {
	tag := "aaaaaaa-oc2026.12.13@sha256:" + strings.Repeat("1", 64)
	image := func(name string) map[string]any {
		return map[string]any{"imageRepository": "registry/" + name, "imageTag": tag}
	}
	payload := image("octogee-gateway")
	payload["profileImages"] = map[string]any{"isolated": image("octogee-gateway-builder")}
	payload["gatewayEdgeImage"] = image("gateway-edge")
	payload["openclawSourceSha"] = strings.Repeat("e", 40)
	return payload
}

func rebindSizing() map[string]any {
	return map[string]any{"sizingProfiles": map[string]any{"pro": map[string]any{"isolation": "isolated", "sizingTier": "m", "computer": map[string]any{"runtime": "gce-vm", "desktop": "omarchy", "machineType": "e2-standard-2", "provisioningModel": "SPOT", "homeSizeGiB": 10, "bootDisk": map[string]any{"type": "pd-ssd", "sizeGb": 80}}}}}
}

func rebindRegistry(id string) map[string]any {
	fields := initialRegistry(id, 1)
	fields["runtime"] = "gce-vm"
	fields["vmSpec"] = map[string]any{"zones": []string{"zone"}, "machineType": "e2-standard-2", "provisioningModel": "SPOT", "diskSizeGb": 80, "bootDiskType": "pd-ssd", "homeDiskSizeGb": 10, "subnetwork": "fixture", "imageFamily": "family", "desktop": "omarchy", "serviceAccountEmail": "fixture"}
	return fields
}

func rebindEnv(t *testing.T) map[string]string {
	t.Helper()
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("requires Helm")
	}
	dir := t.TempDir()
	ca, values := filepath.Join(dir, "ca"), filepath.Join(dir, "values.yaml")
	for path, body := range map[string]string{ca: "fixture", values: "gatewayEdge:\n  enabled: true\n  publicAppOrigins: [https://app.example.com]\n"} {
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return map[string]string{
		"GATEWAY_VALUES_FILE":            values,
		"GATEWAY_VM_KUBERNETES_CA_PATH":  ca,
		"GATEWAY_VM_KUBERNETES_API_HOST": "10.0.0.2",
		"GATEWAY_COMPUTE_PROJECT_ID":     "project",
		"GATEWAY_VM_SPEC_JSON":           `{"desktop":"omarchy","serviceAccountEmail":"fixture","zones":["zone"],"imageFamily":"family","subnetwork":"fixture"}`,
	}
}

func TestPostgresDetachedHomeCheckpointReactivation(t *testing.T) {
	t.Parallel()
	dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("requires disposable PostgreSQL")
	}
	type row = map[string]any
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	settings, err := platformstate.SettingsFromEnv(map[string]string{"OCTOGEE_TEST_POSTGRES_DSN": dsn})
	check(err)
	pool, err := platformstate.NewPool(ctx, settings, "detached-cp-reactivation")
	check(err)
	defer pool.Close()
	schema := fmt.Sprintf("detached_cp_%d", time.Now().UnixNano())
	_, err = platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema, DeploymentTargetID: "fleet-fixture"})
	check(err)
	defer func() { _, err := pool.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE"); check(err) }()
	db := platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema})

	const uid, slug, source, prior, instance = "u-retained-cp", "retainedcp", "shared-rcp", "gw-old-rcp", "819"
	home := row{"id": "818", "projectId": "project", "zone": "zone", "name": "rcp-home", "source": "projects/project/zones/zone/disks/rcp-home", "sizeGb": float64(10)}
	parked := row{"gatewayId": prior, "instanceName": "rcp-vm", "instanceId": instance, "zone": "zone", "parkedAt": 1, "checkpoint": row{"outcome": "stale"}}
	validCP := func() row {
		return row{
			"name":           "20261221T010203Z.tar.gz",
			"generation":     "9007199254740995",
			"size":           2048,
			"sha256":         strings.Repeat("a", 64),
			"instanceId":     instance,
			"completedAt":    100,
			"writerProtocol": 2,
			"coverage":       "builder-home-v2",
		}
	}

	payload := rebindPayload()

	check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: uid, CreatedAt: 1}))
	check(db.Users.Admit(ctx, uid, platformstate.AdmitUserInput{Slug: slug, Persona: row{"name": "RetainedCP"}, CreatedAt: 1, ProvisioningStartedAt: 2}))
	check(db.Gateways.CreateRoot(ctx, row{"gatewayId": source, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard"}))
	check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{GatewayID: source, Release: 1, CreatedAt: 1, CreatedBy: "fixture", Payload: payload, PayloadHash: helm.CanonicalFingerprint(payload)}))
	check(db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: source, UID: uid, Slug: slug, Source: "onboarding", State: "serving", Epoch: 1, CreatedAt: 1, UpdatedAt: 1}))
	check(db.Config.PatchOrchestrator(ctx, rebindSizing(), ""))
	check(db.Users.Patch(ctx, uid, row{"gateway": row{"gatewayId": source, "gatewayAssignedAt": 1}, "home": row{"homeDisk": home, "computer": parked, "homeCheckpoint": validCP()}}, nil))
	check(db.Users.SetActivationLease(ctx, uid, row{"leaseId": "renew", "generation": 2, "sourceGatewayId": source, "sourceAssignmentEpoch": 1, "status": "requested", "entitlementTier": "pro", "sizingTier": "m"}, platformstate.ActivationLeaseFence{HasLeaseID: true}))

	v := &detachedFixture{firstVMFixture: &firstVMFixture{home: home, retained: true}}
	v.state = compute.VmDescription{
		ID: instance, Name: "rcp-vm", Zone: "zone", Status: "SUSPENDED", InternalIP: "10.0.0.4",
		MachineType: "e2-standard-2", ProvisioningModel: compute.ProvisioningSpot, MetadataFingerprint: "finger",
		Labels:          map[string]string{"octogee-owner-uid": uid, "octogee-environment": "test", "purpose": "octogee-computer", "octogee-gateway-id": prior},
		Metadata:        map[string]string{"gateway-id": prior, "octogee-owner-uid": uid, "octogee-computer-desktop": "omarchy"},
		ServiceAccounts: []compute.ServiceAccount{{Email: "fixture", Scopes: []string{"https://www.googleapis.com/auth/cloud-platform", "https://www.googleapis.com/auth/userinfo.email"}}},
	}
	now := func() time.Time { return time.UnixMilli(200) }
	d := &deploymentReconciler{
		store: db, k8s: kube.NewClient("fixture", &vmChartTransport{}), vm: v,
		chart: "../../../../charts/octogee-gateway", chartFP: strings.Repeat("1", 64),
		namespace: "fixture", releaseEnvironment: "test", now: now,
		env: rebindEnv(t),
	}
	d.beforeWrite = d.checkWrite
	handler := adminapi.NewServer(adminapi.ServerDeps{
		Store: db, InternalServiceKey: "fixture", Now: now,
		ReadSizingKey: func(context.Context, string) (string, error) { return "pro", nil },
		VerifyHome:    d.verifyHome,
	}).Handler()

	post := func(path string, want int, part string) string {
		t.Helper()
		r := httptest.NewRequest("POST", "/api/admin/users/"+uid+path, strings.NewReader(`{"leaseId":"renew","generation":2,"sourceGatewayId":"shared-rcp","sourceAssignmentEpoch":1,"sizingKey":"pro","sizingTier":"m"}`))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Internal-Service-Key", "fixture")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != want || !strings.Contains(w.Body.String(), part) {
			t.Fatalf("%s: want %d %q, got %d %s", path, want, part, w.Code, w.Body.String())
		}
		return w.Body.String()
	}

	const prepare, allocate = "/home/prepare", "/isolated-gateway/allocate"
	// Negative security cases must still be refused on both prepare and allocate.
	for _, tc := range []struct {
		name string
		home func() row
	}{
		{"mismatched-instance", func() row {
			cp := validCP()
			cp["instanceId"] = "999"
			return row{"computer": parked, "homeCheckpoint": cp}
		}},
		{"malformed-sha256", func() row {
			cp := validCP()
			cp["sha256"] = "not-a-sha"
			return row{"computer": parked, "homeCheckpoint": cp}
		}},
		{"malformed-name", func() row {
			cp := validCP()
			cp["name"] = "bad.tar.gz"
			return row{"computer": parked, "homeCheckpoint": cp}
		}},
		{"malformed-generation", func() row {
			cp := validCP()
			cp["generation"] = "0"
			return row{"computer": parked, "homeCheckpoint": cp}
		}},
		{"invalid-size", func() row {
			cp := validCP()
			cp["size"] = 0
			return row{"computer": parked, "homeCheckpoint": cp}
		}},
		{"computer-disposable", func() row {
			c := row{"gatewayId": prior, "instanceName": "rcp-vm", "instanceId": instance, "zone": "zone", "parkedAt": 1, "checkpoint": row{"outcome": "stale"}, "disposable": true}
			return row{"computer": c, "homeCheckpoint": validCP()}
		}},
		{"computer-home-checkpoint", func() row {
			c := row{"gatewayId": prior, "instanceName": "rcp-vm", "instanceId": instance, "zone": "zone", "parkedAt": 1, "checkpoint": row{"outcome": "stale"}, "homeCheckpoint": validCP()}
			return row{"computer": c, "homeCheckpoint": validCP()}
		}},
	} {
		t.Run("refuses-"+tc.name, func(t *testing.T) {
			check(db.Users.Patch(ctx, uid, row{"home": tc.home()}, nil))
			post(prepare, 409, "home requires storage reconciliation before activation")
			post(allocate, 409, "parked computer unavailable")
		})
	}

	// Restore valid same-instance scheduled checkpoint and run full lifecycle:
	// prepare -> allocate -> firstBoot rebind (including interrupted bind retry).
	check(db.Users.Patch(ctx, uid, row{"home": row{"computer": parked, "homeCheckpoint": validCP()}}, nil))
	post(prepare, 200, `"state":"ready"`)
	allocBody := post(allocate, 200, `"outcome":"allocated"`)
	var alloc struct {
		GatewayID string `json:"gatewayId"`
	}
	check(json.Unmarshal([]byte(allocBody), &alloc))
	if alloc.GatewayID == "" {
		t.Fatalf("missing allocated gatewayId in %s", allocBody)
	}

	// Seed the fleet_registry row as the controller reconcile loop does before firstBoot.
	fields := rebindRegistry(alloc.GatewayID)
	check(db.FleetRegistry.Create(ctx, fields))
	root, err := db.Gateways.GetRoot(ctx, alloc.GatewayID)
	check(err)
	rt, err := db.FleetRegistry.Get(ctx, alloc.GatewayID)
	check(err)

	// First attempt hits simulated lost binding acknowledgement after stopping and rebinding.
	if err := d.firstBoot(ctx, *root, rt); err == nil || v.stops != 1 || v.bindings != 1 || v.starts != 0 {
		t.Fatalf("expected interrupted rebind attempt, got err=%v stops=%d bindings=%d starts=%d", err, v.stops, v.bindings, v.starts)
	}
	// Retry completes rebind and starts the original retained-disk VM.
	check(d.firstBoot(ctx, *root, rt))

	u, err := db.Users.Get(ctx, uid)
	check(err)
	afterRT, err := db.FleetRegistry.Get(ctx, alloc.GatewayID)
	check(err)
	if u.Home.Computer != nil {
		t.Fatalf("expected parked computer to be cleared after rebind, got %v", u.Home.Computer)
	}
	if u.Home.HomeDisk["id"] != "818" || u.Home.HomeCheckpoint["instanceId"] != instance || u.Home.HomeCheckpoint["generation"] != "9007199254740995" {
		t.Fatalf("lost home disk or scheduled checkpoint after rebind: disk=%v cp=%v", u.Home.HomeDisk, u.Home.HomeCheckpoint)
	}
	if afterRT.VM["instanceId"] != instance || afterRT.VM["status"] != "RUNNING" || v.bindings != 1 || v.stops != 1 || v.starts != 1 {
		t.Fatalf("unexpected VM state after rebind: vm=%v bindings=%d stops=%d starts=%d", afterRT.VM, v.bindings, v.stops, v.starts)
	}
}

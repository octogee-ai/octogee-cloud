package controller

import (
	"context"
	"fmt"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
)

type isolatedHomeClaim struct{ mockKubeTransport }

func (c *isolatedHomeClaim) Request(_ context.Context, req kube.HTTPRequest) (*kube.HTTPResponse, error) {
	if req.Method == "GET" && strings.Contains(req.Path, "/persistentvolumeclaims/") {
		name := req.Path[strings.LastIndex(req.Path, "/")+1:]
		id := strings.TrimSuffix(strings.TrimPrefix(name, "octogee-gateway-"), "-data")
		return &kube.HTTPResponse{Status: 200, Body: []byte(fmt.Sprintf(`{"metadata":{"name":%q,"namespace":"ns","labels":{"octogee.ai/gateway-id":%q}},"spec":{"accessModes":["ReadWriteOncePod"]}}`, name, id))}, nil
	}
	return &kube.HTTPResponse{Status: 404, Body: []byte(`{"reason":"NotFound"}`)}, nil
}

// A move pins both ends to the pods it found when it started. An operator
// release change on the user's isolated pod gateway must wait for the move
// to end, as it does on a shared gateway and on a virtual machine.
func TestPostgresIsolatedPodReleaseWaitsForRunningMove(t *testing.T) {
	t.Parallel()
	dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("OCTOGEE_TEST_POSTGRES_DSN not set")
	}
	ctx := context.Background()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	settings, err := platformstate.SettingsFromEnv(map[string]string{"OCTOGEE_TEST_POSTGRES_DSN": dsn})
	check(err)
	pool, err := platformstate.NewPool(ctx, settings, "go-fleet-test")
	check(err)
	defer pool.Close()
	schema := fmt.Sprintf("go_fleet_iso_roll_%d", time.Now().UnixNano())
	_, err = platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema, DeploymentTargetID: "fleet-fixture"})
	check(err)
	defer func() { _, err := pool.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE"); check(err) }()
	db := platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema})

	now := time.Now()
	runner := &captureHelm{}
	d := deploymentReconciler{store: db, runner: runner, namespace: "ns", chart: "/test", chartFP: "fingerprint", now: func() time.Time { return now }, k8s: kube.NewClient("ns", &isolatedHomeClaim{}),
		beforeWrite: func(context.Context, platformstate.GatewayRoot) error { return nil },
		record:      func(context.Context, platformstate.GatewayRoot, helm.UpsertInstanceOpts, bool) error { return nil }}
	tags := map[string]string{"build-1": "aaaaaaa-oc2026.12.13@sha256:" + strings.Repeat("1", 64), "build-2": "bbbbbbb-oc2026.12.14@sha256:" + strings.Repeat("2", 64)}
	payload := func(build string) map[string]any {
		tag := tags[build]
		return map[string]any{"imageRepository": "reg/octogee-gateway", "imageTag": tag, "gatewayEdgeImage": map[string]any{"imageRepository": "reg/gateway-edge", "imageTag": tag}}
	}
	handler := adminapi.NewServer(adminapi.ServerDeps{Store: db, InternalServiceKey: "fixture", Now: d.now}).Handler()
	setRelease := func(id string, release int) int {
		req := httptest.NewRequest("PATCH", "/api/admin/gateways/"+id, strings.NewReader(fmt.Sprintf(`{"desiredRelease":%d}`, release)))
		req.Header.Set("X-Internal-Service-Key", "fixture")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec.Code
	}
	one := 1
	for _, tc := range []struct{ name, from, to string }{
		{"activation", "shared-a", "isolated-a"},
		{"return", "isolated-b", "shared-b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			iso := tc.to
			if strings.HasPrefix(tc.from, "isolated-") {
				iso = tc.from
			}
			uid := "user-" + tc.name
			check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: uid, CreatedAt: 1}))
			check(db.Users.Admit(ctx, uid, platformstate.AdmitUserInput{Slug: uid, Persona: map[string]any{"name": "Fixture"}, CreatedAt: 1, ProvisioningStartedAt: 2}))
			first := payload("build-1")
			check(db.Gateways.CreateRoot(ctx, map[string]any{"gatewayId": iso, "createdAt": 100, "createdBy": "fixture", "updatedAt": 100, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "isolated", "imageProfile": "standard", "ownerUid": uid, "builderSlug": uid}))
			check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{GatewayID: iso, Release: 1, CreatedAt: 100, CreatedBy: "fixture", Payload: first, PayloadHash: helm.CanonicalFingerprint(first)}))
			second := payload("build-2")
			source := 1
			_, err := db.Gateways.AppendRelease(ctx, platformstate.AppendGatewayReleaseInput{GatewayID: iso, ExpectedLatestRelease: 1, CreatedAt: 200, CreatedBy: "operator", SourceRelease: &source, Payload: second, PayloadHash: helm.CanonicalFingerprint(second), Activate: false, UpdatedBy: "operator"})
			check(err)
			started := now.UnixMilli()
			move := map[string]any{"uid": uid, "userSlug": uid, "fromGatewayId": tc.from, "toGatewayId": tc.to}
			check(db.Journal.CreateOperation(ctx, map[string]any{"id": "move-" + tc.name, "kind": "migrate-user", "status": "running", "origin": "operator", "createdBy": "operator", "createdAt": started, "startedAt": started, "gatewayId": tc.to, "inputUid": uid, "input": move, "steps": []any{}}))

			code := setRelease(iso, 2)
			root, err := db.Gateways.GetRoot(ctx, iso)
			check(err)
			rel, err := db.Gateways.GetRelease(ctx, iso, root.DesiredRelease)
			check(err)
			before := len(runner.writes)
			installed := &helm.HelmInstance{GatewayID: iso, Image: helm.ImageSpec{Repository: "reg/octogee-gateway", Tag: tags["build-1"]}, Replicas: &one}
			err = d.reconcilePod(ctx, *root, rel, installed, nil, false)
			t.Logf("PATCH desiredRelease=%d; desired release %d; reconcile error %v; Helm writes %d", code, root.DesiredRelease, err, len(runner.writes)-before)
			if root.DesiredRelease == 2 && len(runner.writes) != before {
				t.Fatalf("%s: isolated pod %s was replaced by release %d during a running move", tc.name, iso, root.DesiredRelease)
			}
			check(db.Journal.PatchOperation(ctx, "move-"+tc.name, map[string]any{"status": "succeeded", "completedAt": started + 1}, nil))
			if err := d.reconcilePod(ctx, *root, rel, installed, nil, false); err != nil || len(runner.writes) != before+1 || runner.writes[before].ImageTag != tags["build-2"] {
				t.Fatalf("%s: release %d did not roll after the move ended: %v", tc.name, root.DesiredRelease, err)
			}
		})
	}
}

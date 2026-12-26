package controller

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
)

func TestPostgresSharedGatewayDriftWaitsForRunningMove(t *testing.T) {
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
	schema := fmt.Sprintf("go_fleet_move_roll_%d", time.Now().UnixNano())
	_, err = platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema, DeploymentTargetID: "fleet-fixture"})
	check(err)
	defer func() { _, err := pool.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE"); check(err) }()
	db := platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema})

	now := time.Now()
	runner := &captureHelm{}
	d := deploymentReconciler{store: db, runner: runner, namespace: "ns", chart: "/test", chartFP: "fingerprint", now: func() time.Time { return now },
		beforeWrite: func(context.Context, platformstate.GatewayRoot) error { return nil },
		record:      func(context.Context, platformstate.GatewayRoot, helm.UpsertInstanceOpts, bool) error { return nil }}
	tags := map[string]string{"build-1": "aaaaaaa-oc2026.12.13@sha256:" + strings.Repeat("1", 64), "build-2": "bbbbbbb-oc2026.12.14@sha256:" + strings.Repeat("2", 64)}
	payload := func(build string) map[string]any {
		tag := tags[build]
		return map[string]any{"imageRepository": "reg/octogee-gateway", "imageTag": tag, "gatewayEdgeImage": map[string]any{"imageRepository": "reg/gateway-edge", "imageTag": tag}}
	}
	rolled := map[string]*platformstate.GatewayRelease{}
	for _, id := range []string{"shared-src", "shared-dst", "shared-other"} {
		first := payload("build-1")
		check(db.Gateways.CreateRoot(ctx, map[string]any{"gatewayId": id, "createdAt": 100, "createdBy": "fixture", "updatedAt": 100, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard"}))
		check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{GatewayID: id, Release: 1, CreatedAt: 100, CreatedBy: "fixture", Payload: first, PayloadHash: helm.CanonicalFingerprint(first)}))
		second := payload("build-2")
		source := 1
		_, err := db.Gateways.AppendRelease(ctx, platformstate.AppendGatewayReleaseInput{GatewayID: id, ExpectedLatestRelease: 1, CreatedAt: 200, CreatedBy: "operator", SourceRelease: &source, Payload: second, PayloadHash: helm.CanonicalFingerprint(second), Activate: true, UpdatedBy: "operator"})
		check(err)
		rel, err := db.Gateways.GetRelease(ctx, id, 2)
		check(err)
		rolled[id] = rel
	}
	started := now.UnixMilli()
	move := map[string]any{"uid": "user-1", "userSlug": "user-1", "fromGatewayId": "shared-src", "toGatewayId": "shared-dst"}
	check(db.Journal.CreateOperation(ctx, map[string]any{"id": "move-running", "kind": "migrate-user", "status": "running", "origin": "operator", "createdBy": "operator", "createdAt": started, "startedAt": started, "gatewayId": "shared-dst", "inputUid": "user-1", "input": move, "steps": []any{}}))
	queued := map[string]any{"uid": "user-2", "userSlug": "user-2", "fromGatewayId": "shared-other", "toGatewayId": "shared-dst"}
	check(db.Journal.CreateOperation(ctx, map[string]any{"id": "move-queued", "kind": "migrate-user", "status": "pending", "origin": "operator", "createdBy": "operator", "createdAt": started, "gatewayId": "shared-dst", "inputUid": "user-2", "input": queued, "steps": []any{}}))

	one, zero := 1, 0
	roll := func(id string, replicas *int, live int) error {
		t.Helper()
		root, err := db.Gateways.GetRoot(ctx, id)
		check(err)
		if root.LiveRelease == nil || *root.LiveRelease != live {
			check(db.Gateways.PatchRoot(ctx, id, map[string]any{"liveRelease": live}, &platformstate.GatewayRootFence{Revision: root.Revision}))
			root, err = db.Gateways.GetRoot(ctx, id)
			check(err)
		}
		if root.DesiredRelease != 2 {
			t.Fatalf("fixture %s: desired %d", id, root.DesiredRelease)
		}
		installed := &helm.HelmInstance{GatewayID: id, Image: helm.ImageSpec{Repository: "reg/octogee-gateway", Tag: tags["build-1"]}, Replicas: replicas}
		return d.reconcilePod(ctx, *root, rolled[id], installed, nil, false)
	}
	writes := func(want int, id string) bool {
		return len(runner.writes) == want && (id == "" || runner.writes[want-1].GatewayID == id)
	}
	if err := roll("shared-src", &one, 1); err != nil || !writes(1, "shared-src") {
		t.Fatalf("gateway mid-roll was held by a running move: %v, %+v", err, runner.writes)
	}
	for _, id := range []string{"shared-src", "shared-dst"} {
		if err := roll(id, &one, 2); err == nil || !writes(1, "") {
			t.Fatalf("%s drift replaced its pod during a running move: %v, %d writes", id, err, len(runner.writes))
		}
	}
	if err := roll("shared-src", nil, 2); err == nil || !writes(1, "") {
		t.Fatalf("gateway with an unreported replica count rolled during a running move: %v", err)
	}
	if err := roll("shared-dst", &zero, 2); err != nil || !writes(2, "shared-dst") {
		t.Fatalf("scaled-to-zero gateway named by a running move was not brought back: %v, %+v", err, runner.writes)
	}
	if err := roll("shared-other", &one, 2); err != nil || !writes(3, "shared-other") {
		t.Fatalf("gateway named only by a queued move did not roll: %v, %+v", err, runner.writes)
	}
	check(db.Journal.PatchOperation(ctx, "move-running", map[string]any{"stallPark": map[string]any{"parkedAt": started, "reason": "fixture"}}, nil))
	if err := roll("shared-src", &one, 2); err == nil || !writes(3, "") {
		t.Fatalf("source drift rolled during a parked move: %v", err)
	}
	check(db.Journal.PatchOperation(ctx, "move-running", map[string]any{"status": "succeeded", "completedAt": started + 1}, nil))
	for i, id := range []string{"shared-src", "shared-dst"} {
		if err := roll(id, &one, 2); err != nil || !writes(4+i, id) || runner.writes[3+i].ImageTag != tags["build-2"] {
			t.Fatalf("%s did not roll after the move ended: %v, %+v", id, err, runner.writes)
		}
	}
}

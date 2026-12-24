package controller

import (
	"context"
	"fmt"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
)

func TestPostgresGatewayReleaseWorkWaitsForRunningMove(t *testing.T) {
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
	pool, err := platformstate.NewPool(ctx, settings, "go-fleet-test")
	check(err)
	defer pool.Close()
	schema := fmt.Sprintf("go_fleet_move_hold_%d", time.Now().UnixNano())
	_, err = platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema, DeploymentTargetID: "fleet-fixture"})
	check(err)
	defer func() { _, err := pool.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE"); check(err) }()
	db := platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema})
	now := time.UnixMilli(1_000_000)
	d := deploymentReconciler{store: db, now: func() time.Time { return now }}

	const actor = "glm-controller-placement-policy"
	live := map[string]any{"imageRepository": "reg/octogee-gateway", "imageTag": "live"}
	rolling := map[string]any{"imageRepository": "reg/octogee-gateway", "imageTag": "rolling"}
	for _, id := range []string{"shared-a", "shared-b"} {
		check(db.Gateways.CreateRoot(ctx, map[string]any{"gatewayId": id, "createdAt": 100, "createdBy": "fixture", "updatedAt": 100, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard"}))
		check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{GatewayID: id, Release: 1, CreatedAt: 100, CreatedBy: "fixture", Payload: live, PayloadHash: helm.CanonicalFingerprint(live)}))
		check(db.Gateways.PatchRoot(ctx, id, map[string]any{"liveRelease": 1}, nil))
	}
	one, two := 1, 2
	_, err = db.Gateways.AppendRelease(ctx, platformstate.AppendGatewayReleaseInput{GatewayID: "shared-b", ExpectedLatestRelease: 1, CreatedAt: 200, CreatedBy: "fixture", SourceRelease: &one, Payload: rolling, PayloadHash: helm.CanonicalFingerprint(rolling), Activate: true, UpdatedBy: "fixture"})
	check(err)
	note := "shared peer recovery from shared-c"
	staged := int64(300)
	_, err = db.Gateways.AppendRelease(ctx, platformstate.AppendGatewayReleaseInput{GatewayID: "shared-b", ExpectedLatestRelease: 2, CreatedAt: staged, CreatedBy: actor, SourceRelease: &one, Note: &note, Payload: live, PayloadHash: helm.CanonicalFingerprint(live), UpdatedBy: actor})
	check(err)
	roll := "recover-shared-roll-shared-c-to-shared-b-r2-to-r1"
	check(db.Journal.CreateOperation(ctx, map[string]any{"id": roll, "kind": "rollout", "status": "pending", "origin": "automatic", "createdBy": actor, "createdAt": staged, "gatewayId": "shared-b", "input": map[string]any{"gatewayId": "shared-b", "targetRelease": 3, "imageTag": "live", "imageRepository": "reg/octogee-gateway", "sharedPeerRollRecovery": map[string]any{"sourceGatewayId": "shared-c", "targetGatewayId": "shared-b", "supersededRelease": two, "sourceRelease": one}}, "steps": []any{}}))
	repair := "source-repair"
	check(db.Journal.CreateOperation(ctx, map[string]any{"id": repair, "kind": "restart-gateway", "status": "pending", "createdBy": "operator", "createdAt": 400, "gatewayId": "shared-a", "input": map[string]any{"gatewayId": "shared-a", "sourceRecovery": map[string]any{"schedulerStateRecovery": true}}, "steps": []any{}}))
	later := now.UnixMilli() + 60_000
	check(db.Journal.CreateOperation(ctx, map[string]any{"id": "move", "kind": "migrate-user", "status": "running", "origin": "operator", "createdBy": "fixture", "createdAt": 500, "startedAt": 600, "nextAttemptAt": later, "gatewayId": "shared-b", "inputUid": "u1", "input": map[string]any{"uid": "u1", "userSlug": "alice", "fromGatewayId": "shared-a", "toGatewayId": "shared-b"}, "output": map[string]any{"sharedMoveVersion": "1"}, "steps": []any{map[string]any{"name": "quiesce-source", "status": "running", "startedAt": 600}}}))

	selected := func() []string {
		t.Helper()
		ops, err := db.Journal.ListOperationsByStatus(ctx, []string{"pending", "running"})
		check(err)
		var ids []string
		for _, op := range selectOperations(ops, now.UnixMilli()) {
			ids = append(ids, op.ID)
		}
		return ids
	}
	desired := func() (int, string) {
		t.Helper()
		root, err := db.Gateways.GetRoot(ctx, "shared-b")
		check(err)
		op, err := db.Journal.GetOperation(ctx, roll)
		check(err)
		return root.DesiredRelease, op.Status
	}

	if ids := selected(); len(ids) != 0 {
		t.Fatalf("release work selected beside a running move: %v", ids)
	}
	check(d.operationTick(ctx))
	if release, status := desired(); release != 2 || status != "pending" {
		t.Fatalf("staged recovery activated under a running move: release %d, rollout %s", release, status)
	}

	check(db.Journal.PatchOperation(ctx, "move", map[string]any{"status": "succeeded", "completedAt": 700, "nextAttemptAt": platformstate.Clear}, nil))
	if ids := selected(); !slices.Contains(ids, roll) || !slices.Contains(ids, repair) {
		t.Fatalf("release work not selected after the move: %v", ids)
	}
	check(db.Journal.PatchOperation(ctx, repair, map[string]any{"status": "failed", "completedAt": 700}, nil))
	check(d.operationTick(ctx))
	if release, status := desired(); release != 3 || status != "running" {
		t.Fatalf("staged recovery after the move: release %d, rollout %s", release, status)
	}
}

func TestQueuedMoveHoldsGatewaysOnlyWhileDue(t *testing.T) {
	move := func(created int64, next *int64) platformstate.OperationRecord {
		return platformstate.OperationRecord{ID: "move", Kind: "migrate-user", Status: "pending", CreatedAt: created, NextAttemptAt: next, Input: map[string]any{"uid": "u1", "userSlug": "alice", "fromGatewayId": "shared-a", "toGatewayId": "shared-b"}}
	}
	rollout := func(created int64) platformstate.OperationRecord {
		return platformstate.OperationRecord{ID: "rollout", Kind: "rollout", Status: "pending", CreatedAt: created, Input: map[string]any{"gatewayId": "shared-b", "targetRelease": float64(2)}}
	}
	repair := func(created int64) platformstate.OperationRecord {
		return platformstate.OperationRecord{ID: "repair", Kind: "restart-gateway", Status: "pending", CreatedAt: created, Input: map[string]any{"gatewayId": "shared-a", "sourceRecovery": map[string]any{}}}
	}
	backoff := int64(10_000)
	for _, tc := range []struct {
		name string
		ops  []platformstate.OperationRecord
		want []string
	}{
		{"due queued move holds a later rollout", []platformstate.OperationRecord{rollout(20), move(10, nil)}, []string{"move"}},
		{"queued move in backoff holds nothing", []platformstate.OperationRecord{rollout(20), move(10, &backoff)}, []string{"rollout"}},
		{"earlier rollout holds a queued move", []platformstate.OperationRecord{rollout(5), move(10, nil)}, []string{"rollout"}},
		{"queued restart goes ahead of an earlier queued move", []platformstate.OperationRecord{repair(30), move(10, nil)}, []string{"repair"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var ids []string
			for _, op := range selectOperations(tc.ops, 1000) {
				ids = append(ids, op.ID)
			}
			if !slices.Equal(ids, tc.want) {
				t.Fatalf("selected %v, want %v", ids, tc.want)
			}
		})
	}
}

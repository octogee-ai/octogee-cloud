package controller

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/loops"
)

func TestPostgresStuckOperationReaper(t *testing.T) {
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
	pool, err := platformstate.NewPool(ctx, settings, "go-fleet-reaper-test")
	check(err)
	defer pool.Close()
	schema := fmt.Sprintf("go_fleet_reaper_%d", time.Now().UnixNano())
	_, err = platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema, DeploymentTargetID: "fleet-fixture"})
	check(err)
	defer func() { _, err := pool.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE"); check(err) }()
	db := platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema})

	type rec = map[string]any
	now := time.UnixMilli(10_000_000_000)
	clock := func() time.Time { return now }
	bound := (15 * time.Minute).Milliseconds()
	gateway := func(id string) {
		t.Helper()
		payload := rec{"imageRepository": "reg/gw", "imageTag": "r@sha256:" + strings.Repeat("a", 64)}
		check(db.Gateways.CreateRoot(ctx, rec{"gatewayId": id, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard"}))
		check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{GatewayID: id, Release: 1, CreatedAt: 1, CreatedBy: "fixture", Payload: payload, PayloadHash: helm.CanonicalFingerprint(payload)}))
	}
	running := func(id, kind, gatewayID string, startedAt, progressAt int64, input rec) {
		t.Helper()
		input["gatewayId"] = gatewayID
		check(db.Journal.CreateOperation(ctx, rec{"id": id, "kind": kind, "status": "running", "origin": "operator", "createdAt": 1, "createdBy": "fixture", "startedAt": startedAt, "firstStartedAt": startedAt, "lastProgressAt": progressAt, "gatewayId": gatewayID, "input": input, "steps": []any{}}))
	}
	get := func(id string) platformstate.OperationRecord {
		t.Helper()
		op, err := db.Journal.GetOperation(ctx, id)
		check(err)
		if op == nil {
			t.Fatalf("operation %s missing", id)
		}
		return *op
	}
	reap := func() {
		t.Helper()
		_, err := loops.RunStuckOpReaperTick(ctx, loops.ReaperDeps{Store: db, Now: clock})
		check(err)
	}
	selected := func(id string) bool {
		t.Helper()
		ops, err := db.Journal.ListOperationsByStatus(ctx, []string{"pending", "running"})
		check(err)
		return slices.ContainsFunc(selectOperations(ops, now.UnixMilli()), func(op platformstate.OperationRecord) bool { return op.ID == id })
	}

	t.Run("hung rollout is reaped and releases its gateway", func(t *testing.T) {
		gateway("shared-hung")
		stale := now.UnixMilli() - bound - 1
		running("roll-hung", "rollout", "shared-hung", stale, stale, rec{"targetRelease": 1})
		check(db.Journal.CreateOperation(ctx, rec{"id": "roll-next", "kind": "rollout", "status": "pending", "origin": "operator", "createdAt": 2, "createdBy": "fixture", "input": rec{"gatewayId": "shared-hung", "targetRelease": 1}, "steps": []any{}}))
		if selected("roll-next") {
			t.Fatal("queued rollout ran beside a running one")
		}
		reap()
		op := get("roll-hung")
		if op.Status != "failed" || op.Error == nil || !loops.IsReapedOperationError(*op.Error) || op.CompletedAt == nil || *op.CompletedAt != now.UnixMilli() {
			t.Fatalf("hung rollout not reaped: status=%s error=%v", op.Status, op.Error)
		}
		if !selected("roll-next") {
			t.Fatal("reaped rollout still holds its gateway")
		}
	})

	t.Run("rollout with recent progress keeps its claim across a leader change", func(t *testing.T) {
		gateway("shared-live")
		claimed := now.UnixMilli() - 3*bound
		running("roll-live", "rollout", "shared-live", claimed, now.UnixMilli()-bound+60_000, rec{"targetRelease": 1})
		before := get("roll-live")
		_, err := loops.ResumeOrphanedOperations(ctx, loops.ResumeOrphanedDeps{Store: db, ControllerStartedAt: now.UnixMilli(), Now: clock})
		check(err)
		reap()
		op := get("roll-live")
		if op.Status != "running" || op.Revision != before.Revision || op.StartedAt == nil || *op.StartedAt != claimed {
			t.Fatalf("live rollout lost its claim: status=%s", op.Status)
		}
		check(db.Journal.DeleteOperation(ctx, "roll-live"))
	})

	t.Run("worker keeps a waiting rollout alive", func(t *testing.T) {
		gateway("shared-wait")
		claimed := now.UnixMilli() - bound + 60_000
		running("roll-wait", "rollout", "shared-wait", claimed, claimed, rec{"targetRelease": 1})
		d := deploymentReconciler{store: db, now: clock}
		check(d.operationTick(ctx))
		check(d.operationTick(ctx))
		op := get("roll-wait")
		if op.Status != "running" || op.LastProgressAt == nil || *op.LastProgressAt != now.UnixMilli() || value(op.WaitingOn) != "gateway-convergence" {
			t.Fatalf("waiting rollout not kept alive: status=%s progress=%v", op.Status, op.LastProgressAt)
		}
		now = now.Add(time.Duration(bound-60_000) * time.Millisecond)
		reap()
		if get("roll-wait").Status != "running" {
			t.Fatal("reaped a rollout its worker was still polling")
		}
	})

	t.Run("hung process restart releases its runtime fence", func(t *testing.T) {
		gateway("shared-restart")
		stale := now.UnixMilli() - bound
		running("restart-hung", "restart-gateway", "shared-restart", stale, stale, rec{"auditId": "audit-fixture", "release": 1})
		fence := rec{"gatewayId": "shared-restart", "kind": "process", "attemptId": "restart-hung", "auditId": "audit-fixture", "startedAt": stale, "phase": "dispatched", "target": rec{"podName": "pod", "podUid": "uid", "beforeBootId": "boot", "dispatchedAt": stale}}
		check(db.Gateways.CompareAndSetRuntimeRestartFence(ctx, "shared-restart", nil, fence))
		reap()
		root, err := db.Gateways.GetRoot(ctx, "shared-restart")
		check(err)
		if op := get("restart-hung"); op.Status != "failed" || root.RuntimeRestartFence != nil {
			t.Fatalf("restart status=%s fence=%v", op.Status, root.RuntimeRestartFence)
		}
	})
}

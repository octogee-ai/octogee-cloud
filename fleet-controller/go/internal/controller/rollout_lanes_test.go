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

func TestPostgresRolloutLanesFollowTheGatewayRuntime(t *testing.T) {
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
	pool, err := platformstate.NewPool(ctx, settings, "go-fleet-rollout-lanes-test")
	check(err)
	defer pool.Close()
	schema := fmt.Sprintf("go_fleet_lanes_%d", time.Now().UnixNano())
	_, err = platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema, DeploymentTargetID: "fleet-fixture"})
	check(err)
	defer func() { _, err := pool.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE"); check(err) }()
	db := platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema})

	type rec = map[string]any
	now := time.UnixMilli(10_000_000_000)
	image := rec{"imageRepository": "reg/gw", "imageTag": "r@sha256:" + strings.Repeat("a", 64)}
	gateway := func(id string, root rec, runtime string) {
		t.Helper()
		row := rec{"gatewayId": id, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard"}
		for k, v := range root {
			row[k] = v
		}
		check(db.Gateways.CreateRoot(ctx, row))
		payload := rec{"imageRepository": image["imageRepository"], "imageTag": image["imageTag"], "profileImages": rec{"isolated": image}}
		check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{GatewayID: id, Release: 1, CreatedAt: 1, CreatedBy: "fixture", Payload: payload, PayloadHash: helm.CanonicalFingerprint(payload)}))
		if runtime != "" {
			check(db.FleetRegistry.Create(ctx, rec{"gatewayId": id, "runtime": runtime, "createdAt": 1, "release": 1, "lifecycle": "serving", "helm": rec{"imageTag": "old", "imageRepository": "reg/gw"}, "lastError": rec{}, "heartbeat": rec{}}))
		}
	}
	rollout := func(id, gatewayID string, createdAt int) {
		t.Helper()
		check(db.Journal.CreateOperation(ctx, rec{"id": id, "kind": "rollout", "status": "pending", "origin": "operator", "createdAt": createdAt, "createdBy": "fixture", "input": rec{"gatewayId": gatewayID, "targetRelease": 1}, "steps": []any{}}))
	}
	claimed := func(id string) bool {
		t.Helper()
		op, err := db.Journal.GetOperation(ctx, id)
		check(err)
		return op != nil && op.StartedAt != nil
	}

	isolated := rec{"gatewayClass": "isolated", "imageProfile": "isolated", "profile": "isolated", "ownerUid": "owner", "builderSlug": "owner", "sizingTier": "s"}
	gateway("shared-a", nil, "cluster")
	gateway("shared-b", nil, "cluster")
	gateway("owner-vm", isolated, "gce-vm")
	gateway("shared-new", nil, "")
	rollout("roll-shared-a", "shared-a", 1)
	rollout("roll-vm", "owner-vm", 2)
	rollout("roll-shared-b", "shared-b", 3)
	rollout("roll-new", "shared-new", 4)

	d := deploymentReconciler{store: db, now: func() time.Time { return now }}
	check(d.operationTick(ctx))
	for id, want := range map[string]bool{"roll-shared-a": true, "roll-vm": true, "roll-shared-b": false, "roll-new": false} {
		if claimed(id) != want {
			t.Fatalf("%s claimed=%t, want %t", id, !want, want)
		}
	}
}

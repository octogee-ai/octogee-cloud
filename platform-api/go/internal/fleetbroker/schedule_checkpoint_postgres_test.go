package fleetbroker

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
)

func TestPostgresUnchangedScheduleReportWritesNothing(t *testing.T) {
	if os.Getenv("OCTOGEE_TEST_POSTGRES_DSN") == "" {
		t.Skip("requires disposable PostgreSQL")
	}
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	settings, err := platformstate.SettingsFromOS()
	check(err)
	pool, err := platformstate.NewPool(ctx, settings, "schedule-checkpoint-fixture")
	check(err)
	t.Cleanup(pool.Close)
	schema := fmt.Sprintf("schedule_checkpoint_test_%d", time.Now().UnixNano())
	_, err = platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema, DeploymentTargetID: "fixture"})
	check(err)
	t.Cleanup(func() { _, err := pool.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE"); check(err) })
	db := platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema})
	check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: "u1", CreatedAt: int64(1)}))
	check(db.Users.Admit(ctx, "u1", platformstate.AdmitUserInput{Slug: "alice", Persona: map[string]any{}, CreatedAt: int64(1), ProvisioningStartedAt: int64(2)}))
	check(db.Gateways.CreateRoot(ctx, map[string]any{"gatewayId": "shared-a", "createdAt": int64(1), "createdBy": "op", "updatedAt": int64(1), "updatedBy": "op", "latestRelease": 1, "desiredRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard"}))
	observation := func(at int64) map[string]any {
		return map[string]any{"observedAt": at, "status": "ready", "totalPods": 1, "readyPods": 1, "pods": []any{map[string]any{"name": "octogee-gateway-shared-a-0", "uid": "p1"}}}
	}
	check(db.FleetRegistry.Create(ctx, map[string]any{"gatewayId": "shared-a", "release": 1, "lifecycle": "serving", "createdAt": int64(1), "runtime": "cluster", "helm": map[string]any{}, "heartbeat": map[string]any{}, "lastError": map[string]any{}, "kubernetes": observation(1000000)}))
	check(db.Transaction(ctx, platformstate.TransactionOptions{Label: "fixture"}, func(tx *platformstate.Store) error {
		if err := tx.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: "shared-a", UID: "u1", Slug: "alice", Epoch: 2, State: "serving", Source: "onboarding", CreatedAt: 1, UpdatedAt: 1}); err != nil {
			return err
		}
		return tx.Users.SetGatewayMirror(ctx, "u1", map[string]any{"gatewayId": "shared-a", "gatewayAssignedAt": int64(3)}, nil)
	}))
	clock := int64(1000000)
	deps := FleetDeps{Store: &PlatformStateFleetStore{Store: db}, Now: func() time.Time { return time.UnixMilli(clock) }}
	bound := middleware.BoundTenant{Kind: "gateway", GatewayID: "shared-a", PodName: "octogee-gateway-shared-a-0", PodUID: "p1"}
	writes := func() int {
		var n int
		check(pool.QueryRow(ctx, "SELECT count(*) FROM "+schema+".change_log WHERE aggregate = 'builders'").Scan(&n))
		return n
	}
	report := func(at int64, jobs ...map[string]any) {
		clock = at
		check(db.FleetRegistry.Patch(ctx, "shared-a", map[string]any{"kubernetes": observation(at)}, nil))
		postFleet(t, deps, bound, "/schedule-checkpoint", scheduleReport(at, 2, jobs...), 204)
	}
	daily := map[string]any{"id": "job-daily", "agentId": writerAgent, "enabled": true, "state": map[string]any{"nextRunAtMs": 1762500000000}}
	report(1000000, daily)
	first := writes()
	for i := int64(1); i <= 20; i++ {
		report(1000000+i*30000, daily)
	}
	if got := writes() - first; got != 0 {
		t.Fatalf("an unchanged report wrote the user record %d times", got)
	}
	report(1700000, daily, map[string]any{"id": "job-weekly", "agentId": writerAgent})
	if got := writes() - first; got != 1 {
		t.Fatalf("a changed report wrote the user record %d times", got)
	}
	u, err := db.Users.Get(ctx, "u1")
	check(err)
	if ids := len(u.ScheduleCheckpoint["snapshot"].(map[string]any)["jobs"].([]any)); ids != 2 {
		t.Fatal(u.ScheduleCheckpoint)
	}
}

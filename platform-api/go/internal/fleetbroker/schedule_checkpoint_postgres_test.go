package fleetbroker

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
)

type postgresScheduleFixture struct {
	db     *platformstate.Store
	deps   FleetDeps
	clock  *int64
	schema string
	pool   *pgxpool.Pool
}

func newPostgresScheduleFixture(t *testing.T) postgresScheduleFixture {
	t.Helper()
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
	check(db.FleetRegistry.Create(ctx, map[string]any{"gatewayId": "shared-a", "release": 1, "lifecycle": "serving", "createdAt": int64(1), "runtime": "cluster", "helm": map[string]any{}, "heartbeat": map[string]any{}, "lastError": map[string]any{}, "kubernetes": podObservation(1000000, "p1")}))
	check(db.Transaction(ctx, platformstate.TransactionOptions{Label: "fixture"}, func(tx *platformstate.Store) error {
		if err := tx.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: "shared-a", UID: "u1", Slug: "alice", Epoch: 2, State: "serving", Source: "onboarding", CreatedAt: 1, UpdatedAt: 1}); err != nil {
			return err
		}
		return tx.Users.SetGatewayMirror(ctx, "u1", map[string]any{"gatewayId": "shared-a", "gatewayAssignedAt": int64(3)}, nil)
	}))
	clock := int64(1000000)
	return postgresScheduleFixture{db: db, deps: FleetDeps{Store: &PlatformStateFleetStore{Store: db}, Now: func() time.Time { return time.UnixMilli(clock) }}, clock: &clock, schema: schema, pool: pool}
}

func podObservation(at int64, pod string) map[string]any {
	return map[string]any{"observedAt": at, "status": "ready", "totalPods": 1, "readyPods": 1, "pods": []any{map[string]any{"name": "octogee-gateway-shared-a-" + pod, "uid": pod}}}
}

func (f postgresScheduleFixture) observe(t *testing.T, at int64, pod string) middleware.BoundTenant {
	t.Helper()
	*f.clock = at
	if err := f.db.FleetRegistry.Patch(t.Context(), "shared-a", map[string]any{"kubernetes": podObservation(at, pod)}, nil); err != nil {
		t.Fatal(err)
	}
	return middleware.BoundTenant{Kind: "gateway", GatewayID: "shared-a", PodName: "octogee-gateway-shared-a-" + pod, PodUID: pod}
}

func TestPostgresUnchangedScheduleReportWritesNothing(t *testing.T) {
	f := newPostgresScheduleFixture(t)
	ctx, db, deps, schema, pool := t.Context(), f.db, f.deps, f.schema, f.pool
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	writes := func() int {
		var n int
		check(pool.QueryRow(ctx, "SELECT count(*) FROM "+schema+".change_log WHERE aggregate = 'builders'").Scan(&n))
		return n
	}
	report := func(at int64, jobs ...map[string]any) {
		postFleet(t, deps, f.observe(t, at, "p1"), "/schedule-checkpoint", scheduleReport(at, 2, jobs...), 204)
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

func TestPostgresScheduleRestoreForReplacementPod(t *testing.T) {
	f := newPostgresScheduleFixture(t)
	daily := map[string]any{"id": "job-daily", "agentId": writerAgent, "enabled": true, "state": map[string]any{"nextRunAtMs": 999000}}
	postFleet(t, f.deps, f.observe(t, 1000000, "p1"), "/schedule-checkpoint", scheduleReport(1000000, 2, daily), 204)
	replacement := f.observe(t, 1060000, "p2")
	postFleet(t, f.deps, replacement, "/schedule-checkpoint", scheduleReport(1060000, 2), 409)
	restore := `{"uid":"u1","assignmentEpoch":2}`
	if err := f.db.ScheduleTransfers.Create(t.Context(), platformstate.ScheduleTransfer{UID: "u1", MigrationID: "m1", Slug: "alice", SourceGatewayID: "shared-a", TargetGatewayID: "shared-b", Records: []any{}, Skipped: []any{}, SnapshotAt: 1}); err != nil {
		t.Fatal(err)
	}
	if doc := postFleet(t, f.deps, replacement, "/schedule-restore", restore, 409); doc["reason"] != "schedule_transfer_unresolved" {
		t.Fatal(doc)
	}
	transfer, err := f.db.ScheduleTransfers.Get(t.Context(), "u1", "m1")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.ScheduleTransfers.Patch(t.Context(), "u1", "m1", map[string]any{"restoredTo": "shared-a", "restoredAt": int64(2)}, transfer.Revision); err != nil {
		t.Fatal(err)
	}
	snapshot := postFleet(t, f.deps, replacement, "/schedule-restore", restore, 200)["snapshot"].(map[string]any)
	job := snapshot["jobs"].([]any)[0].(map[string]any)
	if job["id"] != "job-daily" || job["state"].(map[string]any)["nextRunAtMs"] != float64(999000) {
		t.Fatal(snapshot)
	}
	postFleet(t, f.deps, f.observe(t, 1070000, "p2"), "/schedule-checkpoint", scheduleReport(1070000, 2, daily), 204)
	if doc := postFleet(t, f.deps, replacement, "/schedule-restore", restore, 409); doc["reason"] != "nothing_to_restore" {
		t.Fatal(doc)
	}
}

func TestPostgresLegacyScheduleWriterTransition(t *testing.T) {
	f := newPostgresScheduleFixture(t)
	daily, weekly := writerJob("daily"), writerJob("weekly")
	legacy := map[string]any{"gatewayId": "shared-a", "assignmentEpoch": 2, "observedAt": 1000000,
		"snapshot": map[string]any{"version": 1, "operationId": "old", "agentIds": []any{writerAgent}, "jobs": []any{daily, weekly}, "scratch": []any{}}}
	if err := f.db.Users.Patch(t.Context(), "u1", map[string]any{"scheduleCheckpoint": legacy}, nil); err != nil {
		t.Fatal(err)
	}
	current := func() *platformstate.PlatformUserRecord {
		t.Helper()
		u, err := f.db.Users.Get(t.Context(), "u1")
		if err != nil || u == nil {
			t.Fatal(err)
		}
		return u
	}
	initial := current()
	restore := `{"uid":"u1","assignmentEpoch":2}`
	// A real deletion and an incomplete replacement inventory look identical.
	// Neither is permission to replay jobs or discard the old snapshot.
	for i, pod := range []string{"p1", "p2"} {
		at := int64(1001000 + i*1000)
		b := f.observe(t, at, pod)
		for path, body := range map[string]string{"/schedule-checkpoint": scheduleReport(at, 2, daily), "/schedule-restore": restore} {
			if r := postFleet(t, f.deps, b, path, body, 409); r["reason"] != "schedule_checkpoint_writer_unknown" || r["snapshot"] != nil {
				t.Fatal(r)
			}
		}
		if current().Revision != initial.Revision {
			t.Fatal("ambiguous reports changed the owner's checkpoint")
		}
	}
	postFleet(t, f.deps, f.observe(t, 1003000, "p2"), "/schedule-checkpoint", scheduleReport(1003000, 2, daily, weekly), 204)
	postFleet(t, f.deps, f.observe(t, 1004000, "p2"), "/schedule-checkpoint", scheduleReport(1004000, 2, daily), 204)
	replacement := f.observe(t, 1005000, "p3")
	postFleet(t, f.deps, replacement, "/schedule-checkpoint", scheduleReport(1005000, 2), 409)
	snapshot := postFleet(t, f.deps, replacement, "/schedule-restore", restore, 200)["snapshot"].(map[string]any)
	if jobs := snapshot["jobs"].([]any); len(jobs) != 1 || jobs[0].(map[string]any)["id"] != "daily" {
		t.Fatal(snapshot)
	}
}

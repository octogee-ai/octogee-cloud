package controller

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/loops"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

func TestPostgresIsolatedActivationFinalTransferReclaimedBySameController(t *testing.T) {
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
	schema := fmt.Sprintf("go_fleet_reclaim_%d", time.Now().UnixNano())
	_, err = platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema, DeploymentTargetID: "fleet-fixture"})
	check(err)
	defer func() { _, err := pool.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE"); check(err) }()
	db := platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema})
	boot := deploymentReconciler{store: db, now: time.Now}
	artifact := map[string]any{"imageRepository": "reg/octogee-gateway", "imageTag": "build"}
	check(db.Gateways.CreateRoot(ctx, map[string]any{"gatewayId": "shared-a", "createdAt": 100, "createdBy": "fixture", "updatedAt": 100, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard"}))
	check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{GatewayID: "shared-a", Release: 1, CreatedAt: 100, CreatedBy: "fixture", Payload: artifact, PayloadHash: helm.CanonicalFingerprint(artifact)}))
	root, err := db.Gateways.GetRoot(ctx, "shared-a")
	check(err)
	replicas := 1
	opts := helm.UpsertInstanceOpts{GatewayID: "shared-a", ImageTag: "build", ImageRepository: "reg/octogee-gateway", Replicas: &replicas}
	check(boot.recordDeployment(ctx, *root, opts, false))
	check(boot.recordDeployment(ctx, *root, opts, true))

	a := newIsolatedActivation(t, db, 1, "cluster")
	controllerPod := &controllerPodObservation{status: 200, uid: "pod-fleet", restart: 0}
	d := &deploymentReconciler{store: db, now: a.now, namespace: "ns", env: map[string]string{"POD_NAME": "fleet", "POD_UID": "pod-fleet"}, k8s: kube.NewClient("ns", controllerPod)}
	sm := a.move("fleet", isolatedPod("dst", "10.0.0.2"))
	sm.Worker.Recover = func(ctx context.Context, task platformstate.MigrationTransferTask, _ surge.SurgePod) error {
		return d.reclaimableTransfer(ctx, task)
	}
	lost := false
	observe := sm.CheckPair
	sm.CheckPair = func(ctx context.Context, s migration.MoveState) error {
		if !lost && a.sends["finish-rsync-import-final"] == 1 && s.Operation.SchedulerHandoff["builderAcknowledgment"] == nil {
			lost = true
			return errors.New("transient pod observation failure")
		}
		return observe(ctx, s)
	}
	srv := adminapi.NewServer(adminapi.ServerDeps{Store: db, Now: a.now,
		Identity: adminapi.IdentityProviderFunc{Fn: func(context.Context, string) (adminapi.VerifiedIdentity, error) {
			return adminapi.VerifiedIdentity{OwnerID: "fixture", Operator: true, OperatorOnly: true}, nil
		}}})
	defer func() { check(srv.Shutdown(ctx)) }()
	metrics := adminapi.NewMetricsRegistry()
	var last error
	deadline := a.clock.Add(3 * time.Hour)
	for a.clock.Before(deadline) {
		if err := a.tick(d, sm); err != nil {
			last = err
		}
		check(d.observeStalls(ctx, metrics))
		_, err := loops.RunStuckOpReaperTick(ctx, loops.ReaperDeps{Store: db, Now: a.now})
		check(err)
		op := a.load()
		if op.Status != "running" {
			break
		}
		if op.StallPark != nil && op.StallPark["resumedAt"] == nil {
			req := httptest.NewRequest("POST", "/api/admin/operations/"+a.id+"/resume-parked", strings.NewReader(`{"reason":"fixture"}`))
			req.Header.Set("Authorization", "Bearer fixture")
			req.Header.Set("Content-Type", "application/json")
			out := httptest.NewRecorder()
			srv.Handler().ServeHTTP(out, req)
			if out.Code != http.StatusAccepted {
				t.Fatal("resume", out.Code, out.Body.String())
			}
		}
		a.clock = a.clock.Add(time.Minute)
	}
	if !lost {
		t.Fatal("the observation after the final transfer never failed")
	}
	op := a.load()
	task, err := db.MigrationTasks.Get(ctx, platformstate.MigrationTransferTaskID("mig-"+a.id, "final"))
	check(err)
	ack, _ := op.SchedulerHandoff["builderAcknowledgment"].(map[string]any)
	if gw, ok := a.served(); op.Status != "succeeded" || !ok || gw != a.to || task.Status != "succeeded" || task.Attempt != 2 || ack["transferAttemptId"] != task.AttemptID {
		t.Fatalf("the move did not finish on the same controller: status=%s last=%v task=%s attempt=%d", op.Status, last, task.Status, task.Attempt)
	}
}

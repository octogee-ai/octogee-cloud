package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/heartbeat"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

func TestPostgresBuilderSourceRebindAndTargetGoneAndRecoverAck(t *testing.T) {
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
	schema := fmt.Sprintf("go_fleet_item478_%d", time.Now().UnixNano())
	_, err = platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema, DeploymentTargetID: "fleet-fixture"})
	check(err)
	defer func() { _, err := pool.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE"); check(err) }()
	db := platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema})
	boot := deploymentReconciler{store: db, now: time.Now}
	artifact := guestArtifact()
	check(db.Gateways.CreateRoot(ctx, map[string]any{"gatewayId": "shared-a", "createdAt": 100, "createdBy": "fixture", "updatedAt": 100, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard"}))
	check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{GatewayID: "shared-a", Release: 1, CreatedAt: 100, CreatedBy: "fixture", Payload: artifact, PayloadHash: helm.CanonicalFingerprint(artifact)}))
	root, err := db.Gateways.GetRoot(ctx, "shared-a")
	check(err)
	replicas := 1
	opts := helm.UpsertInstanceOpts{GatewayID: "shared-a", ImageTag: "build", ImageRepository: "reg/octogee-gateway", Replicas: &replicas}
	check(boot.recordDeployment(ctx, *root, opts, false))
	check(boot.recordDeployment(ctx, *root, opts, true))

	rebuilt := surge.SurgePod{UID: "src-2", Name: "src", PodIP: "10.0.0.3", GatewayContainerID: "src-gw-2", EdgeContainerID: "src-edge-2", Ready: true, GatewayContainerRunning: true}
	dst := isolatedPod("dst", "10.0.0.2")
	replacement := isolatedPod("dst-2", "10.0.0.4")

	t.Run("item4: cluster builder rolls back when source pod is replaced during serving phase", func(t *testing.T) {
		a := newIsolatedActivation(t, db, 401, "cluster")
		d := &deploymentReconciler{store: db, now: a.now}
		a.stopAt = "wait-for-active-work"
		if err := a.tick(d, a.move("fleet", dst)); !errors.Is(err, errStopMove) {
			t.Fatal("move did not stop at wait-for-active-work", err)
		}
		last := a.drive(t, d, a.moveFrom("fleet", rebuilt, dst), time.Hour)
		op := a.load()
		user, err := db.Users.Get(ctx, a.uid)
		check(err)
		src, err := db.Gateways.GetAssignment(ctx, a.from, a.uid)
		check(err)
		if op.Status != "failed" || op.RolledBack == nil || !*op.RolledBack || src == nil || src.State != "serving" || user.Fences.Migration != nil || a.sends["unmount-"+a.to+"@10.0.0.2"] != 1 {
			t.Fatalf("expected clean rollback after source replacement in serving phase: status=%s rolledBack=%v err=%v sends=%v", op.Status, op.RolledBack, last, a.sends)
		}
	})

	t.Run("item4: gce-vm builder rolls back when source pod is replaced during serving phase", func(t *testing.T) {
		a := newIsolatedActivation(t, db, 402, "gce-vm")
		d := &deploymentReconciler{store: db, now: a.now}
		a.stopAt = "pre-sync-state"
		if err := a.tick(d, a.move("fleet", dst)); !errors.Is(err, errStopMove) {
			t.Fatal("move did not stop at pre-sync-state", err)
		}
		last := a.drive(t, d, a.moveFrom("fleet", rebuilt, dst), time.Hour)
		op := a.load()
		user, err := db.Users.Get(ctx, a.uid)
		check(err)
		src, err := db.Gateways.GetAssignment(ctx, a.from, a.uid)
		check(err)
		if op.Status != "failed" || op.RolledBack == nil || !*op.RolledBack || src == nil || src.State != "serving" || user.Fences.Migration != nil || a.sends["unmount-"+a.to+"@10.0.0.2"] != 1 {
			t.Fatalf("expected clean rollback for gce-vm after source replacement in serving phase: status=%s rolledBack=%v err=%v sends=%v", op.Status, op.RolledBack, last, a.sends)
		}
	})

	t.Run("item4: gce-vm builder rolls back when source pod is replaced before final sync", func(t *testing.T) {
		a := newIsolatedActivation(t, db, 403, "gce-vm")
		d := &deploymentReconciler{store: db, now: a.now}
		a.stopAt = "flush-source"
		if err := a.tick(d, a.move("fleet", dst)); !errors.Is(err, errStopMove) {
			t.Fatal("move did not stop at flush-source", err)
		}
		last := a.drive(t, d, a.moveFrom("fleet", rebuilt, dst), time.Hour)
		op := a.load()
		user, err := db.Users.Get(ctx, a.uid)
		check(err)
		src, err := db.Gateways.GetAssignment(ctx, a.from, a.uid)
		check(err)
		if op.Status != "failed" || op.RolledBack == nil || !*op.RolledBack || src == nil || src.State != "serving" || user.Fences.Migration != nil || a.sends["unmount-"+a.to+"@10.0.0.2"] != 1 || a.sends["resume@10.0.0.3"] != 0 {
			t.Fatalf("expected clean rollback for gce-vm after source replacement pre-final: status=%s rolledBack=%v err=%v sends=%v", op.Status, op.RolledBack, last, a.sends)
		}
	})

	t.Run("item4: revertStep with replaced source pod and failed unacked final task finishes rollback", func(t *testing.T) {
		a := newIsolatedActivation(t, db, 404, "cluster")
		d := &deploymentReconciler{store: db, now: a.now}
		a.stopFinal = true
		if err := a.tick(d, a.move("fleet", dst)); !errors.Is(err, errStopMove) {
			t.Fatal("move did not reach final", err)
		}
		taskID := platformstate.MigrationTransferTaskID("mig-"+a.id, "final")
		task, err := db.MigrationTasks.Get(ctx, taskID)
		check(err)
		reason := "final failed before ack"
		check(db.MigrationTasks.Finish(ctx, taskID, platformstate.MigrationTransferClaim{Attempt: task.Attempt, AttemptID: task.AttemptID, LeaseOwner: *task.LeaseOwner}, a.clock.UnixMilli(), &reason))
		op := a.load()
		steps := append([]any{}, op.Steps...)
		lastStep := steps[len(steps)-1].(map[string]any)
		steps[len(steps)-1] = map[string]any{"name": "final-sync-state", "status": "failed", "startedAt": lastStep["startedAt"], "completedAt": a.clock.UnixMilli(), "error": "cancelled by an operator"}
		steps = append(steps, map[string]any{"name": "rollback:unmount-target", "status": "running", "startedAt": a.clock.UnixMilli()})
		check(db.Journal.PatchOperation(ctx, op.ID, map[string]any{"steps": steps}, &platformstate.OperationFence{Revision: op.Revision, Statuses: []string{"running"}, HasStartedAt: true, StartedAt: op.StartedAt}))

		last := a.drive(t, d, a.moveFrom("fleet", rebuilt, dst), time.Hour)
		op = a.load()
		src, err := db.Gateways.GetAssignment(ctx, a.from, a.uid)
		check(err)
		user, err := db.Users.Get(ctx, a.uid)
		check(err)
		if op.Status != "failed" || op.RolledBack == nil || !*op.RolledBack || src == nil || src.State != "serving" || user.Fences.Migration != nil || a.sends["resume@10.0.0.3"] != 0 {
			t.Fatalf("revertStep wedged when source pod replaced with failed final: status=%s rolledBack=%v err=%v sends=%v", op.Status, op.RolledBack, last, a.sends)
		}
	})

	t.Run("item4: revertStep after replaced target finishes when source pod is replaced with final running", func(t *testing.T) {
		a := newIsolatedActivation(t, db, 405, "cluster")
		d := &deploymentReconciler{store: db, now: a.now, namespace: "ns", env: map[string]string{"POD_NAME": "fleet", "POD_UID": "pod-fleet"}, k8s: kube.NewClient("ns", &controllerPodObservation{status: 200, uid: "pod-fleet", restart: 0})}
		a.stopFinal = true
		if err := a.tick(d, a.move("fleet", dst)); !errors.Is(err, errStopMove) {
			t.Fatal("move did not leave final running", err)
		}
		a.stopAt = "rollback:unmount-target"
		if err := a.tick(d, a.move("fleet", replacement)); !errors.Is(err, errStopMove) {
			t.Fatal("move did not enter rollback", err)
		}
		sm := a.moveFrom("fleet", rebuilt, replacement)
		sm.Worker.Recover = func(ctx context.Context, task platformstate.MigrationTransferTask, _ surge.SurgePod) error {
			return d.reclaimableTransfer(ctx, task)
		}
		last := a.drive(t, d, sm, time.Hour)
		op := a.load()
		task, err := db.MigrationTasks.Get(ctx, platformstate.MigrationTransferTaskID("mig-"+a.id, "final"))
		check(err)
		src, err := db.Gateways.GetAssignment(ctx, a.from, a.uid)
		check(err)
		user, err := db.Users.Get(ctx, a.uid)
		check(err)
		if op.Status != "failed" || op.RolledBack == nil || !*op.RolledBack || task.Status != "failed" || src == nil || src.State != "serving" || user.Fences.Migration != nil || a.sends["resume@10.0.0.3"] != 0 || a.sends["unmount-"+a.to+"@10.0.0.4"] != 1 {
			t.Fatalf("revertStep wedged after both target and source replaced: status=%s rolledBack=%v task=%s err=%v sends=%v", op.Status, op.RolledBack, task.Status, last, a.sends)
		}
	})

	t.Run("item4 safety: revertStep with acked final and replaced source without replaced target still refuses", func(t *testing.T) {
		a := newIsolatedActivation(t, db, 406, "cluster")
		d := &deploymentReconciler{store: db, now: a.now}
		a.stopOnAck = true
		if err := a.tick(d, a.move("fleet", dst)); !errors.Is(err, errStopMove) {
			t.Fatal("move did not reach ack", err)
		}
		op := a.load()
		steps := append([]any{}, op.Steps...)
		lastStep := steps[len(steps)-1].(map[string]any)
		steps[len(steps)-1] = map[string]any{"name": "final-sync-state", "status": "failed", "startedAt": lastStep["startedAt"], "completedAt": a.clock.UnixMilli()}
		steps = append(steps, map[string]any{"name": "rollback:unmount-target", "status": "running", "startedAt": a.clock.UnixMilli()})
		check(db.Journal.PatchOperation(ctx, op.ID, map[string]any{"steps": steps}, &platformstate.OperationFence{Revision: op.Revision, Statuses: []string{"running"}, HasStartedAt: true, StartedAt: op.StartedAt}))

		last := a.drive(t, d, a.moveFrom("fleet", rebuilt, dst), 10*time.Minute)
		op = a.load()
		if op.Status != "running" || op.RolledBack != nil || last == nil || last.Error() != "target import still holds state" {
			t.Fatalf("expected acked final in revertStep to refuse rollback: status=%s err=%v", op.Status, last)
		}
	})

	t.Run("item7: revertStep with TargetGone and failed unacked final task rolls back cleanly", func(t *testing.T) {
		a := newIsolatedActivation(t, db, 701, "cluster")
		d := &deploymentReconciler{store: db, now: a.now}
		a.stopFinal = true
		if err := a.tick(d, a.move("fleet", dst)); !errors.Is(err, errStopMove) {
			t.Fatal("move did not leave final running", err)
		}
		taskID := platformstate.MigrationTransferTaskID("mig-"+a.id, "final")
		task, err := db.MigrationTasks.Get(ctx, taskID)
		check(err)
		reason := "final import failed before ack"
		check(db.MigrationTasks.Finish(ctx, taskID, platformstate.MigrationTransferClaim{Attempt: task.Attempt, AttemptID: task.AttemptID, LeaseOwner: *task.LeaseOwner}, a.clock.UnixMilli(), &reason))
		op := a.load()
		steps := append([]any{}, op.Steps...)
		lastStep := steps[len(steps)-1].(map[string]any)
		steps[len(steps)-1] = map[string]any{"name": "final-sync-state", "status": "failed", "startedAt": lastStep["startedAt"], "completedAt": a.clock.UnixMilli(), "error": "target evicted"}
		steps = append(steps, map[string]any{"name": "rollback:unmount-target", "status": "running", "startedAt": a.clock.UnixMilli()})
		check(db.Journal.PatchOperation(ctx, op.ID, map[string]any{"steps": steps}, &platformstate.OperationFence{Revision: op.Revision, Statuses: []string{"running"}, HasStartedAt: true, StartedAt: op.StartedAt}))

		sm := a.move("fleet", surge.SurgePod{})
		sm.TargetGone = true
		last := a.drive(t, d, sm, time.Hour)
		op = a.load()
		src, err := db.Gateways.GetAssignment(ctx, a.from, a.uid)
		check(err)
		user, err := db.Users.Get(ctx, a.uid)
		check(err)
		transfer, err := db.ScheduleTransfers.Get(ctx, a.uid, "mig-"+a.id)
		check(err)
		if op.Status != "failed" || op.RolledBack == nil || !*op.RolledBack || src == nil || src.State != "serving" || user.Fences.Migration != nil || transfer == nil || transfer.RestoredTo != a.from || a.sends["resume@10.0.0.1"] != 1 || a.sends["restore@10.0.0.1"] != 1 {
			t.Fatalf("TargetGone with failed unacked final did not roll back: status=%s rolledBack=%v err=%v transfer=%v sends=%v", op.Status, op.RolledBack, last, transfer, a.sends)
		}
	})

	t.Run("item7 safety: revertStep with TargetGone and acked final refuses rollback", func(t *testing.T) {
		a := newIsolatedActivation(t, db, 702, "cluster")
		d := &deploymentReconciler{store: db, now: a.now}
		a.stopOnAck = true
		if err := a.tick(d, a.move("fleet", dst)); !errors.Is(err, errStopMove) {
			t.Fatal("move did not reach ack", err)
		}
		op := a.load()
		steps := append([]any{}, op.Steps...)
		lastStep := steps[len(steps)-1].(map[string]any)
		steps[len(steps)-1] = map[string]any{"name": "final-sync-state", "status": "failed", "startedAt": lastStep["startedAt"], "completedAt": a.clock.UnixMilli()}
		steps = append(steps, map[string]any{"name": "rollback:unmount-target", "status": "running", "startedAt": a.clock.UnixMilli()})
		check(db.Journal.PatchOperation(ctx, op.ID, map[string]any{"steps": steps}, &platformstate.OperationFence{Revision: op.Revision, Statuses: []string{"running"}, HasStartedAt: true, StartedAt: op.StartedAt}))

		sm := a.move("fleet", surge.SurgePod{})
		sm.TargetGone = true
		last := a.drive(t, d, sm, 10*time.Minute)
		op = a.load()
		if op.Status != "running" || op.RolledBack != nil || last == nil || last.Error() != "target import still holds state" || a.sends["resume@10.0.0.1"] != 0 {
			t.Fatalf("TargetGone with acked final must refuse rollback: status=%s err=%v sends=%v", op.Status, last, a.sends)
		}
	})

	t.Run("item7 safety: revertStep with TargetGone and failed task with builderAcknowledgment refuses rollback", func(t *testing.T) {
		a := newIsolatedActivation(t, db, 703, "cluster")
		d := &deploymentReconciler{store: db, now: a.now}
		a.stopOnAck = true
		if err := a.tick(d, a.move("fleet", dst)); !errors.Is(err, errStopMove) {
			t.Fatal("move did not reach ack", err)
		}
		taskID := platformstate.MigrationTransferTaskID("mig-"+a.id, "final")
		task, err := db.MigrationTasks.Get(ctx, taskID)
		check(err)
		owner, restarts, expires := "pod-fleet:0", 0, a.clock.Add(time.Hour).UnixMilli()
		running := *task
		running.Status, running.LeaseOwner, running.LeasePod, running.LeaseRestartCount, running.LeaseExpiresAt, running.CompletedAt = "running", &owner, &platformstate.MigrationTransferLeasePod{Name: "fleet", UID: "pod-fleet"}, &restarts, &expires, nil
		check(db.MigrationTasks.Claim(ctx, running, task.Revision, false))
		reason := "late failure after ack"
		check(db.MigrationTasks.Finish(ctx, taskID, platformstate.MigrationTransferClaim{Attempt: running.Attempt, AttemptID: running.AttemptID, LeaseOwner: owner}, a.clock.UnixMilli(), &reason))
		op := a.load()
		steps := append([]any{}, op.Steps...)
		lastStep := steps[len(steps)-1].(map[string]any)
		steps[len(steps)-1] = map[string]any{"name": "final-sync-state", "status": "failed", "startedAt": lastStep["startedAt"], "completedAt": a.clock.UnixMilli()}
		steps = append(steps, map[string]any{"name": "rollback:unmount-target", "status": "running", "startedAt": a.clock.UnixMilli()})
		check(db.Journal.PatchOperation(ctx, op.ID, map[string]any{"steps": steps}, &platformstate.OperationFence{Revision: op.Revision, Statuses: []string{"running"}, HasStartedAt: true, StartedAt: op.StartedAt}))

		sm := a.move("fleet", surge.SurgePod{})
		sm.TargetGone = true
		last := a.drive(t, d, sm, 10*time.Minute)
		op = a.load()
		if op.Status != "running" || op.RolledBack != nil || last == nil || last.Error() != "target import still holds state" || a.sends["resume@10.0.0.1"] != 0 {
			t.Fatalf("TargetGone with failed+acked final must refuse rollback: status=%s err=%v sends=%v", op.Status, last, a.sends)
		}
	})

	newItem8Client := func(a *isolatedActivation, overrideReceipt func(map[string]any)) (*surge.SurgeRuntimeClient, *int) {
		readOnlyCalls := 0
		base := a.client
		client := &surge.SurgeRuntimeClient{
			PrivateKey: base.PrivateKey,
			Transport: registryTransport(func(req *http.Request) (*http.Response, error) {
				pod := a.pods[req.URL.Hostname()]
				if pod == "" {
					pod = "dst"
				}
				gateway, fleetState := strings.CutPrefix(req.URL.Path, heartbeat.FleetStatePath+"/")
				var rsp map[string]any
				status := http.StatusOK
				switch {
				case req.URL.Path == "/health":
					rsp = map[string]any{"status": "ready", "podUid": pod, "rsyncAttemptFencing": true}
				case req.URL.Path == "/surge-ready":
					rsp = map[string]any{
						"openclawUp":      true,
						"handoffReleased": true,
						"prelaunchState":  "serving",
						"terminalTarget": map[string]any{
							"migrationId":       "mig-" + a.id,
							"slug":              a.slug,
							"targetPodUid":      pod,
							"completionStarted": true,
							"processHeld":       false,
						},
					}
				case fleetState:
					rsp = map[string]any{
						"gatewayId":   gateway,
						"podUid":      pod,
						"status":      "ready",
						"version":     "v1",
						"startedAt":   1,
						"customers":   []string{a.slug},
						"migratingIn": []string{a.slug},
						"configuredBuilder": map[string]any{
							"state":      "claimed",
							"generation": 1,
						},
						"openclawProcess": map[string]any{
							"state": "serving",
						},
					}
				case strings.HasPrefix(req.URL.Path, "/finish-rsync-import/"):
					var body map[string]any
					check(json.NewDecoder(req.Body).Decode(&body))
					if body["readBuilderHandoffOnly"] != true {
						return nil, errors.New("expected readBuilderHandoffOnly=true")
					}
					readOnlyCalls++
					op := a.load()
					receipt := map[string]any{
						"uid":                a.uid,
						"slug":               a.slug,
						"migrationId":        "mig-" + a.id,
						"sourceGatewayId":    a.from,
						"gatewayId":          a.to,
						"sourceEpoch":        a.epoch,
						"claimStartedAt":     *op.StartedAt,
						"targetPodUid":       pod,
						"systemConfigCommit": strings.Repeat("b", 40),
						"transferAttemptId":  body["transferAttemptId"],
					}
					if overrideReceipt != nil {
						overrideReceipt(receipt)
					}
					rsp = map[string]any{
						"imported":       true,
						"migrationId":    "mig-" + a.id,
						"slug":           a.slug,
						"builderHandoff": receipt,
					}
				default:
					return base.Transport.RoundTrip(req)
				}
				rec := httptest.NewRecorder()
				rec.WriteHeader(status)
				check(json.NewEncoder(rec).Encode(rsp))
				return rec.Result(), nil
			}),
		}
		return client, &readOnlyCalls
	}

	giveUp := func(a *isolatedActivation) {
		task, err := db.MigrationTasks.Get(ctx, platformstate.MigrationTransferTaskID("mig-"+a.id, "final"))
		check(err)
		reason := "controller stopped during transfer"
		check(db.MigrationTasks.Finish(ctx, task.ID, platformstate.MigrationTransferClaim{Attempt: task.Attempt, AttemptID: task.AttemptID, LeaseOwner: *task.LeaseOwner}, a.now().UnixMilli(), &reason))
	}

	t.Run("item8: recoverTransfer recovers builderAcknowledgment when TerminalTarget is set after check failure", func(t *testing.T) {
		a := newIsolatedActivation(t, db, 801, "cluster")
		d := &deploymentReconciler{store: db, now: a.now, namespace: "ns", env: map[string]string{"POD_NAME": "fleet", "POD_UID": "pod-fleet"}, k8s: kube.NewClient("ns", &controllerPodObservation{status: 200, uid: "pod-fleet", restart: 0})}
		a.stopFinal = true
		if err := a.tick(d, a.move("fleet", dst)); !errors.Is(err, errStopMove) {
			t.Fatal("move did not leave final running", err)
		}
		taskID := platformstate.MigrationTransferTaskID("mig-"+a.id, "final")
		origTask, err := db.MigrationTasks.Get(ctx, taskID)
		check(err)
		if origTask.Status != "running" || a.load().SchedulerHandoff["builderAcknowledgment"] != nil {
			t.Fatal("expected running final task with nil ack")
		}

		client, readOnlyCalls := newItem8Client(a, nil)
		d.surge = client
		sm := a.move("fleet", dst)
		sm.Worker.Client = client
		sm.Worker.Recover = d.recoverTransfer

		last := a.drive(t, d, sm, time.Hour)
		op := a.load()
		afterTask, err := db.MigrationTasks.Get(ctx, taskID)
		check(err)
		ack, _ := op.SchedulerHandoff["builderAcknowledgment"].(map[string]any)
		if *readOnlyCalls != 1 || op.Status != "succeeded" || op.CutoverCommittedAt == nil || afterTask.Status != "succeeded" || afterTask.Attempt != 1 || afterTask.AttemptID != origTask.AttemptID || ack["transferAttemptId"] != origTask.AttemptID || a.sends["finish-rsync-import-final"] != 1 {
			t.Fatalf("expected ACK recovery and single-attempt commit: readOnlyCalls=%d status=%s task=%s attempt=%d finishSends=%d last=%v ack=%v", *readOnlyCalls, op.Status, afterTask.Status, afterTask.Attempt, a.sends["finish-rsync-import-final"], last, ack)
		}
	})

	t.Run("item8 safety: recoverTransfer rejects mismatched receipt and keeps task running", func(t *testing.T) {
		a := newIsolatedActivation(t, db, 802, "cluster")
		d := &deploymentReconciler{store: db, now: a.now, namespace: "ns", env: map[string]string{"POD_NAME": "fleet", "POD_UID": "pod-fleet"}, k8s: kube.NewClient("ns", &controllerPodObservation{status: 200, uid: "pod-fleet", restart: 0})}
		a.stopFinal = true
		if err := a.tick(d, a.move("fleet", dst)); !errors.Is(err, errStopMove) {
			t.Fatal("move did not leave final running", err)
		}
		taskID := platformstate.MigrationTransferTaskID("mig-"+a.id, "final")
		origTask, err := db.MigrationTasks.Get(ctx, taskID)
		check(err)

		client, readOnlyCalls := newItem8Client(a, func(receipt map[string]any) {
			receipt["transferAttemptId"] = "wrong-attempt-id"
		})
		d.surge = client
		recErr := d.recoverTransfer(ctx, *origTask, dst)
		if recErr == nil || *readOnlyCalls != 1 {
			t.Fatalf("expected mismatched receipt rejection: err=%v calls=%d", recErr, *readOnlyCalls)
		}
		afterTask, err := db.MigrationTasks.Get(ctx, taskID)
		check(err)
		if afterTask.Status != "running" || a.load().SchedulerHandoff["builderAcknowledgment"] != nil {
			t.Fatalf("task or ack mutated on invalid receipt: task=%s ack=%v", afterTask.Status, a.load().SchedulerHandoff["builderAcknowledgment"])
		}
	})

	t.Run("item8 safety: recoverTransfer refuses when another live controller owns task", func(t *testing.T) {
		a := newIsolatedActivation(t, db, 803, "cluster")
		d := &deploymentReconciler{store: db, now: a.now, namespace: "ns", env: map[string]string{"POD_NAME": "fleet-2", "POD_UID": "pod-fleet-2"}, k8s: kube.NewClient("ns", &controllerPodObservation{status: 200, uid: "pod-fleet", restart: 0})}
		a.stopFinal = true
		if err := a.tick(d, a.move("fleet", dst)); !errors.Is(err, errStopMove) {
			t.Fatal("move did not leave final running", err)
		}
		taskID := platformstate.MigrationTransferTaskID("mig-"+a.id, "final")
		origTask, err := db.MigrationTasks.Get(ctx, taskID)
		check(err)

		client, readOnlyCalls := newItem8Client(a, nil)
		d.surge = client
		recErr := d.recoverTransfer(ctx, *origTask, dst)
		if recErr == nil || recErr.Error() != "previous controller still owns transfer" || *readOnlyCalls != 0 {
			t.Fatalf("expected refusal while another controller owns task: err=%v calls=%d", recErr, *readOnlyCalls)
		}
	})

	for i, status := range []string{"running", "failed"} {
		t.Run("item8: readBuilderTargetHealth recovers ACK when TerminalTarget is already set on target after a "+status+" attempt", func(t *testing.T) {
			a := newIsolatedActivation(t, db, 804+4*i, "cluster")
			d := &deploymentReconciler{store: db, now: a.now, namespace: "ns", env: map[string]string{"POD_NAME": "fleet", "POD_UID": "pod-fleet"}, k8s: kube.NewClient("ns", &controllerPodObservation{status: 200, uid: "pod-fleet", restart: 0})}
			a.stopFinal = true
			if err := a.tick(d, a.move("fleet", dst)); !errors.Is(err, errStopMove) {
				t.Fatal("move did not leave final running", err)
			}
			if status == "failed" {
				giveUp(a)
			}
			var state migration.MoveState
			check(db.Transaction(ctx, platformstate.TransactionOptions{ReadOnly: true, Label: "test.read"}, func(tx *platformstate.Store) error {
				var e error
				state, e = migration.ReadMove(ctx, tx, a.load())
				return e
			}))
			client, readOnlyCalls := newItem8Client(a, nil)
			d.surge = client
			_, hErr := d.readBuilderTargetHealth(ctx, dst, state)
			if *readOnlyCalls != 1 {
				t.Fatalf("expected readBuilderTargetHealth to query readBuilderHandoffOnly once: calls=%d err=%v", *readOnlyCalls, hErr)
			}
			taskID := platformstate.MigrationTransferTaskID("mig-"+a.id, "final")
			afterTask, err := db.MigrationTasks.Get(ctx, taskID)
			check(err)
			op := a.load()
			if afterTask.Status != "succeeded" || op.SchedulerHandoff["builderAcknowledgment"] == nil {
				t.Fatalf("expected persisted ack and succeeded task: task=%s ack=%v err=%v", afterTask.Status, op.SchedulerHandoff["builderAcknowledgment"], hErr)
			}
		})
	}

	t.Run("a receipt is not recorded once the move started to roll back", func(t *testing.T) {
		a := newIsolatedActivation(t, db, 809, "cluster")
		d := &deploymentReconciler{store: db, now: a.now, namespace: "ns", env: map[string]string{"POD_NAME": "fleet", "POD_UID": "pod-fleet"}, k8s: kube.NewClient("ns", &controllerPodObservation{status: 200, uid: "pod-fleet", restart: 0})}
		a.stopFinal = true
		if err := a.tick(d, a.move("fleet", dst)); !errors.Is(err, errStopMove) {
			t.Fatal("move did not leave final running", err)
		}
		giveUp(a)
		task, err := db.MigrationTasks.Get(ctx, platformstate.MigrationTransferTaskID("mig-"+a.id, "final"))
		check(err)
		d.surge, _ = newItem8Client(a, func(map[string]any) {
			op := a.load()
			steps := append(op.Steps, map[string]any{"name": "rollback:unmount-target", "status": "running", "startedAt": a.now().UnixMilli()})
			check(db.Journal.PatchOperation(ctx, op.ID, map[string]any{"steps": steps}, &platformstate.OperationFence{Revision: op.Revision}))
		})
		if err := d.useFinishedImport(ctx, *task, dst); err == nil {
			t.Fatal("the receipt was accepted during a rollback")
		}
		after, err := db.MigrationTasks.Get(ctx, task.ID)
		check(err)
		if op := a.load(); !migration.RollingBack(op) || after.Status != "failed" || op.SchedulerHandoff["builderAcknowledgment"] != nil {
			t.Fatal("the rollback was not left alone", after.Status, op.Steps)
		}
	})

	for i, during := range []bool{false, true} {
		name := "before"
		if during {
			name = "while"
		}
		t.Run("a retried final transfer starts no new attempt when the move starts to roll back "+name+" the target is asked for its receipt", func(t *testing.T) {
			a := newIsolatedActivation(t, db, 810+i, "cluster")
			d := &deploymentReconciler{store: db, now: a.now, namespace: "ns", env: map[string]string{"POD_NAME": "fleet", "POD_UID": "pod-fleet"}, k8s: kube.NewClient("ns", &controllerPodObservation{status: 200, uid: "pod-fleet", restart: 0})}
			a.stopFinal = true
			if err := a.tick(d, a.move("fleet", dst)); !errors.Is(err, errStopMove) {
				t.Fatal("move did not leave final running", err)
			}
			giveUp(a)
			task, err := db.MigrationTasks.Get(ctx, platformstate.MigrationTransferTaskID("mig-"+a.id, "final"))
			check(err)
			rollBack := func() {
				op := a.load()
				steps := append(op.Steps, map[string]any{"name": "rollback:unmount-target", "status": "running", "startedAt": a.now().UnixMilli()})
				check(db.Journal.PatchOperation(ctx, op.ID, map[string]any{"steps": steps}, &platformstate.OperationFence{Revision: op.Revision}))
			}
			var state migration.MoveState
			check(db.Transaction(ctx, platformstate.TransactionOptions{ReadOnly: true, Label: "test.read"}, func(tx *platformstate.Store) error {
				var e error
				state, e = migration.ReadMove(ctx, tx, a.load())
				return e
			}))
			asked := false
			d.surge = &surge.SurgeRuntimeClient{PrivateKey: a.client.PrivateKey, Transport: registryTransport(func(*http.Request) (*http.Response, error) {
				asked = true
				rollBack()
				rec := httptest.NewRecorder()
				rec.WriteHeader(http.StatusNotFound)
				rec.WriteString(`{"error":"Builder handoff acknowledgment unavailable"}`)
				return rec.Result(), nil
			})}
			if !during {
				rollBack()
			}
			worker := migration.TransferWorker{DB: db, Client: d.surge, Now: a.now, Pod: platformstate.MigrationTransferLeasePod{Name: "fleet", UID: "pod-fleet"},
				Check:    func(context.Context, migration.HandoffRequest) error { return nil },
				Recover:  func(context.Context, platformstate.MigrationTransferTask, surge.SurgePod) error { return nil },
				Finished: d.useFinishedImport,
				PrepareStores: func(context.Context, migration.HandoffRequest, func(context.Context) error) ([]migration.SourceAnchor, error) {
					return nil, errStopMove
				}}
			if err := worker.Run(ctx, state.Request, surge.SurgePod{}, dst, "final"); err == nil || asked != during {
				t.Fatal("the transfer did not stop as expected", err, asked)
			}
			after, err := db.MigrationTasks.Get(ctx, task.ID)
			check(err)
			if after.Status != "failed" || after.Attempt != task.Attempt || after.Revision != task.Revision {
				t.Fatal("a new attempt was started during a rollback", after.Status, after.Attempt)
			}
		})
	}

	for i, tc := range []struct {
		name             string
		failed, finished bool
		attempts         int
	}{
		{"uses an import the target finished before the controller stopped listening", false, true, 1},
		{"uses a finished import after the controller gave the attempt up", true, true, 1},
		{"starts a new attempt when the target holds no finished import", false, false, 2},
	} {
		t.Run("a retried final transfer "+tc.name, func(t *testing.T) {
			a := newIsolatedActivation(t, db, 805+i, "cluster")
			d := &deploymentReconciler{store: db, now: a.now, namespace: "ns", env: map[string]string{"POD_NAME": "fleet", "POD_UID": "pod-fleet"}, k8s: kube.NewClient("ns", &controllerPodObservation{status: 200, uid: "pod-fleet", restart: 0})}
			a.stopFinal = true
			if err := a.tick(d, a.move("fleet", dst)); !errors.Is(err, errStopMove) {
				t.Fatal("move did not leave final running", err)
			}
			if tc.failed {
				giveUp(a)
			}
			receipts, _ := newItem8Client(a, nil)
			d.surge = &surge.SurgeRuntimeClient{PrivateKey: a.client.PrivateKey, Transport: registryTransport(func(req *http.Request) (*http.Response, error) {
				rec := httptest.NewRecorder()
				switch {
				case req.URL.Path == "/surge-ready":
					check(json.NewEncoder(rec).Encode(map[string]any{"openclawUp": true, "handoffReleased": true}))
				case strings.HasPrefix(req.URL.Path, heartbeat.FleetStatePath+"/"):
					check(json.NewEncoder(rec).Encode(map[string]any{"gatewayId": a.to, "podUid": "dst", "status": "ready", "version": "v1", "startedAt": 1, "customers": []string{}, "migratingIn": []string{}}))
				case strings.HasPrefix(req.URL.Path, "/finish-rsync-import/"):
					raw, err := io.ReadAll(req.Body)
					check(err)
					var body map[string]any
					check(json.Unmarshal(raw, &body))
					req.Body = io.NopCloser(bytes.NewReader(raw))
					if body["readBuilderHandoffOnly"] != true {
						return a.client.Transport.RoundTrip(req)
					}
					if tc.finished {
						return receipts.Transport.RoundTrip(req)
					}
					rec.WriteHeader(http.StatusNotFound)
					rec.WriteString(`{"error":"Builder handoff acknowledgment unavailable"}`)
				default:
					return receipts.Transport.RoundTrip(req)
				}
				return rec.Result(), nil
			})}
			sm := a.move("fleet", dst)
			sm.Worker.Client, sm.Worker.Recover, sm.Worker.Finished = d.surge, d.recoverTransfer, d.useFinishedImport
			last := a.drive(t, d, sm, time.Hour)
			op := a.load()
			task, err := db.MigrationTasks.Get(ctx, platformstate.MigrationTransferTaskID("mig-"+a.id, "final"))
			check(err)
			if gw, ok := a.served(); op.Status != "succeeded" || !ok || gw != a.to || task.Status != "succeeded" || task.Attempt != tc.attempts || a.sends["finish-rsync-import-final"] != tc.attempts {
				t.Fatal("the retried transfer did not finish as expected", op.Status, last, gw, task.Status, task.Attempt, a.sends)
			}
		})
	}
}

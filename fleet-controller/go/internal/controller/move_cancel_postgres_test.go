package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/loops"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

const (
	cancelledBeforeStart = "migration cancelled by an operator before it started"
	cancelledRolledBack  = "migration cancelled by an operator before the final copy; source retained"
)

func observedPods(pods map[string][]string, before func()) func(context.Context, string) (kube.GatewayPodDiagnostics, error) {
	if pods == nil {
		return nil
	}
	return func(_ context.Context, id string) (kube.GatewayPodDiagnostics, error) {
		if before != nil {
			before()
		}
		uids, ok := pods[id]
		if !ok {
			return kube.GatewayPodDiagnostics{Status: kube.PodStatusUnknown}, errors.New("unexpected gateway observation " + id)
		}
		d := kube.GatewayPodDiagnostics{Status: kube.PodStatusMissing, Pods: []kube.GatewayPodDiagnostic{}}
		for _, uid := range uids {
			d.Pods = append(d.Pods, kube.GatewayPodDiagnostic{Name: uid, UID: &uid, Phase: "Running", ReadyContainers: 2, TotalContainers: 2})
			d.TotalPods++
			d.ReadyPods++
			d.Status = kube.PodStatusReady
		}
		return d, nil
	}
}

func (a *isolatedActivation) cancelWith(t *testing.T, observe func(context.Context, string) (kube.GatewayPodDiagnostics, error), want int) map[string]any {
	t.Helper()
	srv := adminapi.NewServer(adminapi.ServerDeps{Store: a.db, Now: a.now, ObserveGatewayPods: observe,
		Identity: adminapi.IdentityProviderFunc{Fn: func(context.Context, string) (adminapi.VerifiedIdentity, error) {
			return adminapi.VerifiedIdentity{OwnerID: "fixture", Operator: true, OperatorOnly: true}, nil
		}}})
	defer func() { a.check(srv.Shutdown(context.Background())) }()
	var out map[string]any
	a.check(json.Unmarshal([]byte(a.call(t, srv, "/api/admin/operations/"+a.id+"/cancel", map[string]any{"reason": "operator fixture"}, want)), &out))
	return out
}

func (a *isolatedActivation) cancel(t *testing.T, pods map[string][]string, want int) map[string]any {
	t.Helper()
	return a.cancelWith(t, observedPods(pods, nil), want)
}

func (a *isolatedActivation) refused(t *testing.T, pods map[string][]string, code string) {
	t.Helper()
	before := a.load()
	out := a.cancel(t, pods, http.StatusConflict)
	if out["reasonCode"] != code {
		t.Fatal("unexpected refusal", out)
	}
	if after := a.load(); after.Revision != before.Revision {
		t.Fatal("a refused cancel changed the operation", after.Status, after.Steps)
	}
}

func (a *isolatedActivation) hook(fn func(*http.Request)) {
	inner := a.client
	a.client = &surge.SurgeRuntimeClient{PrivateKey: inner.PrivateKey, Transport: registryTransport(func(req *http.Request) (*http.Response, error) {
		fn(req)
		return a.serve(req)
	})}
}

func (a *isolatedActivation) parkWithoutResume(t *testing.T, d *deploymentReconciler, target surge.SurgePod) error {
	t.Helper()
	metrics := adminapi.NewMetricsRegistry()
	var last error
	for deadline := a.clock.Add(6 * time.Hour); a.clock.Before(deadline); a.clock = a.clock.Add(time.Minute) {
		if err := a.tick(d, a.move("fleet", target)); err != nil {
			last = err
		}
		a.check(d.observeStalls(t.Context(), metrics))
		_, err := loops.RunStuckOpReaperTick(t.Context(), loops.ReaperDeps{Store: a.db, Now: a.now})
		a.check(err)
		if op := a.load(); op.StallPark != nil && op.StallPark["resumedAt"] == nil {
			return last
		}
	}
	t.Fatal("the move never parked", last)
	return last
}

func (a *isolatedActivation) assertRolledBack(t *testing.T, message string) {
	t.Helper()
	ctx := t.Context()
	op := a.load()
	if op.Status != "failed" || op.RolledBack == nil || !*op.RolledBack || op.CutoverCommittedAt != nil || op.Error == nil || *op.Error != message {
		t.Fatal("the cancel did not end the move", op.Status, op.Error, op.RolledBack)
	}
	user, err := a.db.Users.Get(ctx, a.uid)
	a.check(err)
	dst, err := a.db.Gateways.GetAssignment(ctx, a.to, a.uid)
	a.check(err)
	if gw, ok := a.served(); !ok || gw != a.from || dst != nil || user.Fences.Migration != nil || user.Gateway.GatewayID != a.from {
		t.Fatal("the user is not serving on the source with the migration fence cleared", gw, dst, user.Fences.Migration)
	}
	if a.sends["finish-rsync-import-final"] != 0 || a.sends["prepare-rsync-import-final"] != 0 {
		t.Fatal("a cancelled move ran its final copy", a.sends)
	}
}

func newSharedToShared(t *testing.T, db *platformstate.Store, n int) *isolatedActivation {
	ctx := t.Context()
	a := &isolatedActivation{t: t, db: db, slug: fmt.Sprintf("cancel-%d", n), from: "shared-a", to: "shared-b", epoch: n, sends: map[string]int{}, pods: map[string]string{"10.0.0.1": "src", "10.0.0.2": "dst"}, clock: time.Now()}
	a.uid = "user-" + a.slug
	agent := "octogee-" + a.slug + "-coach"
	a.check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: a.uid, CreatedAt: 1}))
	a.check(db.Users.Admit(ctx, a.uid, platformstate.AdmitUserInput{Slug: a.slug, Persona: map[string]any{"name": "Fixture"}, CreatedAt: 1, ProvisioningStartedAt: 2}))
	a.check(db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: a.from, UID: a.uid, Slug: a.slug, Source: "onboarding", State: "serving", Epoch: a.epoch, CreatedAt: 100, UpdatedAt: 100}))
	a.check(db.Users.Patch(ctx, a.uid, map[string]any{"openclaw": map[string]any{"status": "complete"}, "gateway": map[string]any{"gatewayId": a.from, "gatewayAssignedAt": 100}}, nil))
	a.check(db.AgentStores.Put(ctx, a.uid, platformstate.AgentStoreRecord{Kind: "agent", AgentID: agent, GatewayID: &a.from, AssignmentEpoch: &a.epoch, StoreID: fmt.Sprintf("12345678-1234-1234-1234-%012d", n), Schema: fmt.Sprintf("agent_cancel_%d", n), RecordedAt: 100}))
	id, err := db.Journal.EnqueueOperation(ctx, map[string]any{"kind": "migrate-user", "status": "pending", "createdAt": 100, "createdBy": "fixture", "inputUid": a.uid, "gatewayId": a.to, "input": map[string]any{"uid": a.uid, "userSlug": a.slug, "fromGatewayId": a.from, "toGatewayId": a.to}, "steps": []any{}})
	a.check(err)
	a.id = id
	a.client = &surge.SurgeRuntimeClient{PrivateKey: testFleetKey(t), Transport: registryTransport(a.serve)}
	return a
}

func TestPostgresCancelUncommittedMove(t *testing.T) {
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
	schema := fmt.Sprintf("go_fleet_cancel_%d", time.Now().UnixNano())
	_, err = platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema, DeploymentTargetID: "fleet-fixture"})
	check(err)
	defer func() { _, err := pool.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE"); check(err) }()
	db := platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema})
	boot := deploymentReconciler{store: db, now: time.Now}
	artifact := map[string]any{"imageRepository": "reg/octogee-gateway", "imageTag": "build", "profileImages": map[string]any{"isolated": map[string]any{"imageRepository": "reg/octogee-gateway-builder", "imageTag": "build"}}}
	for _, id := range []string{"shared-a", "shared-b"} {
		check(db.Gateways.CreateRoot(ctx, map[string]any{"gatewayId": id, "createdAt": 100, "createdBy": "fixture", "updatedAt": 100, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard"}))
		check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{GatewayID: id, Release: 1, CreatedAt: 100, CreatedBy: "fixture", Payload: artifact, PayloadHash: helm.CanonicalFingerprint(artifact)}))
		root, err := db.Gateways.GetRoot(ctx, id)
		check(err)
		replicas := 1
		opts := helm.UpsertInstanceOpts{GatewayID: id, ImageTag: "build", ImageRepository: "reg/octogee-gateway", Replicas: &replicas}
		check(boot.recordDeployment(ctx, *root, opts, false))
		check(boot.recordDeployment(ctx, *root, opts, true))
	}
	target := isolatedPod("dst", "10.0.0.2")
	replacement := isolatedPod("dst-2", "10.0.0.4")
	both := func(a *isolatedActivation, src, dst string) map[string][]string {
		return map[string][]string{a.from: {src}, a.to: {dst}}
	}

	t.Run("an activation whose target pod was replaced before quiescence is stuck until cancelled, then rolls back and can be activated again", func(t *testing.T) {
		a := newIsolatedActivation(t, db, 101, "cluster")
		d := &deploymentReconciler{store: db, now: a.now}
		a.stopAt = "wait-for-active-work"
		if err := a.tick(d, a.move("fleet", target)); !errors.Is(err, errStopMove) {
			t.Fatal("the move did not reach the source drain", err)
		}
		last := a.parkWithoutResume(t, d, replacement)
		if op := a.load(); op.Status != "running" || last == nil || last.Error() != "migration checkpoint mismatch" {
			t.Fatal("expected the stuck activation", op.Status, last)
		}
		if gw, ok := a.served(); !ok || gw != a.from {
			t.Fatal("the user should still be served on the source", gw)
		}
		a.cancel(t, both(a, "src", "dst-2"), http.StatusAccepted)
		a.drive(t, d, a.move("fleet", replacement), time.Hour)
		a.assertRolledBack(t, cancelledRolledBack)
		if a.sends["unmount-"+a.to+"@10.0.0.4"] != 1 || a.sends["unmount-"+a.to+"@10.0.0.2"] != 0 {
			t.Fatal("the rollback did not release the current target pod only", a.sends)
		}
		a.failActivation(t)
		a.reactivate(t, d)
	})

	t.Run("a quiesced move between shared gateways rolls back to the source and a second cancel changes nothing", func(t *testing.T) {
		a := newSharedToShared(t, db, 102)
		d := &deploymentReconciler{store: db, now: a.now}
		a.stopAt = "flush-source"
		if err := a.tick(d, a.move("fleet", target)); !errors.Is(err, errStopMove) {
			t.Fatal("the move did not reach the flush", err)
		}
		first := a.cancel(t, both(a, "src", "dst"), http.StatusAccepted)
		pending := a.load()
		if again := a.cancel(t, both(a, "src", "dst"), http.StatusAccepted); fmt.Sprint(again) != fmt.Sprint(first) || a.load().Revision != pending.Revision {
			t.Fatal("a second cancel during the rollback answered differently or wrote", first, again)
		}
		a.drive(t, d, a.move("fleet", target), time.Hour)
		a.assertRolledBack(t, cancelledRolledBack)
		transfer, err := db.ScheduleTransfers.Get(ctx, a.uid, "mig-"+a.id)
		check(err)
		if transfer == nil || transfer.RestoredTo != a.from || a.sends["restore@10.0.0.1"] != 1 || a.sends["resume@10.0.0.1"] != 1 || a.sends["unmount-"+a.to+"@10.0.0.2"] != 1 {
			t.Fatal("the source was not resumed with its schedules, or the target kept the copy", transfer, a.sends)
		}
		done := a.load()
		if again := a.cancel(t, both(a, "src", "dst"), http.StatusAccepted); fmt.Sprint(again) != fmt.Sprint(first) || a.load().Revision != done.Revision {
			t.Fatal("a second cancel after the rollback answered differently or wrote", first, again)
		}
	})

	for i, runtime := range []string{"cluster", "gce-vm"} {
		t.Run("a quiesced activation to an isolated "+runtime+" target rolls back to the source", func(t *testing.T) {
			a := newIsolatedActivation(t, db, 103+i, runtime)
			d := &deploymentReconciler{store: db, now: a.now}
			a.stopAt = "flush-source"
			if err := a.tick(d, a.move("fleet", target)); !errors.Is(err, errStopMove) {
				t.Fatal("the move did not reach the flush", err)
			}
			pods := both(a, "src", "dst")
			if runtime == "gce-vm" {
				delete(pods, a.to)
			}
			a.cancel(t, pods, http.StatusAccepted)
			a.drive(t, d, a.move("fleet", target), time.Hour)
			a.assertRolledBack(t, cancelledRolledBack)
			transfer, err := db.ScheduleTransfers.Get(ctx, a.uid, "mig-"+a.id)
			check(err)
			if transfer == nil || transfer.RestoredTo != a.from || a.sends["restore@10.0.0.1"] != 1 || a.sends["resume@10.0.0.1"] != 1 || a.sends["unmount-"+a.to+"@10.0.0.2"] != 1 || a.sends["resume@10.0.0.2"] != 0 {
				t.Fatal("the source was not resumed with its schedules, or the target kept the copy", transfer, a.sends)
			}
		})
	}

	t.Run("a pending move ends without any gateway call", func(t *testing.T) {
		a := newIsolatedActivation(t, db, 105, "cluster")
		first := a.cancel(t, map[string][]string{}, http.StatusAccepted)
		op := a.load()
		if op.Status != "failed" || op.Error == nil || *op.Error != cancelledBeforeStart || op.StartedAt != nil || len(a.sends) != 0 {
			t.Fatal("the pending move did not end cleanly", op.Status, op.Error, a.sends)
		}
		if gw, ok := a.served(); !ok || gw != a.from {
			t.Fatal("the user is not serving on the source", gw)
		}
		if again := a.cancel(t, map[string][]string{}, http.StatusAccepted); fmt.Sprint(again) != fmt.Sprint(first) || a.load().Revision != op.Revision {
			t.Fatal("a second cancel answered differently or wrote", first, again)
		}
		d := &deploymentReconciler{store: db, now: a.now}
		a.drive(t, d, a.move("fleet", target), 10*time.Minute)
		if len(a.sends) != 0 {
			t.Fatal("the controller ran a cancelled move", a.sends)
		}
		a.failActivation(t)
		a.reactivate(t, d)
	})

	t.Run("a committed move is refused and finishes forward", func(t *testing.T) {
		a := newIsolatedActivation(t, db, 106, "cluster")
		d := &deploymentReconciler{store: db, now: a.now}
		a.stopCommit = true
		if err := a.tick(d, a.move("fleet", target)); !errors.Is(err, errStopMove) {
			t.Fatal("the move did not reach the commit", err)
		}
		a.refused(t, both(a, "src", "dst"), "move-committed")
		a.drive(t, d, a.move("fleet", target), time.Hour)
		if op := a.load(); op.Status != "succeeded" {
			t.Fatal("the committed move did not finish", op.Status, op.Error)
		}
		if gw, ok := a.served(); !ok || gw != a.to {
			t.Fatal("the user is not served on the target", gw)
		}
		a.refused(t, both(a, "src", "dst"), "operation-finished")
	})

	t.Run("a move whose final copy has started is refused", func(t *testing.T) {
		a := newIsolatedActivation(t, db, 107, "cluster")
		d := &deploymentReconciler{store: db, now: a.now}
		a.stopAt = "final-sync-state"
		if err := a.tick(d, a.move("fleet", target)); !errors.Is(err, errStopMove) {
			t.Fatal("the move did not reach the final copy", err)
		}
		a.refused(t, both(a, "src", "dst"), "final-copy-started")
	})

	t.Run("a quiesced move whose source pod was replaced is refused", func(t *testing.T) {
		a := newSharedToShared(t, db, 108)
		d := &deploymentReconciler{store: db, now: a.now}
		a.stopAt = "flush-source"
		if err := a.tick(d, a.move("fleet", target)); !errors.Is(err, errStopMove) {
			t.Fatal("the move did not reach the flush", err)
		}
		a.refused(t, both(a, "src-2", "dst"), "source-replaced-after-quiesce")
		a.refused(t, nil, "pods-unobserved")
	})

	t.Run("a move whose target has no pod is refused", func(t *testing.T) {
		a := newSharedToShared(t, db, 109)
		d := &deploymentReconciler{store: db, now: a.now}
		a.stopAt = "pre-sync-state"
		if err := a.tick(d, a.move("fleet", target)); !errors.Is(err, errStopMove) {
			t.Fatal("the move did not reach the pre copy", err)
		}
		a.refused(t, map[string][]string{a.from: {"src"}, a.to: {}}, "target-pod-missing")
	})

	t.Run("a cancel during a running copy is refused", func(t *testing.T) {
		a := newSharedToShared(t, db, 110)
		d := &deploymentReconciler{store: db, now: a.now}
		fired := false
		a.hook(func(req *http.Request) {
			if !fired && strings.HasPrefix(req.URL.Path, "/prepare-rsync-import") {
				fired = true
				a.refused(t, both(a, "src", "dst"), "transfer-in-flight")
			}
		})
		a.drive(t, d, a.move("fleet", target), time.Hour)
		if op := a.load(); !fired || a.sends["flush@10.0.0.1"] != 1 || a.sends["finish-rsync-import-pre"] != 1 {
			t.Fatal("the refused cancel disturbed the move", fired, op.Status, a.sends)
		}
	})

	t.Run("a cancel during the move's own rollback is refused", func(t *testing.T) {
		a := newIsolatedActivation(t, db, 111, "cluster")
		d := &deploymentReconciler{store: db, now: a.now}
		a.stopAt = "flush-source"
		if err := a.tick(d, a.move("fleet", target)); !errors.Is(err, errStopMove) {
			t.Fatal("the move did not reach the flush", err)
		}
		fired := false
		a.hook(func(req *http.Request) {
			if !fired && strings.HasPrefix(req.URL.Path, "/unmount") {
				fired = true
				a.refused(t, both(a, "src", "dst-2"), "rollback-in-progress")
			}
		})
		a.drive(t, d, a.move("fleet", replacement), time.Hour)
		if op := a.load(); !fired || op.Error == nil || *op.Error != "isolated target pod replaced before cutover; source retained" {
			t.Fatal("the move's own rollback changed", fired, op.Error)
		}
	})

	t.Run("a return that has started is refused", func(t *testing.T) {
		uid := "user-cancel-return"
		check(db.Gateways.CreateRoot(ctx, map[string]any{"gatewayId": "gw-cancel-return", "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "isolated", "imageProfile": "isolated", "ownerUid": uid, "builderSlug": "cancel-return", "sizingTier": "s", "sizingProfile": "small", "builderAccess": map[string]any{"controlUiEnabled": true}, "allocation": map[string]any{"leaseId": "lease", "generation": 1, "claimedByUid": uid}}))
		id, err := db.Journal.EnqueueOperation(ctx, map[string]any{"kind": "migrate-user", "status": "running", "createdAt": 100, "startedAt": 200, "createdBy": "fixture", "inputUid": uid, "gatewayId": "shared-a", "input": map[string]any{"uid": uid, "userSlug": "cancel-return", "fromGatewayId": "gw-cancel-return", "toGatewayId": "shared-a"}, "steps": []any{map[string]any{"name": "keys-sync-state", "status": "running", "startedAt": 200}}, "output": map[string]any{"sharedMoveVersion": "1", "sourcePodUid": "ret"}, "schedulerHandoff": map[string]any{"uid": uid}})
		check(err)
		a := &isolatedActivation{t: t, db: db, id: id, uid: uid, from: "gw-cancel-return", to: "shared-a", clock: time.Now()}
		a.refused(t, map[string][]string{a.from: {"ret"}, a.to: {"src"}}, "return-in-flight")
	})

	t.Run("an operation that is not a move is refused", func(t *testing.T) {
		id, err := db.Journal.EnqueueOperation(ctx, map[string]any{"kind": "restart-gateway", "status": "pending", "createdAt": 100, "createdBy": "fixture", "gatewayId": "shared-a", "input": map[string]any{"gatewayId": "shared-a"}, "steps": []any{}})
		check(err)
		a := &isolatedActivation{t: t, db: db, id: id, clock: time.Now()}
		a.refused(t, map[string][]string{}, "not-a-move")
	})

	t.Run("a cancel read just before the commit loses to the commit", func(t *testing.T) {
		a := newIsolatedActivation(t, db, 112, "cluster")
		d := &deploymentReconciler{store: db, now: a.now}
		a.stopAt = "flush-source"
		if err := a.tick(d, a.move("fleet", target)); !errors.Is(err, errStopMove) {
			t.Fatal("the move did not reach the flush", err)
		}
		committed := false
		commit := func() {
			for i := 0; !committed && i < 10; i++ {
				a.clock = a.clock.Add(time.Minute)
				_ = a.tick(d, a.move("fleet", target))
				committed = a.load().CutoverCommittedAt != nil
			}
		}
		out := a.cancelWith(t, observedPods(both(a, "src", "dst"), commit), http.StatusConflict)
		if !committed || out["reasonCode"] != "operation-changed" {
			t.Fatal("expected the commit to win", committed, out)
		}
		a.drive(t, d, a.move("fleet", target), time.Hour)
		if op := a.load(); op.Status != "succeeded" || op.RolledBack != nil && *op.RolledBack {
			t.Fatal("the commit did not win", op.Status, op.Error)
		}
		if gw, ok := a.served(); !ok || gw != a.to || a.sends["unmount-"+a.to+"@10.0.0.2"] != 0 {
			t.Fatal("the committed move was disturbed", gw, a.sends)
		}
	})

	t.Run("a cancel recorded while a tick is flushing the source wins before the final copy", func(t *testing.T) {
		a := newSharedToShared(t, db, 113)
		d := &deploymentReconciler{store: db, now: a.now}
		fired := false
		a.hook(func(req *http.Request) {
			if !fired && strings.HasPrefix(req.URL.Path, "/flush") {
				fired = true
				a.cancel(t, both(a, "src", "dst"), http.StatusAccepted)
			}
		})
		a.drive(t, d, a.move("fleet", target), time.Hour)
		if !fired {
			t.Fatal("the flush was never reached")
		}
		a.assertRolledBack(t, cancelledRolledBack)
		if a.sends["resume@10.0.0.1"] != 1 || a.sends["restore@10.0.0.1"] != 1 {
			t.Fatal("the source was not resumed with its schedules", a.sends)
		}
	})
}

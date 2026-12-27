package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/loops"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

const (
	cancelledBeforeStart      = "migration cancelled by an operator before it started"
	cancelledRolledBack       = "migration cancelled by an operator before the final copy; source retained"
	cancelledUncommittedFinal = "migration cancelled by an operator before cutover; source retained"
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

func (a *isolatedActivation) parkWithoutResume(t *testing.T, d *deploymentReconciler, sm migration.SharedMove) error {
	t.Helper()
	metrics := adminapi.NewMetricsRegistry()
	var last error
	for deadline := a.clock.Add(6 * time.Hour); a.clock.Before(deadline); a.clock = a.clock.Add(time.Minute) {
		if err := a.tick(d, sm); err != nil {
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
	return newMoveBetween(t, db, n, "shared-a", "shared-b")
}

func newMoveBetween(t *testing.T, db *platformstate.Store, n int, from, to string) *isolatedActivation {
	ctx := t.Context()
	a := &isolatedActivation{t: t, db: db, slug: fmt.Sprintf("cancel-%d", n), from: from, to: to, epoch: n, sends: map[string]int{}, pods: map[string]string{"10.0.0.1": "src", "10.0.0.2": "dst"}, clock: time.Now()}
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
	endAbandonedMove(t, db, id)
	a.client = &surge.SurgeRuntimeClient{PrivateKey: testFleetKey(t), Transport: registryTransport(a.serve)}
	return a
}

func TestPostgresCancelUncommittedMove(t *testing.T) {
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
		last := a.parkWithoutResume(t, d, a.move("fleet", replacement))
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
		endAbandonedMove(t, db, a.id)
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

	t.Run("allowUncommittedFinal validates request shape and still refuses committed or shared-to-shared final moves", func(t *testing.T) {
		a := newIsolatedActivation(t, db, 114, "cluster")
		d := &deploymentReconciler{store: db, now: a.now}
		a.stopAt = "final-sync-state"
		if err := a.tick(d, a.move("fleet", target)); !errors.Is(err, errStopMove) {
			t.Fatal("the move did not reach the final copy", err)
		}
		srv := adminapi.NewServer(adminapi.ServerDeps{
			Store:              db,
			Now:                a.now,
			ObserveGatewayPods: observedPods(both(a, "src", "dst"), nil),
			Identity: adminapi.IdentityProviderFunc{Fn: func(context.Context, string) (adminapi.VerifiedIdentity, error) {
				return adminapi.VerifiedIdentity{OwnerID: "fixture", Operator: true, OperatorOnly: true}, nil
			}},
		})
		defer func() { check(srv.Shutdown(context.Background())) }()

		// Non-boolean allowUncommittedFinal -> 400.
		a.call(t, srv, "/api/admin/operations/"+a.id+"/cancel", map[string]any{"reason": "bad type", "allowUncommittedFinal": "yes"}, http.StatusBadRequest)
		// Explicit false -> 409 final-copy-started.
		var out map[string]any
		check(json.Unmarshal([]byte(a.call(t, srv, "/api/admin/operations/"+a.id+"/cancel", map[string]any{"reason": "explicit false", "allowUncommittedFinal": false}, http.StatusConflict)), &out))
		if out["reasonCode"] != "final-copy-started" {
			t.Fatalf("expected final-copy-started when allowUncommittedFinal=false, got %v", out)
		}
		// True without CheckUncommittedBuilderTarget wired -> 409 target-unverified.
		out = nil
		check(json.Unmarshal([]byte(a.call(t, srv, "/api/admin/operations/"+a.id+"/cancel", map[string]any{"reason": "missing verifier", "allowUncommittedFinal": true}, http.StatusConflict)), &out))
		if out["reasonCode"] != "target-unverified" {
			t.Fatalf("expected target-unverified when target verifier missing, got %v", out)
		}

		// Shared-to-Shared at final-sync-state records forwardRecovery and must refuse even with allowUncommittedFinal=true.
		s2s := newSharedToShared(t, db, 115)
		s2s.stopAt = "final-sync-state"
		if err := s2s.tick(d, s2s.move("fleet", target)); !errors.Is(err, errStopMove) {
			t.Fatal("shared-to-shared move did not reach final copy", err)
		}
		out = nil
		check(json.Unmarshal([]byte(s2s.call(t, srv, "/api/admin/operations/"+s2s.id+"/cancel", map[string]any{"reason": "shared final", "allowUncommittedFinal": true}, http.StatusConflict)), &out))
		if out["reasonCode"] != "move-committed" {
			t.Fatalf("expected move-committed for shared-to-shared final move, got %v", out)
		}
	})
}

func TestPostgresCancelUncommittedFinalHeldRetainedVMAndPark(t *testing.T) {
	t.Parallel()
	dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("OCTOGEE_TEST_POSTGRES_DSN not set")
	}
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm binary not installed")
	}
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	type rec = map[string]any

	ctx := context.Background()
	settings, err := platformstate.SettingsFromEnv(map[string]string{"OCTOGEE_TEST_POSTGRES_DSN": dsn})
	check(err)
	pool, err := platformstate.NewPool(ctx, settings, "go-fleet-cancel-final-held-test")
	check(err)
	defer pool.Close()
	schema := fmt.Sprintf("go_cancel_final_held_%d", time.Now().UnixNano())
	_, err = platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema, DeploymentTargetID: "fleet-fixture"})
	check(err)
	defer func() { _, err := pool.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE"); check(err) }()

	db := platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema})
	tmp := t.TempDir()
	values := filepath.Join(tmp, "values.yaml")
	ca := filepath.Join(tmp, "ca.crt")
	check(os.WriteFile(ca, []byte("fixture"), 0600))
	check(os.WriteFile(values, []byte("gatewayEdge:\n  enabled: true\n  publicAppOrigins: [https://app.example.com]\n"), 0600))

	id := "residentretained-m-732cd511"
	source := "shared-20908a366510"
	sharedPodUID := "pod-shared-src"
	sharedPodIP := "10.0.1.5"
	targetIP := "10.1.1.2"
	uid := "u-resident"
	slug := "resident"
	agent := "octogee-" + slug + "-coach"
	gen := 26
	leaseID := "lease-g26"
	moveID := fmt.Sprintf("builder-activate-%s-g%d", id, gen)
	migID := "mig-" + moveID
	podUID := compute.GatewayVMPodName(id, "123")

	digest1 := "sha256:" + strings.Repeat("1", 64)
	openclawSHA := strings.Repeat("f", 40)
	tag1 := "aaaaaaa-oc2026.12.13@" + digest1
	img := func(name string) rec { return rec{"imageRepository": "registry/" + name, "imageTag": tag1} }
	payload1 := img("octogee-gateway")
	payload1["profileImages"] = rec{"isolated": img("octogee-gateway-builder")}
	payload1["gatewayEdgeImage"] = img("gateway-edge")
	payload1["openclawSourceSha"] = openclawSHA

	container := func(name, repo string) rec {
		ref := "registry/" + repo + "@" + digest1
		return rec{"name": name, "running": true, "imageReference": ref, "digests": []any{ref}}
	}

	home := rec{"id": "33", "sizeGb": 30, "source": "projects/project/zones/zone/disks/home"}
	alloc := rec{"kind": "disposable-builder", "schemaVersion": 1, "leaseId": leaseID, "generation": gen, "claimedByUid": uid}

	check(db.Gateways.CreateRoot(ctx, rec{
		"gatewayId": id, "createdAt": 1, "createdBy": "fixture", "updatedAt": 50, "updatedBy": "glm-controller-disposable-gateway",
		"latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running",
		"configSchemaVersion": 1, "gatewayClass": "isolated", "profile": "isolated", "imageProfile": "isolated",
		"sizingTier": "m", "sizingProfile": "retained", "ownerUid": uid, "builderSlug": slug, "allocation": alloc,
	}))
	check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{
		GatewayID: id, Release: 1, CreatedAt: 1, CreatedBy: "fixture",
		Payload: payload1, PayloadHash: helm.CanonicalFingerprint(payload1),
	}))
	check(db.Gateways.CreateRoot(ctx, rec{
		"gatewayId": source, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture",
		"latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running",
		"configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard",
	}))
	check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{
		GatewayID: source, Release: 1, CreatedAt: 1, CreatedBy: "fixture",
		Payload: payload1, PayloadHash: helm.CanonicalFingerprint(payload1),
	}))

	epoch := 4
	check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: uid, CreatedAt: 1}))
	check(db.Users.Admit(ctx, uid, platformstate.AdmitUserInput{Slug: slug, Persona: rec{"name": "Resident"}, CreatedAt: 1, ProvisioningStartedAt: 2}))
	check(db.Transaction(ctx, platformstate.TransactionOptions{Label: "seed-activation"}, func(tx *platformstate.Store) error {
		if err := tx.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{
			GatewayID: source, UID: uid, Slug: slug, State: "serving", Epoch: epoch,
			Source: "onboarding", CreatedAt: 50, UpdatedAt: 50,
		}); err != nil {
			return err
		}
		return tx.Users.Patch(ctx, uid, rec{
			"openclaw": rec{"status": "complete"},
			"gateway":  rec{"gatewayId": source, "gatewayAssignedAt": 50},
			"home":     rec{"homeDisk": home},
		}, nil)
	}))
	check(db.Users.SetActivationLease(ctx, uid, rec{
		"leaseId": leaseID, "generation": gen, "sourceGatewayId": source, "sourceAssignmentEpoch": epoch,
		"targetGatewayId": id, "status": "activating", "activationOperationId": moveID, "builderSlug": slug,
		"requestedAt": 60, "cause": "user", "entitlementTier": "retained", "sizingTier": "m",
	}, platformstate.ActivationLeaseFence{HasLeaseID: false}))
	check(db.AgentStores.Put(ctx, uid, platformstate.AgentStoreRecord{
		Kind: "agent", AgentID: agent,
		GatewayID: &source, AssignmentEpoch: &epoch,
		StoreID: "11111111-2222-4333-8444-555555555555", Schema: "agent_resident", RecordedAt: 50,
	}))
	check(db.Journal.CreateOperation(ctx, rec{
		"id": moveID, "kind": "migrate-user", "origin": "automatic", "status": "pending",
		"createdAt": 95, "createdBy": "glm-controller-placement-policy", "gatewayId": id, "inputUid": uid,
		"input": rec{
			"uid": uid, "userSlug": slug, "source": "builder-activation-lease",
			"fromGatewayId": source, "toGatewayId": id,
		},
		"steps": []any{},
	}))

	check(db.FleetRegistry.Create(ctx, rec{
		"gatewayId": source, "runtime": "cluster", "createdAt": 1, "release": 1, "lifecycle": "serving",
		"openclawHealthyBuild": openclawSHA,
		"helm":                 rec{"imageTag": tag1},
		"lastError":            rec{},
		"heartbeat": rec{
			"status": "ready", "startedAt": 10, "lastHeartbeatAt": 95,
			"mountedCustomers": []string{slug}, "migratingIn": []string{},
		},
		"kubernetes": rec{
			"status": "ready", "totalPods": 1, "readyPods": 1,
			"pods": []any{rec{"uid": sharedPodUID}}, "observedAt": 95,
		},
	}))

	heldSample := rec{
		"instanceId": "123", "observedAt": 95, "retainedPoints": 1, "ready": false,
		"freeBytes": int64(3 << 30), "bundleVersion": "unavailable", "currentPointId": "boot-" + strings.Repeat("a", 32),
	}
	check(db.FleetRegistry.Create(ctx, rec{
		"gatewayId": id, "runtime": "gce-vm", "createdAt": 1, "release": 1, "lifecycle": "serving",
		"helm": rec{}, "lastError": rec{},
		"heartbeat": rec{
			"status": "booting", "startedAt": 85, "lastHeartbeatAt": 95,
			"mountedCustomers":  []string{},
			"migratingIn":       []string{},
			"openclawProcess":   rec{"state": "held"},
			"configuredBuilder": rec{"state": "claimed", "generation": gen},
		},
		"vm": rec{
			"instanceName": "name", "zone": "zone", "instanceId": "123", "internalIp": targetIP,
			"status": "RUNNING", "startedAt": 80, "provisioningModel": "STANDARD",
		},
		"vmInstance":     rec{"replicas": 1, "ownerUid": uid, "builderSlug": slug},
		"vmHome":         rec{"checkpointAcknowledgedAt": 40, "lastCheckpoint": rec{"instanceId": "123", "completedAt": 45}},
		"vmBootRecovery": heldSample,
		"vmImages": rec{
			"instanceId": "123", "observedAt": 95,
			"containers": []any{
				container("gateway", "octogee-gateway-builder"),
				container("gateway-edge", "gateway-edge"),
			},
		},
	}))

	now := int64(100)
	guest := &warmVM{
		testVM: testVM{state: compute.VmDescription{
			ID: "123", Name: "name", Zone: "zone", InternalIP: targetIP,
			Status:            "RUNNING",
			ProvisioningModel: compute.ProvisioningStandard,
			Metadata: map[string]string{
				"gateway-id":        id,
				"octogee-owner-uid": uid,
				"gateway-image":     "registry/octogee-gateway-builder@" + digest1,
			},
		}},
		disks: compute.GuestDisks{Home: home, BootImageID: "77", BootDiskID: "55"},
	}

	kubeTransport := &parkedDeployKubeTransport{
		namespace:      "fixture",
		controllerName: "glm-controller-0",
		controllerUID:  "pod-controller",
		sharedID:       source,
		sharedPodUID:   sharedPodUID,
		sharedPodIP:    sharedPodIP,
		sharedDigest:   digest1,
	}

	prelaunchState := "held"
	targetUnreserved := false
	pretendTargetAcked := false
	failRestoreOnce := true
	sends := map[string]int{}

	key := testFleetKey(t)
	surgeClient := &surge.SurgeRuntimeClient{
		PrivateKey: key,
		Now:        func() time.Time { return time.UnixMilli(now) },
		Transport: registryTransport(func(req *http.Request) (*http.Response, error) {
			host := req.URL.Hostname()
			w := httptest.NewRecorder()
			isSource := host == sharedPodIP
			switch req.URL.Path {
			case "/health":
				if isSource {
					fmt.Fprintf(w, `{"podUid":%q,"status":"ready","rsyncAttemptFencing":true}`, sharedPodUID)
				} else {
					fmt.Fprintf(w, `{"podUid":%q,"status":"booting","rsyncAttemptFencing":true}`, podUID)
				}
				return w.Result(), nil
			case "/surge-ready":
				if isSource {
					fmt.Fprintf(w, `{"handoffReleased":true,"openclawUp":true,"prelaunchState":"none"}`)
				} else {
					w.WriteHeader(http.StatusServiceUnavailable)
					out := rec{
						"handoffReleased": false,
						"openclawUp":      false,
						"prelaunchState":  prelaunchState,
					}
					if targetUnreserved {
						out["terminalTarget"] = rec{
							"migrationId":       migID,
							"slug":              slug,
							"targetPodUid":      podUID,
							"processHeld":       true,
							"completionStarted": false,
						}
					}
					_ = json.NewEncoder(w).Encode(out)
				}
				return w.Result(), nil
			case "/fleet-state/" + source:
				_ = json.NewEncoder(w).Encode(rec{
					"podUid": sharedPodUID, "gatewayId": source, "startedAt": 10, "status": "ready",
					"version": "aaaaaaa-oc2026.12.13", "customers": []string{slug}, "migratingIn": []string{},
					"privateProjectAgentWorkspace": map[string]bool{slug: false},
				})
				return w.Result(), nil
			case "/fleet-state/" + id:
				migrating := []string{}
				proc := rec{"state": prelaunchState}
				if prelaunchState == "hydrated" && !targetUnreserved {
					migrating = []string{slug}
					proc["migrationId"] = migID
				}
				_ = json.NewEncoder(w).Encode(rec{
					"podUid": podUID, "gatewayId": id, "startedAt": 100, "status": "booting",
					"version": "aaaaaaa-oc2026.12.13", "customers": []string{}, "migratingIn": migrating,
					"configuredBuilder":            rec{"state": "claimed", "generation": gen},
					"openclawProcess":              proc,
					"privateProjectAgentWorkspace": map[string]bool{slug: false},
				})
				return w.Result(), nil
			}

			var body rec
			check(json.NewDecoder(req.Body).Decode(&body))
			action := strings.Split(req.URL.Path, "/")[1]
			rsp := rec{"slug": slug, "migrationId": migID}
			switch action {
			case "prepare-rsync-import", "push-rsync-state", "finish-rsync-import":
				mode := fmt.Sprint(body["mode"])
				sends[action+"-"+mode]++
				if action == "prepare-rsync-import" {
					prelaunchState = "hydrated"
				}
				if action == "finish-rsync-import" && mode == "final" {
					if body["readBuilderHandoffOnly"] == true {
						sends["read-ack-only"]++
						if pretendTargetAcked {
							rsp["imported"] = true
							rsp["builderHandoff"] = rec{"transferAttemptId": body["transferAttemptId"]}
							check(json.NewEncoder(w).Encode(rsp))
							return w.Result(), nil
						}
						w.WriteHeader(http.StatusNotFound)
						w.WriteString(`{"error":"Builder handoff acknowledgment unavailable"}`)
						return w.Result(), nil
					}
					w.WriteHeader(http.StatusConflict)
					w.WriteString(`{"error":"migration import busy or held"}`)
					return w.Result(), nil
				}
				rsp["imported"], rsp["certificatePem"], rsp["port"] = true, "fixture", 4321
			case "abort-rsync-import":
				sends[action]++
				rsp["imported"] = false
			case "quiesce":
				sends[action]++
				rsp["drained"], rsp["runningCount"] = true, 0
			case "schedules":
				opName := fmt.Sprint(body["op"])
				sends["schedules-"+opName]++
				rsp["op"] = opName
				switch opName {
				case "snapshot":
					rsp["records"] = []any{rec{"agentId": agent, "job": rec{"name": "daily", "enabled": true}, "sourceJobId": "job-1"}}
					rsp["skipped"] = []any{}
				case "remove":
					rsp["removed"], rsp["failed"] = 1, []any{}
				case "restore":
					if failRestoreOnce {
						failRestoreOnce = false
						w.WriteHeader(http.StatusServiceUnavailable)
						w.WriteString(`{"error":"scheduler warming"}`)
						return w.Result(), nil
					}
					rsp["created"], rsp["existing"], rsp["failed"] = 1, 0, []any{}
				default:
					t.Fatalf("unexpected schedule op %s", opName)
				}
			case "flush":
				sends[action]++
				rsp["ok"] = true
			case "resume":
				sends[action+"-"+fmt.Sprint(body["role"])]++
				rsp["resumed"] = true
			case "unmount":
				sends[action]++
				prelaunchState = "held"
				targetUnreserved = true
				rsp["unmounted"] = false
			default:
				t.Fatalf("unexpected POST action %s (%s)", action, req.URL.Path)
			}
			check(json.NewEncoder(w).Encode(rsp))
			return w.Result(), nil
		}),
	}

	k8sClient := kube.NewClient("fixture", kubeTransport)
	d := deploymentReconciler{
		store:              db,
		k8s:                k8sClient,
		vm:                 guest,
		surge:              surgeClient,
		chart:              "../../../../charts/octogee-gateway",
		chartFP:            strings.Repeat("1", 64),
		namespace:          "fixture",
		releaseEnvironment: "test",
		now:                func() time.Time { return time.UnixMilli(now) },
		env: map[string]string{
			"POD_NAME":                       "glm-controller-0",
			"POD_UID":                        "pod-controller",
			"OPENCLAW_AGENT_STORE_ADMIN_DSN": dsn,
			"OPENCLAW_AGENT_STORE_DSN":       dsn,
			"GATEWAY_VALUES_FILE":            values,
			"GATEWAY_VM_KUBERNETES_CA_PATH":  ca,
			"GATEWAY_VM_KUBERNETES_API_HOST": "10.0.0.2",
			"GATEWAY_COMPUTE_PROJECT_ID":     "project",
			"GATEWAY_VM_SPEC_JSON":           `{"desktop":"omarchy","serviceAccountEmail":"fixture","zones":["zone"],"imageFamily":"family","subnetwork":"fixture"}`,
		},
	}
	d.storeHandoff = func(ctx context.Context, in migration.HandoffRequest, checkClaim func(context.Context) error, _ bool) ([]migration.SourceAnchor, error) {
		if err := checkClaim(ctx); err != nil {
			return nil, err
		}
		h, _, err := d.resolveHandoff(ctx, in)
		if err != nil {
			return nil, err
		}
		return h.Anchors, checkClaim(ctx)
	}
	d.revertStoreHandoff = func(ctx context.Context, in migration.HandoffRequest, checkClaim func(context.Context) error) error {
		if err := checkClaim(ctx); err != nil {
			return err
		}
		h, _, err := d.resolveRollbackHandoff(ctx, in)
		if err != nil {
			return err
		}
		if h.Source.Gateway != id || h.Target.Gateway != source || len(h.Anchors) != 1 || h.Anchors[0].AgentID != agent {
			t.Fatalf("unexpected rollback store handoff %+v", h)
		}
		if !targetUnreserved {
			t.Fatal("revertStoreHandoff called before target unmount")
		}
		sends["revert-stores"]++
		return checkClaim(ctx)
	}

	root, err := db.Gateways.GetRoot(ctx, id)
	check(err)
	rt, err := db.FleetRegistry.Get(ctx, id)
	check(err)
	rel1, err := db.Gateways.GetRelease(ctx, id, 1)
	check(err)
	user1, err := db.Users.Get(ctx, uid)
	check(err)
	opts1, _, err := d.vmReleaseOptions(ctx, *root, rt, rel1)
	check(err)
	bridge1, err := d.bridgeIP(ctx)
	check(err)
	bundle1, err := d.renderVMRelease(ctx, *root, rt, user1, opts1, bridge1, nil)
	check(err)
	check(db.Gateways.PutVMRuntime(ctx, id, bundle1))

	refreshHeartbeats := func() {
		proc := rec{"state": prelaunchState}
		migrating := []string{}
		if prelaunchState == "hydrated" && !targetUnreserved {
			proc["migrationId"] = migID
			migrating = []string{slug}
		}
		check(db.FleetRegistry.Patch(ctx, id, rec{
			"vmBootRecovery": rec{
				"instanceId": "123", "observedAt": now, "retainedPoints": 1, "ready": false,
				"freeBytes": int64(3 << 30), "bundleVersion": "unavailable", "currentPointId": "boot-" + strings.Repeat("a", 32),
			},
			"heartbeat": rec{
				"status": "booting", "startedAt": 85, "lastHeartbeatAt": now,
				"mountedCustomers":  []string{},
				"migratingIn":       migrating,
				"openclawProcess":   proc,
				"configuredBuilder": rec{"state": "claimed", "generation": gen},
			},
			"vmImages": rec{
				"instanceId": "123", "observedAt": now,
				"containers": []any{
					container("gateway", "octogee-gateway-builder"),
					container("gateway-edge", "gateway-edge"),
				},
			},
		}, nil))
		check(db.FleetRegistry.Patch(ctx, source, rec{
			"heartbeat": rec{
				"status": "ready", "startedAt": 10, "lastHeartbeatAt": now,
				"mountedCustomers": []string{slug}, "migratingIn": []string{},
			},
			"kubernetes": rec{
				"status": "ready", "totalPods": 1, "readyPods": 1,
				"pods": []any{rec{"uid": sharedPodUID}}, "observedAt": now,
			},
		}, nil))
	}

	// 1. Run builder-activate until final-sync-state fails repeatedly and parks with CutoverCommittedAt == nil.
	metrics := adminapi.NewMetricsRegistry()
	for range 10 {
		now += 600_000
		refreshHeartbeats()
		_ = d.operationTick(ctx)
		check(d.observeStalls(ctx, metrics))
		op, e := db.Journal.GetOperation(ctx, moveID)
		check(e)
		if isParked(*op) {
			break
		}
	}
	parkedOp, err := db.Journal.GetOperation(ctx, moveID)
	check(err)
	if !isParked(*parkedOp) || parkedOp.CutoverCommittedAt != nil {
		t.Fatalf("expected parked uncommitted final-sync-state move, got %+v", parkedOp)
	}

	handler := adminapi.NewServer(adminapi.ServerDeps{
		Store:                         db,
		Auditor:                       &adminapi.MutationAuditor{Store: db, Now: d.now},
		InternalServiceKey:            "fixture",
		Now:                           d.now,
		ObserveGatewayPods:            k8sClient.ObserveGatewayPods,
		CheckUncommittedBuilderTarget: d.checkUncommittedBuilderTarget,
	}).Handler()

	postCancel := func(body string, idem string) (int, rec) {
		t.Helper()
		req := httptest.NewRequest("POST", "/api/admin/operations/"+moveID+"/cancel", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Internal-Service-Key", "fixture")
		req.Header.Set("Idempotency-Key", idem)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		var out rec
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out
	}

	// 2. Without allowUncommittedFinal, cancel is refused with 409 final-copy-started.
	now += 10
	refreshHeartbeats()
	if code, out := postCancel(`{"reason":"stale held anchor"}`, "cancel-default"); code != http.StatusConflict || out["reasonCode"] != "final-copy-started" {
		t.Fatalf("expected 409 final-copy-started without allowUncommittedFinal, got %d %v", code, out)
	}

	// 3. If live target already has BuilderAck on readBuilderHandoffOnly, allowUncommittedFinal refuses with 409 move-committed!
	pretendTargetAcked = true
	if code, out := postCancel(`{"reason":"stale held anchor","allowUncommittedFinal":true}`, "cancel-acked"); code != http.StatusConflict || out["reasonCode"] != "move-committed" {
		t.Fatalf("expected 409 move-committed when target already has BuilderAck, got %d %v", code, out)
	}
	pretendTargetAcked = false

	// 4. With allowUncommittedFinal: true and live target proven uncommitted (404 Builder handoff acknowledgment unavailable), cancel succeeds (202)!
	if code, out := postCancel(`{"reason":"stale held anchor","allowUncommittedFinal":true}`, "cancel-uncommitted"); code != http.StatusAccepted || out["cancelled"] != true {
		t.Fatalf("expected 202 cancelled=true with allowUncommittedFinal=true, got %d %v", code, out)
	}

	// 5. Tick 1 of rollback:unmount-target unreserves held target (/unmount), resumes Shared source, and hits transient 503 on schedule restore.
	// Also verify rollback proceeds even when source and target report different OpenClaw runtime builds (e.g. target rolled onto a newer release).
	// Tick 2 exercises ReadUnreservedHeldOwnerHealth on the already-unreserved target (terminalTarget.processHeld=true, completionStarted=false)
	// and completes schedule restore + assignment serving + migration fence clear!
	check(db.FleetRegistry.Patch(ctx, source, rec{"openclawHealthyBuild": strings.Repeat("b", 40)}, nil))
	now += 10
	refreshHeartbeats()
	if err := d.operationTick(ctx); err == nil {
		t.Fatal("expected first rollback tick to retry after transient 503 scheduler warming")
	}
	if !targetUnreserved || sends["unmount"] != 1 || sends["revert-stores"] != 1 {
		t.Fatalf("expected first rollback tick to unmount/unreserve held target and revert stores, sends=%v", sends)
	}

	now += 600_000
	refreshHeartbeats()
	check(d.operationTick(ctx))

	rolledOp, err := db.Journal.GetOperation(ctx, moveID)
	check(err)
	if rolledOp.Status != "failed" || rolledOp.RolledBack == nil || !*rolledOp.RolledBack ||
		rolledOp.CutoverCommittedAt != nil || value(rolledOp.Error) != cancelledUncommittedFinal ||
		rolledOp.SchedulerHandoffReleased == nil || !*rolledOp.SchedulerHandoffReleased {
		t.Fatalf("expected rolled-back cancelled final move, got status=%s rolledBack=%v error=%q", rolledOp.Status, rolledOp.RolledBack, value(rolledOp.Error))
	}

	// Idempotent repeat cancel returns 202 without mutating the finished operation.
	revAfterRollback := rolledOp.Revision
	if code, out := postCancel(`{"reason":"repeat","allowUncommittedFinal":true}`, "cancel-repeat"); code != http.StatusAccepted || out["cancelled"] != true {
		t.Fatalf("expected idempotent 202 on already-cancelled final move, got %d %v", code, out)
	}
	reloadedOp, err := db.Journal.GetOperation(ctx, moveID)
	check(err)
	if reloadedOp.Revision != revAfterRollback {
		t.Fatal("repeat cancel mutated settled operation")
	}

	srcAssign, err := db.Gateways.GetAssignment(ctx, source, uid)
	check(err)
	dstAssign, err := db.Gateways.GetAssignment(ctx, id, uid)
	check(err)
	afterCancelUser, err := db.Users.Get(ctx, uid)
	check(err)
	tr, err := db.ScheduleTransfers.Get(ctx, uid, migID)
	check(err)
	if srcAssign == nil || srcAssign.State != "serving" || dstAssign != nil ||
		afterCancelUser.Fences.Migration != nil || afterCancelUser.Gateway.GatewayID != source ||
		tr == nil || tr.RestoredTo != source {
		t.Fatalf("expected source serving with schedules restored and migration fence cleared: src=%+v dst=%+v fences=%+v tr=%+v", srcAssign, dstAssign, afterCancelUser.Fences, tr)
	}

	// 6. Settle the retained Builder activation lease via POST /users/{uid}/activation-lease/fail-and-park
	// and verify parkRolledBackGuest suspends the unreserved held VM and marks ActivationLease "parked"!
	now += 10
	refreshHeartbeats()
	parkReq := httptest.NewRequest("POST", "/api/admin/users/"+uid+"/activation-lease/fail-and-park",
		strings.NewReader(fmt.Sprintf(`{"leaseId":%q,"generation":%d,"targetGatewayId":%q,"operationId":%q,"message":%q}`, leaseID, gen, id, moveID, cancelledUncommittedFinal)))
	parkReq.Header.Set("Content-Type", "application/json")
	parkReq.Header.Set("X-Internal-Service-Key", "fixture")
	parkReq.Header.Set("Idempotency-Key", "fail-and-park-g26")
	pw := httptest.NewRecorder()
	handler.ServeHTTP(pw, parkReq)
	if pw.Code != http.StatusOK || !strings.Contains(pw.Body.String(), `"parked":true`) {
		t.Fatalf("expected fail-and-park 200 parked=true, got %d %s", pw.Code, pw.Body.String())
	}

	pausedRoot, err := db.Gateways.GetRoot(ctx, id)
	check(err)
	liveRT, err := db.FleetRegistry.Get(ctx, id)
	check(err)
	check(d.observeVM(ctx, *pausedRoot, liveRT))

	parkedUser, err := db.Users.Get(ctx, uid)
	check(err)
	suspendedRT, err := db.FleetRegistry.Get(ctx, id)
	check(err)
	if parkedUser.ActivationLease["status"] != "parked" || suspendedRT.VM["status"] != "SUSPENDED" ||
		suspendedRT.VM["stopReason"] != "idle" || number(suspendedRT.VMInstance["replicas"]) != 0 {
		t.Fatalf("expected ActivationLease=parked and VM SUSPENDED/idle, got lease=%v vm=%v vmInstance=%v", parkedUser.ActivationLease, suspendedRT.VM, suspendedRT.VMInstance)
	}
}

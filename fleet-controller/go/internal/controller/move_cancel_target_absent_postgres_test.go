package controller

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/heartbeat"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/loops"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

type absentTargetCluster struct {
	pods        map[string][]map[string]any
	controllers []string
	onList      func(gatewayID string)
	onGet       func(name string)
}

func (c *absentTargetCluster) Request(_ context.Context, req kube.HTTPRequest) (*kube.HTTPResponse, error) {
	name, named := strings.CutPrefix(req.Path, "/api/v1/namespaces/ns/pods/")
	switch {
	case req.Method == "GET" && named:
		if c.onGet != nil {
			c.onGet(name)
		}
		for _, pods := range c.pods {
			for _, p := range pods {
				if nestedMap(p, "metadata")["name"] == name {
					body, err := json.Marshal(p)
					return &kube.HTTPResponse{Status: 200, Body: body}, err
				}
			}
		}
		if !slices.Contains(append([]string{"fleet"}, c.controllers...), name) {
			return &kube.HTTPResponse{Status: 404, Body: []byte(`{}`)}, nil
		}
		return &kube.HTTPResponse{Status: 200, Body: []byte(`{"metadata":{"name":"` + name + `","uid":"pod-` + name + `"},"status":{"phase":"Running","containerStatuses":[{"name":"glm-controller","restartCount":0,"state":{"running":{}}}]}}`)}, nil
	case req.Method == "GET" && req.Path == "/api/v1/namespaces/ns/pods":
		_, only, _ := strings.Cut(req.Query["labelSelector"], "gateway-id=")
		if only != "" && c.onList != nil {
			c.onList(only)
		}
		items := []any{}
		for gw, pods := range c.pods {
			if only == "" || gw == only {
				for _, p := range pods {
					items = append(items, p)
				}
			}
		}
		body, err := json.Marshal(map[string]any{"metadata": map[string]any{"resourceVersion": "1"}, "items": items})
		return &kube.HTTPResponse{Status: 200, Body: body}, err
	}
	return nil, fmt.Errorf("unexpected cluster request %s %s", req.Method, req.Path)
}

func absentTargetImage(name string) string {
	return "registry/" + name + ":" + stoppedGuestTag
}

func clusterPod(gatewayID, uid, ip, phase, image string, started, deleting bool) map[string]any {
	meta := map[string]any{"name": uid, "uid": uid, "namespace": "ns", "labels": map[string]any{"app": "octogee-gateway", "gateway-id": gatewayID}}
	if deleting {
		meta["deletionTimestamp"] = "2026-12-15T00:00:00Z"
	}
	status := map[string]any{"phase": phase}
	if started {
		status["podIP"] = ip
		status["conditions"] = []any{map[string]any{"type": "Ready", "status": "True"}}
		status["containerStatuses"] = []any{
			map[string]any{"name": "gateway", "containerID": "containerd://" + uid + "-gw", "imageID": strings.Replace(image, ":"+stoppedGuestTag, "@"+stoppedGuestDigest, 1), "state": map[string]any{"running": map[string]any{}}},
			map[string]any{"name": "gateway-edge", "containerID": "containerd://" + uid + "-edge", "imageID": "registry/gateway-edge@" + stoppedGuestDigest, "state": map[string]any{"running": map[string]any{}}},
		}
	}
	return map[string]any{"metadata": meta, "spec": map[string]any{"containers": []any{map[string]any{"name": "gateway", "image": image}, map[string]any{"name": "gateway-edge", "image": absentTargetImage("gateway-edge")}}}, "status": status}
}

type absentTargetMove struct {
	*isolatedActivation
	cluster *absentTargetCluster
	d       *deploymentReconciler
}

func (m *absentTargetMove) observe(ctx context.Context, id string) (kube.GatewayPodDiagnostics, error) {
	return kube.NewClient("ns", m.cluster).ObserveGatewayPods(ctx, id)
}

func (m *absentTargetMove) loop(t *testing.T, span time.Duration, resume bool, until func(platformstate.OperationRecord) bool) error {
	t.Helper()
	metrics := adminapi.NewMetricsRegistry()
	srv := adminapi.NewServer(adminapi.ServerDeps{Store: m.db, Now: m.now,
		Identity: adminapi.IdentityProviderFunc{Fn: func(context.Context, string) (adminapi.VerifiedIdentity, error) {
			return adminapi.VerifiedIdentity{OwnerID: "fixture", Operator: true, OperatorOnly: true}, nil
		}}})
	defer func() { m.check(srv.Shutdown(context.Background())) }()
	var last error
	for deadline := m.clock.Add(span); m.clock.Before(deadline); m.clock = m.clock.Add(time.Minute) {
		before := m.load()
		if err := m.d.operationTick(t.Context()); err != nil {
			last = err
		}
		if after := m.load(); after.Output["retryHistory"] != nil && after.Revision != before.Revision {
			history, _ := after.Output["retryHistory"].([]any)
			if n := len(history); n > 0 {
				entry, _ := history[n-1].(map[string]any)
				last = errors.New(textField(entry, "error"))
			}
		}
		m.check(m.d.observeStalls(t.Context(), metrics))
		_, err := loops.RunStuckOpReaperTick(t.Context(), loops.ReaperDeps{Store: m.db, Now: m.now})
		m.check(err)
		op := m.load()
		if until != nil && until(op) || op.Status != "running" {
			return last
		}
		if resume && op.StallPark != nil && op.StallPark["resumedAt"] == nil {
			m.call(t, srv, "/api/admin/operations/"+m.id+"/resume-parked", map[string]any{"reason": "fixture"}, http.StatusAccepted)
		}
	}
	return last
}

func (m *absentTargetMove) targetCalls() int {
	n := 0
	for call, count := range m.sends {
		if strings.Contains(call, "@") && !strings.HasSuffix(call, "@10.0.0.1") {
			n += count
		}
	}
	return n
}

func TestPostgresCancelMoveWhoseTargetHasNoPod(t *testing.T) {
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
	image := func(name string) map[string]any {
		return map[string]any{"imageRepository": "registry/" + name, "imageTag": stoppedGuestTag}
	}
	artifact := image("octogee-gateway")
	artifact["profileImages"] = map[string]any{"isolated": image("octogee-gateway-builder")}
	artifact["gatewayEdgeImage"] = image("gateway-edge")
	artifact["openclawSourceSha"] = stoppedGuestBuild
	srcPod := clusterPod("shared-a", "src", "10.0.0.1", "Running", absentTargetImage("octogee-gateway"), true, false)

	setup := func(t *testing.T) *platformstate.Store {
		schema := "go_fleet_absent_" + strings.ToLower(rand.Text())
		_, err := platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema, DeploymentTargetID: "fleet-fixture"})
		check(err)
		t.Cleanup(func() { _, err := pool.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE"); check(err) })
		db := platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema})
		boot := deploymentReconciler{store: db, now: time.Now}
		for _, id := range []string{"shared-a", "shared-b"} {
			check(db.Gateways.CreateRoot(ctx, map[string]any{"gatewayId": id, "createdAt": 100, "createdBy": "fixture", "updatedAt": 100, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard"}))
			check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{GatewayID: id, Release: 1, CreatedAt: 100, CreatedBy: "fixture", Payload: artifact, PayloadHash: helm.CanonicalFingerprint(artifact)}))
			root, err := db.Gateways.GetRoot(ctx, id)
			check(err)
			replicas := 1
			opts := helm.UpsertInstanceOpts{GatewayID: id, ImageTag: stoppedGuestTag, ImageRepository: "registry/octogee-gateway", Replicas: &replicas}
			check(boot.recordDeployment(ctx, *root, opts, false))
			check(boot.recordDeployment(ctx, *root, opts, true))
			check(db.FleetRegistry.Patch(ctx, id, map[string]any{"openclawHealthyBuild": stoppedGuestBuild}, nil))
		}
		return db
	}
	wire := func(a *isolatedActivation, targetPods ...map[string]any) *absentTargetMove {
		m := &absentTargetMove{isolatedActivation: a, cluster: &absentTargetCluster{pods: map[string][]map[string]any{a.from: {srcPod}, a.to: targetPods}}}
		m.d = &deploymentReconciler{
			store:     a.db,
			now:       a.now,
			namespace: "ns",
			k8s:       kube.NewClient("ns", m.cluster),
			surge:     a.client,
			env:       map[string]string{"POD_NAME": "fleet", "POD_UID": "pod-fleet"},
			storeHandoff: func(ctx context.Context, _ migration.HandoffRequest, checkClaim func(context.Context) error, mode storeHandoffMode) ([]migration.SourceAnchor, error) {
				if mode != storeRollback {
					return nil, errors.New("unexpected forward store transfer")
				}
				return nil, checkClaim(ctx)
			},
		}
		return m
	}
	activation := func(t *testing.T, db *platformstate.Store, stopAt string) *isolatedActivation {
		a := newIsolatedActivation(t, db, 1, "cluster")
		check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{GatewayID: a.to, Release: 1, CreatedAt: 100, CreatedBy: "fixture", Payload: artifact, PayloadHash: helm.CanonicalFingerprint(artifact)}))
		a.stopAt = stopAt
		if err := a.tick(&deploymentReconciler{store: db, now: a.now}, a.move("fleet", isolatedPod("dst", "10.0.0.2"))); !errors.Is(err, errStopMove) {
			t.Fatal("the move did not reach", stopAt, err)
		}
		return a
	}
	leftFinal := func(t *testing.T, db *platformstate.Store) *isolatedActivation {
		a := newIsolatedActivation(t, db, 1, "cluster")
		check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{GatewayID: a.to, Release: 1, CreatedAt: 100, CreatedBy: "fixture", Payload: artifact, PayloadHash: helm.CanonicalFingerprint(artifact)}))
		a.stopFinal = true
		if err := a.tick(&deploymentReconciler{store: db, now: a.now}, a.move("fleet", isolatedPod("dst", "10.0.0.2"))); !errors.Is(err, errStopMove) {
			t.Fatal("the move did not leave its final transfer running", err)
		}
		return a
	}
	leftPre := func(t *testing.T, db *platformstate.Store) *isolatedActivation {
		a := newSharedToShared(t, db, 1)
		run, crash := context.WithCancel(t.Context())
		sm := a.move("fleet", isolatedPod("dst", "10.0.0.2"))
		pair := sm.CheckPair
		sm.CheckPair = func(ctx context.Context, s migration.MoveState) error {
			if a.sends["finish-rsync-import-pre"] > 0 {
				crash()
				return context.Canceled
			}
			return pair(ctx, s)
		}
		for i := 0; i < 5 && run.Err() == nil; i++ {
			_ = sm.Run(run, a.load())
		}
		if run.Err() == nil {
			t.Fatal("the move did not reach its pre copy")
		}
		row, err := db.MigrationTasks.Get(ctx, platformstate.MigrationTransferTaskID("mig-"+a.id, "pre"))
		check(err)
		owner, restarts, expires := "pod-fleet:0", 0, a.clock.Add(time.Hour).UnixMilli()
		crashed := *row
		crashed.Status, crashed.Attempt, crashed.AttemptID, crashed.LeaseOwner, crashed.LeasePod, crashed.LeaseRestartCount, crashed.LeaseExpiresAt, crashed.CompletedAt, crashed.Error = "running", row.Attempt+1, row.AttemptID+"-crashed", &owner, &platformstate.MigrationTransferLeasePod{Name: "fleet", UID: "pod-fleet"}, &restarts, &expires, nil, nil
		check(db.MigrationTasks.Claim(ctx, crashed, row.Revision, false))
		return a
	}
	intoRollback := func(t *testing.T, a *isolatedActivation) {
		a.stopAt = "rollback:unmount-target"
		if err := a.tick(&deploymentReconciler{store: a.db, now: a.now}, a.move("fleet", isolatedPod("dst-2", "10.0.0.4"))); !errors.Is(err, errStopMove) {
			t.Fatal("the move did not enter its own rollback", err)
		}
	}
	task := func(t *testing.T, a *isolatedActivation, mode string) platformstate.MigrationTransferTask {
		row, err := a.db.MigrationTasks.Get(ctx, platformstate.MigrationTransferTaskID("mig-"+a.id, mode))
		check(err)
		if row == nil {
			t.Fatal("no", mode, "transfer")
		}
		return *row
	}
	sharedMove := func(t *testing.T, db *platformstate.Store, stopAt string) *isolatedActivation {
		a := newSharedToShared(t, db, 1)
		a.stopAt = stopAt
		if err := a.tick(&deploymentReconciler{store: db, now: a.now}, a.move("fleet", isolatedPod("dst", "10.0.0.2"))); !errors.Is(err, errStopMove) {
			t.Fatal("the move did not reach", stopAt, err)
		}
		return a
	}
	evicted := func(gw string) []map[string]any {
		return []map[string]any{
			clusterPod(gw, "dst", "10.0.0.2", "Failed", absentTargetImage("octogee-gateway-builder"), false, false),
			clusterPod(gw, "dst-3", "", "Pending", absentTargetImage("octogee-gateway-builder"), false, false),
		}
	}

	drainedBuilder := func(t *testing.T, phase string) *absentTargetMove {
		t.Helper()
		db := setup(t)
		a := newIsolatedActivation(t, db, 80, "gce-vm")
		m := wire(a)
		src, err := m.d.movePod(ctx, a.from)
		check(err)
		a.stopAt = phase
		a.replying = phase == "resume-busy-source"
		if err := a.moveFrom("fleet", src, isolatedPod("dst", "10.0.0.2")).Run(ctx, a.load()); !errors.Is(err, errStopMove) {
			t.Fatal("did not reach final drain", err)
		}
		rt, err := db.FleetRegistry.Get(ctx, a.to)
		check(err)
		home := rt.VMHome
		if home == nil {
			home = map[string]any{}
		}
		home["idleSleep"] = map[string]any{"epoch": 10}
		check(db.FleetRegistry.Patch(ctx, a.to, map[string]any{"vmHome": home}, nil))
		return m
	}

	t.Run("paused target cannot inherit a stale wake", func(t *testing.T) {
		m := drainedBuilder(t, "final-sync-state")
		paused, discovered := false, false
		m.cluster.onList = func(id string) { discovered = true }
		m.cluster.onGet = func(name string) {
			if name == "fleet" && !paused {
				check(m.db.Gateways.PatchRoot(ctx, m.to, map[string]any{"desiredStatus": "paused"}, nil))
				paused = true
			}
		}
		err := m.d.sharedMove(ctx, m.load())
		rt, getErr := m.db.FleetRegistry.Get(ctx, m.to)
		check(getErr)
		if err == nil || !paused || nestedMap(rt.VMHome, "idleSleep")["wakeRequestedAt"] != nil {
			t.Fatal("stale move requested wake after pause", err, paused, rt.VMHome)
		}
		if discovered {
			t.Fatal("continued source discovery after placement changed")
		}
	})

	for _, tc := range []struct{ phase, action string }{{"quiesce-source", "quiesce"}, {"remove-schedules", "schedules"}} {
		t.Run("recovery waits for "+tc.phase, func(t *testing.T) {
			m := drainedBuilder(t, tc.phase)
			rt, err := m.db.FleetRegistry.Get(ctx, m.to)
			check(err)
			delete(rt.VMHome, "idleSleep")
			check(m.db.FleetRegistry.Patch(ctx, m.to, map[string]any{"vmHome": rt.VMHome}, nil))
			src, err := m.d.movePod(ctx, m.from)
			check(err)
			first := m.moveFrom("fleet", src, isolatedPod("dst", "10.0.0.2"))
			observed := false
			// The first worker has sent the request, but the supervisor has
			// not yet stopped chat or removed the schedules.
			first.Worker.Client = &surge.SurgeRuntimeClient{PrivateKey: m.client.PrivateKey, Transport: registryTransport(func(req *http.Request) (*http.Response, error) {
				if !observed && strings.HasPrefix(req.URL.Path, "/"+tc.action+"/") {
					observed = true
					rt.VMHome["idleSleep"] = map[string]any{"epoch": 10}
					check(m.db.FleetRegistry.Patch(ctx, m.to, map[string]any{"vmHome": rt.VMHome}, nil))
					err := m.d.sharedMove(ctx, m.load())
					if !errors.Is(err, migration.ErrWakePending) || !isDependencyWait(err) || m.sends["resume"] != 0 || m.sends["restore"] != 0 {
						t.Errorf("recovery overtook %s: %v %v", tc.phase, err, m.sends)
					}
					if tc.action == "quiesce" {
						m.stopAt = "remove-schedules"
					} else {
						m.stopAt = "flush-source"
					}
				}
				return m.serve(req)
			})}
			_ = first.Run(ctx, m.load())
			if !observed {
				t.Fatal("source mutation never reached supervisor")
			}
			if err := m.d.sharedMove(ctx, m.load()); !errors.Is(err, migration.ErrWakePending) {
				t.Fatal(err)
			}
			if owner, serving := m.served(); !serving || owner != m.from || m.sends["resume"] != 1 || m.sends["restore"] != 1 {
				t.Fatal("did not restore Shared after the outstanding mutation", owner, m.sends)
			}
		})
	}

	t.Run("schedule restore holds the transfer until commit", func(t *testing.T) {
		m := drainedBuilder(t, "final-sync-state")
		checked := false
		m.cluster.onList = func(id string) {
			if id != m.from || m.sends["restore"] != 1 || checked {
				return
			}
			checked = true
			// A second worker cannot complete the restore and allow the
			// user to delete jobs while the first restore is still in flight.
			var uid string
			err := m.db.Pool().QueryRow(ctx, "SELECT uid FROM "+m.db.Schema()+".schedule_transfers WHERE uid=$1 AND migration_id=$2 FOR UPDATE NOWAIT", m.uid, "mig-"+m.id).Scan(&uid)
			if platformstate.SQLState(err) != "55P03" {
				t.Errorf("concurrent worker can complete the restore before commit: %q %v", uid, err)
			}
		}
		if err := m.d.sharedMove(ctx, m.load()); !errors.Is(err, migration.ErrWakePending) || !checked {
			t.Fatal("missed restore", err, m.sends)
		}
		if err := m.d.sharedMove(ctx, m.load()); !errors.Is(err, migration.ErrWakePending) || m.sends["restore"] != 1 {
			t.Fatal("stale worker reapplied restored schedules", err, m.sends)
		}
	})

	t.Run("resume Shared after a busy final drain while the guest sleeps", func(t *testing.T) {
		m := drainedBuilder(t, "resume-busy-source")
		for range 2 {
			if err := m.d.sharedMove(ctx, m.load()); !errors.Is(err, migration.ErrWakePending) {
				t.Fatal(err)
			}
			if owner, serving := m.served(); !serving || owner != m.from || m.sends["resume"] != 1 || m.sends["restore"] != 0 || migration.RollingBack(m.load()) {
				t.Fatal("busy reply should keep its pending move", owner, m.sends)
			}
		}
	})

	for _, change := range []string{"paused", "reassigned"} {
		t.Run("no pod wake after target "+change+" during discovery", func(t *testing.T) {
			db := setup(t)
			m := wire(activation(t, db, "pre-sync-state"))
			_, err := db.SleepState.EnsureAwake(ctx, m.to, "gke-pod-snapshot", "", 1)
			check(err)
			epoch, err := db.SleepState.BeginSleepPrep(ctx, m.to, "fleet", 10, 100)
			check(err)
			check(db.SleepState.CommitSleeping(ctx, m.to, epoch, "snap", "hash", 1, nil, nil, 20))
			changed := false
			m.cluster.onList = func(id string) {
				if changed || id != m.from {
					return
				}
				patch := map[string]any{"desiredStatus": "paused"}
				if change == "reassigned" {
					patch = map[string]any{"ownerUid": "other-user", "builderSlug": "other-builder", "allocation": map[string]any{"leaseId": "another-lease", "generation": 2, "claimedByUid": "other-user"}}
				}
				check(db.Gateways.PatchRoot(ctx, m.to, patch, nil))
				changed = true
			}
			wakes := 0
			m.d.wakeGateway = func(context.Context, string, string) error { wakes++; return errors.New("unexpected stale wake") }
			if err := m.d.sharedMove(ctx, m.load()); err == nil || !changed || wakes != 0 {
				t.Fatalf("changed=%v stale wake calls=%d err=%v", changed, wakes, err)
			}
		})
	}

	for _, source := range []string{"missing", "replaced", "unchanged"} {
		t.Run("pod wake despite Shared source "+source, func(t *testing.T) {
			db := setup(t)
			a := newIsolatedActivation(t, db, 1, "cluster")
			check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{GatewayID: a.to, Release: 1, CreatedAt: 100, CreatedBy: "fixture", Payload: artifact, PayloadHash: helm.CanonicalFingerprint(artifact)}))
			m := wire(a)
			src, err := m.d.movePod(ctx, a.from)
			check(err)
			a.stopAt = "final-sync-state"
			if err := a.moveFrom("fleet", src, isolatedPod("dst", "10.0.0.2")).Run(ctx, a.load()); !errors.Is(err, errStopMove) {
				t.Fatal("drain", err)
			}
			switch source {
			case "missing":
				delete(m.cluster.pods, m.from)
			case "replaced":
				m.cluster.pods[m.from] = []map[string]any{clusterPod(m.from, "replacement", "10.0.0.7", "Running", absentTargetImage("octogee-gateway"), true, false)}
			}
			_, err = db.SleepState.EnsureAwake(ctx, m.to, "gke-pod-snapshot", "", 1)
			check(err)
			epoch, err := db.SleepState.BeginSleepPrep(ctx, m.to, "fleet", 10, 100)
			check(err)
			check(db.SleepState.CommitSleeping(ctx, m.to, epoch, "snap", "hash", 1, nil, nil, 20))
			wakes := 0
			m.d.wakeGateway = func(_ context.Context, id, reason string) error {
				wakes++
				if id != m.to || reason != "migration" {
					t.Fatalf("wrong wake: %q %q", id, reason)
				}
				if source == "unchanged" {
					if gw, ok := m.served(); !ok || gw != m.from {
						t.Fatal("waited on wake before restoring Shared")
					}
				}
				return errors.New("waiting for pod")
			}
			err = m.d.sharedMove(ctx, m.load())
			if err == nil || wakes != 1 {
				t.Fatalf("target wake requests=%d, err=%v", wakes, err)
			}
			if source != "unchanged" && (m.sends["resume"] != 0 || m.sends["restore"] != 0) {
				t.Fatal("unverified source restored", m.sends)
			}
		})
	}

	t.Run("resume Shared requests wake despite a replaced source", func(t *testing.T) {
		m := drainedBuilder(t, "final-sync-state")
		m.cluster.pods[m.from] = []map[string]any{clusterPod(m.from, "replacement", "10.0.0.7", "Running", absentTargetImage("octogee-gateway"), true, false)}
		if err := m.d.sharedMove(ctx, m.load()); err == nil || m.sends["resume"] != 0 || m.sends["restore"] != 0 {
			t.Fatal("unexpected recovery on replaced source", err, m.sends)
		}
		rt, err := m.db.FleetRegistry.Get(ctx, m.to)
		check(err)
		if nestedMap(rt.VMHome, "idleSleep")["wakeRequestedAt"] == nil {
			t.Fatal("replaced source prevented wake demand")
		}
	})

	t.Run("resume Shared after controller restart between schedule restore and commit", func(t *testing.T) {
		m := drainedBuilder(t, "final-sync-state")
		// Interrupt the final source verification after the restore response.
		m.cluster.onList = func(id string) {
			if id == m.from && m.sends["restore"] == 1 {
				m.cluster.pods[id] = nil
			}
		}
		if err := m.d.sharedMove(ctx, m.load()); err == nil || errors.Is(err, migration.ErrWakePending) || m.sends["restore"] != 1 {
			t.Fatal("did not interrupt before commit", err, m.sends)
		}
		restarted := wire(m.isolatedActivation)
		for range 2 {
			if err := restarted.d.sharedMove(ctx, restarted.load()); !errors.Is(err, migration.ErrWakePending) {
				t.Fatal(err)
			}
		}
		if gw, ok := restarted.served(); !ok || gw != m.from || m.sends["restore@10.0.0.1"] != 2 || m.sends["finish-rsync-import-final"] != 0 {
			t.Fatal("restart did not reconcile the uncertain restore once", gw, m.sends)
		}
	})

	for _, phase := range []string{"quiesce-source", "remove-schedules", "flush-source", "final-sync-state"} {
		t.Run("resume Shared while the unclaimed guest wakes at "+phase, func(t *testing.T) {
			m := drainedBuilder(t, phase)
			wantRestore := 1
			if phase == "quiesce-source" {
				wantRestore = 0
			}
			for range 2 {
				err := m.d.sharedMove(ctx, m.load())
				if !errors.Is(err, migration.ErrWakePending) {
					t.Fatal("expected cleanup to wait for the target", err)
				}
				owner, serving := m.served()
				if !serving || owner != m.from || m.sends["resume@10.0.0.1"] != 1 || m.sends["restore@10.0.0.1"] != wantRestore || m.sends["finish-rsync-import-final"] != 0 || !migration.RollingBack(m.load()) {
					t.Fatal("Shared is unavailable while waiting for cleanup", owner, m.sends)
				}
			}
			rt, err := m.db.FleetRegistry.Get(ctx, m.to)
			check(err)
			delete(rt.VMHome, "idleSleep")
			check(m.db.FleetRegistry.Patch(ctx, m.to, map[string]any{"vmHome": rt.VMHome}, nil))
			src, err := m.d.movePod(ctx, m.from)
			check(err)
			sm := m.moveFrom("fleet", src, isolatedPod("dst", "10.0.0.2"))
			check(sm.Run(ctx, m.load()))
			if owner, serving := m.served(); !serving || owner != m.from || m.sends["resume"] != 1 || m.sends["restore"] != wantRestore || m.sends["unmount-"+m.to+"@10.0.0.2"] != 1 || m.load().Status != "failed" {
				t.Fatal("rollback did not finish cleanup with Shared still serving", owner, m.sends, m.load().Status)
			}
		})
	}

	t.Run("cancel a sleeping target without a schedulable pod", func(t *testing.T) {
		db := setup(t)
		m := wire(activation(t, db, "flush-source"), evicted("gw-ack-1")...)
		m.loop(t, 6*time.Hour, false, func(op platformstate.OperationRecord) bool {
			return op.StallPark != nil && op.StallPark["resumedAt"] == nil
		})
		m.cancelWith(t, m.observe, http.StatusAccepted)
		_, err := db.SleepState.EnsureAwake(ctx, m.to, "gke-pod-snapshot", "", 1)
		check(err)
		epoch, err := db.SleepState.BeginSleepPrep(ctx, m.to, "fleet", 10, 100)
		check(err)
		check(db.SleepState.CommitSleeping(ctx, m.to, epoch, "snap", "hash", 1, nil, nil, 20))
		wakes := 0
		m.d.wakeGateway = func(context.Context, string, string) error {
			wakes++
			return errors.New("unschedulable")
		}
		m.loop(t, time.Hour, true, nil)
		if wakes != 0 {
			t.Errorf("tried to wake an absent target %d times", wakes)
		}
		m.assertRolledBack(t, cancelledRolledBack)
		if m.sends["resume@10.0.0.1"] != 1 || m.sends["restore@10.0.0.1"] != 1 {
			t.Fatal("failed to restore Shared", m.sends)
		}
	})

	t.Run("a quiesced activation whose target pod was evicted and cannot be scheduled is stuck, then a cancel rolls it back without the target", func(t *testing.T) {
		db := setup(t)
		m := wire(activation(t, db, "flush-source"), evicted("gw-ack-1")...)
		last := m.loop(t, 6*time.Hour, false, func(op platformstate.OperationRecord) bool {
			return op.StallPark != nil && op.StallPark["resumedAt"] == nil
		})
		if op := m.load(); op.Status != "running" || op.StallPark == nil || last == nil {
			t.Fatal("expected the move to park while its target has no running pod", op.Status, last)
		}
		if row, err := db.Gateways.GetAssignment(ctx, m.from, m.uid); err != nil || row == nil || row.State != "quiescing" {
			t.Fatal("the source should stay quiesced while the move is stuck", row, err)
		}
		if _, ok := m.served(); ok {
			t.Fatal("no gateway should serve the user while the move is stuck")
		}
		calls := m.targetCalls()
		m.cancelWith(t, m.observe, http.StatusAccepted)
		m.loop(t, time.Hour, true, nil)
		m.assertRolledBack(t, cancelledRolledBack)
		transfer, err := db.ScheduleTransfers.Get(ctx, m.uid, "mig-"+m.id)
		check(err)
		if transfer == nil || transfer.RestoredTo != m.from || m.sends["resume@10.0.0.1"] != 1 || m.sends["restore@10.0.0.1"] != 1 || m.targetCalls() != calls {
			t.Fatal("the rollback did not restore the source alone", transfer, m.sends)
		}
		m.failActivation(t)
		m.reactivate(t, m.d)
	})

	t.Run("a move between shared gateways whose target has no pod before quiescence is cancelled with no gateway call", func(t *testing.T) {
		db := setup(t)
		m := wire(sharedMove(t, db, "pre-sync-state"))
		m.loop(t, 10*time.Minute, false, nil)
		if gw, ok := m.served(); !ok || gw != m.from {
			t.Fatal("the source should keep serving the user", gw)
		}
		before := len(m.sends)
		m.cancelWith(t, m.observe, http.StatusAccepted)
		m.loop(t, time.Hour, true, nil)
		m.assertRolledBack(t, cancelledRolledBack)
		if len(m.sends) != before {
			t.Fatal("a rollback with nothing to release made a gateway call", m.sends)
		}
	})

	t.Run("a target pod that is terminating but still running holds the rollback until it is gone", func(t *testing.T) {
		db := setup(t)
		m := wire(sharedMove(t, db, "flush-source"), clusterPod("shared-b", "dst", "10.0.0.2", "Running", absentTargetImage("octogee-gateway"), true, true))
		calls := m.targetCalls()
		m.cancelWith(t, m.observe, http.StatusAccepted)
		m.loop(t, 30*time.Minute, true, nil)
		if op := m.load(); op.Status != "running" || m.sends["resume@10.0.0.1"] != 0 {
			t.Fatal("the rollback went ahead while the target pod could still hold the copy", op.Status, m.sends)
		}
		m.cluster.pods[m.to] = nil
		m.loop(t, time.Hour, true, nil)
		m.assertRolledBack(t, cancelledRolledBack)
		if m.sends["resume@10.0.0.1"] != 1 || m.sends["restore@10.0.0.1"] != 1 || m.targetCalls() != calls {
			t.Fatal("the rollback did not restore the source alone", m.sends)
		}
	})

	t.Run("a target pod that comes back before the rollback writes is released through the normal rollback", func(t *testing.T) {
		db := setup(t)
		m := wire(sharedMove(t, db, "flush-source"))
		m.cluster.onList = func(gw string) {
			if gw == m.to && m.sends["restore@10.0.0.1"] == 1 && len(m.cluster.pods[m.to]) == 0 {
				m.cluster.pods[m.to] = []map[string]any{clusterPod(m.to, "dst-2", "10.0.0.4", "Running", absentTargetImage("octogee-gateway"), true, false)}
			}
		}
		m.cancelWith(t, m.observe, http.StatusAccepted)
		m.loop(t, time.Hour, true, nil)
		m.assertRolledBack(t, cancelledRolledBack)
		if m.sends["unmount-"+m.to+"@10.0.0.4"] != 1 || m.sends["restore@10.0.0.1"] != 2 {
			t.Fatal("the returned target pod was not released by the rollback", m.sends)
		}
	})

	t.Run("a move whose own rollback finds its target without a pod finishes the rollback", func(t *testing.T) {
		db := setup(t)
		a := sharedMove(t, db, "flush-source")
		inner := a.client
		a.client = &surge.SurgeRuntimeClient{PrivateKey: inner.PrivateKey, Transport: registryTransport(func(req *http.Request) (*http.Response, error) {
			if strings.HasPrefix(req.URL.Path, "/unmount") {
				return nil, errors.New("connect: no route to host")
			}
			return a.serve(req)
		})}
		if err := a.tick(&deploymentReconciler{store: db, now: a.now}, a.move("fleet", isolatedPod("dst-2", "10.0.0.4"))); err == nil {
			t.Fatal("expected the rollback to fail at the unmount")
		}
		if op := a.load(); op.Status != "running" || len(op.Steps) < 2 || op.Steps[len(op.Steps)-1].(map[string]any)["name"] != "rollback:unmount-target" {
			t.Fatal("the move did not begin its own rollback", op.Status, op.Steps)
		}
		a.client = inner
		m := wire(a)
		m.loop(t, time.Hour, true, nil)
		m.assertRolledBack(t, "shared migration failed before final sync; source retained")
		if m.sends["resume@10.0.0.1"] != 1 || m.sends["restore@10.0.0.1"] != 1 {
			t.Fatal("the source was not restored", m.sends)
		}
	})

	t.Run("an activation whose target pod is gone with its final transfer left running rolls back and closes the transfer", func(t *testing.T) {
		db := setup(t)
		a := leftFinal(t, db)
		if row := task(t, a, "final"); row.Status != "running" {
			t.Fatal("the final transfer was not left running", row.Status)
		}
		m := wire(a, evicted(a.to)...)
		if out := m.cancelWith(t, m.observe, http.StatusConflict); out["reasonCode"] != "final-copy-started" {
			t.Fatal("a cancel with a final transfer was not refused", out)
		}
		intoRollback(t, a)
		calls := m.targetCalls()
		last := m.loop(t, time.Hour, true, nil)
		op := m.load()
		user, err := db.Users.Get(ctx, m.uid)
		check(err)
		src, err := db.Gateways.GetAssignment(ctx, m.from, m.uid)
		check(err)
		if op.Status != "failed" || op.RolledBack == nil || !*op.RolledBack || op.CutoverCommittedAt != nil || src == nil || src.State != "serving" || user.Fences.Migration != nil || user.Gateway.GatewayID != m.from {
			t.Fatal("the rollback did not finish on the source", op.Status, op.Error, last)
		}
		if row := task(t, a, "final"); row.Status != "failed" || m.sends["resume@10.0.0.1"] != 1 || m.sends["restore@10.0.0.1"] != 1 || m.targetCalls() != calls {
			t.Fatal("the transfer was not closed with the source restored once and no target call", row.Status, m.sends)
		}
	})

	t.Run("a rollback whose target pod is gone keeps waiting while another live controller holds the running transfer", func(t *testing.T) {
		db := setup(t)
		a := leftFinal(t, db)
		intoRollback(t, a)
		m := wire(a, evicted(a.to)...)
		m.cluster.controllers = []string{"fleet-2"}
		m.d.env = map[string]string{"POD_NAME": "fleet-2", "POD_UID": "pod-fleet-2"}
		last := m.loop(t, time.Hour, true, nil)
		row := task(t, a, "final")
		if op := m.load(); op.Status != "running" || op.RolledBack != nil || last == nil || last.Error() != failureMessage("migrate-user", errors.New("previous controller still owns transfer")) || row.Status != "running" || row.Attempt != 1 || m.sends["resume@10.0.0.1"] != 0 {
			t.Fatal("a transfer another controller may still drive was closed", op.Status, last, row.Status, m.sends)
		}
	})

	t.Run("a move between shared gateways whose target pod is gone with its pre transfer left running rolls back and closes the transfer", func(t *testing.T) {
		db := setup(t)
		a := leftPre(t, db)
		if row := task(t, a, "pre"); row.Status != "running" {
			t.Fatal("the pre transfer was not left running", row.Status)
		}
		m := wire(a)
		if out := m.cancelWith(t, m.observe, http.StatusConflict); out["reasonCode"] != "transfer-in-flight" {
			t.Fatal("a cancel with a running transfer was not refused", out)
		}
		intoRollback(t, a)
		calls := m.targetCalls()
		last := m.loop(t, time.Hour, true, nil)
		op := m.load()
		if gw, ok := m.served(); op.Status != "failed" || op.RolledBack == nil || !*op.RolledBack || !ok || gw != m.from {
			t.Fatal("the rollback did not finish on the source", op.Status, op.Error, last)
		}
		if row := task(t, a, "pre"); row.Status != "failed" || m.targetCalls() != calls {
			t.Fatal("the transfer was not closed without a target call", row.Status, m.sends)
		}
	})

	t.Run("an activation without a disk whose writer pod is gone", func(t *testing.T) {
		const message = "isolated target pod replaced before cutover; source retained"
		image := absentTargetImage("octogee-gateway-builder")
		diskless := func(t *testing.T) *isolatedActivation {
			db := setup(t)
			a := newIsolatedActivation(t, db, 1, "cluster")
			check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{GatewayID: a.to, Release: 1, CreatedAt: 100, CreatedBy: "fixture", Payload: artifact, PayloadHash: helm.CanonicalFingerprint(artifact)}))
			check(db.Gateways.PatchRoot(ctx, a.to, map[string]any{
				"allocation":      map[string]any{"leaseId": "lease", "generation": 1, "claimedByUid": a.uid, "kind": "disposable-builder", "ephemeralHomeGiB": 4},
				"ephemeralWriter": map[string]any{"podUid": "dst", "podName": "dst", "node": map[string]any{"providerId": "gce://proj-a/zone-a/node-a", "instanceId": "123"}}}, nil))
			return a
		}
		reach := func(t *testing.T, a *isolatedActivation, stop func()) {
			stop()
			if err := a.tick(&deploymentReconciler{store: a.db, now: a.now}, a.move("fleet", isolatedPod("dst", "10.0.0.2"))); !errors.Is(err, errStopMove) {
				t.Fatal("the move did not reach its starting point", err)
			}
		}
		lose := func(a *isolatedActivation) {
			inner := a.client
			a.client = &surge.SurgeRuntimeClient{PrivateKey: inner.PrivateKey, Transport: registryTransport(func(req *http.Request) (*http.Response, error) {
				if slices.Contains([]string{"10.0.0.2", "10.0.0.4"}, req.URL.Hostname()) {
					a.sends["refused@"+req.URL.Hostname()]++
					return nil, errors.New("connect: connection refused")
				}
				return a.serve(req)
			})}
		}
		failFinal := func(t *testing.T, a *isolatedActivation) {
			row, reason := task(t, a, "final"), "controller stopped during transfer"
			check(a.db.MigrationTasks.Finish(ctx, row.ID, platformstate.MigrationTransferClaim{Attempt: row.Attempt, AttemptID: row.AttemptID, LeaseOwner: *row.LeaseOwner}, a.clock.UnixMilli(), &reason))
		}
		exclude := func(t *testing.T, a *isolatedActivation, method string) {
			root, err := a.db.Gateways.GetRoot(ctx, a.to)
			check(err)
			writer := maps.Clone(root.EphemeralWriter)
			writer["exclusion"] = map[string]any{"at": a.clock.UnixMilli(), "method": method}
			check(a.db.Gateways.PatchRoot(ctx, a.to, map[string]any{"ephemeralWriter": writer}, nil))
		}
		crashing := func(a *isolatedActivation) map[string]any {
			pod := clusterPod(a.to, "dst-2", "10.0.0.4", "Running", image, true, false)
			delete(nestedMap(pod, "status"), "conditions")
			gateway := nestedMap(pod, "status")["containerStatuses"].([]any)[0].(map[string]any)
			gateway["state"], gateway["restartCount"] = map[string]any{"waiting": map[string]any{"reason": "CrashLoopBackOff"}}, 8
			return pod
		}
		restarted := func(a *isolatedActivation) map[string]any {
			pod := clusterPod(a.to, "dst-2", "10.0.0.4", "Running", image, true, false)
			delete(nestedMap(pod, "status"), "conditions")
			return pod
		}
		exited := func(a *isolatedActivation) map[string]any {
			pod := clusterPod(a.to, "dst", "10.0.0.2", "Failed", image, true, false)
			for _, raw := range nestedMap(pod, "status")["containerStatuses"].([]any) {
				c := raw.(map[string]any)
				c["state"] = map[string]any{"terminated": map[string]any{"containerID": c["containerID"], "finishedAt": "2026-12-15T00:00:00Z"}}
			}
			return pod
		}
		assertSource := func(t *testing.T, m *absentTargetMove, last error) {
			t.Helper()
			op := m.load()
			if op.Status != "failed" || op.RolledBack == nil || !*op.RolledBack || op.CutoverCommittedAt != nil || op.Error == nil || *op.Error != message {
				t.Fatal("the move did not end as rolled back", op.Status, value(op.Error), last)
			}
			user, err := m.db.Users.Get(ctx, m.uid)
			check(err)
			target, err := m.db.Gateways.GetAssignment(ctx, m.to, m.uid)
			check(err)
			if gw, ok := m.served(); !ok || gw != m.from || target != nil || user.Fences.Migration != nil || user.Gateway.GatewayID != m.from {
				t.Fatal("the user is not serving on the source with the fence cleared", gw, target, user.Fences.Migration)
			}
			root, err := m.db.Gateways.GetRoot(ctx, m.to)
			check(err)
			if root.EphemeralWriter["podUid"] != "dst" {
				t.Fatal("the rollback handed the home to another pod", root.EphemeralWriter)
			}
		}
		final := func(t *testing.T, a *isolatedActivation) {
			reach(t, a, func() { a.stopFinal = true })
			failFinal(t, a)
		}
		none := func(*isolatedActivation) []map[string]any { return nil }
		for _, tc := range []struct {
			name     string
			start    func(*testing.T, *isolatedActivation)
			pods     func(*isolatedActivation) []map[string]any
			quiesced int
		}{
			{"after a failed final copy, with a replacement in a crash loop", final, func(a *isolatedActivation) []map[string]any { return []map[string]any{crashing(a)} }, 1},
			{"after a failed final copy, with a replacement that has just restarted", final, func(a *isolatedActivation) []map[string]any { return []map[string]any{restarted(a)} }, 1},
			{"after a failed final copy, with no other pod", final, none, 1},
			{"with its final copy left running", func(t *testing.T, a *isolatedActivation) { reach(t, a, func() { a.stopFinal = true }) }, none, 1},
			{"after the target acknowledged the final copy", func(t *testing.T, a *isolatedActivation) { reach(t, a, func() { a.stopOnAck = true }) }, func(a *isolatedActivation) []map[string]any { return []map[string]any{crashing(a)} }, 1},
			{"before the source was quiesced", func(t *testing.T, a *isolatedActivation) { reach(t, a, func() { a.stopAt = "pre-sync-state" }) }, func(a *isolatedActivation) []map[string]any { return []map[string]any{crashing(a)} }, 0},
			{"with its node proven gone", func(t *testing.T, a *isolatedActivation) { final(t, a); exclude(t, a, "compute-instance-gone") }, func(a *isolatedActivation) []map[string]any { return []map[string]any{crashing(a)} }, 1},
			{"with its pod exited", func(t *testing.T, a *isolatedActivation) { final(t, a); exclude(t, a, "terminal-pod") }, func(a *isolatedActivation) []map[string]any { return []map[string]any{exited(a)} }, 1},
		} {
			t.Run(tc.name+" rolls back, and the user can activate again", func(t *testing.T) {
				a := diskless(t)
				tc.start(t, a)
				lose(a)
				m := wire(a, tc.pods(a)...)
				calls := m.targetCalls()
				last := m.loop(t, time.Hour, false, nil)
				assertSource(t, m, last)
				if m.sends["resume@10.0.0.1"] != tc.quiesced || m.sends["restore@10.0.0.1"] != tc.quiesced || m.targetCalls() != calls {
					t.Fatal("the rollback did not restore the source alone", m.sends)
				}
				m.failActivation(t)
				m.reactivate(t, m.d)
			})
		}

		t.Run("holds the rollback while the writer pod is still shutting down", func(t *testing.T) {
			a := diskless(t)
			final(t, a)
			lose(a)
			m := wire(a, clusterPod(a.to, "dst", "10.0.0.2", "Running", image, true, true), crashing(a))
			last := m.loop(t, 30*time.Minute, true, nil)
			if op := m.load(); op.Status != "running" || last == nil || m.sends["resume@10.0.0.1"] != 0 {
				t.Fatal("the rollback went ahead while the writer could still run", op.Status, last, m.sends)
			}
			m.cluster.pods[m.to] = m.cluster.pods[m.to][1:]
			last = m.loop(t, time.Hour, true, nil)
			assertSource(t, m, last)
		})

		t.Run("holds the rollback when the writer pod shows up again after it looked gone", func(t *testing.T) {
			a := diskless(t)
			final(t, a)
			lose(a)
			m := wire(a, crashing(a))
			reads := 0
			m.cluster.onGet = func(name string) {
				if name != "dst" {
					return
				}
				if reads++; reads == 2 {
					m.cluster.pods[m.to] = append(m.cluster.pods[m.to], clusterPod(a.to, "dst", "10.0.0.2", "Running", image, true, true))
				}
			}
			last := m.loop(t, 30*time.Minute, true, nil)
			if op := m.load(); reads < 2 || op.Status != "running" || last == nil || m.sends["resume@10.0.0.1"] != 0 {
				t.Fatal("the rollback went ahead while the writer could still run", reads, op.Status, last, m.sends)
			}
		})

		t.Run("lost while the source waits to resume after a busy drain resumes the source", func(t *testing.T) {
			a := diskless(t)
			inner, busy := a.client, 0
			a.client = &surge.SurgeRuntimeClient{PrivateKey: inner.PrivateKey, Transport: registryTransport(func(req *http.Request) (*http.Response, error) {
				if !strings.HasPrefix(req.URL.Path, "/quiesce") {
					return a.serve(req)
				}
				busy++
				rec := httptest.NewRecorder()
				err := json.NewEncoder(rec).Encode(map[string]any{"slug": a.slug, "migrationId": "mig-" + a.id, "drained": false, "runningCount": 1})
				return rec.Result(), err
			})}
			reach(t, a, func() { a.stopAt = "resume-busy-source" })
			lose(a)
			m := wire(a, crashing(a))
			last := m.loop(t, time.Hour, true, nil)
			assertSource(t, m, last)
			if busy == 0 || m.sends["resume@10.0.0.1"] != 1 {
				t.Fatal("the source was not resumed once", busy, m.sends)
			}
		})

		t.Run("does not cut over to a writer that was excluded after its acknowledgment", func(t *testing.T) {
			a := diskless(t)
			reach(t, a, func() { a.stopOnAck = true })
			exclude(t, a, "compute-instance-gone")
			a.clock = a.clock.Add(time.Hour)
			err := a.tick(&deploymentReconciler{store: a.db, now: a.now}, a.move("fleet", isolatedPod("dst", "10.0.0.2")))
			if op := a.load(); err == nil || op.Status != "running" || op.CutoverCommittedAt != nil {
				t.Fatal("the user was handed to an excluded writer", op.Status, err)
			}
		})

		for _, step := range []string{"quiesce-source", "final-sync-state"} {
			t.Run("an excluded writer whose pod still reports running gets no step of the move at "+step, func(t *testing.T) {
				a := diskless(t)
				reach(t, a, func() {
					if step == "final-sync-state" {
						a.stopFinal = true
					} else {
						a.stopAt = step
					}
				})
				if step == "final-sync-state" {
					failFinal(t, a)
				}
				exclude(t, a, "compute-instance-gone")
				a.stopAt, a.stopFinal = "", false
				lose(a)
				m := wire(a, clusterPod(a.to, "dst", "10.0.0.2", "Running", image, true, false))
				before, calls := a.load(), m.targetCalls()
				last := m.loop(t, 20*time.Minute, true, nil)
				if op := m.load(); op.Status != "running" || last == nil || len(op.Steps) != len(before.Steps) || m.targetCalls() != calls {
					t.Fatal("the move went on towards an excluded writer", op.Status, op.Steps[len(before.Steps)-1:], last, m.sends)
				}
				m.cluster.pods[m.to] = nil
				last = m.loop(t, time.Hour, true, nil)
				assertSource(t, m, last)
			})
		}

		for name, tc := range map[string]struct {
			excluded, sourceReplaced bool
		}{"with its node proven gone": {excluded: true}, "and whose source pod was replaced too": {sourceReplaced: true}} {
			t.Run(name+" returns the agent stores to the source", func(t *testing.T) {
				a := diskless(t)
				final(t, a)
				if tc.excluded {
					exclude(t, a, "compute-instance-gone")
				}
				lose(a)
				m := wire(a, crashing(a))
				if tc.sourceReplaced {
					m.cluster.pods[m.from] = []map[string]any{clusterPod(m.from, "src-2", "10.0.0.3", "Running", absentTargetImage("octogee-gateway"), true, false)}
				}
				m.d.storeHandoff, m.d.routinesDir = nil, "../../catalogs"
				m.d.env["OPENCLAW_AGENT_STORE_ADMIN_DSN"], m.d.env["OPENCLAW_AGENT_STORE_DSN"] = dsn, dsn
				admin, err := pgx.Connect(ctx, dsn)
				check(err)
				defer admin.Close(ctx)
				scope := admin.Config().Database
				check(pgx.BeginFunc(ctx, admin, func(tx pgx.Tx) error {
					for _, s := range []gatewayStore{{id: a.from, scope: scope, owner: "shared"}, {id: a.to, uid: a.uid, scope: scope, owner: "builder:" + a.uid}} {
						if err := s.issue(ctx, tx, "fixture", func() error { return nil }); err != nil {
							return err
						}
					}
					return nil
				}))
				rows, err := a.db.AgentStores.List(ctx, a.uid)
				check(err)
				store := rows[0]
				_, err = admin.Exec(ctx, "DROP SCHEMA IF EXISTS "+store.Schema+" CASCADE")
				check(err)
				check(pgx.BeginFunc(ctx, admin, func(tx pgx.Tx) error {
					_, err := tx.Exec(ctx, fmt.Sprintf(`SET LOCAL ROLE %[4]s; CREATE SCHEMA %[1]s;
						CREATE TABLE %[1]s.schema_meta (meta_key text,role text,agent_id text); INSERT INTO %[1]s.schema_meta VALUES ('primary','agent','%[2]s');
						CREATE TABLE %[1]s.openclaw_schema_meta (store text,store_id text); INSERT INTO %[1]s.openclaw_schema_meta VALUES ('agent','%[3]s')`,
						store.Schema, store.AgentID, store.StoreID, storeRole("builder", scope+":"+a.uid)))
					return err
				}))
				last := m.loop(t, time.Hour, true, nil)
				var owner string
				check(admin.QueryRow(ctx, "SELECT r.rolname FROM pg_namespace n JOIN pg_roles r ON r.oid=n.nspowner WHERE n.nspname=$1", store.Schema).Scan(&owner))
				op := m.load()
				if op.Status != "failed" || op.RolledBack == nil || !*op.RolledBack || owner != storeRole("shared", scope+":"+a.from) {
					t.Fatal("the source did not get its agent stores back", op.Status, value(op.Error), owner, last)
				}
			})
		}
	})

	present := func(a *isolatedActivation) {
		a.pods["10.0.0.4"] = "dst-2"
		inner := a.client
		a.client = &surge.SurgeRuntimeClient{PrivateKey: inner.PrivateKey, Transport: registryTransport(func(req *http.Request) (*http.Response, error) {
			pod := a.pods[req.URL.Hostname()]
			var rsp map[string]any
			gateway, fleetState := strings.CutPrefix(req.URL.Path, heartbeat.FleetStatePath+"/")
			switch {
			case req.URL.Path == "/health":
				rsp = map[string]any{"status": "ready", "podUid": pod, "rsyncAttemptFencing": true}
			case req.URL.Path == "/surge-ready":
				rsp = map[string]any{"openclawUp": true, "handoffReleased": true}
			case fleetState:
				rsp = map[string]any{"gatewayId": gateway, "podUid": pod, "status": "ready", "version": "v1", "startedAt": 1, "customers": []string{}, "migratingIn": []string{}}
			default:
				return a.serve(req)
			}
			rec := httptest.NewRecorder()
			check(json.NewEncoder(rec).Encode(rsp))
			return rec.Result(), nil
		})}
	}
	for _, tc := range []struct {
		name           string
		source, target surge.SurgePod
		pod            map[string]any
		liveOwner      bool
	}{
		{"a move between shared gateways with its pre transfer left running rolls back to its source with a replaced target pod present", surge.SurgePod{UID: "src", Name: "src", PodIP: "10.0.0.1", GatewayContainerID: "src-gw", EdgeContainerID: "src-edge", Ready: true, GatewayContainerRunning: true}, isolatedPod("dst-2", "10.0.0.4"), clusterPod("shared-b", "dst-2", "10.0.0.4", "Running", absentTargetImage("octogee-gateway"), true, false), false},
		{"a move between shared gateways with its pre transfer left running rolls back to its source with its target pod present and a restarted source", surge.SurgePod{UID: "src", Name: "src", PodIP: "10.0.0.1", GatewayContainerID: "src-gw-2", EdgeContainerID: "src-edge", Ready: true, GatewayContainerRunning: true}, isolatedPod("dst", "10.0.0.2"), clusterPod("shared-b", "dst", "10.0.0.2", "Running", absentTargetImage("octogee-gateway"), true, false), false},
		{"a move between shared gateways with its pre transfer left running keeps waiting with its target pod present while another live controller holds the transfer", surge.SurgePod{UID: "src", Name: "src", PodIP: "10.0.0.1", GatewayContainerID: "src-gw-2", EdgeContainerID: "src-edge", Ready: true, GatewayContainerRunning: true}, isolatedPod("dst", "10.0.0.2"), clusterPod("shared-b", "dst", "10.0.0.2", "Running", absentTargetImage("octogee-gateway"), true, false), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := setup(t)
			a := leftPre(t, db)
			present(a)
			a.stopAt = "rollback:unmount-target"
			if err := a.tick(&deploymentReconciler{store: db, now: a.now}, a.moveFrom("fleet", tc.source, tc.target)); !errors.Is(err, errStopMove) {
				t.Fatal("the move did not enter its own rollback", err)
			}
			a.stopAt = ""
			m := wire(a, tc.pod)
			if tc.liveOwner {
				m.cluster.controllers = []string{"fleet-2"}
				m.d.env = map[string]string{"POD_NAME": "fleet-2", "POD_UID": "pod-fleet-2"}
			}
			last := m.loop(t, time.Hour, true, nil)
			op := m.load()
			if tc.liveOwner {
				if row := task(t, a, "pre"); op.Status != "running" || op.RolledBack != nil || last == nil || last.Error() != failureMessage("migrate-user", errors.New("previous controller still owns transfer")) || row.Status != "running" || m.sends["resume@10.0.0.1"] != 0 {
					t.Fatal("a transfer another controller may still drive was closed", op.Status, last, row.Status, m.sends)
				}
				return
			}
			if gw, ok := m.served(); op.Status != "failed" || op.RolledBack == nil || !*op.RolledBack || !ok || gw != m.from {
				t.Fatal("the rollback did not finish on the source", op.Status, op.Error, last, m.sends)
			}
			if row := task(t, a, "pre"); row.Status != "failed" || m.sends["unmount-"+m.to+"@"+tc.target.PodIP] != 1 {
				t.Fatal("the transfer was not closed and the target copy released", row.Status, m.sends)
			}
		})
	}
}

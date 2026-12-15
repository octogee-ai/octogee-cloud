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

type absentTargetCluster struct {
	pods   map[string][]map[string]any
	onList func(gatewayID string)
}

func (c *absentTargetCluster) Request(_ context.Context, req kube.HTTPRequest) (*kube.HTTPResponse, error) {
	switch {
	case req.Method == "GET" && req.Path == "/api/v1/namespaces/ns/pods/fleet":
		return &kube.HTTPResponse{Status: 200, Body: []byte(`{"metadata":{"name":"fleet","uid":"pod-fleet"},"status":{"phase":"Running","containerStatuses":[{"name":"glm-controller","restartCount":0,"state":{"running":{}}}]}}`)}, nil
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
		schema := fmt.Sprintf("go_fleet_absent_%d", time.Now().UnixNano())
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
		m.d = &deploymentReconciler{store: a.db, now: a.now, namespace: "ns", k8s: kube.NewClient("ns", m.cluster), surge: a.client, env: map[string]string{"POD_NAME": "fleet", "POD_UID": "pod-fleet"}}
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
}

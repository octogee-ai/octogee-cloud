package controller

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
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

type stoppedGuestCluster struct{}

func (stoppedGuestCluster) Request(_ context.Context, req kube.HTTPRequest) (*kube.HTTPResponse, error) {
	switch {
	case req.Method == "GET" && req.Path == "/api/v1/namespaces/ns/pods/fleet":
		return &kube.HTTPResponse{Status: 200, Body: []byte(`{"metadata":{"name":"fleet","uid":"pod-fleet"},"status":{"phase":"Running","containerStatuses":[{"name":"glm-controller","restartCount":0,"state":{"running":{}}}]}}`)}, nil
	case req.Method == "GET" && strings.HasSuffix(req.Path, "/services/octogee-vm-bridge"):
		return &kube.HTTPResponse{Status: 200, Body: []byte(`{"status":{"loadBalancer":{"ingress":[{"ip":"10.0.0.1"}]}}}`)}, nil
	}
	return nil, fmt.Errorf("unexpected cluster request %s %s", req.Method, req.Path)
}

func TestPostgresMoveFromStoppedGuestDoesNotStrandTheUser(t *testing.T) {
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
	schema := fmt.Sprintf("go_fleet_stopped_guest_%d", time.Now().UnixNano())
	_, err = platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema, DeploymentTargetID: "fleet-fixture"})
	check(err)
	defer func() { _, err := pool.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE"); check(err) }()
	db := platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema})

	clock := time.UnixMilli(1_800_000_000_000)
	now := func() time.Time { return clock }
	at := clock.UnixMilli()
	iso, shared, uid, slug := "gw-ann", "shared-b", "u-ann", "ann"
	opID := "builder-return-" + iso + "-g1"

	payload := map[string]any{"imageRepository": "registry/octogee-gateway", "imageTag": "live"}
	for _, id := range []string{iso, shared} {
		root := map[string]any{"gatewayId": id, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard"}
		if id == iso {
			root["gatewayClass"], root["imageProfile"], root["sizingTier"], root["sizingProfile"], root["ownerUid"], root["builderSlug"] = "isolated", "isolated", "s", "small", uid, slug
			root["allocation"] = map[string]any{"kind": "disposable-builder", "schemaVersion": 1, "leaseId": "lease", "generation": 1, "claimedByUid": uid}
		}
		check(db.Gateways.CreateRoot(ctx, root))
		check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{GatewayID: id, Release: 1, CreatedAt: 1, CreatedBy: "fixture", Payload: payload, PayloadHash: helm.CanonicalFingerprint(payload)}))
		check(db.Gateways.PatchRoot(ctx, id, map[string]any{"liveRelease": 1}, nil))
	}
	check(db.FleetRegistry.Create(ctx, map[string]any{"gatewayId": shared, "runtime": "cluster", "createdAt": 1, "release": 1, "lifecycle": "serving", "helm": map[string]any{}, "lastError": map[string]any{}, "heartbeat": map[string]any{"status": "ready", "lastHeartbeatAt": at}, "kubernetes": map[string]any{"status": "ready", "observedAt": at, "totalPods": 1, "readyPods": 1}}))
	check(db.FleetRegistry.Create(ctx, map[string]any{"gatewayId": iso, "runtime": "gce-vm", "createdAt": 1, "release": 1, "lifecycle": "serving", "helm": map[string]any{}, "lastError": map[string]any{}, "heartbeat": map[string]any{"status": "ready", "lastHeartbeatAt": at}, "vm": map[string]any{"instanceName": "vm-ann", "zone": "zone", "instanceId": "123", "internalIp": "10.1.1.2", "status": "RUNNING", "startedAt": 10}, "vmInstance": map[string]any{"replicas": 1, "ownerUid": uid, "builderSlug": slug}}))

	check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: uid, CreatedAt: 1}))
	check(db.Users.Admit(ctx, uid, platformstate.AdmitUserInput{Slug: slug, Persona: map[string]any{"name": "Ann"}, CreatedAt: 1, ProvisioningStartedAt: 2}))
	check(db.Transaction(ctx, platformstate.TransactionOptions{Label: "seed"}, func(tx *platformstate.Store) error {
		if err := tx.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: iso, UID: uid, Slug: slug, Source: "migrate-user", State: "serving", Epoch: 1, CreatedAt: 1, UpdatedAt: 1}); err != nil {
			return err
		}
		return tx.Users.Patch(ctx, uid, map[string]any{"openclaw": map[string]any{"status": "complete"}, "gateway": map[string]any{"gatewayId": iso, "gatewayAssignedAt": 1}}, nil)
	}))
	generation := 1
	check(db.AgentStores.Put(ctx, uid, platformstate.AgentStoreRecord{Kind: "agent", AgentID: "octogee-" + slug + "-coach", GatewayID: &iso, Generation: &generation, StoreID: "12345678-1234-1234-1234-000000000001", Schema: "agent_ann", RecordedAt: 1}))
	check(db.Users.SetActivationLease(ctx, uid, map[string]any{"leaseId": "lease", "generation": 1, "targetGatewayId": iso, "status": "active", "returnRequestedAt": at}, platformstate.ActivationLeaseFence{HasLeaseID: true}))

	placement := adminapi.ServerDeps{Store: db, Now: now}
	reconcile := func() {
		t.Helper()
		u, err := db.Users.Get(ctx, uid)
		check(err)
		check(placement.ReconcileActivation(ctx, u))
	}
	reconcile()
	reconcile()
	load := func() platformstate.OperationRecord {
		t.Helper()
		op, err := db.Journal.GetOperation(ctx, opID)
		check(err)
		if op == nil {
			t.Fatal("return was not enqueued")
		}
		return *op
	}
	if op := load(); op.Status != "pending" || op.Input["toGatewayId"] != shared {
		t.Fatalf("return not queued: %+v", op)
	}

	priv := testFleetKey(t)
	unreachable := &surge.SurgeRuntimeClient{PrivateKey: priv, Now: now, Transport: registryTransport(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("connect: no route to host")
	})}
	guest := &testVM{state: compute.VmDescription{ID: "123", Name: "vm-ann", Zone: "zone", InternalIP: "10.1.1.2", Status: "RUNNING", Metadata: map[string]string{"gateway-id": iso, "octogee-owner-uid": uid}}}
	claim := migration.SharedMove{
		Worker: migration.TransferWorker{DB: db, Client: unreachable, Now: now, Pod: platformstate.MigrationTransferLeasePod{Name: "fleet", UID: "pod-fleet"}, PrepareStores: func(ctx context.Context, in migration.HandoffRequest, verify func(context.Context) error) ([]migration.SourceAnchor, error) {
			return in.Anchors, verify(ctx)
		}},
		Source: surge.SurgePod{UID: compute.GatewayVMPodName(iso, "123"), Name: compute.GatewayVMPodName(iso, "123"), PodIP: "10.1.1.2", Ready: true, GatewayContainerRunning: true},
		Target: surge.SurgePod{UID: "shared-pod", Name: "shared-pod", PodIP: "10.2.0.2", Ready: true, GatewayContainerRunning: true},
		Park: func(context.Context, migration.MoveState, *compute.GuestDisks, func(context.Context) error) error {
			return errors.New("unreachable")
		},
		CheckPair: func(_ context.Context, s migration.MoveState) error {
			if s.Operation.Status == "running" {
				guest.state.Status = "TERMINATED"
				return errors.New("isolated migration guest not current")
			}
			return nil
		},
		Preflight: func(ctx context.Context, _ migration.HandoffRequest, verify func(context.Context) error) error {
			return verify(ctx)
		},
	}
	runErr := claim.Run(ctx, load())
	claimed := load()
	if runErr == nil || claimed.Status != "running" || claimed.StartedAt == nil {
		t.Fatalf("move not claimed before the guest stopped: %v %s", runErr, claimed.Status)
	}

	d := &deploymentReconciler{store: db, vm: guest, k8s: kube.NewClient("ns", stoppedGuestCluster{}), namespace: "ns", surge: unreachable, env: map[string]string{"POD_NAME": "fleet", "POD_UID": "pod-fleet"}, now: now}
	metrics := adminapi.NewMetricsRegistry()
	started := clock
	var ticks, restarts int
	for clock.Sub(started) < 24*time.Hour {
		clock = clock.Add(5 * time.Minute)
		ticks++
		_ = d.operationTick(ctx)
		root, err := db.Gateways.GetRoot(ctx, iso)
		check(err)
		rt, err := db.FleetRegistry.Get(ctx, iso)
		check(err)
		before := guest.writes
		_ = d.observeVM(ctx, *root, rt)
		restarts += guest.writes - before
		_ = d.observeStalls(ctx, metrics)
		_, err = loops.RunStuckOpReaperTick(ctx, loops.ReaperDeps{Store: db, Now: now})
		check(err)
		_ = d.releaseNativeHolds(ctx)
		_ = placement.ReconcilePlacement(ctx)
		if ticks%12 == 0 {
			_, err = loops.ResumeOrphanedOperations(ctx, loops.ResumeOrphanedDeps{Store: db, ControllerStartedAt: clock.UnixMilli(), Now: now})
			check(err)
		}
	}

	op := load()
	u, err := db.Users.Get(ctx, uid)
	check(err)
	rows, err := db.Gateways.ListAssignmentsForUID(ctx, uid)
	check(err)
	rt, err := db.FleetRegistry.Get(ctx, iso)
	check(err)
	t.Logf("after %s: operation %s stallPark=%v waitingOn=%v error=%v; guest %s (restarts %d), registry status %v; assignment %+v; migration fence %v; lease %v; vmHome %v",
		clock.Sub(started), op.Status, op.StallPark != nil, value(op.WaitingOn), value(op.Error), guest.state.Status, restarts, rt.VM["status"], rows, u.Fences.Migration, u.ActivationLease["status"], rt.VMHome)

	servedOn := ""
	if len(rows) == 1 && rows[0].State == "serving" {
		servedOn = rows[0].GatewayID
	}
	if servedOn == iso && guest.state.Status == "RUNNING" || servedOn == shared && op.Status == "succeeded" {
		return
	}
	if op.Status == "failed" && op.Error != nil && servedOn != "" && (servedOn != iso || guest.state.Status == "RUNNING") {
		return
	}
	t.Fatalf("a day after the source guest stopped, the user is served by no running gateway and the move is still %s", op.Status)
}

package controller

import (
	"context"
	"crypto/rand"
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

type failingStartVM struct {
	testVM
	starts int
}

func (v *failingStartVM) Start(context.Context, string, string) error {
	v.starts++
	return &compute.ComputeError{StatusCode: 500, Reason: "ZONE_RESOURCE_POOL_EXHAUSTED", Message: "zone does not have enough resources"}
}

type stoppedGuestMove struct {
	t         *testing.T
	ctx       context.Context
	db        *platformstate.Store
	clock     *time.Time
	iso       string
	shared    string
	uid       string
	opID      string
	returning bool
	guest     *testVM
	d         *deploymentReconciler
}

func (m *stoppedGuestMove) check(err error) {
	m.t.Helper()
	if err != nil {
		m.t.Fatal(err)
	}
}

func (m *stoppedGuestMove) load() platformstate.OperationRecord {
	m.t.Helper()
	op, err := m.db.Journal.GetOperation(m.ctx, m.opID)
	m.check(err)
	if op == nil {
		m.t.Fatal("move was not enqueued")
	}
	return *op
}

func (m *stoppedGuestMove) report() {
	m.t.Helper()
	at := m.clock.UnixMilli()
	containers := []any{
		map[string]any{"name": "gateway", "running": true, "imageReference": "registry/octogee-gateway-builder:" + stoppedGuestTag, "digests": []any{"registry/octogee-gateway-builder@" + stoppedGuestDigest}},
		map[string]any{"name": "gateway-edge", "running": true, "imageReference": "registry/gateway-edge:" + stoppedGuestTag, "digests": []any{"registry/gateway-edge@" + stoppedGuestDigest}},
	}
	m.check(m.db.FleetRegistry.Patch(m.ctx, m.iso, map[string]any{
		"heartbeat":            map[string]any{"status": "ready", "lastHeartbeatAt": at, "startedAt": at},
		"vmImages":             map[string]any{"instanceId": "123", "observedAt": at, "containers": containers},
		"openclawHealthyBuild": stoppedGuestBuild,
	}, nil))
}

func (m *stoppedGuestMove) observe() error {
	m.t.Helper()
	root, err := m.db.Gateways.GetRoot(m.ctx, m.iso)
	m.check(err)
	rt, err := m.db.FleetRegistry.Get(m.ctx, m.iso)
	m.check(err)
	return m.d.observeVM(m.ctx, *root, rt)
}

func (m *stoppedGuestMove) quiesce() {
	m.t.Helper()
	m.check(m.db.Transaction(m.ctx, platformstate.TransactionOptions{Label: "fixture.quiesce"}, func(tx *platformstate.Store) error {
		u, err := tx.Users.Get(m.ctx, m.uid)
		if err != nil {
			return err
		}
		op, err := tx.Journal.GetOperation(m.ctx, m.opID)
		if err != nil {
			return err
		}
		if err := tx.Users.SetFence(m.ctx, m.uid, "migration", map[string]any{"state": "moving", "phase": "transferring", "operationId": m.opID, "startedAt": *op.StartedAt}, u.Fences.Migration); err != nil {
			return err
		}
		return tx.Gateways.PatchAssignment(m.ctx, u.Gateway.GatewayID, m.uid, map[string]any{"state": "quiescing", "updatedByOperationId": m.opID, "updatedAt": m.clock.UnixMilli()}, nil)
	}))
}

func (m *stoppedGuestMove) assertSameGuestAccepted() {
	m.t.Helper()
	op := m.load()
	var state migration.MoveState
	m.check(m.db.Transaction(m.ctx, platformstate.TransactionOptions{Label: "fixture.read-move", ReadOnly: true}, func(tx *platformstate.Store) error {
		var err error
		state, err = migration.ReadMove(m.ctx, tx, op)
		return err
	}))
	if m.returning && state.Request.ReturnInstance != "123" {
		m.t.Fatalf("restarted source lost its move identity: %q", state.Request.ReturnInstance)
	}
	root, err := m.db.Gateways.GetRoot(m.ctx, m.iso)
	m.check(err)
	migrationID := ""
	if !m.returning {
		migrationID = state.Request.MigrationID
	}
	pod, err := m.d.isolatedEndpoint(m.ctx, *root, true, migrationID)
	m.check(err)
	if pod.UID != compute.GatewayVMPodName(m.iso, "123") || pod.PodIP != "10.1.1.2" || m.guest.state.ID != "123" {
		m.t.Fatalf("move resolved a different guest after restart: %+v", pod)
	}
}

const (
	stoppedGuestDigest = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	stoppedGuestTag    = "aaaaaaa-oc2026.12.13@" + stoppedGuestDigest
	stoppedGuestBuild  = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
)

func newStoppedGuestMove(t *testing.T, returning bool) *stoppedGuestMove {
	dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("OCTOGEE_TEST_POSTGRES_DSN not set")
	}
	ctx := t.Context()
	clock := time.UnixMilli(time.Now().UnixMilli())
	m := &stoppedGuestMove{t: t, ctx: ctx, clock: &clock, iso: "gw-ann", shared: "shared-b", uid: "u-ann", returning: returning}
	settings, err := platformstate.SettingsFromEnv(map[string]string{"OCTOGEE_TEST_POSTGRES_DSN": dsn})
	m.check(err)
	pool, err := platformstate.NewPool(ctx, settings, "go-fleet-test")
	m.check(err)
	t.Cleanup(pool.Close)
	schema := "go_fleet_stopped_guest_" + strings.ToLower(rand.Text())
	_, err = platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema, DeploymentTargetID: "fleet-fixture"})
	m.check(err)
	t.Cleanup(func() {
		if _, err := pool.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Error(err)
		}
	})
	db := platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema})
	m.db = db
	now := func() time.Time { return *m.clock }
	at := clock.UnixMilli()
	iso, shared, uid, slug := m.iso, m.shared, m.uid, "ann"

	image := func(name string) map[string]any {
		return map[string]any{"imageRepository": "registry/" + name, "imageTag": stoppedGuestTag}
	}
	payload := image("octogee-gateway")
	payload["profileImages"] = map[string]any{"isolated": image("octogee-gateway-builder")}
	payload["gatewayEdgeImage"] = image("gateway-edge")
	payload["openclawSourceSha"] = stoppedGuestBuild
	for _, id := range []string{iso, shared} {
		root := map[string]any{"gatewayId": id, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard"}
		if id == iso {
			root["gatewayClass"], root["imageProfile"], root["sizingTier"], root["sizingProfile"], root["ownerUid"], root["builderSlug"] = "isolated", "isolated", "s", "small", uid, slug
			root["allocation"] = map[string]any{"kind": "disposable-builder", "schemaVersion": 1, "leaseId": "lease", "generation": 1, "claimedByUid": uid}
		}
		m.check(db.Gateways.CreateRoot(ctx, root))
		m.check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{GatewayID: id, Release: 1, CreatedAt: 1, CreatedBy: "fixture", Payload: payload, PayloadHash: helm.CanonicalFingerprint(payload)}))
		m.check(db.Gateways.PatchRoot(ctx, id, map[string]any{"liveRelease": 1}, nil))
	}
	m.check(db.Gateways.PutVMRuntime(ctx, iso, map[string]any{
		"gatewayId":       iso,
		"renderedAt":      at - 60_000,
		"builderIdentity": map[string]any{"ownerUid": uid, "builderSlug": slug, "leaseId": "lease", "generation": 1},
		"hostAliases":     map[string]any{"platform": "10.0.0.1"},
		"containers": []any{
			map[string]any{"name": "gateway", "image": "registry/octogee-gateway-builder:" + stoppedGuestTag},
			map[string]any{"name": "gateway-edge", "image": "registry/gateway-edge:" + stoppedGuestTag},
		},
	}))
	m.check(db.FleetRegistry.Create(ctx, map[string]any{"gatewayId": shared, "runtime": "cluster", "createdAt": 1, "release": 1, "lifecycle": "serving", "helm": map[string]any{}, "lastError": map[string]any{}, "heartbeat": map[string]any{"status": "ready", "lastHeartbeatAt": at}, "kubernetes": map[string]any{"status": "ready", "observedAt": at, "totalPods": 1, "readyPods": 1}}))
	m.check(db.FleetRegistry.Create(ctx, map[string]any{"gatewayId": iso, "runtime": "gce-vm", "createdAt": 1, "release": 1, "lifecycle": "serving", "helm": map[string]any{}, "lastError": map[string]any{}, "heartbeat": map[string]any{"status": "ready", "lastHeartbeatAt": at}, "vm": map[string]any{"instanceName": "vm-ann", "zone": "zone", "instanceId": "123", "internalIp": "10.1.1.2", "status": "RUNNING", "startedAt": 10}, "vmInstance": map[string]any{"replicas": 1, "ownerUid": uid, "builderSlug": slug}}))
	m.report()

	home := iso
	lease := map[string]any{"leaseId": "lease", "generation": 1, "targetGatewayId": iso, "status": "active", "returnRequestedAt": at}
	m.opID = "builder-return-" + iso + "-g1"
	if !returning {
		home = shared
		lease = map[string]any{"leaseId": "lease", "generation": 1, "targetGatewayId": iso, "status": "provisioning", "sourceGatewayId": shared, "sourceAssignmentEpoch": 1}
		m.opID = "builder-activate-" + iso + "-g1"
	}
	m.check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: uid, CreatedAt: 1}))
	m.check(db.Users.Admit(ctx, uid, platformstate.AdmitUserInput{Slug: slug, Persona: map[string]any{"name": "Ann"}, CreatedAt: 1, ProvisioningStartedAt: 2}))
	m.check(db.Transaction(ctx, platformstate.TransactionOptions{Label: "seed"}, func(tx *platformstate.Store) error {
		if err := tx.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: home, UID: uid, Slug: slug, Source: "migrate-user", State: "serving", Epoch: 1, CreatedAt: 1, UpdatedAt: 1}); err != nil {
			return err
		}
		return tx.Users.Patch(ctx, uid, map[string]any{"openclaw": map[string]any{"status": "complete"}, "gateway": map[string]any{"gatewayId": home, "gatewayAssignedAt": 1}}, nil)
	}))
	generation, epoch := 1, 1
	store := platformstate.AgentStoreRecord{Kind: "agent", AgentID: "octogee-" + slug + "-coach", GatewayID: &home, Generation: &generation, StoreID: "12345678-1234-1234-1234-000000000001", Schema: "agent_ann", RecordedAt: 1}
	if !returning {
		store.Generation, store.AssignmentEpoch = nil, &epoch
	}
	m.check(db.AgentStores.Put(ctx, uid, store))
	m.check(db.Users.SetActivationLease(ctx, uid, lease, platformstate.ActivationLeaseFence{HasLeaseID: true}))

	if returning {
		m.check(db.Config.PatchOrchestrator(ctx, map[string]any{"placementAutomationOwner": "client", "placementAutomationYieldedAt": at}, ""))
		testPlacementVerb(t, db, uid, "activation-lease/advance", `{"leaseId":"lease","generation":1,"fromStatus":"active","toStatus":"returning"}`)
		testPlacementVerb(t, db, uid, "placement-migrations", fmt.Sprintf(`{"operationId":%q,"slug":%q,"fromGatewayId":%q,"toGatewayId":%q,"expectedTargetUsersAtMost":0,"source":"builder-activation-lease"}`, m.opID, slug, iso, shared))
	} else if queued := testQueueActivation(t, db, uid, slug, shared, iso, 1); queued != m.opID {
		t.Fatalf("activation queued as %s", queued)
	}
	if op := m.load(); op.Status != "pending" || op.Input["toGatewayId"] != map[bool]string{true: shared, false: iso}[returning] {
		t.Fatalf("move not queued: %+v", op)
	}

	priv := testFleetKey(t)
	unreachable := &surge.SurgeRuntimeClient{PrivateKey: priv, Now: now, Transport: registryTransport(func(req *http.Request) (*http.Response, error) {
		// The fixture loses the VM immediately after Fleet claims the move.
		if returning && req.URL.Path == "/source-activation-ready/"+iso && m.load().Status == "pending" {
			rec := httptest.NewRecorder()
			fmt.Fprintf(rec, `{"migrationId":%q,"slug":%q,"exportable":true}`, "mig-"+m.opID, slug)
			return rec.Result(), nil
		}
		return nil, errors.New("connect: no route to host")
	})}
	m.guest = &testVM{state: compute.VmDescription{ID: "123", Name: "vm-ann", Zone: "zone", InternalIP: "10.1.1.2", Status: "RUNNING", Metadata: map[string]string{"gateway-id": iso, "octogee-owner-uid": uid}}}
	guestPod := surge.SurgePod{UID: compute.GatewayVMPodName(iso, "123"), Name: compute.GatewayVMPodName(iso, "123"), PodIP: "10.1.1.2", Ready: true, GatewayContainerRunning: true}
	sharedPod := surge.SurgePod{UID: "shared-pod", Name: "shared-pod", PodIP: "10.2.0.2", Ready: true, GatewayContainerRunning: true}
	claim := migration.SharedMove{
		Worker: migration.TransferWorker{DB: db, Client: unreachable, Now: now, Pod: platformstate.MigrationTransferLeasePod{Name: "fleet", UID: "pod-fleet"}, PrepareStores: func(ctx context.Context, in migration.HandoffRequest, verify func(context.Context) error) ([]migration.SourceAnchor, error) {
			return in.Anchors, verify(ctx)
		}},
		Source: guestPod,
		Target: sharedPod,
		Park: func(context.Context, migration.MoveState, *compute.GuestDisks, func(context.Context) error) error {
			return errors.New("unreachable")
		},
		CheckPair: func(_ context.Context, s migration.MoveState) error {
			if s.Operation.Status == "running" {
				return errors.New("guest stopped")
			}
			return nil
		},
		Preflight: func(ctx context.Context, _ migration.HandoffRequest, verify func(context.Context) error) error {
			return verify(ctx)
		},
	}
	if !returning {
		claim.Source, claim.Target = sharedPod, guestPod
	}
	runErr := claim.Run(ctx, m.load())
	if claimed := m.load(); runErr == nil || claimed.Status != "running" || claimed.StartedAt == nil || claimed.CutoverCommittedAt != nil {
		t.Fatalf("move not claimed: %v %s", runErr, claimed.Status)
	}
	m.d = &deploymentReconciler{store: db, vm: m.guest, k8s: kube.NewClient("ns", stoppedGuestCluster{}), namespace: "ns", surge: unreachable, env: map[string]string{"POD_NAME": "fleet", "POD_UID": "pod-fleet"}, now: now}
	return m
}

func TestPostgresMoveFromStoppedGuestDoesNotStrandTheUser(t *testing.T) {
	t.Parallel()
	m := newStoppedGuestMove(t, true)
	ctx, db := m.ctx, m.db
	m.guest.state.Status = "TERMINATED"

	metrics := adminapi.NewMetricsRegistry()
	started := *m.clock
	var ticks int
	for m.clock.Sub(started) < 24*time.Hour {
		*m.clock = m.clock.Add(5 * time.Minute)
		ticks++
		_ = m.d.operationTick(ctx)
		_ = m.observe()
		if m.guest.state.Status == "RUNNING" {
			m.report()
		}
		_ = m.d.observeStalls(ctx, metrics)
		_, err := loops.RunStuckOpReaperTick(ctx, loops.ReaperDeps{Store: db, Now: func() time.Time { return *m.clock }})
		m.check(err)
		_ = m.d.releaseNativeHolds(ctx)
		if ticks%12 == 0 {
			_, err = loops.ResumeOrphanedOperations(ctx, loops.ResumeOrphanedDeps{Store: db, ControllerStartedAt: m.clock.UnixMilli(), Now: func() time.Time { return *m.clock }})
			m.check(err)
		}
	}

	op := m.load()
	rows, err := db.Gateways.ListAssignmentsForUID(ctx, m.uid)
	m.check(err)
	rt, err := db.FleetRegistry.Get(ctx, m.iso)
	m.check(err)
	t.Logf("after %s: operation %s stallPark=%v waitingOn=%v; guest %s (restarts %d), registry status %v; assignment %+v",
		m.clock.Sub(started), op.Status, op.StallPark != nil, value(op.WaitingOn), m.guest.state.Status, m.guest.writes, rt.VM["status"], rows)

	servedOn := ""
	if len(rows) == 1 && rows[0].State == "serving" {
		servedOn = rows[0].GatewayID
	}
	if m.guest.writes > 1 {
		t.Fatalf("restarted a running guest %d times", m.guest.writes)
	}
	if servedOn == m.iso && m.guest.state.Status == "RUNNING" || servedOn == m.shared && op.Status == "succeeded" {
		return
	}
	if op.Status == "failed" && op.Error != nil && servedOn != "" && (servedOn != m.iso || m.guest.state.Status == "RUNNING") {
		return
	}
	t.Fatalf("a day after the source guest stopped, the user is served by no running gateway and the move is still %s", op.Status)
}

func TestPostgresQuiescedGuestRestartsInPlaceForItsMove(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		returning bool
	}{{"return-source", true}, {"activation-target", false}} {
		t.Run(tc.name, func(t *testing.T) {
			m := newStoppedGuestMove(t, tc.returning)
			m.quiesce()
			m.assertSameGuestAccepted()
			before, err := m.db.Gateways.ListAssignmentsForUID(m.ctx, m.uid)
			m.check(err)

			m.guest.state.Status = "TERMINATED"
			*m.clock = m.clock.Add(time.Minute)
			if err := m.observe(); err != nil {
				t.Fatalf("stopped guest named by its uncommitted move was not restarted: %v", err)
			}
			rt, err := m.db.FleetRegistry.Get(m.ctx, m.iso)
			m.check(err)
			if m.guest.writes != 1 || m.guest.state.Status != "RUNNING" || m.guest.state.ID != "123" || rt.VM["instanceId"] != "123" || rt.VM["status"] != "RUNNING" || rt.VM["stopReason"] != nil {
				t.Fatalf("guest not restarted in place: writes=%d vm=%v", m.guest.writes, rt.VM)
			}
			if err := m.observe(); err != nil || m.guest.writes != 1 {
				t.Fatalf("running guest restarted again: %v writes=%d", err, m.guest.writes)
			}

			after, err := m.db.Gateways.ListAssignmentsForUID(m.ctx, m.uid)
			m.check(err)
			u, err := m.db.Users.Get(m.ctx, m.uid)
			m.check(err)
			if len(after) != 1 || after[0].GatewayID != before[0].GatewayID || after[0].State != "quiescing" || after[0].Revision != before[0].Revision || u.Fences.Migration["state"] != "moving" || u.Fences.Migration["operationId"] != m.opID {
				t.Fatalf("restart released the quiesced owner: %+v fence %v", after, u.Fences.Migration)
			}
			if op := m.load(); op.Status != "running" || op.CutoverCommittedAt != nil {
				t.Fatalf("restart changed the move: %+v", op)
			}

			m.report()
			m.assertSameGuestAccepted()
		})
	}
}

func TestPostgresStoppedGuestRestartFailureParksItsMove(t *testing.T) {
	t.Parallel()
	m := newStoppedGuestMove(t, true)
	m.quiesce()
	failing := &failingStartVM{testVM: *m.guest}
	failing.state.Status = "TERMINATED"
	m.d.vm = failing
	metrics := adminapi.NewMetricsRegistry()
	started := *m.clock
	var parkedAfter time.Duration
	for m.clock.Sub(started) < 2*time.Hour {
		*m.clock = m.clock.Add(30 * time.Second)
		_ = m.d.operationTick(m.ctx)
		if err := m.observe(); err == nil || !strings.Contains(err.Error(), "ZONE_RESOURCE_POOL_EXHAUSTED") {
			t.Fatalf("restart failure was not surfaced: %v", err)
		}
		_ = m.d.observeStalls(m.ctx, metrics)
		if op := m.load(); parkedAfter == 0 && op.StallPark != nil {
			parkedAfter = m.clock.Sub(started)
		}
	}
	op := m.load()
	rt, err := m.db.FleetRegistry.Get(m.ctx, m.iso)
	m.check(err)
	if parkedAfter == 0 || parkedAfter > time.Hour || op.Status != "running" || value(op.WaitingOn) == "" {
		t.Fatalf("move with an unstartable guest was not parked within an hour: parked after %s, %+v", parkedAfter, op)
	}
	if rt.VM["status"] != "TERMINATED" || rt.VM["stopReason"] != startRefused {
		t.Fatalf("registry hides the stopped guest: %v", rt.VM)
	}
	t.Logf("parked after %s; %d start attempts in %s", parkedAfter, failing.starts, m.clock.Sub(started))
}

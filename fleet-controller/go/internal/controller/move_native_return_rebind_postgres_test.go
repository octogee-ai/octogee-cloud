package controller

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

func newNativeReturnMoveFixture(t *testing.T) (*committedGuestMove, surge.SurgePod, surge.SurgePod, surge.SurgePod) {
	t.Helper()
	dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("OCTOGEE_TEST_POSTGRES_DSN not set")
	}
	ctx := t.Context()
	clock := time.UnixMilli(time.Now().UnixMilli())
	m := &stoppedGuestMove{t: t, ctx: ctx, clock: &clock, iso: "gw-ann", shared: "shared-b", uid: "u-ann", returning: true}
	settings, err := platformstate.SettingsFromEnv(map[string]string{"OCTOGEE_TEST_POSTGRES_DSN": dsn})
	m.check(err)
	pool, err := platformstate.NewPool(ctx, settings, "go-fleet-native-return-rebind-test")
	m.check(err)
	t.Cleanup(pool.Close)
	schema := "go_fleet_native_ret_rebind_" + strings.ToLower(rand.Text())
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

	lease := map[string]any{"leaseId": "lease", "generation": 1, "targetGatewayId": iso, "status": "active", "returnRequestedAt": at}
	m.opID = "builder-return-" + iso + "-g1"
	m.check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: uid, CreatedAt: 1}))
	m.check(db.Users.Admit(ctx, uid, platformstate.AdmitUserInput{Slug: slug, Persona: map[string]any{"name": "Ann"}, CreatedAt: 1, ProvisioningStartedAt: 2}))
	m.check(db.Transaction(ctx, platformstate.TransactionOptions{Label: "seed"}, func(tx *platformstate.Store) error {
		if err := tx.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: iso, UID: uid, Slug: slug, Source: "migrate-user", State: "serving", Epoch: 1, CreatedAt: 1, UpdatedAt: 1}); err != nil {
			return err
		}
		return tx.Users.Patch(ctx, uid, map[string]any{"openclaw": map[string]any{"status": "complete"}, "gateway": map[string]any{"gatewayId": iso, "gatewayAssignedAt": 1}}, nil)
	}))
	generation := 1
	m.check(db.AgentStores.Put(ctx, uid, platformstate.AgentStoreRecord{Kind: "agent", AgentID: "octogee-" + slug + "-coach", GatewayID: &iso, Generation: &generation, StoreID: "12345678-1234-1234-1234-000000000001", Schema: "agent_ann", RecordedAt: 1}))
	m.check(db.Users.SetActivationLease(ctx, uid, lease, platformstate.ActivationLeaseFence{HasLeaseID: true}))
	m.check(db.Config.PatchOrchestrator(ctx, map[string]any{"placementAutomationOwner": "client", "placementAutomationYieldedAt": at}, ""))
	testPlacementVerb(t, db, uid, "activation-lease/advance", `{"leaseId":"lease","generation":1,"fromStatus":"active","toStatus":"returning"}`)
	testPlacementVerb(t, db, uid, "placement-migrations", fmt.Sprintf(`{"operationId":%q,"slug":%q,"fromGatewayId":%q,"toGatewayId":%q,"expectedTargetUsersAtMost":0,"source":"builder-activation-lease"}`, m.opID, slug, iso, shared))

	m.guest = &testVM{state: compute.VmDescription{ID: "123", Name: "vm-ann", Zone: "zone", InternalIP: "10.1.1.2", Status: "RUNNING", Metadata: map[string]string{"gateway-id": iso, "octogee-owner-uid": uid}}}
	c := &committedGuestMove{stoppedGuestMove: m, sends: map[string]int{}}
	c.vm = &warmVM{testVM: *m.guest, disks: compute.GuestDisks{Home: map[string]any{"id": "88", "source": "projects/project/zones/zone/disks/home"}, BootImageID: "21", BootDiskID: "22"}}
	m.guest = &c.vm.testVM
	m.d = &deploymentReconciler{store: db, vm: c.vm, k8s: kube.NewClient("ns", stoppedGuestCluster{}), namespace: "ns", env: map[string]string{"POD_NAME": "fleet", "POD_UID": "pod-fleet"}, now: now}
	m.check(db.Users.Patch(ctx, uid, map[string]any{"home": map[string]any{"homeDisk": c.vm.disks.Home}}, nil))

	gwImg := "us-central1-docker.pkg.dev/octogee/octogee/octogee-gateway@sha256:" + strings.Repeat("a", 64)
	edgeImg := "us-central1-docker.pkg.dev/octogee/octogee/gateway-edge@sha256:" + strings.Repeat("b", 64)
	vmPod := surge.SurgePod{
		UID:                     compute.GatewayVMPodName(iso, "123"),
		Name:                    compute.GatewayVMPodName(iso, "123"),
		PodIP:                   c.guestIP(),
		Ready:                   true,
		GatewayContainerRunning: true,
		GatewayContainerID:      compute.GatewayVMPodName(iso, "123") + "/gateway",
		EdgeContainerID:         compute.GatewayVMPodName(iso, "123") + "/gateway-edge",
	}
	oldShared := surge.SurgePod{
		UID:                     "68d9d9a6-acb0-4433-8004-20e9fb838e02",
		Name:                    "octogee-gateway-shared-b-99b69f657-hlkbl",
		PodIP:                   "10.2.0.2",
		Ready:                   true,
		GatewayContainerRunning: true,
		GatewayContainerID:      "containerd://old-gw",
		EdgeContainerID:         "containerd://old-edge",
		ObservedGatewayImage:    gwImg,
		ObservedEdgeImage:       edgeImg,
	}
	newShared := surge.SurgePod{
		UID:                     "82e75726-1111-4222-8333-444455556666",
		Name:                    "octogee-gateway-shared-b-99b69f657-5jhbj",
		PodIP:                   "10.2.0.3",
		Ready:                   true,
		GatewayContainerRunning: true,
		GatewayContainerID:      "containerd://new-gw",
		EdgeContainerID:         "containerd://new-edge",
		ObservedGatewayImage:    gwImg,
		ObservedEdgeImage:       edgeImg,
	}
	return c, vmPod, oldShared, newShared
}

func (c *committedGuestMove) nativeReturnAtFinalSync(t *testing.T, oldPod, vmPod surge.SurgePod, failFinish bool) (migration.SharedMove, *int) {
	t.Helper()
	var finalTaskAttempts int
	var injected bool
	client := &surge.SurgeRuntimeClient{PrivateKey: testFleetKey(t), Now: func() time.Time { return *c.clock }, Transport: registryTransport(func(req *http.Request) (*http.Response, error) {
		var body map[string]any
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			return nil, err
		}
		action := strings.Split(req.URL.Path, "/")[1]
		if action == "prepare-rsync-import" && body["mode"] == "final" {
			finalTaskAttempts++
		}
		if failFinish && !injected && action == "finish-rsync-import" && body["mode"] == "final" {
			injected = true
			return nil, errors.New("destination pod preempted")
		}
		bodyBytes, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		clone := req.Clone(req.Context())
		clone.Body = httptest.NewRequest(req.Method, req.URL.String(), strings.NewReader(string(bodyBytes))).Body
		return c.serve(clone)
	})}
	sm := migration.SharedMove{
		VM: c.vm,
		Worker: migration.TransferWorker{
			DB:     c.db,
			Client: client,
			Now:    func() time.Time { return *c.clock },
			Pod:    platformstate.MigrationTransferLeasePod{Name: "fleet", UID: "pod-fleet"},
			Recover: func(_ context.Context, task platformstate.MigrationTransferTask, pod surge.SurgePod) error {
				if task.Mode != "final" || task.Status != "running" && task.Status != "failed" {
					return errors.New("unexpected transfer task recovery")
				}
				if pod.UID == "" {
					return errors.New("missing recovery pod uid")
				}
				return nil
			},
			PrepareStores: func(ctx context.Context, in migration.HandoffRequest, verify func(context.Context) error) ([]migration.SourceAnchor, error) {
				return in.Anchors, verify(ctx)
			},
		},
		Source: vmPod,
		Target: oldPod,
		Park:   c.d.parkReturnedVM,
		CheckPair: func(ctx context.Context, s migration.MoveState) error {
			if s.Operation.CutoverCommittedAt == nil {
				return nil
			}
			rt, err := c.db.FleetRegistry.Get(ctx, c.iso)
			if err != nil {
				return err
			}
			if rt.VM["instanceId"] != s.Request.ReturnInstance || rt.VM["internalIp"] != c.guestIP() {
				return errors.New("committed guest changed")
			}
			return nil
		},
		Preflight: func(ctx context.Context, _ migration.HandoffRequest, verify func(context.Context) error) error {
			return verify(ctx)
		},
		ProveReplacement: func(_ context.Context, state migration.MoveState, prior surge.SurgePod) error {
			if prior.UID != oldPod.UID || state.Assignment.State != "quiescing" || state.Operation.CutoverCommittedAt != nil || state.Transfer == nil || state.Transfer.RestoredTo != "" || state.Target.GatewayClass != "shared" {
				return errors.New("replacement proof rejected")
			}
			return nil
		},
	}
	stopAtFinal := sm
	stopAtFinal.CheckPair = func(ctx context.Context, s migration.MoveState) error {
		if failFinish && injected {
			return errStopMove
		}
		if !failFinish && lastStep(s.Operation) == "final-sync-state" && s.Operation.CutoverCommittedAt == nil {
			return errStopMove
		}
		return sm.CheckPair(ctx, s)
	}
	err := stopAtFinal.Run(c.ctx, c.load())
	if err == nil {
		t.Fatal("expected native return to pause during final-sync-state")
	}
	op := c.load()
	if lastStep(op) != "final-sync-state" || op.CutoverCommittedAt != nil || op.Output["returnInstance"] != "123" || op.SchedulerHandoff["forwardRecovery"] == nil {
		t.Fatalf("unexpected pre-cutover native return state: step=%v committed=%v output=%v handoff=%v", lastStep(op), op.CutoverCommittedAt, op.Output, op.SchedulerHandoff)
	}
	return sm, &finalTaskAttempts
}

func TestPostgresNativeReturnRebindsReplacedSharedDestination(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name           string
		failFinish     bool
		markTaskFailed bool
		wantAttempts   int
	}{
		{name: "running final task", failFinish: true, wantAttempts: 2},
		{name: "failed final task", failFinish: true, markTaskFailed: true, wantAttempts: 2},
		{name: "before final task starts", failFinish: false, wantAttempts: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, vmPod, oldShared, newShared := newNativeReturnMoveFixture(t)
			sm, attempts := c.nativeReturnAtFinalSync(t, oldShared, vmPod, tc.failFinish)
			taskID := platformstate.MigrationTransferTaskID("mig-"+c.opID, "final")
			if tc.markTaskFailed {
				task, err := c.db.MigrationTasks.Get(c.ctx, taskID)
				c.check(err)
				if task == nil || task.Status != "running" || task.LeaseOwner == nil {
					t.Fatalf("expected running final task before marking failed, got %+v", task)
				}
				reason := "destination pod preempted"
				claim := platformstate.MigrationTransferClaim{Attempt: task.Attempt, AttemptID: task.AttemptID, LeaseOwner: *task.LeaseOwner}
				c.check(c.db.MigrationTasks.Finish(c.ctx, taskID, claim, c.clock.UnixMilli(), &reason))
			}

			// Replace the Shared destination pod with a fresh ready pod on the exact same immutable digests.
			sm.Target = newShared
			clear(c.sends)
			c.guestAgent()
			if err := sm.Run(c.ctx, c.load()); err != nil {
				t.Fatalf("expected native return to rebind replaced Shared destination and finish: %v", err)
			}
			// Drive past native checkpoint acknowledgment if still waiting after cutover.
			if c.load().Status == "running" {
				end := c.drive(sm, time.Hour)
				if end.op.Status != "succeeded" {
					t.Fatalf("expected native return to succeed after rebind, got status=%s step=%v err=%v", end.op.Status, lastStep(end.op), end.lastErr)
				}
			}
			op := c.load()
			if op.Status != "succeeded" || op.CutoverCommittedAt == nil {
				t.Fatalf("expected succeeded native return, got status=%s committed=%v", op.Status, op.CutoverCommittedAt)
			}
			if op.Output["replacedPodUid"] != oldShared.UID || op.Output["returnInstance"] != "123" {
				t.Fatalf("expected replacedPodUid=%s and preserved returnInstance=123, got %v", oldShared.UID, op.Output)
			}
			targetOut, _ := op.Output["targetEndpoint"].(map[string]any)
			if targetOut["uid"] != newShared.UID {
				t.Fatalf("expected targetEndpoint.uid=%s, got %v", newShared.UID, targetOut)
			}
			if *attempts != tc.wantAttempts {
				t.Fatalf("expected %d final transfer attempts, got %d", tc.wantAttempts, *attempts)
			}
			if c.sends["prepare-rsync-import-final@"+newShared.PodIP] != 1 || c.sends["verify@"+newShared.PodIP] != 1 || c.sends["scheduler-activate@"+newShared.PodIP] != 1 {
				t.Fatalf("expected final sync, verify, and scheduler activate on new pod %s, got %v", newShared.PodIP, c.sends)
			}
			if c.sends["prepare-rsync-import-final@"+oldShared.PodIP] != 0 || c.sends["verify@"+oldShared.PodIP] != 0 {
				t.Fatalf("unexpected call against replaced pod %s: %v", oldShared.PodIP, c.sends)
			}
			task, err := c.db.MigrationTasks.Get(c.ctx, taskID)
			c.check(err)
			if task == nil || task.Status != "succeeded" || task.Attempt != tc.wantAttempts {
				t.Fatalf("expected succeeded final task attempt=%d, got %+v", tc.wantAttempts, task)
			}
		})
	}
}

func TestPostgresNativeReturnRebindRejectsUnsafeReplacements(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		mutate    func(t *testing.T, c *committedGuestMove, sm *migration.SharedMove, vmPod, oldShared, newShared surge.SurgePod)
		wantError string
	}{
		{
			name: "old pod still present",
			mutate: func(_ *testing.T, _ *committedGuestMove, sm *migration.SharedMove, _, _, newShared surge.SurgePod) {
				sm.Target = newShared
				sm.ProveReplacement = func(context.Context, migration.MoveState, surge.SurgePod) error {
					return errOldDestinationPodPresent
				}
			},
			wantError: errOldDestinationPodPresent.Error(),
		},
		{
			name: "gateway image digest mismatch",
			mutate: func(_ *testing.T, _ *committedGuestMove, sm *migration.SharedMove, _, _, newShared surge.SurgePod) {
				newShared.ObservedGatewayImage = "us-central1-docker.pkg.dev/octogee/octogee/octogee-gateway@sha256:" + strings.Repeat("c", 64)
				sm.Target = newShared
			},
			wantError: "migration checkpoint mismatch",
		},
		{
			name: "edge image digest mismatch",
			mutate: func(_ *testing.T, _ *committedGuestMove, sm *migration.SharedMove, _, _, newShared surge.SurgePod) {
				newShared.ObservedEdgeImage = "us-central1-docker.pkg.dev/octogee/octogee/gateway-edge@sha256:" + strings.Repeat("d", 64)
				sm.Target = newShared
			},
			wantError: "migration checkpoint mismatch",
		},
		{
			name: "source VM changed",
			mutate: func(_ *testing.T, _ *committedGuestMove, sm *migration.SharedMove, vmPod, _, newShared surge.SurgePod) {
				vmPod.GatewayContainerID = vmPod.GatewayContainerID + "-restarted"
				sm.Source = vmPod
				sm.Target = newShared
			},
			wantError: "migration checkpoint mismatch",
		},
		{
			name: "cutover already committed",
			mutate: func(t *testing.T, c *committedGuestMove, sm *migration.SharedMove, _, _, newShared surge.SurgePod) {
				commitOnly := *sm
				commitOnly.CheckPair = func(ctx context.Context, s migration.MoveState) error {
					if s.Operation.CutoverCommittedAt != nil {
						return errStopMove
					}
					return sm.CheckPair(ctx, s)
				}
				_ = commitOnly.Run(c.ctx, c.load())
				op := c.load()
				if op.CutoverCommittedAt == nil {
					t.Fatalf("expected cutover committed before replacement check, step=%v", lastStep(op))
				}
				sm.Target = newShared
			},
			wantError: "migration checkpoint mismatch",
		},
		{
			name: "schedule transfer already restored",
			mutate: func(t *testing.T, c *committedGuestMove, sm *migration.SharedMove, _, _, newShared surge.SurgePod) {
				tr, err := c.db.ScheduleTransfers.Get(c.ctx, c.uid, "mig-"+c.opID)
				c.check(err)
				// Use c.iso (current owner pre-cutover) so ReadMove passes and rebindDestination enforces RestoredTo == "".
				c.check(c.db.ScheduleTransfers.Patch(c.ctx, c.uid, "mig-"+c.opID, map[string]any{"restoredTo": c.iso, "restoredAt": c.clock.UnixMilli()}, tr.Revision))
				sm.Target = newShared
			},
			wantError: "migration checkpoint mismatch",
		},
		{
			name: "target changed to non-shared",
			mutate: func(t *testing.T, c *committedGuestMove, sm *migration.SharedMove, _, _, newShared surge.SurgePod) {
				c.check(c.db.Gateways.PatchRoot(c.ctx, c.shared, map[string]any{"gatewayClass": "isolated", "ownerUid": c.uid, "builderSlug": "ann", "allocation": map[string]any{"kind": "disposable-builder", "schemaVersion": 1, "leaseId": "other-lease", "generation": 1, "claimedByUid": c.uid}}, nil))
				sm.Target = newShared
			},
			wantError: "migration scope changed",
		},
		{
			name: "final transfer already succeeded",
			mutate: func(t *testing.T, c *committedGuestMove, sm *migration.SharedMove, _, _, newShared surge.SurgePod) {
				taskID := platformstate.MigrationTransferTaskID("mig-"+c.opID, "final")
				task, err := c.db.MigrationTasks.Get(c.ctx, taskID)
				c.check(err)
				claim := platformstate.MigrationTransferClaim{Attempt: task.Attempt, AttemptID: task.AttemptID, LeaseOwner: *task.LeaseOwner}
				c.check(c.db.MigrationTasks.Finish(c.ctx, taskID, claim, c.clock.UnixMilli(), nil))
				sm.Target = newShared
			},
			wantError: "migration checkpoint mismatch",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, vmPod, oldShared, newShared := newNativeReturnMoveFixture(t)
			sm, _ := c.nativeReturnAtFinalSync(t, oldShared, vmPod, tc.name != "cutover already committed")
			tc.mutate(t, c, &sm, vmPod, oldShared, newShared)

			before := c.load()
			clear(c.sends)
			err := sm.Run(c.ctx, before)
			if err == nil || !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("expected error containing %q, got %v", tc.wantError, err)
			}
			after := c.load()
			if after.Revision != before.Revision || after.Output["replacedPodUid"] != nil || len(c.sends) != 0 {
				t.Fatalf("unsafe replacement mutated operation or called gateway: rev %s->%s output=%v sends=%v", before.Revision, after.Revision, after.Output, c.sends)
			}
		})
	}
}

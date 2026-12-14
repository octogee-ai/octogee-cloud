package controller

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

func testDeletionDuringMove(t *testing.T, db *platformstate.Store) {
	ctx := context.Background()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	slug, from, to, epoch := "move-deletion", "shared-a", "shared-b", 0
	uid, agent := "user-"+slug, "octogee-"+slug+"-coach"
	check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: uid, CreatedAt: 1}))
	check(db.Users.Admit(ctx, uid, platformstate.AdmitUserInput{Slug: slug, Persona: map[string]any{"name": "Fixture"}, CreatedAt: 1, ProvisioningStartedAt: 2}))
	check(db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: from, UID: uid, Slug: slug, Source: "onboarding", State: "serving", Epoch: epoch, CreatedAt: 100, UpdatedAt: 100}))
	check(db.Users.Patch(ctx, uid, map[string]any{"openclaw": map[string]any{"status": "complete"}, "gateway": map[string]any{"gatewayId": from, "gatewayAssignedAt": 100}}, nil))
	check(db.AgentStores.Put(ctx, uid, platformstate.AgentStoreRecord{Kind: "agent", AgentID: agent, GatewayID: &from, AssignmentEpoch: &epoch, StoreID: "12345678-1234-1234-1234-0000000000de", Schema: "agent_fixture_deletion", RecordedAt: 100}))
	id, err := db.Journal.EnqueueOperation(ctx, map[string]any{"kind": "migrate-user", "status": "pending", "createdAt": 100, "createdBy": "fixture", "inputUid": uid, "gatewayId": to, "input": map[string]any{"uid": uid, "userSlug": slug, "fromGatewayId": from, "toGatewayId": to}, "steps": []any{}})
	check(err)
	client := &surge.SurgeRuntimeClient{PrivateKey: testFleetKey(t), Transport: registryTransport(func(req *http.Request) (*http.Response, error) {
		var body map[string]any
		check(json.NewDecoder(req.Body).Decode(&body))
		rsp := map[string]any{"slug": slug, "migrationId": "mig-" + id}
		switch strings.Split(req.URL.Path, "/")[1] {
		case "prepare-rsync-import", "push-rsync-state", "finish-rsync-import":
			rsp["imported"], rsp["certificatePem"], rsp["port"] = true, "fixture", 4321
		case "quiesce":
			rsp["drained"], rsp["runningCount"] = true, 0
		case "schedules":
			rsp["op"] = body["op"]
			switch body["op"] {
			case "snapshot":
				rsp["records"] = []any{map[string]any{"agentId": agent, "job": map[string]any{"name": "daily", "enabled": true}, "sourceJobId": "j"}}
				rsp["skipped"] = []any{}
			case "remove":
				rsp["removed"], rsp["failed"] = 1, []any{}
			case "restore":
				rsp["created"], rsp["existing"], rsp["failed"] = 1, 0, []any{}
			}
		case "flush":
			rsp["ok"] = true
		case "verify":
			rsp["ready"] = true
		case "unmount":
			rsp["unmounted"] = true
		case "resume":
			rsp["resumed"] = true
		}
		rec := httptest.NewRecorder()
		check(json.NewEncoder(rec).Encode(rsp))
		return rec.Result(), nil
	})}
	errPaused := errors.New("paused before final sync")
	paused := true
	sm := migration.SharedMove{
		Worker: migration.TransferWorker{DB: db, Client: client, Now: time.Now, Pod: platformstate.MigrationTransferLeasePod{Name: "fleet", UID: "pod-fleet"},
			Recover: func(context.Context, platformstate.MigrationTransferTask, surge.SurgePod) error { return nil },
			PrepareStores: func(ctx context.Context, in migration.HandoffRequest, verify func(context.Context) error) ([]migration.SourceAnchor, error) {
				return in.Anchors, verify(ctx)
			}},
		Source: surge.SurgePod{UID: "src", PodIP: "10.0.0.1"}, Target: surge.SurgePod{UID: "dst", PodIP: "10.0.0.2", Ready: true, GatewayContainerRunning: true},
		CheckPair: func(_ context.Context, s migration.MoveState) error {
			if n := len(s.Operation.Steps); paused && n > 0 {
				if last, _ := s.Operation.Steps[n-1].(map[string]any); last["name"] == "flush-source" && last["status"] == "running" {
					return errPaused
				}
			}
			return nil
		},
		Preflight: func(ctx context.Context, _ migration.HandoffRequest, verify func(context.Context) error) error {
			return verify(ctx)
		},
	}
	load := func() platformstate.OperationRecord {
		op, err := db.Journal.GetOperation(ctx, id)
		check(err)
		return *op
	}
	if err := sm.Run(ctx, load()); !errors.Is(err, errPaused) {
		t.Fatalf("move did not pause before final sync: %v", err)
	}
	if op := load(); op.Status != "running" || op.MigrationCancellationDeferred() {
		t.Fatalf("fixture is not a running pre-cutover move: %s", op.Status)
	}
	request := platformstate.DeletionRequest{UID: uid, Actor: "operator", Now: time.Now().UnixMilli()}
	if _, err := db.ScheduleCustomerDeletion(ctx, request); !errors.Is(err, platformstate.ErrDeletionConflict) {
		t.Fatalf("deletion admitted during a running move: %v", err)
	}
	user, err := db.Users.Get(ctx, uid)
	check(err)
	if user.Gateway == nil || user.Gateway.GatewayID != from || user.AccountLifecycle != nil && user.AccountLifecycle.Status != "active" {
		t.Fatal("refused deletion changed the user")
	}
	paused = false
	check(sm.Run(ctx, load()))
	if op := load(); op.Status != "succeeded" {
		t.Fatalf("move did not finish after refused deletion: %s", op.Status)
	}
	request.Now = time.Now().UnixMilli()
	plan, err := db.ScheduleCustomerDeletion(ctx, request)
	check(err)
	user, err = db.Users.Get(ctx, uid)
	check(err)
	rows, err := db.Gateways.ListAssignmentsForUID(ctx, uid)
	check(err)
	if plan.Status != "deletion_scheduled" || user.Gateway != nil || user.Fences.Migration != nil || len(rows) != 0 {
		t.Fatalf("deletion after the move did not detach the user: %+v", plan)
	}
}

func testDeletionWithQueuedMove(t *testing.T, db *platformstate.Store) {
	ctx := context.Background()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	from, to := "shared-a", "shared-queued"
	now := time.Now()
	artifact := map[string]any{"imageRepository": "reg/octogee-gateway", "imageTag": "build"}
	check(db.Gateways.CreateRoot(ctx, map[string]any{"gatewayId": to, "createdAt": 100, "createdBy": "fixture", "updatedAt": 100, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard"}))
	check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{GatewayID: to, Release: 1, CreatedAt: 100, CreatedBy: "fixture", Payload: artifact, PayloadHash: helm.CanonicalFingerprint(artifact)}))
	root, err := db.Gateways.GetRoot(ctx, to)
	check(err)
	replicas := 1
	opts := helm.UpsertInstanceOpts{GatewayID: to, ImageTag: "build", ImageRepository: "reg/octogee-gateway", Replicas: &replicas}
	deployed := deploymentReconciler{store: db, now: func() time.Time { return now }}
	check(deployed.recordDeployment(ctx, *root, opts, false))
	check(deployed.recordDeployment(ctx, *root, opts, true))
	for i, path := range []string{"operator", "placement", "activation", "rebuild"} {
		t.Run(path, func(t *testing.T) {
			slug := "queued-deletion-" + path
			uid := "user-" + slug
			check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: uid, CreatedAt: 1}))
			check(db.Users.Admit(ctx, uid, platformstate.AdmitUserInput{Slug: slug, Persona: map[string]any{"name": "Fixture"}, CreatedAt: 1, ProvisioningStartedAt: 2}))
			row := platformstate.GatewayAssignment{GatewayID: from, UID: uid, Slug: slug, Source: "onboarding", State: "serving", Epoch: 0, CreatedAt: 100, UpdatedAt: 100}
			check(db.Gateways.CreateAssignment(ctx, row))
			check(db.Users.Patch(ctx, uid, map[string]any{"openclaw": map[string]any{"status": "complete"}, "gateway": map[string]any{"gatewayId": from, "gatewayAssignedAt": 100}}, nil))
			var id string
			switch path {
			case "operator":
				var err error
				id, err = db.Journal.EnqueueOperation(ctx, map[string]any{"kind": "migrate-user", "status": "pending", "origin": "operator", "createdBy": "fixture", "createdAt": time.Now().UnixMilli(), "inputUid": uid, "gatewayId": to, "input": map[string]any{"uid": uid, "userSlug": slug, "fromGatewayId": from, "toGatewayId": to}, "steps": []any{}})
				check(err)
			case "placement":
				id = testPlacementAdmission(t, db, row, to)
			case "activation":
				target := "gw-" + slug
				check(db.Gateways.CreateRoot(ctx, map[string]any{"gatewayId": target, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "isolated", "imageProfile": "isolated", "ownerUid": uid, "builderSlug": slug, "sizingTier": "s", "sizingProfile": "small", "builderAccess": map[string]any{"controlUiEnabled": true}, "allocation": map[string]any{"leaseId": "lease", "generation": 1, "claimedByUid": uid}}))
				check(db.Users.SetActivationLease(ctx, uid, map[string]any{"leaseId": "lease", "generation": 1, "sourceGatewayId": from, "sourceAssignmentEpoch": 0, "targetGatewayId": target, "status": "provisioning"}, platformstate.ActivationLeaseFence{HasLeaseID: true}))
				check(db.Config.PatchOrchestrator(ctx, map[string]any{"placementAutomationOwner": "fleet-controller", "placementAutomationYieldedAt": nil}, ""))
				deps := adminapi.ServerDeps{Store: db, Now: time.Now}
				for range 2 {
					users, err := db.Users.ListPendingPlacement(ctx)
					check(err)
					for i := range users {
						if users[i].UID == uid {
							check(deps.ReconcileActivation(ctx, &users[i]))
						}
					}
				}
				id = "builder-activate-" + target + "-g1"
			case "rebuild":
				id = "rebuild-" + slug
				check(db.Journal.CreateOperation(ctx, map[string]any{"id": id, "kind": "migrate-user", "status": "pending", "origin": "operator", "createdBy": "fixture", "createdAt": time.Now().UnixMilli(), "steps": []any{}, "gatewayId": "gw-" + slug, "inputUid": uid, "input": map[string]any{"source": "operator-durable-rebuild", "durableRebuild": true, "uid": uid, "userSlug": slug, "fromGatewayId": from, "toGatewayId": "gw-" + slug, "expectedSourceEpoch": 0, "sourcePodUid": "src", "targetInstanceId": "1"}}))
			}
			if op, err := db.Journal.GetOperation(ctx, id); err != nil || op == nil || op.Status != "pending" {
				t.Fatalf("no queued move: %v", err)
			}
			now := time.Now().Add(time.Duration(i) * time.Hour)
			plan, err := db.ScheduleCustomerDeletion(ctx, platformstate.DeletionRequest{UID: uid, Actor: "operator", Now: now.UnixMilli()})
			check(err)
			d := deploymentReconciler{store: db, surge: &surge.SurgeRuntimeClient{PrivateKey: testFleetKey(t)}, now: func() time.Time { return now }}
			get := func(id string) platformstate.OperationRecord {
				op, err := db.Journal.GetOperation(ctx, id)
				check(err)
				return *op
			}
			if move := get(id); move.Status != "failed" || value(move.CancelledByDeletionID) != plan.DeletionID {
				t.Fatalf("deletion left the queued move %s", move.Status)
			}
			for tick := 0; tick < 20 && get(plan.SuspensionOperationID).Status == "pending"; tick++ {
				move, suspension := get(id), get(plan.SuspensionOperationID)
				var order []string
				for _, op := range selectOperations([]platformstate.OperationRecord{move, suspension}, now.UnixMilli()) {
					order = append(order, op.Kind)
				}
				err := d.operationTick(ctx)
				move = get(id)
				var backoff int64
				if move.NextAttemptAt != nil {
					backoff = *move.NextAttemptAt - now.UnixMilli()
				}
				t.Logf("tick %d selected %v: move=%s backoff=%dms err=%v", tick, order, move.Status, backoff, err)
				now = now.Add(5 * time.Second)
			}
			move, suspension := get(id), get(plan.SuspensionOperationID)
			user, err := db.Users.Get(ctx, uid)
			check(err)
			rows, err := db.Gateways.ListAssignmentsForUID(ctx, uid)
			check(err)
			if suspension.Status != "running" || move.Status != "failed" || value(move.CancelledByDeletionID) != plan.DeletionID || user.Fences.Migration != nil || len(rows) != 0 {
				t.Fatalf("queued move did not yield to the suspension: move=%s suspension=%s fence=%v assignments=%d", move.Status, suspension.Status, user.Fences.Migration, len(rows))
			}
			check(db.Journal.PatchOperation(ctx, suspension.ID, map[string]any{"status": "failed", "completedAt": now.UnixMilli(), "error": "end of fixture"}, nil))
			check(db.Journal.PatchOperation(ctx, plan.ErasureOperationID, map[string]any{"status": "failed", "completedAt": now.UnixMilli(), "error": "end of fixture"}, nil))
		})
	}
}

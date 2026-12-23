package controller

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
)

func testSuspendFirstBoot(t *testing.T, db *platformstate.Store) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	const uid, slug, from, id = "fixtureDeleteBoot", "newboot", "shared-first", "gw-first"
	home := map[string]any{"name": "home", "projectId": "project", "id": "1234", "sizeGb": 30, "zone": "zone", "source": "projects/project/zones/zone/disks/home"}
	m := &firstVMFixture{home: home}
	m.state = compute.VmDescription{ID: "785459", Name: "newboot", Zone: "zone", Status: "TERMINATED", ProvisioningModel: compute.ProvisioningSpot, Metadata: map[string]string{"gateway-id": id, "octogee-owner-uid": uid}, Labels: map[string]string{"octogee-owner-uid": strings.ToLower(uid)}}
	transport := &retiringGateway{gateway: id, attempts: 1}
	dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
	d := deploymentReconciler{store: db, vm: m, now: time.Now, namespace: "fixture", runner: transport, k8s: kube.NewClient("fixture", transport), env: map[string]string{"OPENCLAW_AGENT_STORE_ADMIN_DSN": dsn, "OPENCLAW_AGENT_STORE_DSN": dsn, "GKE_WORKLOAD_IDENTITY_PROJECT": "none"}}
	check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: uid, CreatedAt: 1}))
	check(db.Users.Admit(ctx, uid, platformstate.AdmitUserInput{Slug: slug, Persona: map[string]any{"name": "Echo"}, CreatedAt: 1, ProvisioningStartedAt: 2}))
	check(db.Gateways.CreateRoot(ctx, map[string]any{"gatewayId": from, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard"}))
	assignment := platformstate.GatewayAssignment{GatewayID: from, UID: uid, Slug: slug, Source: "onboarding", State: "serving", Epoch: 1, CreatedAt: 1, UpdatedAt: 1}
	check(db.Gateways.CreateAssignment(ctx, assignment))
	check(db.Users.Patch(ctx, uid, map[string]any{"gateway": map[string]any{"gatewayId": from, "gatewayAssignedAt": 1}, "openclaw": map[string]any{"managedBy": "operator"}, "home": map[string]any{"homeDisk": home}}, nil))
	check(db.Gateways.CreateRoot(ctx, map[string]any{"gatewayId": id, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "isolated", "imageProfile": "isolated", "ownerUid": uid, "builderSlug": slug, "sizingTier": "s", "sizingProfile": "small", "allocation": map[string]any{"leaseId": "operator-boot", "generation": 1, "claimedByUid": uid}}))
	fields := initialRegistry(id, 1)
	fields["runtime"] = "gce-vm"
	fields["vmSpec"] = map[string]any{"provisioningModel": "SPOT"}
	fields["vm"] = map[string]any{"instanceId": "785459", "instanceName": "newboot", "zone": "zone", "status": "RUNNING", "startedAt": 100, "updatedAt": 100, "provisioningModel": "SPOT", "internalIp": "10.1.1.4"}
	fields["vmInstance"] = map[string]any{"replicas": 1, "gatewayId": id, "ownerUid": uid, "builderSlug": slug}
	check(db.FleetRegistry.Create(ctx, fields))
	check(db.Journal.CreateOperation(ctx, map[string]any{"id": "first-move", "kind": "migrate-user", "status": "pending", "createdBy": "fixture", "createdAt": 1, "steps": []any{}, "gatewayId": id, "inputUid": uid, "input": map[string]any{"uid": uid, "userSlug": slug, "fromGatewayId": from, "toGatewayId": id, "source": "operator-isolated-gateway"}}))
	get := func(opID string) platformstate.OperationRecord {
		t.Helper()
		op, err := db.Journal.GetOperation(ctx, opID)
		check(err)
		if op == nil {
			t.Fatalf("missing op %s", opID)
		}
		return *op
	}
	root := func() *platformstate.GatewayRoot { r, e := db.Gateways.GetRoot(ctx, id); check(e); return r }
	guest := func() *platformstate.FleetRegistryRecord { r, e := db.FleetRegistry.Get(ctx, id); check(e); return r }
	plan, err := db.ScheduleCustomerDeletion(ctx, platformstate.DeletionRequest{UID: uid, Actor: "fixture", Now: d.now().UnixMilli(), EraseNow: true})
	check(err)
	job := func() *platformstate.UserDeletionJob {
		j, e := db.Jobs.GetDeletion(ctx, plan.DeletionID)
		check(e)
		return j
	}
	check(d.observeVM(ctx, *root(), guest()))
	if guest().VM["status"] != "TERMINATED" || m.writes != 0 {
		t.Fatal("stopped state missing or restarted")
	}
	check(db.Gateways.PatchRoot(ctx, id, map[string]any{"desiredStatus": "paused"}, nil))
	check(d.observeVM(ctx, *root(), guest()))
	move := get("first-move")
	if move.Status != "failed" || value(move.CancelledByDeletionID) != plan.DeletionID || m.writes != 0 {
		t.Fatalf("queued move outlived the deletion claim: %s", move.Status)
	}
	susp := get(plan.SuspensionOperationID)
	check(db.Gateways.CreateAssignment(ctx, assignment))
	if err := d.userErasure(ctx, susp); !errors.Is(err, errDeletionChanged) {
		t.Fatalf("assignment drift: %v", err)
	}
	check(db.Gateways.DeleteAssignment(ctx, from, uid, nil))
	attempt := 1
	for _, mutate := range []func(*platformstate.OperationRecord){
		func(op *platformstate.OperationRecord) { op.Attempts = &attempt },
		func(op *platformstate.OperationRecord) { op.AttemptHistory = []any{"started"} },
		func(op *platformstate.OperationRecord) { op.FirstStartedAt = &op.CreatedAt },
		func(op *platformstate.OperationRecord) { op.Steps = []any{"began"} },
		func(op *platformstate.OperationRecord) { op.SchedulerHandoff = map[string]any{} },
		func(op *platformstate.OperationRecord) {
			op.Status = "running"
			op.Output = map[string]any{"sharedMoveVersion": "1"}
		},
	} {
		prior := move
		prior.Status, prior.CompletedAt, prior.CancelledByDeletionID = "pending", nil, nil
		mutate(&prior)
		selected := selectOperations([]platformstate.OperationRecord{susp, prior}, d.now().UnixMilli())
		if len(selected) != 1 || selected[0].ID != move.ID {
			t.Fatalf("in-flight move lost its claim: %+v", selected)
		}
	}
	check(d.operationTick(ctx))
	susp = get(susp.ID)
	if op := get(move.ID); op.Status != "failed" || value(op.CancelledByDeletionID) != plan.DeletionID || susp.Status != "running" || get(plan.ErasureOperationID).Status != "pending" {
		t.Fatalf("move=%s suspend=%s", op.Status, susp.Status)
	}
	ready, err := d.retireAccountGateways(ctx, susp, job())
	check(err)
	if ready {
		t.Fatal("retired before claim")
	}
	child := get(textField(root().RetirementClaim, "operationId"))
	check(d.advanceOperation(ctx, child))
	if op := get(child.ID); op.Status != "succeeded" {
		t.Fatalf("retirement %s: %s", op.Status, value(op.Error))
	}
	ready, err = d.retireAccountGateways(ctx, susp, job())
	check(err)
	if ready || job().RetiredGatewayProofs[id]["runtime"] != "gce-vm" || guest() != nil || m.writes != 0 {
		t.Fatal("no durable parked guest receipt")
	}
	ready, err = d.retireAccountGateways(ctx, susp, job())
	check(err)
	if !ready {
		t.Fatal("retirement not replayable")
	}
	for _, opID := range []string{susp.ID, plan.ErasureOperationID} {
		check(db.Journal.PatchOperation(ctx, opID, map[string]any{"status": "failed", "completedAt": d.now().UnixMilli(), "error": "end of fixture"}, nil))
	}
}

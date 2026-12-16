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

func testSuspendHeldGuest(t *testing.T, db *platformstate.Store, mode string) {
	delivered := mode == "delivered"
	cancelled := mode != "held" && !delivered
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	uid, slug, from, id, instance, disk := "fixtureHeld", "holdalice", "gw-held", "gw-held", "785471", "1237"
	if delivered {
		uid, slug, from, id, instance, disk = "fixtureDelivered", "deliveredalice", "gw-delivered", "gw-delivered", "785474", "1240"
	}
	if cancelled {
		uid, slug, from, id, instance, disk = "fixtureQueued", "queuedalice", "shared-cancelled", "gw-unused", "785472", "1238"
		if mode == "rollback" {
			uid, slug, from, id, instance, disk = "fixtureRollback", "rollbackalice", "shared-rollback", "gw-rollback", "785473", "1239"
		}
		check(db.Gateways.CreateRoot(ctx, map[string]any{"gatewayId": from, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard"}))
	}
	home := map[string]any{"name": "home-" + slug, "projectId": "project", "id": disk, "sizeGb": 30, "zone": "zone", "source": "projects/project/zones/zone/disks/home-" + slug}
	m := &warmVM{disks: compute.GuestDisks{Home: home, BootDiskID: "55", BootImageID: "77"}}
	m.state = compute.VmDescription{ID: instance, Name: slug, Zone: "zone", Status: "RUNNING", ProvisioningModel: compute.ProvisioningSpot, Metadata: map[string]string{"gateway-id": id, "octogee-owner-uid": uid}, Labels: map[string]string{"octogee-owner-uid": strings.ToLower(uid)}}
	transport := &retiringGateway{gateway: id, attempts: 1}
	dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
	d := deploymentReconciler{store: db, vm: m, now: time.Now, namespace: "fixture", runner: transport, k8s: kube.NewClient("fixture", transport), env: map[string]string{"OPENCLAW_AGENT_STORE_ADMIN_DSN": dsn, "OPENCLAW_AGENT_STORE_DSN": dsn, "GKE_WORKLOAD_IDENTITY_PROJECT": "none"}}
	check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: uid, CreatedAt: 1}))
	check(db.Users.Admit(ctx, uid, platformstate.AdmitUserInput{Slug: slug, Persona: map[string]any{"name": "Echo"}, CreatedAt: 1, ProvisioningStartedAt: 2}))
	check(db.Gateways.CreateRoot(ctx, map[string]any{"gatewayId": id, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "desiredStatus": "paused", "liveRelease": 1, "configSchemaVersion": 1, "gatewayClass": "isolated", "imageProfile": "isolated", "ownerUid": uid, "builderSlug": slug, "sizingTier": "s", "sizingProfile": "small", "allocation": map[string]any{"leaseId": "operator-boot", "generation": 1, "claimedByUid": uid}}))
	assignment := platformstate.GatewayAssignment{GatewayID: from, UID: uid, Slug: slug, Source: "onboarding", State: "serving", Epoch: 1, CreatedAt: 1, UpdatedAt: 1}
	check(db.Gateways.CreateAssignment(ctx, assignment))
	check(db.Users.Patch(ctx, uid, map[string]any{"gateway": map[string]any{"gatewayId": from, "gatewayAssignedAt": 1}, "openclaw": map[string]any{"managedBy": "operator"}, "home": map[string]any{"homeDisk": home}}, nil))
	fields := initialRegistry(id, 1)
	fields["runtime"] = "gce-vm"
	fields["vmSpec"] = map[string]any{"provisioningModel": "SPOT"}
	fields["vm"] = map[string]any{"instanceId": instance, "instanceName": slug, "zone": "zone", "status": "RUNNING", "startedAt": 100, "updatedAt": 100, "provisioningModel": "SPOT", "internalIp": "10.1.1.4"}
	fields["vmInstance"] = map[string]any{"replicas": 1, "gatewayId": id, "ownerUid": uid, "builderSlug": slug}
	fields["lifecycle"] = "serving"
	fields["release"] = 1
	fields["vmBootRecovery"] = map[string]any{"observedAt": 350, "instanceId": instance, "ready": false, "freeBytes": int64(3 << 30), "retainedPoints": 1, "currentPointId": "boot-" + strings.Repeat("a", 32), "bundleVersion": "unavailable"}
	vmHome := map[string]any{"parkRequestedAt": 200, "checkpointRequestedAt": 200}
	if cancelled || delivered {
		check(db.Gateways.PatchRoot(ctx, id, map[string]any{"desiredStatus": "running"}, nil))
		if delivered {
			seedDeliveredGuest(t, db, fields["vmInstance"].(map[string]any), m.disks, uid, slug, id, instance)
		} else if mode == "rollback" {
			seedFailedOperatorPrecopy(t, db, uid, slug, from, id, instance)
		} else {
			check(db.Journal.CreateOperation(ctx, map[string]any{"id": "queued-move", "kind": "migrate-user", "status": "pending", "createdBy": "fixture", "createdAt": 1, "steps": []any{}, "gatewayId": id, "inputUid": uid, "input": map[string]any{"uid": uid, "userSlug": slug, "fromGatewayId": from, "toGatewayId": id, "source": "operator-isolated-gateway"}}))
		}
		vmHome = map[string]any{}
		now := time.Now().UnixMilli()
		fields["heartbeat"] = map[string]any{"mountedCustomers": []string{}, "migratingIn": []string{}, "lastHeartbeatAt": now, "startedAt": 100, "version": "v1", "openclawVersion": "v1"}
		if delivered {
			fields["heartbeat"].(map[string]any)["mountedCustomers"] = []string{slug}
		}
		boot := fields["vmBootRecovery"].(map[string]any)
		boot["observedAt"], boot["bundleVersion"], boot["ready"] = now, "v1", true
	}
	fields["vmHome"] = vmHome
	check(db.FleetRegistry.Create(ctx, fields))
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

	check(d.userErasure(ctx, get(plan.SuspensionOperationID)))
	susp := get(plan.SuspensionOperationID)
	check(db.Jobs.PatchDeletion(ctx, plan.DeletionID, map[string]any{"cleanupContext": map[string]any{"uid": uid, "slug": slug, "currentGatewayId": from}}, deletionFence(job())))
	if cancelled || delivered {
		if cancelled {
			check(db.Journal.PatchOperation(ctx, susp.ID, map[string]any{"steps": []any{map[string]any{"name": "unmount-gateway", "status": "done"}}}, nil))
			susp = get(susp.ID)
		}
		run := func() error {
			op := get(susp.ID)
			if delivered && !hasSuspendedWriter(op.Steps, id) {
				handled, err := d.finishDeletingPark(ctx, op, job())
				if !handled {
					t.Fatal("missed delivered guest")
				}
				return err
			}
			_, err := d.retireAccountGateways(ctx, op, job())
			return err
		}
		heartbeat := guest().Heartbeat
		if delivered {
			heartbeat["mountedCustomers"] = []string{slug, "other"}
		} else {
			heartbeat["mountedCustomers"] = []string{slug}
		}
		check(db.FleetRegistry.Patch(ctx, id, map[string]any{"heartbeat": heartbeat}, nil))
		if run() == nil || root().DesiredStatus != "running" || guest().VMHome["parkRequestedAt"] != nil {
			t.Fatal("requested park on occupied destination")
		}
		heartbeat["mountedCustomers"] = []string{}
		if delivered {
			heartbeat["mountedCustomers"] = []string{slug}
			heartbeat["lastHeartbeatAt"] = 100
			check(db.FleetRegistry.Patch(ctx, id, map[string]any{"heartbeat": heartbeat}, nil))
			if run() == nil {
				t.Fatal("parked using stale telemetry")
			}
			heartbeat["lastHeartbeatAt"] = d.now().UnixMilli()
		}
		check(db.FleetRegistry.Patch(ctx, id, map[string]any{"heartbeat": heartbeat}, nil))
		if delivered {
			for _, bad := range []map[string]any{{"cutoverCommittedAt": platformstate.Clear}, {"schedulerHandoffReleased": false}, {"rolledBack": true}} {
				check(db.Journal.PatchOperation(ctx, "first-delivered", bad, nil))
				if run() == nil || root().DesiredStatus != "running" || guest().VMHome["parkRequestedAt"] != nil {
					t.Fatalf("parked despite changed delivery %v", bad)
				}
				check(db.Journal.PatchOperation(ctx, "first-delivered", map[string]any{"cutoverCommittedAt": 150, "schedulerHandoffReleased": true, "rolledBack": false}, nil))
			}
			m.disks.BootImageID = "78"
			if run() == nil {
				t.Fatal("requested park on replacement image")
			}
			m.disks.BootImageID = "77"
		}
		if mode == "rollback" {
			for _, bad := range []map[string]any{{"cutoverCommittedAt": 125}, {"schedulerHandoffReleased": false}, {"rolledBack": false}} {
				check(db.Journal.PatchOperation(ctx, "failed-precopy", bad, nil))
				if run() == nil || root().DesiredStatus != "running" || guest().VMHome["parkRequestedAt"] != nil {
					t.Fatalf("parked despite changed rollback %v", bad)
				}
				check(db.Journal.PatchOperation(ctx, "failed-precopy", map[string]any{"cutoverCommittedAt": platformstate.Clear, "schedulerHandoffReleased": true, "rolledBack": true}, nil))
			}
		}
		check(run())
		req := number(guest().VMHome["parkRequestedAt"])
		if req <= 0 || root().DesiredStatus != "paused" || number(guest().VMHome["checkpointRequestedAt"]) != req {
			t.Fatal("missing park request")
		}
		check(run())
		if len(m.events) != 0 {
			t.Fatal("suspended before checkpoint")
		}
		vmHome = guest().VMHome
		vmHome["lastCheckpoint"] = map[string]any{"completedAt": req + 1, "instanceId": m.state.ID}
		vmHome["checkpointAcknowledgedAt"] = req
		check(db.FleetRegistry.Patch(ctx, id, map[string]any{"vmHome": vmHome}, nil))
		check(db.Gateways.CreateAssignment(ctx, assignment))
		if run() == nil || len(m.events) != 0 {
			t.Fatal("suspended reassigned user")
		}
		check(db.Gateways.DeleteAssignment(ctx, from, uid, nil))
		good := m.disks.Home
		m.disks.Home = map[string]any{"id": "9123", "source": good["source"]}
		if run() == nil || len(m.events) != 0 {
			t.Fatal("suspended replacement disk")
		}
		m.disks.Home = good
		m.disks.BootDiskID = "56"
		if run() == nil || len(m.events) != 0 {
			t.Fatal("suspended replacement boot disk")
		}
		m.disks.BootDiskID = "55"
		if delivered {
			h := get("first-delivered").SchedulerHandoff
			ack := nestedMap(h, "builderAcknowledgment")
			ack["sourceEpoch"] = 1
			check(db.Journal.PatchOperation(ctx, "first-delivered", map[string]any{"schedulerHandoff": h}, nil))
			if run() == nil || len(m.events) != 0 {
				t.Fatal("suspended after delivery receipt changed")
			}
			ack["sourceEpoch"] = 0
			check(db.Journal.PatchOperation(ctx, "first-delivered", map[string]any{"schedulerHandoff": h}, nil))
		}
		if mode == "rollback" || delivered {
			lease, expires, restart := "other", req+30000, 1
			task := platformstate.MigrationTransferTask{
				ID: platformstate.MigrationTransferTaskID("mig-other-"+mode, "pre"), Kind: "gateway-rsync-transfer", MigrationID: "mig-other-" + mode,
				Slug: slug, Mode: "pre", SourceGatewayID: from, TargetGatewayID: id, Status: "running", Attempt: 1, AttemptID: "other-pre",
				CreatedAt: req, StartedAt: req, UpdatedAt: req, LeaseOwner: &lease, LeaseExpiresAt: &expires,
				LeasePod: &platformstate.MigrationTransferLeasePod{Name: "pod", UID: "id"}, LeaseRestartCount: &restart,
			}
			check(db.MigrationTasks.Claim(ctx, task, "", true))
			if run() == nil || len(m.events) != 0 {
				t.Fatal("suspended despite a new transfer")
			}
			check(db.MigrationTasks.Finish(ctx, task.ID, platformstate.MigrationTransferClaim{Attempt: 1, AttemptID: task.AttemptID, LeaseOwner: lease}, req+1, nil))
		}
		check(run())
		steps := get(susp.ID).Steps
		if strings.Join(m.events, ",") != "suspend" || guest().VM["status"] != "SUSPENDED" || delivered && !hasSuspendedWriter(steps, id) || cancelled && !hasUnmount(steps) {
			t.Fatal("missing suspension or unmount")
		}
		check(run())
		if root().DesiredStatus != "retired" {
			t.Fatal("retirement not claimed")
		}
		check(d.advanceOperation(ctx, get(textField(root().RetirementClaim, "operationId"))))
		check(run())
		if guest() != nil || job().RetiredGatewayProofs[id]["runtime"] != "gce-vm" {
			t.Fatal("no final proof")
		}
		for _, opID := range []string{susp.ID, plan.ErasureOperationID} {
			check(db.Journal.PatchOperation(ctx, opID, map[string]any{"status": "failed", "completedAt": d.now().UnixMilli(), "error": "end of fixture"}, nil))
		}
		return
	}
	finish := func() error {
		handled, err := d.finishDeletingPark(ctx, susp, job())
		if !handled {
			t.Fatal("missed checkpoint hold")
		}
		return err
	}
	check(finish())
	if len(m.events) != 0 {
		t.Fatal("suspended without ACK")
	}
	vmHome["checkpointAcknowledgedAt"] = 200
	vmHome["lastCheckpoint"] = map[string]any{"completedAt": 300, "instanceId": instance}
	check(db.FleetRegistry.Patch(ctx, id, map[string]any{"vmHome": vmHome}, nil))
	check(db.Gateways.CreateAssignment(ctx, assignment))
	if finish() == nil || len(m.events) != 0 {
		t.Fatal("lost assignment fence")
	}
	check(db.Gateways.DeleteAssignment(ctx, id, uid, nil))
	heartbeat := func(mount, incoming []string) {
		check(db.FleetRegistry.Patch(ctx, id, map[string]any{"heartbeat": map[string]any{"mountedCustomers": mount, "migratingIn": incoming}}, nil))
	}
	for _, mount := range [][]string{{"other"}, {slug, "other"}, {slug, slug}} {
		heartbeat(mount, []string{})
		if finish() == nil || len(m.events) != 0 {
			t.Fatal("unsafe mount")
		}
	}
	heartbeat([]string{slug}, []string{slug})
	if finish() == nil || len(m.events) != 0 {
		t.Fatal("transfer still active")
	}
	heartbeat([]string{slug}, []string{})
	check(finish())
	_, err = d.retireAccountGateways(ctx, get(susp.ID), job())
	check(err)
	if strings.Join(m.events, ",") != "suspend" || !hasSuspendedWriter(get(susp.ID).Steps, id) || guest().VM["status"] != "SUSPENDED" || root().DesiredStatus != "retired" {
		t.Fatal("missing retirement or exclusion")
	}
	child := get(textField(root().RetirementClaim, "operationId"))
	check(d.advanceOperation(ctx, child))
	if op := get(child.ID); op.Status != "succeeded" {
		t.Fatalf("retirement %s: %s", op.Status, value(op.Error))
	}
	_, err = d.retireAccountGateways(ctx, get(susp.ID), job())
	check(err)
	if job().RetiredGatewayProofs[id]["runtime"] != "gce-vm" || guest() != nil {
		t.Fatal("no final proof")
	}

	for _, opID := range []string{susp.ID, plan.ErasureOperationID} {
		check(db.Journal.PatchOperation(ctx, opID, map[string]any{"status": "failed", "completedAt": d.now().UnixMilli(), "error": "end of fixture"}, nil))
	}
}

func seedFailedOperatorPrecopy(t *testing.T, db *platformstate.Store, uid, slug, from, id, instance string) {
	t.Helper()
	const mig = "mig-failed-precopy"
	var steps []any
	for i, name := range []string{"keys-sync-state", "pre-sync-state", "rollback:unmount-target"} {
		start := int64(110 + 10*i)
		step := map[string]any{"name": name, "status": "done", "startedAt": start, "completedAt": start + 10}
		steps = append(steps, step)
		if i == 2 {
			break
		}
		mode := []string{"keys", "pre"}[i]
		end := start + 8
		task := platformstate.MigrationTransferTask{ID: platformstate.MigrationTransferTaskID(mig, mode), Kind: "gateway-rsync-transfer", MigrationID: mig, Slug: slug, Mode: mode, SourceGatewayID: from, TargetGatewayID: id, Status: "succeeded", Attempt: 1, AttemptID: "attempt-" + mode, CreatedAt: start, StartedAt: start + 1, CompletedAt: &end, UpdatedAt: end}
		if mode == "pre" {
			msg := "precopy-claim failed"
			task.Error, task.Status, step["status"] = &msg, "failed", "failed"
		}
		if err := db.MigrationTasks.Claim(t.Context(), task, "", true); err != nil {
			t.Fatal(err)
		}
	}
	err := db.Journal.CreateOperation(t.Context(), map[string]any{
		"id": "failed-precopy", "kind": "migrate-user", "status": "failed", "createdBy": "fixture", "createdAt": 1, "startedAt": 110, "firstStartedAt": 110, "completedAt": 140,
		"gatewayId": id, "inputUid": uid, "steps": steps, "rolledBack": true, "schedulerHandoffReleased": true, "schedulerHandoffReleasedAt": 140,
		"schedulerHandoff": map[string]any{"uid": uid, "slug": slug, "fromGatewayId": from, "toGatewayId": id, "scheduleTransfer": true, "migrationId": mig + ":scheduler:1:claim:110"},
		"input":            map[string]any{"uid": uid, "userSlug": slug, "fromGatewayId": from, "toGatewayId": id, "source": "operator-isolated-gateway"},
		"output":           map[string]any{"sharedMoveVersion": "1", "targetPodUid": compute.GatewayVMPodName(id, instance)},
	})
	if err != nil {
		t.Fatal(err)
	}
}

func seedDeliveredGuest(t *testing.T, db *platformstate.Store, registry map[string]any, disks compute.GuestDisks, uid, slug, id, instance string) {
	t.Helper()
	const from, op, mig = "shared-delivered", "first-delivered", "mig-first-delivered"
	pod := compute.GatewayVMPodName(id, instance)
	registry["firstOperatorHome"] = map[string]any{
		"operationId": op, "leaseId": "operator-boot", "sourceGatewayId": from, "sourceEpoch": 0, "instanceId": instance,
		"homeDiskId": disks.Home["id"], "homeDiskSource": disks.Home["source"], "bootDiskId": disks.BootDiskID, "bootImageId": disks.BootImageID,
	}
	end := int64(140)
	task := platformstate.MigrationTransferTask{ID: platformstate.MigrationTransferTaskID(mig, "final"), Kind: "gateway-rsync-transfer", MigrationID: mig, Slug: slug, Mode: "final", SourceGatewayID: from, TargetGatewayID: id, Status: "succeeded", Attempt: 1, AttemptID: "attempt-final", CreatedAt: 120, StartedAt: 125, CompletedAt: &end, UpdatedAt: end}
	if err := db.MigrationTasks.Claim(t.Context(), task, "", true); err != nil {
		t.Fatal(err)
	}
	if err := db.ScheduleTransfers.Create(t.Context(), platformstate.ScheduleTransfer{UID: uid, MigrationID: mig, Slug: slug, SourceGatewayID: from, TargetGatewayID: id, Records: []any{}, Skipped: []any{}, SnapshotAt: 115, RestoreAttemptedTo: id, RestoredTo: id, RestoreAttemptedAt: 155, RestoredAt: 155, RestoreFailures: []any{}}); err != nil {
		t.Fatal(err)
	}
	ack := map[string]any{"migrationId": mig, "uid": uid, "slug": slug, "sourceGatewayId": from, "gatewayId": id, "sourceEpoch": 0, "targetPodUid": pod, "claimStartedAt": 110, "transferAttemptId": task.AttemptID, "systemConfigCommit": strings.Repeat("a", 40)}
	err := db.Journal.CreateOperation(t.Context(), map[string]any{
		"id": op, "kind": "migrate-user", "status": "succeeded", "createdAt": 1, "createdBy": "fixture", "startedAt": 110, "firstStartedAt": 110, "cutoverCommittedAt": 150, "completedAt": 160,
		"gatewayId": id, "inputUid": uid, "steps": []any{}, "rolledBack": false, "schedulerHandoffReleased": true, "schedulerHandoffReleasedAt": 160,
		"schedulerHandoff": map[string]any{"uid": uid, "slug": slug, "fromGatewayId": from, "toGatewayId": id, "scheduleTransfer": true, "migrationId": mig + ":scheduler:1:claim:110", "builderAcknowledgment": ack},
		"input":            map[string]any{"uid": uid, "userSlug": slug, "fromGatewayId": from, "toGatewayId": id, "source": "operator-isolated-gateway"},
		"output":           map[string]any{"sharedMoveVersion": "1", "targetPodUid": pod},
	})
	if err != nil {
		t.Fatal(err)
	}
}

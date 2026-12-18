package controller

import (
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

func TestConcurrentDrainRoster(t *testing.T) {
	serving := func(slug string) platformstate.GatewayAssignment {
		return platformstate.GatewayAssignment{Slug: slug, State: "serving"}
	}
	stateRow := func(slug, state string) platformstate.GatewayAssignment {
		return platformstate.GatewayAssignment{Slug: slug, State: state}
	}
	cases := []struct {
		name     string
		rows     []platformstate.GatewayAssignment
		mounted  []string
		optional string
		want     bool
	}{
		{"empty", nil, nil, "migrating", true},
		{"quiescing still mounted", []platformstate.GatewayAssignment{serving("a"), stateRow("b", "quiescing")}, []string{"a", "b"}, "quiescing", true},
		{"quiescing unmounted", []platformstate.GatewayAssignment{serving("a"), stateRow("b", "quiescing")}, []string{"a"}, "quiescing", true},
		{"migrating not yet mounted", []platformstate.GatewayAssignment{serving("a"), stateRow("b", "migrating")}, []string{"a"}, "migrating", true},
		{"migrating already mounted", []platformstate.GatewayAssignment{serving("a"), stateRow("b", "migrating")}, []string{"a", "b"}, "migrating", true},
		{"missing serving", []platformstate.GatewayAssignment{serving("a"), stateRow("b", "migrating")}, []string{"b"}, "migrating", false},
		{"unknown mounted", []platformstate.GatewayAssignment{serving("a")}, []string{"a", "stranger"}, "migrating", false},
		{"duplicate mounted", []platformstate.GatewayAssignment{serving("a")}, []string{"a", "a"}, "migrating", false},
		{"wrong optional state", []platformstate.GatewayAssignment{serving("a"), stateRow("b", "quiescing")}, []string{"a", "b"}, "migrating", false},
	}
	for _, tc := range cases {
		if got := concurrentDrainRoster(tc.rows, tc.mounted, tc.optional); got != tc.want {
			t.Errorf("%s: got %v want %v", tc.name, got, tc.want)
		}
	}
}

func TestConcurrentPeerSharedDrain(t *testing.T) {
	origin := "automatic"
	creator := "glm-controller-placement-policy"
	uid := "peer-uid"
	rolledBack := true
	base := func() platformstate.OperationRecord {
		return platformstate.OperationRecord{
			ID:        "op-peer",
			Kind:      "migrate-user",
			Status:    "running",
			Origin:    &origin,
			CreatedBy: &creator,
			InputUID:  &uid,
			Input: map[string]any{
				"source":               "continuous-placement-policy",
				"uid":                  uid,
				"userSlug":             "peer-slug",
				"fromGatewayId":        "shared-old",
				"toGatewayId":          "shared-new",
				"durableRebuild":       true,
				"plannedSharedRestore": map[string]any{"targetPodUid": "pod-new"},
			},
			Output: map[string]any{"sharedRebuildVersion": "1", "phase": "holding"},
		}
	}
	if gotUID, gotSlug, ok := concurrentPeerSharedDrain(base(), "shared-old", "shared-new", "pod-new", "incoming-uid"); !ok || gotUID != uid || gotSlug != "peer-slug" {
		t.Fatalf("rebuild peer rejected: %q %q %v", gotUID, gotSlug, ok)
	}
	live := base()
	delete(live.Input, "durableRebuild")
	delete(live.Input, "plannedSharedRestore")
	live.Output = map[string]any{"sharedMoveVersion": "1"}
	if _, _, ok := concurrentPeerSharedDrain(live, "shared-old", "shared-new", "pod-new", "incoming-uid"); !ok {
		t.Fatal("same-version peer without targetEndpoint rejected")
	}
	live.Output["targetEndpoint"] = map[string]any{"uid": "pod-new"}
	if _, _, ok := concurrentPeerSharedDrain(live, "shared-old", "shared-new", "pod-new", "incoming-uid"); !ok {
		t.Fatal("same-version peer with matching targetEndpoint rejected")
	}
	live.Output["targetEndpoint"] = map[string]any{"uid": "other-pod"}
	if _, _, ok := concurrentPeerSharedDrain(live, "shared-old", "shared-new", "pod-new", "incoming-uid"); ok {
		t.Fatal("same-version peer with mismatched targetEndpoint accepted")
	}
	badCases := []struct {
		name   string
		mutate func(*platformstate.OperationRecord)
	}{
		{"wrong pod", func(op *platformstate.OperationRecord) {
			op.Input["plannedSharedRestore"] = map[string]any{"targetPodUid": "other-pod"}
		}},
		{"different source", func(op *platformstate.OperationRecord) { op.Input["fromGatewayId"] = "shared-other" }},
		{"different target", func(op *platformstate.OperationRecord) { op.Input["toGatewayId"] = "shared-other" }},
		{"same uid as incoming", func(op *platformstate.OperationRecord) {
			inc := "incoming-uid"
			op.InputUID = &inc
			op.Input["uid"] = inc
		}},
		{"compensating rollback", func(op *platformstate.OperationRecord) {
			op.SourceRuntimeRecovery = map[string]any{"sharedSourceRollback": map[string]any{"phase": "rolling-back"}}
		}},
		{"rolled back", func(op *platformstate.OperationRecord) { op.RolledBack = &rolledBack }},
		{"pending status", func(op *platformstate.OperationRecord) { op.Status = "pending" }},
		{"non-automatic origin", func(op *platformstate.OperationRecord) {
			manual := "operator"
			op.Origin = &manual
		}},
		{"durable recovery", func(op *platformstate.OperationRecord) { op.Input["durableRecovery"] = true }},
	}
	for _, tc := range badCases {
		op := base()
		tc.mutate(&op)
		if _, _, ok := concurrentPeerSharedDrain(op, "shared-old", "shared-new", "pod-new", "incoming-uid"); ok {
			t.Errorf("%s: invalid peer op accepted", tc.name)
		}
	}
}

func testConcurrentSharedDrainAdmission(t *testing.T, d *deploymentReconciler, from, to string, pods [2]surge.SurgePod, completedSlug string) {
	t.Helper()
	ctx, db := t.Context(), d.store
	check := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	type rec = map[string]any
	const (
		peerUID      = "concurrent-peer-uid"
		peerSlug     = "concurrentpeer"
		peerOpID     = "concurrent-peer-rebuild"
		livePeerUID  = "concurrent-live-uid"
		livePeerSlug = "concurrentlive"
		livePeerOpID = "concurrent-live-move"
		incomingUID  = "concurrent-incoming-uid"
		incomingSlug = "concurrentinc"
	)
	for _, u := range []struct{ uid, slug string }{{peerUID, peerSlug}, {livePeerUID, livePeerSlug}, {incomingUID, incomingSlug}} {
		check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: u.uid, CreatedAt: 1}))
		check(db.Users.Admit(ctx, u.uid, platformstate.AdmitUserInput{Slug: u.slug, Persona: rec{"name": "Fixture"}, CreatedAt: 1, ProvisioningStartedAt: 2}))
		check(db.Users.Patch(ctx, u.uid, rec{"openclaw": rec{"status": "complete"}}, nil))
	}
	check(db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: from, UID: incomingUID, Slug: incomingSlug, Source: "onboarding", State: "serving", Epoch: 0, CreatedAt: 100, UpdatedAt: 100}))
	peerOp := peerOpID
	check(db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: from, UID: peerUID, Slug: peerSlug, Source: "onboarding", State: "quiescing", Epoch: 0, CreatedAt: 100, UpdatedAt: 100, UpdatedByOperationID: &peerOp}))
	check(db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: to, UID: peerUID, Slug: peerSlug, Source: "migrate-user", State: "migrating", Epoch: 1, CreatedAt: 100, UpdatedAt: 100, UpdatedByOperationID: &peerOp}))
	for _, uid := range []string{peerUID, incomingUID} {
		check(db.Users.Patch(ctx, uid, rec{"gateway": rec{"gatewayId": from, "gatewayAssignedAt": 100}}, nil))
	}
	check(db.Journal.CreateOperation(ctx, rec{
		"id": peerOpID, "kind": "migrate-user", "status": "running", "origin": "automatic", "createdAt": 10, "createdBy": "glm-controller-placement-policy", "steps": []any{},
		"inputUid": peerUID,
		"input": rec{
			"source": "continuous-placement-policy", "uid": peerUID, "userSlug": peerSlug, "fromGatewayId": from, "toGatewayId": to,
			"durableRebuild": true, "sourcePodUid": pods[0].UID, "plannedSharedRestore": rec{"targetPodUid": pods[1].UID},
		},
		"output": rec{"sharedRebuildVersion": "1", "phase": "holding"},
	}))

	srcRoot, err := db.Gateways.GetRoot(ctx, from)
	check(err)
	dstRoot, err := db.Gateways.GetRoot(ctx, to)
	check(err)
	incAssign, err := db.Gateways.GetAssignment(ctx, from, incomingUID)
	check(err)
	incUser, err := db.Users.Get(ctx, incomingUID)
	check(err)
	origin, creator := "automatic", "glm-controller-placement-policy"
	incOp := adminapi.SharedDrainMove(*incAssign, to, 0)
	incoming := migration.MoveState{
		Operation: platformstate.OperationRecord{
			ID: incOp.ID, Kind: "migrate-user", Status: "pending", Origin: &origin, CreatedBy: &creator,
			Input: rec{"source": "continuous-placement-policy", "uid": incomingUID, "userSlug": incomingSlug, "fromGatewayId": from, "toGatewayId": to},
		},
		Request:    migration.HandoffRequest{UID: incomingUID, Slug: incomingSlug, From: from, To: to, Epoch: incAssign.Epoch},
		Source:     *srcRoot,
		Target:     *dstRoot,
		Assignment: *incAssign,
		User:       *incUser,
	}

	prevSurge := d.surge
	t.Cleanup(func() { d.surge = prevSurge })

	srcGate := signedResumeGate(t, from, incomingSlug, pods[0].UID, "aaaaaaa", 1)
	srcGate.ready = true
	srcGate.customers = []string{incomingSlug, peerSlug}
	srcPod := surge.SurgePod{UID: pods[0].UID, PodIP: "10.0.0.1", Image: "reg/gw:aaaaaaa", Ready: true, GatewayContainerRunning: true}
	d.surge = srcGate.client
	check(d.checkMoveEndpoint(ctx, from, srcPod, nil, &incoming))
	srcGate.customers = []string{incomingSlug}
	check(d.checkMoveEndpoint(ctx, from, srcPod, nil, &incoming))
	srcGate.customers = nil
	if d.checkMoveEndpoint(ctx, from, srcPod, nil, &incoming) == nil {
		t.Fatal("accepted source missing serving incoming user")
	}
	srcGate.customers = []string{incomingSlug}
	check(db.Journal.PatchOperation(ctx, peerOpID, rec{"input": rec{"source": "continuous-placement-policy", "uid": peerUID, "userSlug": peerSlug, "fromGatewayId": from, "toGatewayId": to, "durableRebuild": true, "sourcePodUid": "other-src-pod", "plannedSharedRestore": rec{"targetPodUid": pods[1].UID}}}, nil))
	if d.checkMoveEndpoint(ctx, from, srcPod, nil, &incoming) == nil {
		t.Fatal("accepted source quiescing peer with wrong sourcePodUid")
	}
	check(db.Journal.PatchOperation(ctx, peerOpID, rec{"input": rec{"source": "continuous-placement-policy", "uid": peerUID, "userSlug": peerSlug, "fromGatewayId": from, "toGatewayId": "other-target", "durableRebuild": true, "sourcePodUid": pods[0].UID, "plannedSharedRestore": rec{"targetPodUid": pods[1].UID}}}, nil))
	if d.checkMoveEndpoint(ctx, from, srcPod, nil, &incoming) == nil {
		t.Fatal("accepted source quiescing peer draining to another target")
	}
	check(db.Journal.PatchOperation(ctx, peerOpID, rec{"status": "failed"}, nil))
	if d.checkMoveEndpoint(ctx, from, srcPod, nil, &incoming) == nil {
		t.Fatal("accepted source quiescing peer with non-running op")
	}
	check(db.Journal.PatchOperation(ctx, peerOpID, rec{"status": "running", "input": rec{"source": "continuous-placement-policy", "uid": peerUID, "userSlug": peerSlug, "fromGatewayId": from, "toGatewayId": to, "durableRebuild": true, "sourcePodUid": pods[0].UID, "plannedSharedRestore": rec{"targetPodUid": pods[1].UID}}}, nil))

	dstGate := signedResumeGate(t, to, completedSlug, pods[1].UID, "bbbbbbb", 1)
	dstGate.ready = true
	dstPod := surge.SurgePod{UID: pods[1].UID, PodIP: "10.0.0.2", Image: "reg/gw:bbbbbbb", Ready: true, GatewayContainerRunning: true}
	d.surge = dstGate.client

	dstGate.customers = []string{completedSlug}
	dstGate.pins = []string{}
	check(d.checkMoveEndpoint(ctx, to, dstPod, nil, &incoming))

	dstGate.customers = []string{completedSlug, peerSlug}
	dstGate.pins = []string{completedSlug, peerSlug}
	check(d.checkMoveEndpoint(ctx, to, dstPod, nil, &incoming))

	dstGate.pins = []string{peerSlug, peerSlug}
	if d.checkMoveEndpoint(ctx, to, dstPod, nil, &incoming) == nil {
		t.Fatal("accepted duplicate peer pin")
	}
	dstGate.pins = []string{completedSlug, peerSlug}

	check(db.Journal.PatchOperation(ctx, peerOpID, rec{"cutoverCommittedAt": 105}, nil))
	check(db.Gateways.PatchAssignment(ctx, to, peerUID, rec{"state": "serving"}, nil))
	check(d.checkMoveEndpoint(ctx, to, dstPod, nil, &incoming))
	check(db.Gateways.PatchAssignment(ctx, to, peerUID, rec{"state": "migrating"}, nil))
	check(db.Journal.PatchOperation(ctx, peerOpID, rec{"cutoverCommittedAt": platformstate.Clear}, nil))

	check(db.Journal.CreateOperation(ctx, rec{
		"id": livePeerOpID, "kind": "migrate-user", "status": "running", "origin": "automatic", "createdAt": 11, "createdBy": "glm-controller-placement-policy", "steps": []any{},
		"inputUid": livePeerUID,
		"input":    rec{"source": "continuous-placement-policy", "uid": livePeerUID, "userSlug": livePeerSlug, "fromGatewayId": from, "toGatewayId": to},
		"output":   rec{"sharedMoveVersion": "1"},
	}))
	leaseOwner := "test-owner"
	liveTaskID := "mig-" + livePeerOpID + "__final"
	wrongSrcTaskID := "mig-" + livePeerOpID + "__pre"
	check(db.MigrationTasks.Claim(ctx, platformstate.MigrationTransferTask{
		ID: liveTaskID, Kind: "rsync-import", MigrationID: "mig-" + livePeerOpID, Slug: livePeerSlug, Mode: "final",
		SourceGatewayID: from, TargetGatewayID: to, Status: "running", Attempt: 1, AttemptID: "att-1", LeaseOwner: &leaseOwner, CreatedAt: 11, UpdatedAt: 11, StartedAt: 11,
	}, "", true))
	dstGate.pins = []string{completedSlug, peerSlug, livePeerSlug}
	check(d.checkMoveEndpoint(ctx, to, dstPod, nil, &incoming))

	check(db.MigrationTasks.Finish(ctx, liveTaskID, platformstate.MigrationTransferClaim{Attempt: 1, AttemptID: "att-1", LeaseOwner: leaseOwner}, 12, nil))
	if d.checkMoveEndpoint(ctx, to, dstPod, nil, &incoming) == nil {
		t.Fatal("accepted live peer pin without active migration task")
	}
	check(db.MigrationTasks.Claim(ctx, platformstate.MigrationTransferTask{
		ID: wrongSrcTaskID, Kind: "rsync-import", MigrationID: "mig-" + livePeerOpID, Slug: livePeerSlug, Mode: "pre",
		SourceGatewayID: "other-shared", TargetGatewayID: to, Status: "running", Attempt: 1, AttemptID: "att-1", LeaseOwner: &leaseOwner, CreatedAt: 11, UpdatedAt: 11, StartedAt: 11,
	}, "", true))
	if d.checkMoveEndpoint(ctx, to, dstPod, nil, &incoming) == nil {
		t.Fatal("accepted migration task from different source")
	}
	check(db.MigrationTasks.Finish(ctx, wrongSrcTaskID, platformstate.MigrationTransferClaim{Attempt: 1, AttemptID: "att-1", LeaseOwner: leaseOwner}, 12, nil))
	check(db.Journal.DeleteOperation(ctx, livePeerOpID))
	dstGate.pins = []string{completedSlug, peerSlug}

	check(db.Gateways.DeleteAssignment(ctx, to, peerUID, nil))
	dstGate.customers = []string{completedSlug}
	if d.checkMoveEndpoint(ctx, to, dstPod, nil, &incoming) == nil {
		t.Fatal("accepted rebuild peer pin without migrating assignment row")
	}
	check(db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: to, UID: peerUID, Slug: peerSlug, Source: "migrate-user", State: "migrating", Epoch: 1, CreatedAt: 100, UpdatedAt: 100, UpdatedByOperationID: &peerOp}))
	dstGate.customers = []string{completedSlug, peerSlug}

	check(db.Journal.PatchOperation(ctx, peerOpID, rec{"sourceRuntimeRecovery": rec{"sharedSourceRollback": rec{"phase": "rolling-back"}}}, nil))
	if d.checkMoveEndpoint(ctx, to, dstPod, nil, &incoming) == nil {
		t.Fatal("accepted compensating peer drain")
	}
	check(db.Journal.PatchOperation(ctx, peerOpID, rec{"sourceRuntimeRecovery": platformstate.Clear}, nil))

	check(db.Journal.PatchOperation(ctx, peerOpID, rec{"input": rec{"source": "continuous-placement-policy", "uid": peerUID, "userSlug": peerSlug, "fromGatewayId": "other-shared", "toGatewayId": to, "durableRebuild": true, "plannedSharedRestore": rec{"targetPodUid": pods[1].UID}}}, nil))
	if d.checkMoveEndpoint(ctx, to, dstPod, nil, &incoming) == nil {
		t.Fatal("accepted peer drain from different source")
	}

	check(db.Journal.PatchOperation(ctx, peerOpID, rec{"input": rec{"source": "continuous-placement-policy", "uid": peerUID, "userSlug": peerSlug, "fromGatewayId": from, "toGatewayId": to, "durableRebuild": true, "plannedSharedRestore": rec{"targetPodUid": "other-pod"}}}, nil))
	if d.checkMoveEndpoint(ctx, to, dstPod, nil, &incoming) == nil {
		t.Fatal("accepted peer drain targeting different pod")
	}

	check(db.Journal.DeleteOperation(ctx, peerOpID))
	if d.checkMoveEndpoint(ctx, to, dstPod, nil, &incoming) == nil {
		t.Fatal("accepted orphaned migrating assignment without running peer op")
	}

	check(db.Gateways.PatchAssignment(ctx, to, peerUID, rec{"state": "quiescing"}, nil))
	if d.checkMoveEndpoint(ctx, to, dstPod, nil, &incoming) == nil {
		t.Fatal("accepted quiescing row on target")
	}

	d.surge = prevSurge
	check(db.Transaction(ctx, platformstate.TransactionOptions{Label: "fixture.cleanup-concurrent-shared"}, func(tx *platformstate.Store) error {
		for _, uid := range []string{peerUID, incomingUID} {
			if err := tx.Users.SetGatewayMirror(ctx, uid, nil, nil); err != nil {
				return err
			}
		}
		for _, pair := range [][2]string{{to, peerUID}, {from, peerUID}, {from, incomingUID}} {
			if err := tx.Gateways.DeleteAssignment(ctx, pair[0], pair[1], nil); err != nil {
				return err
			}
		}
		return nil
	}))
}

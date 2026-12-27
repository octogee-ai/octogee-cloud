package controller

import (
	"slices"
	"strings"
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
		t.Fatal("accepted a pin without a transfer or an import")
	}
	dstGate.customers = []string{completedSlug, peerSlug, livePeerSlug}
	if d.checkMoveEndpoint(ctx, to, dstPod, nil, &incoming) == nil {
		t.Fatal("accepted a mounted user whose move the target does not name")
	}
	dstGate.finished = map[string]string{livePeerSlug: "mig-" + livePeerOpID}
	check(d.checkMoveEndpoint(ctx, to, dstPod, nil, &incoming))
	dstGate.pins = []string{completedSlug, peerSlug}
	if d.checkMoveEndpoint(ctx, to, dstPod, nil, &incoming) == nil {
		t.Fatal("accepted an unassigned mounted user without an import pin")
	}
	const secondSlug = "concurrentsecond"
	check(db.Journal.CreateOperation(ctx, rec{
		"id": "concurrent-second-move", "kind": "migrate-user", "status": "running", "origin": "automatic", "createdAt": 12, "createdBy": "glm-controller-placement-policy", "steps": []any{},
		"inputUid": "concurrent-second-uid",
		"input":    rec{"source": "continuous-placement-policy", "uid": "concurrent-second-uid", "userSlug": secondSlug, "fromGatewayId": from, "toGatewayId": to},
		"output":   rec{"sharedMoveVersion": "1"},
	}))
	dstGate.pins = []string{completedSlug, peerSlug, livePeerSlug, secondSlug}
	dstGate.finished[secondSlug] = "mig-concurrent-second-move"
	dstGate.customers = []string{completedSlug, peerSlug, livePeerSlug, secondSlug}
	if d.checkMoveEndpoint(ctx, to, dstPod, nil, &incoming) == nil {
		t.Fatal("accepted two mounted users without an assignment")
	}
	delete(dstGate.finished, secondSlug)
	dstGate.customers = []string{completedSlug, peerSlug, livePeerSlug}
	if d.checkMoveEndpoint(ctx, to, dstPod, nil, &incoming) == nil {
		t.Fatal("accepted a second pin without a transfer or an import")
	}
	check(db.Journal.DeleteOperation(ctx, "concurrent-second-move"))
	dstGate.customers = []string{completedSlug, peerSlug, livePeerSlug}
	dstGate.pins = []string{completedSlug, peerSlug, livePeerSlug}
	check(db.Journal.PatchOperation(ctx, livePeerOpID, rec{"status": "failed"}, nil))
	if d.checkMoveEndpoint(ctx, to, dstPod, nil, &incoming) == nil {
		t.Fatal("accepted a mounted user whose move is no longer open")
	}
	const freshOpID = "concurrent-fresh-move"
	check(db.Journal.CreateOperation(ctx, rec{
		"id": freshOpID, "kind": "migrate-user", "status": "running", "origin": "automatic", "createdAt": 13, "createdBy": "glm-controller-placement-policy", "steps": []any{},
		"inputUid": livePeerUID,
		"input":    rec{"source": "continuous-placement-policy", "uid": livePeerUID, "userSlug": livePeerSlug, "fromGatewayId": from, "toGatewayId": to},
		"output":   rec{"sharedMoveVersion": "1"},
	}))
	rejectStale := func(state string) {
		t.Helper()
		if d.checkMoveEndpoint(ctx, to, dstPod, nil, &incoming) == nil {
			t.Fatal("accepted the mounted user of a failed move for a new move:", state)
		}
	}
	rejectStale("no transfer")
	freshTaskID := "mig-" + freshOpID + "__final"
	check(db.MigrationTasks.Claim(ctx, platformstate.MigrationTransferTask{
		ID: freshTaskID, Kind: "rsync-import", MigrationID: "mig-" + freshOpID, Slug: livePeerSlug, Mode: "final",
		SourceGatewayID: from, TargetGatewayID: to, Status: "running", Attempt: 1, AttemptID: "att-1", LeaseOwner: &leaseOwner, CreatedAt: 13, UpdatedAt: 13, StartedAt: 13,
	}, "", true))
	rejectStale("transfer running")
	stale := dstGate.finished
	dstGate.finished = nil
	rejectStale("transfer running, import not named")
	dstGate.finished = stale
	unreached := "target unreachable"
	check(db.MigrationTasks.Finish(ctx, freshTaskID, platformstate.MigrationTransferClaim{Attempt: 1, AttemptID: "att-1", LeaseOwner: leaseOwner}, 14, &unreached))
	rejectStale("transfer failed before it reached the target")
	check(db.Journal.DeleteOperation(ctx, freshOpID))
	check(db.Journal.PatchOperation(ctx, livePeerOpID, rec{"status": "running"}, nil))
	dstGate.customers = []string{completedSlug, peerSlug}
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

func TestCollectConcurrentPeers(t *testing.T) {
	origin, creator := "automatic", "glm-controller-placement-policy"
	mkUID := func(s string) *string { return &s }
	rebuildPeer := func(id, uid, slug string) platformstate.OperationRecord {
		return platformstate.OperationRecord{
			ID:        id,
			Kind:      "migrate-user",
			Status:    "running",
			Origin:    &origin,
			CreatedBy: &creator,
			InputUID:  mkUID(uid),
			Input: map[string]any{
				"source":               "continuous-placement-policy",
				"uid":                  uid,
				"userSlug":             slug,
				"fromGatewayId":        "shared-b",
				"toGatewayId":          "shared-c",
				"durableRebuild":       true,
				"sourcePodUid":         "pod-b",
				"plannedSharedRestore": map[string]any{"targetPodUid": "pod-c"},
			},
			Output: map[string]any{"sharedRebuildVersion": "1", "phase": "holding"},
		}
	}
	livePeer := platformstate.OperationRecord{
		ID:        "op-live",
		Kind:      "migrate-user",
		Status:    "running",
		Origin:    &origin,
		CreatedBy: &creator,
		InputUID:  mkUID("u-live"),
		Input: map[string]any{
			"source":        "continuous-placement-policy",
			"uid":           "u-live",
			"userSlug":      "dave",
			"fromGatewayId": "shared-b",
			"toGatewayId":   "shared-c",
		},
		Output: map[string]any{"sharedMoveVersion": "1", "sourcePodUid": "pod-b", "targetEndpoint": map[string]any{"uid": "pod-c"}},
	}

	byUID, bySlug, byOpID, ok := collectConcurrentPeers([]platformstate.OperationRecord{rebuildPeer("op-1", "u-rebuild", "carol"), livePeer}, "shared-b", "shared-c", "", "pod-b", "u-departing")
	if !ok || len(byUID) != 2 || len(bySlug) != 2 || !byOpID["op-1"] || !byOpID["op-live"] {
		t.Fatalf("unexpected concurrent peers: ok=%v byUID=%v byOpID=%v", ok, byUID, byOpID)
	}
	if _, _, _, ok := collectConcurrentPeers([]platformstate.OperationRecord{rebuildPeer("op-1", "u-rebuild", "carol"), rebuildPeer("op-2", "u-rebuild", "carol")}, "shared-b", "shared-c", "", "pod-b", "u-departing"); ok {
		t.Fatal("duplicate peer UID accepted")
	}
	wrongSrcPod := livePeer
	wrongSrcPod.Output = map[string]any{"sharedMoveVersion": "1", "sourcePodUid": "pod-other"}
	byUID, _, _, ok = collectConcurrentPeers([]platformstate.OperationRecord{wrongSrcPod}, "shared-b", "shared-c", "", "pod-b", "u-departing")
	if !ok || len(byUID) != 0 {
		t.Fatalf("wrong source pod peer included: ok=%v len=%d", ok, len(byUID))
	}
}

func TestCompletedPinProofHelpers(t *testing.T) {
	origin, creator := "automatic", "glm-controller-placement-policy"
	opID := "op-rebuild"
	assignment := platformstate.GatewayAssignment{
		GatewayID:            "shared-b",
		UID:                  "u-alice",
		Slug:                 "alice",
		Source:               "migrate-user",
		State:                "serving",
		Epoch:                2,
		CreatedAt:            90,
		UpdatedAt:            105,
		UpdatedByOperationID: &opID,
	}
	rebuildOp := platformstate.OperationRecord{
		ID:     opID,
		Kind:   "migrate-user",
		Status: "succeeded",
		Input: map[string]any{
			"uid":                  "u-alice",
			"userSlug":             "alice",
			"toGatewayId":          "shared-b",
			"durableRebuild":       true,
			"expectedSourceEpoch":  1,
			"plannedSharedRestore": map[string]any{"targetPodUid": "pod-b"},
		},
		RestoreAttempt: map[string]any{
			"operationId":              opID,
			"phase":                    "acknowledged",
			"gatewayId":                "shared-b",
			"uid":                      "u-alice",
			"assignmentEpoch":          2,
			"freshRuntimeStoreReceipt": map[string]any{"podUid": "pod-b", "boundAt": 99},
		},
		Output: map[string]any{"sharedRebuildVersion": "1", "phase": "complete"},
	}
	if !completedRebuildImport(rebuildOp, assignment, "pod-b") {
		t.Fatal("valid completed rebuild import rejected")
	}
	if completedRebuildImport(rebuildOp, assignment, "pod-other") {
		t.Fatal("rebuild import with wrong pod accepted")
	}
	quiescing := assignment
	quiescing.State = "quiescing"
	outboundID := "op-drain-out"
	quiescing.UpdatedByOperationID = &outboundID
	if completedRebuildImportForOp(rebuildOp, quiescing, "pod-b", true) {
		t.Fatal("matchUpdatedBy=true accepted mismatched updatedByOperationId")
	}
	if !completedRebuildImportForOp(rebuildOp, quiescing, "pod-b", false) {
		t.Fatal("quiescing peer arrival rebuild rejected when matchUpdatedBy=false")
	}

	disklessFresh := platformstate.OperationRecord{
		ID:     "op-diskless",
		Kind:   "migrate-user",
		Status: "succeeded",
		Input:  map[string]any{"uid": "u-alice", "userSlug": "alice", "toGatewayId": "shared-b", "durableRecovery": true},
		RestoreAttempt: map[string]any{
			"operationId":              "op-diskless",
			"phase":                    "acknowledged",
			"gatewayId":                "shared-b",
			"uid":                      "u-alice",
			"assignmentEpoch":          2,
			"freshRuntimeStores":       true,
			"freshRuntimeStoreReceipt": map[string]any{"podUid": "pod-b", "boundAt": 99},
		},
		Output: map[string]any{"disklessReturnVersion": "1", "phase": "complete", "targetPodUid": "pod-b"},
	}
	disklessAssignment := assignment
	disklessAssignment.UpdatedByOperationID = &disklessFresh.ID
	if !completedDisklessReturnImport(disklessFresh, disklessAssignment, "pod-b", true) {
		t.Fatal("fresh diskless return import rejected")
	}
	if completedDisklessReturnImport(disklessFresh, disklessAssignment, "pod-other", true) {
		t.Fatal("fresh diskless return with wrong pod accepted")
	}
	disklessSameBuild := platformstate.OperationRecord{
		ID:     disklessFresh.ID,
		Kind:   "migrate-user",
		Status: "succeeded",
		Input:  disklessFresh.Input,
		RestoreAttempt: map[string]any{
			"operationId":     disklessFresh.ID,
			"phase":           "acknowledged",
			"gatewayId":       "shared-b",
			"uid":             "u-alice",
			"assignmentEpoch": 2,
		},
		Output: disklessFresh.Output,
	}
	if !completedDisklessReturnImport(disklessSameBuild, disklessAssignment, "pod-b", true) {
		t.Fatal("same-build diskless return import rejected")
	}

	committed := int64(90)
	notRolledBack := false
	liveOp := platformstate.OperationRecord{
		ID:                 "op-live-in",
		Kind:               "migrate-user",
		Status:             "succeeded",
		Origin:             &origin,
		CreatedBy:          &creator,
		RolledBack:         &notRolledBack,
		CutoverCommittedAt: &committed,
		Input:              map[string]any{"source": "continuous-placement-policy", "uid": "u-alice", "userSlug": "alice", "fromGatewayId": "shared-a", "toGatewayId": "shared-b"},
		SchedulerHandoff:   map[string]any{"scheduleTransfer": true, "uid": "u-alice", "slug": "alice", "fromGatewayId": "shared-a", "toGatewayId": "shared-b", "forwardRecovery": map[string]any{"phase": "source-flushed", "schemaVersion": 1, "sourceEpoch": 1}},
		Output:             map[string]any{"sharedMoveVersion": "1", "targetEndpoint": map[string]any{"uid": "pod-b", "ready": true, "terminating": false, "crashLooping": false, "gatewayContainerRunning": true}},
	}
	if !completedLiveImport(liveOp, assignment, "shared-a", "pod-b") {
		t.Fatal("valid completed live import rejected")
	}
	if completedLiveImport(liveOp, assignment, "shared-a", "pod-other") {
		t.Fatal("live import with wrong pod accepted")
	}
}

func testBackToBackSharedDrainPins(t *testing.T, d *deploymentReconciler, sharedB string, podB surge.SurgePod, aliceArriveOp platformstate.OperationRecord) {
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
		sharedC         = "shared-c"
		carolUID        = "b2b-carol-uid"
		carolSlug       = "b2bcarol"
		carolArriveOpID = "b2b-carol-arrive-rebuild"
		carolDrainOpID  = "b2b-carol-drain-rebuild"
		daveUID         = "b2b-dave-uid"
		daveSlug        = "b2bdave"
		onbUID          = "b2b-onb-uid"
		onbSlug         = "b2bonb"
	)
	aliceUID := textField(aliceArriveOp.Input, "uid")
	aliceSlug := textField(aliceArriveOp.Input, "userSlug")

	sharedBRoot, err := db.Gateways.GetRoot(ctx, sharedB)
	check(err)
	sharedCRec := rec{
		"gatewayId": sharedC, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture",
		"latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1,
		"gatewayClass": "shared", "imageProfile": "standard",
	}
	if sharedBRoot.AgentStoreShardID != nil {
		sharedCRec["agentStoreShardId"] = *sharedBRoot.AgentStoreShardID
	}
	check(db.Gateways.CreateRoot(ctx, sharedCRec))
	for _, u := range []struct{ uid, slug string }{{carolUID, carolSlug}, {daveUID, daveSlug}, {onbUID, onbSlug}} {
		check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: u.uid, CreatedAt: 1, AgentStoreShardID: sharedBRoot.AgentStoreShardID}))
		check(db.Users.Admit(ctx, u.uid, platformstate.AdmitUserInput{Slug: u.slug, Persona: rec{"name": "Fixture"}, CreatedAt: 1, ProvisioningStartedAt: 2, AgentStoreShardID: sharedBRoot.AgentStoreShardID}))
		check(db.Users.Patch(ctx, u.uid, rec{"openclaw": rec{"status": "complete"}}, nil))
	}

	// Peer 1 (carol): arrived on sharedB via durable_rebuild (CreatedAt=90 < CutoverCommittedAt=105),
	// now actively draining sharedB -> sharedC (assignment UpdatedByOperationID updated to carolDrainOpID).
	check(db.Journal.CreateOperation(ctx, rec{
		"id": carolArriveOpID, "kind": "migrate-user", "status": "succeeded", "createdAt": 1, "createdBy": "fixture", "steps": []any{},
		"completedAt": 106, "cutoverCommittedAt": 105, "schedulerHandoffReleased": true, "schedulerHandoffReleasedAt": 106,
		"inputUid": carolUID, "input": rec{"userSlug": carolSlug, "uid": carolUID, "fromGatewayId": "shared-a", "toGatewayId": sharedB, "expectedSourceEpoch": 0, "durableRebuild": true, "plannedSharedRestore": rec{"targetPodUid": podB.UID}},
		"restoreAttempt": rec{"operationId": carolArriveOpID, "phase": "acknowledged", "gatewayId": sharedB, "uid": carolUID, "assignmentEpoch": 1, "freshRuntimeStoreReceipt": rec{"podUid": podB.UID, "boundAt": 99}},
		"output":         rec{"sharedRebuildVersion": "1", "phase": "complete"},
	}))
	check(db.Journal.CreateOperation(ctx, rec{
		"id": carolDrainOpID, "kind": "migrate-user", "status": "running", "origin": "automatic", "createdAt": 200, "createdBy": "glm-controller-placement-policy", "steps": []any{},
		"inputUid": carolUID,
		"input":    rec{"source": "continuous-placement-policy", "uid": carolUID, "userSlug": carolSlug, "fromGatewayId": sharedB, "toGatewayId": sharedC, "durableRebuild": true, "sourcePodUid": podB.UID, "plannedSharedRestore": rec{"targetPodUid": "pod-c"}},
		"output":   rec{"sharedRebuildVersion": "1", "phase": "holding"},
	}))
	check(db.Users.SetFence(ctx, carolUID, "migration", rec{"operationId": carolDrainOpID, "state": "moving"}, "absent"))
	carolDrainOp := carolDrainOpID
	check(db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: sharedB, UID: carolUID, Slug: carolSlug, Source: "migrate-user", State: "quiescing", Epoch: 1, CreatedAt: 90, UpdatedAt: 200, UpdatedByOperationID: &carolDrainOp}))
	check(db.Users.Patch(ctx, carolUID, rec{"gateway": rec{"gatewayId": sharedB, "gatewayAssignedAt": 100}}, nil))

	// Peer 2 (dave): arrived on sharedB via completed live Shared move, queued pending to sharedC.
	davePrior := platformstate.GatewayAssignment{UID: daveUID, Slug: daveSlug, GatewayID: "shared-a", Epoch: 0}
	daveArriveOp := adminapi.SharedDrainMove(davePrior, sharedB, 0)
	check(db.Journal.CreateOperation(ctx, rec{
		"id": daveArriveOp.ID, "kind": "migrate-user", "status": "succeeded", "origin": "automatic", "createdAt": 10, "createdBy": "glm-controller-placement-policy", "steps": []any{},
		"completedAt": 110, "cutoverCommittedAt": 108, "schedulerHandoffReleased": true, "schedulerHandoffReleasedAt": 110, "rolledBack": false,
		"inputUid": daveUID, "input": rec{"source": "continuous-placement-policy", "uid": daveUID, "userSlug": daveSlug, "fromGatewayId": "shared-a", "toGatewayId": sharedB},
		"schedulerHandoff": rec{"scheduleTransfer": true, "uid": daveUID, "slug": daveSlug, "fromGatewayId": "shared-a", "toGatewayId": sharedB, "forwardRecovery": rec{"phase": "source-flushed", "schemaVersion": 1, "sourceEpoch": 0}},
		"output":           rec{"sharedMoveVersion": "1", "targetEndpoint": rec{"uid": podB.UID, "ready": true, "terminating": false, "crashLooping": false, "gatewayContainerRunning": true}},
	}))
	check(db.ScheduleTransfers.Create(ctx, platformstate.ScheduleTransfer{UID: daveUID, MigrationID: "mig-" + daveArriveOp.ID, Slug: daveSlug, SourceGatewayID: "shared-a", TargetGatewayID: sharedB, SnapshotAt: 100, RestoredTo: sharedB, RestoredAt: 109, Records: []any{}, Skipped: []any{}}))
	check(db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: sharedB, UID: daveUID, Slug: daveSlug, Source: "migrate-user", State: "serving", Epoch: 1, CreatedAt: 108, UpdatedAt: 108, UpdatedByOperationID: &daveArriveOp.ID}))
	check(db.Users.Patch(ctx, daveUID, rec{"gateway": rec{"gatewayId": sharedB, "gatewayAssignedAt": 108}}, nil))
	daveEpoch := 1
	check(db.AgentStores.Put(ctx, daveUID, platformstate.AgentStoreRecord{Kind: "agent", AgentID: "octogee-" + daveSlug + "-coach", GatewayID: &sharedB, AssignmentEpoch: &daveEpoch, StoreID: "22222222-0000-0000-0000-000000000001", Schema: "agent_" + daveSlug, RecordedAt: 108}))
	daveAssign, err := db.Gateways.GetAssignment(ctx, sharedB, daveUID)
	check(err)
	daveDrainSpec := adminapi.SharedDrainMove(*daveAssign, sharedC, 0)
	check(db.Journal.CreateOperation(ctx, rec{
		"id": daveDrainSpec.ID, "kind": "migrate-user", "status": "pending", "origin": "automatic", "createdAt": 205, "createdBy": "glm-controller-placement-policy", "steps": []any{},
		"inputUid": daveUID, "gatewayId": sharedC,
		"input": rec{"source": "continuous-placement-policy", "uid": daveUID, "userSlug": daveSlug, "fromGatewayId": sharedB, "toGatewayId": sharedC},
	}))

	// Peer 3 (onboarding user on sharedB with no pin).
	check(db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: sharedB, UID: onbUID, Slug: onbSlug, Source: "onboarding", State: "serving", Epoch: 0, CreatedAt: 100, UpdatedAt: 100}))
	check(db.Users.Patch(ctx, onbUID, rec{"gateway": rec{"gatewayId": sharedB, "gatewayAssignedAt": 100}}, nil))

	// Enqueue departing drain for alice (who arrived via durable_rebuild on sharedB).
	aliceAssign, err := db.Gateways.GetAssignment(ctx, sharedB, aliceUID)
	check(err)
	aliceDrainSpec := adminapi.SharedDrainMove(*aliceAssign, sharedC, 0)
	check(db.Journal.CreateOperation(ctx, rec{
		"id": aliceDrainSpec.ID, "kind": "migrate-user", "status": "pending", "origin": "automatic", "createdAt": 210, "createdBy": "glm-controller-placement-policy", "steps": []any{},
		"inputUid": aliceUID, "gatewayId": sharedC,
		"input": rec{"source": "continuous-placement-policy", "uid": aliceUID, "userSlug": aliceSlug, "fromGatewayId": sharedB, "toGatewayId": sharedC},
	}))
	aliceDrainOp, err := db.Journal.GetOperation(ctx, aliceDrainSpec.ID)
	check(err)
	departing, err := migration.ReadMove(ctx, db, *aliceDrainOp)
	check(err)

	prevSurge := d.surge
	t.Cleanup(func() { d.surge = prevSurge })
	gate := signedResumeGate(t, sharedB, aliceSlug, podB.UID, "bbbbbbb", 1)
	gate.ready = true
	gate.customers = []string{aliceSlug, carolSlug, daveSlug, onbSlug}
	gate.pins = []string{aliceSlug, carolSlug, daveSlug}
	srcPod := surge.SurgePod{UID: podB.UID, PodIP: podB.PodIP, Image: "reg/gw:bbbbbbb", Ready: true, GatewayContainerRunning: true}
	d.surge = gate.client

	// Core Shared-to-Shared drain with completed rebuild + live pins, queued peer drain, and quiescing peer drain must succeed.
	check(d.checkMoveEndpoint(ctx, sharedB, srcPod, &departing, &departing))
	// Quiescing peer already unmounted from source also succeeds.
	gate.customers = []string{aliceSlug, daveSlug, onbSlug}
	check(d.checkMoveEndpoint(ctx, sharedB, srcPod, &departing, &departing))
	gate.customers = []string{aliceSlug, carolSlug, daveSlug, onbSlug}
	// Single-pin for departing user succeeds when completed.
	gate.pins = []string{aliceSlug}
	check(d.checkMoveEndpoint(ctx, sharedB, srcPod, &departing, &departing))
	gate.pins = []string{aliceSlug, carolSlug, daveSlug}

	expectReject := func(label string, src *migration.MoveState) {
		t.Helper()
		if err := d.checkMoveEndpoint(ctx, sharedB, srcPod, src, &departing); err == nil {
			t.Fatalf("%s: expected rejection, got nil", label)
		}
	}

	// Missing source MoveState still fails with unverified handoff evidence.
	if err := d.checkMoveEndpoint(ctx, sharedB, srcPod, nil, &departing); err == nil || !strings.Contains(err.Error(), "migration source has unverified handoff evidence") {
		t.Fatalf("nil source error = %v", err)
	}

	// Unreleased departing arrival op is rejected for both multi-pin and single-pin.
	check(db.Journal.PatchOperation(ctx, aliceArriveOp.ID, rec{"schedulerHandoffReleased": false}, nil))
	expectReject("multi-pin unreleased departing op", &departing)
	gate.pins = []string{aliceSlug}
	expectReject("single-pin unreleased departing op", &departing)
	gate.pins = []string{aliceSlug, carolSlug, daveSlug}
	check(db.Journal.PatchOperation(ctx, aliceArriveOp.ID, rec{"schedulerHandoffReleased": true}, nil))

	// Unreleased arrival op for concurrent quiescing peer is rejected.
	check(db.Journal.PatchOperation(ctx, carolArriveOpID, rec{"schedulerHandoffReleased": false}, nil))
	expectReject("quiescing peer unreleased import", &departing)
	check(db.Journal.PatchOperation(ctx, carolArriveOpID, rec{"schedulerHandoffReleased": true}, nil))

	// Wrong pod UID on health endpoint is rejected.
	gate.reportUID = "wrong-pod"
	expectReject("mismatched pod uid", &departing)
	gate.reportUID = podB.UID

	// Active inbound operation or task targeting sharedB is rejected.
	const inboundOpID = "b2b-inbound-op"
	check(db.Journal.CreateOperation(ctx, rec{
		"id": inboundOpID, "kind": "migrate-user", "status": "running", "origin": "automatic", "createdAt": 220, "createdBy": "glm-controller-placement-policy", "steps": []any{},
		"inputUid": "other-uid", "input": rec{"source": "continuous-placement-policy", "uid": "other-uid", "userSlug": "other", "fromGatewayId": "shared-a", "toGatewayId": sharedB, "durableRebuild": true},
		"output": rec{"sharedRebuildVersion": "1", "phase": "holding"},
	}))
	expectReject("active inbound operation on source gateway", &departing)
	check(db.Journal.DeleteOperation(ctx, inboundOpID))

	leaseOwner := "test-owner"
	const inboundTaskID = "mig-b2b-inbound-task__final"
	check(db.MigrationTasks.Claim(ctx, platformstate.MigrationTransferTask{
		ID: inboundTaskID, Kind: "rsync-import", MigrationID: "mig-b2b-inbound-task", Slug: "other", Mode: "final",
		SourceGatewayID: "shared-a", TargetGatewayID: sharedB, Status: "running", Attempt: 1, AttemptID: "att-in", LeaseOwner: &leaseOwner, CreatedAt: 220, UpdatedAt: 220, StartedAt: 220,
	}, "", true))
	expectReject("active inbound transfer task on source gateway", &departing)
	check(db.MigrationTasks.Finish(ctx, inboundTaskID, platformstate.MigrationTransferClaim{Attempt: 1, AttemptID: "att-in", LeaseOwner: leaseOwner}, 221, nil))

	// Quiescing peer draining to another target gateway is rejected.
	check(db.Journal.PatchOperation(ctx, carolDrainOpID, rec{"input": rec{"source": "continuous-placement-policy", "uid": carolUID, "userSlug": carolSlug, "fromGatewayId": sharedB, "toGatewayId": "shared-other", "durableRebuild": true, "sourcePodUid": podB.UID, "plannedSharedRestore": rec{"targetPodUid": "pod-c"}}}, nil))
	expectReject("quiescing peer to different target", &departing)
	check(db.Journal.PatchOperation(ctx, carolDrainOpID, rec{"input": rec{"source": "continuous-placement-policy", "uid": carolUID, "userSlug": carolSlug, "fromGatewayId": sharedB, "toGatewayId": sharedC, "durableRebuild": true, "sourcePodUid": podB.UID, "plannedSharedRestore": rec{"targetPodUid": "pod-c"}}}, nil))

	// Queued untouched peer drain targeting another Shared gateway is rejected.
	check(db.Journal.PatchOperation(ctx, daveDrainSpec.ID, rec{"input": rec{"source": "continuous-placement-policy", "uid": daveUID, "userSlug": daveSlug, "fromGatewayId": sharedB, "toGatewayId": "shared-other"}}, nil))
	expectReject("pending peer drain to different target", &departing)
	check(db.Journal.PatchOperation(ctx, daveDrainSpec.ID, rec{"input": rec{"source": "continuous-placement-policy", "uid": daveUID, "userSlug": daveSlug, "fromGatewayId": sharedB, "toGatewayId": sharedC}}, nil))

	// Onboarding user listed in migratingIn pins is rejected.
	gate.pins = slices.Clone(append(gate.pins, onbSlug))
	expectReject("onboarding user pin", &departing)
	gate.pins = []string{aliceSlug, carolSlug, daveSlug}

	// Sanity check recovery back to green, then clean up synthetic fixture rows.
	check(d.checkMoveEndpoint(ctx, sharedB, srcPod, &departing, &departing))
	d.surge = prevSurge
	check(db.Transaction(ctx, platformstate.TransactionOptions{Label: "fixture.cleanup-b2b-shared-drain"}, func(tx *platformstate.Store) error {
		if err := tx.Users.SetFence(ctx, carolUID, "migration", platformstate.Clear, rec{"operationId": carolDrainOpID, "state": "moving"}); err != nil {
			return err
		}
		for _, uid := range []string{carolUID, daveUID, onbUID} {
			if err := tx.Users.SetGatewayMirror(ctx, uid, nil, nil); err != nil {
				return err
			}
			if err := tx.Gateways.DeleteAssignment(ctx, sharedB, uid, nil); err != nil {
				return err
			}
		}
		for _, opID := range []string{carolArriveOpID, carolDrainOpID, daveArriveOp.ID, daveDrainSpec.ID, aliceDrainSpec.ID} {
			if err := tx.Journal.DeleteOperation(ctx, opID); err != nil {
				return err
			}
		}
		return tx.Gateways.DeleteRoot(ctx, sharedC, nil)
	}))
}

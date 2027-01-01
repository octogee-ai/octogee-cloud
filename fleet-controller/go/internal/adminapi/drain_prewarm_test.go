package adminapi

import (
	"maps"
	"reflect"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

// A newer wake waits for Shared to drain. The stalled update never started,
// either on a settled VM or as a retry of a rolled-back update.
func prepareStalledPrewarm(t *testing.T, f placementFixture, a platformstate.GatewayAssignment, move *PlacementMove, afterRollback bool) func() {
	t.Helper()
	ctx := t.Context()
	const id, prior, retry = "builder-mara", "failed-prewarm", "stalled-retry"
	home := placementRow{"id": "44", "source": "projects/project/zones/zone/disks/home-mara", "projectId": "project", "zone": "zone", "name": "home-mara", "diskType": "pd-balanced", "sizeGb": 20}
	f.check(f.db.Users.Patch(ctx, a.UID, placementRow{"home": placementRow{"homeDisk": home}}, nil))
	latest, updatedBy := 33, "return"
	if afterRollback {
		latest, updatedBy = 35, prior
	}
	f.isolated(id, a.UID, a.Slug, placementRow{
		"desiredStatus": "paused", "latestRelease": latest, "liveRelease": 33, "desiredRelease": 33, "updatedBy": updatedBy, "updatedAt": 3000,
		"allocation": placementRow{"kind": "disposable-builder", "schemaVersion": 1, "leaseId": "old-lease", "generation": 1, "claimedByUid": a.UID},
	})
	vm := placementRow{"instanceId": "456", "instanceName": "fixture", "status": "SUSPENDED", "zone": "zone"}
	f.check(f.db.FleetRegistry.Create(ctx, placementRow{
		"gatewayId": id, "runtime": "gce-vm", "release": 33, "lifecycle": "serving", "createdAt": 1,
		"heartbeat": placementRow{}, "helm": placementRow{}, "lastError": placementRow{},
		"vm": vm, "vmInstance": placementRow{"ownerUid": a.UID, "builderSlug": a.Slug, "replicas": 0},
	}))
	input := placementRow{
		"uid": a.UID, "gatewayId": id, "mode": "guest-release", "environmentRollout": true, "generation": 1,
		"sourceSha": strings.Repeat("c", 40), "payload": placementRow{"imageTag": "fixture"},
	}
	disks := placementRow{"bootDiskId": "111", "homeDiskId": "44"}
	out := placementRow{"retainedVersion": "1", "prewarmState": "parked", "release": 35, "previousRelease": 33,
		"sourceGatewayId": a.GatewayID, "sourceAssignmentEpoch": a.Epoch, "instanceId": "456", "previousInstanceId": "456", "guestDisks": disks}
	if afterRollback {
		f.operation(prior, placementRow{
			"kind": "prewarm-gateway", "input": input, "inputUid": a.UID, "gatewayId": id, "status": "failed",
			"createdAt": 1600, "startedAt": 1800, "completedAt": 3000, "rolledBack": true, "output": out,
		})
	}
	history := []any{placementRow{"attempt": 1, "steps": []any{}}, placementRow{"attempt": 2, "steps": []any{}}}
	f.operation(retry, placementRow{"kind": "prewarm-gateway", "input": input, "inputUid": a.UID, "gatewayId": id, "status": "pending", "createdAt": 3500,
		"attempts": 2, "attemptHistory": history, "stallPark": placementRow{"reason": "repeated-failure", "parkedAt": 5000}})
	owner, err := f.db.Users.Get(ctx, a.UID)
	f.check(err)
	deny := func(reason string) {
		t.Helper()
		before, err := f.db.Journal.GetOperation(ctx, retry)
		f.check(err)
		if _, err := move.Enqueue(ctx, f.db, f.now, false); err == nil {
			t.Fatalf("unexpected drain with %s", reason)
		}
		after, err := f.db.Journal.GetOperation(ctx, retry)
		f.check(err)
		if !reflect.DeepEqual(before, after) {
			t.Fatalf("refusal with %s mutated the retry", reason)
		}
	}
	deny("unpaired replacement")
	move.Pair = move.To
	f.check(f.db.ControllerState.PutSharedPoolScaler(ctx, platformstate.SharedPoolScalerState{
		SchemaVersion: 1, Replacements: []placementRow{{"sourceGatewayId": move.From, "targetGatewayId": move.To}},
	}, true, nil))
	for key, v := range (placementRow{
		"sourceGatewayId": "shared-other", "sourceAssignmentEpoch": a.Epoch + 1, "targetGatewayId": "other",
		"generation": 1, "pendingDemand": placementRow{"cause": "message"}, "status": "activating", "leaseId": "",
	}) {
		l := maps.Clone(owner.ActivationLease)
		l[key] = v
		f.check(f.db.Users.SetActivationLease(ctx, a.UID, l, platformstate.ActivationLeaseFence{}))
		deny(key)
	}
	for _, key := range []string{"sourceGatewayId", "sourceAssignmentEpoch"} {
		l := maps.Clone(owner.ActivationLease)
		delete(l, key)
		f.check(f.db.Users.SetActivationLease(ctx, a.UID, l, platformstate.ActivationLeaseFence{}))
		deny("missing " + key)
	}
	f.check(f.db.Users.SetActivationLease(ctx, a.UID, owner.ActivationLease, platformstate.ActivationLeaseFence{}))
	if afterRollback {
		f.check(f.db.Journal.PatchOperation(ctx, prior, placementRow{"rolledBack": false}, nil))
		deny("unconfirmed rollback")
		f.check(f.db.Journal.PatchOperation(ctx, prior, placementRow{"rolledBack": true}, nil))
		for key, v := range (placementRow{
			"release": 34, "previousRelease": 32, "instanceId": "other", "previousInstanceId": "other",
			"sourceAssignmentEpoch": a.Epoch + 1, "sourceGatewayId": "unrelated", "prewarmState": "booting",
			"guestDisks": placementRow{"bootDiskId": "111", "homeDiskId": "99"},
		}) {
			receipt := maps.Clone(out)
			receipt[key] = v
			f.check(f.db.Journal.PatchOperation(ctx, prior, placementRow{"output": receipt}, nil))
			deny("rollback " + key)
		}
		f.check(f.db.Journal.PatchOperation(ctx, prior, placementRow{"output": out}, nil))
	} else {
		candidate := placementRow{"uid": a.UID, "phase": "promoted", "sourceGatewayId": "previous-builder", "sourceAssignmentEpoch": a.Epoch - 1, "instanceId": "456", "home": home,
			"targetRelease": placementRow{"release": 33, "openclawSourceSha": strings.Repeat("a", 40), "payloadHash": strings.Repeat("b", 64)}}
		setHome := func(h placementRow) { f.check(f.db.FleetRegistry.Patch(ctx, id, placementRow{"vmHome": h}, nil)) }
		setHome(placementRow{"parkRequestedAt": 1000})
		deny("pending park")
		wrong := maps.Clone(candidate)
		wrong["instanceId"] = "999"
		setHome(placementRow{"durableRebuildCandidate": wrong})
		deny("another promoted VM")
		setHome(placementRow{"durableRebuildCandidate": candidate})
	}
	newInput := maps.Clone(input)
	if afterRollback {
		newInput["sourceSha"] = strings.Repeat("d", 40)
	} else {
		delete(newInput, "sourceSha")
	}
	for key, v := range (placementRow{
		"input": newInput, "firstStartedAt": 3700, "lastResumedAt": 4600, "cutoverCommittedAt": 4700,
		"cancellationRequestedAt": 4600, "lastProgressAt": 3900, "progress": []any{"started"},
		"attemptHistory": []any{placementRow{"steps": []any{"wake"}}, history[1]},
	}) {
		f.check(f.db.Journal.PatchOperation(ctx, retry, placementRow{key: v}, nil))
		deny(key)
		var restore any = platformstate.Clear
		if key == "input" {
			restore = input
		}
		if key == "attemptHistory" {
			restore = history
		}
		f.check(f.db.Journal.PatchOperation(ctx, retry, placementRow{key: restore}, nil))
	}
	active := maps.Clone(vm)
	active["status"] = "RUNNING"
	f.check(f.db.FleetRegistry.Patch(ctx, id, placementRow{"vm": active}, nil))
	deny("running guest")
	f.check(f.db.FleetRegistry.Patch(ctx, id, placementRow{"vm": vm}, nil))
	f.assignment(id, "u1", "alice", "serving", 1)
	deny("occupied guest")
	f.check(f.db.Gateways.DeleteAssignment(ctx, id, "u1", nil))
	f.operation("concurrent-roll", placementRow{"kind": "rollout", "status": "pending", "gatewayId": id, "createdAt": 4100})
	deny("concurrent rollout")
	f.check(f.db.Journal.PatchOperation(ctx, "concurrent-roll", placementRow{"status": "failed", "completedAt": 4500}, nil))
	old, err := f.db.Journal.GetOperation(ctx, retry)
	f.check(err)
	root, err := f.db.Gateways.GetRoot(ctx, id)
	f.check(err)
	rt, err := f.db.FleetRegistry.Get(ctx, id)
	f.check(err)
	if _, err := move.Enqueue(ctx, f.db, f.now, true); err != nil {
		t.Fatalf("guarded preview: %v", err)
	}
	preview, err := f.db.Journal.GetOperation(ctx, retry)
	f.check(err)
	pending, err := f.db.Journal.GetOperation(ctx, move.ID)
	f.check(err)
	if !reflect.DeepEqual(preview, old) || pending != nil {
		t.Fatal("preview mutated the queue")
	}
	return func() {
		t.Helper()
		after, err := f.db.Users.Get(ctx, a.UID)
		f.check(err)
		r, err := f.db.Gateways.GetRoot(ctx, id)
		f.check(err)
		runtime, err := f.db.FleetRegistry.Get(ctx, id)
		f.check(err)
		if !reflect.DeepEqual(after.ActivationLease, owner.ActivationLease) || !reflect.DeepEqual(owner.Home, after.Home) || !reflect.DeepEqual(root, r) || !reflect.DeepEqual(rt, runtime) {
			t.Fatal("drain changed demand or guest custody")
		}
		op, err := f.db.Journal.GetOperation(ctx, retry)
		f.check(err)
		if op.Status != "failed" || op.Output["prewarmState"] != "superseded" || !reflect.DeepEqual(op.AttemptHistory, old.AttemptHistory) {
			t.Fatal("stalled retry was not superseded with its history intact")
		}
		if v, err := move.Enqueue(ctx, f.db, f.now, false); err != nil || v["outcome"] != "already-enqueued" {
			t.Fatalf("repeat: %v %v", v, err)
		}
	}
}

func TestUntouchedBackgroundPrewarmClassification(t *testing.T) {
	gw := "vm-a"
	base := platformstate.OperationRecord{
		Kind:      "prewarm-gateway",
		Status:    "pending",
		GatewayID: &gw,
		Input:     map[string]any{"mode": "guest-release", "environmentRollout": true},
	}
	if !UntouchedBackgroundPrewarm(base, gw) {
		t.Fatal("expected untouched environment prewarm to match")
	}
	manual := base
	manual.Input = map[string]any{"mode": "guest-release"}
	if !UntouchedBackgroundPrewarm(manual, gw) {
		t.Fatal("expected untouched manual guest-release prewarm to match")
	}
	if UntouchedBackgroundPrewarm(base, "vm-other") {
		t.Fatal("matched different gateway")
	}
	for _, mutate := range []func(*platformstate.OperationRecord){
		func(o *platformstate.OperationRecord) { o.Kind = "rollout" },
		func(o *platformstate.OperationRecord) { o.Status = "running" },
		func(o *platformstate.OperationRecord) { o.StartedAt = new(int64) },
		func(o *platformstate.OperationRecord) { o.FirstStartedAt = new(int64) },
		func(o *platformstate.OperationRecord) { o.Steps = []any{"booting"} },
		func(o *platformstate.OperationRecord) { o.Output = map[string]any{"prewarmState": "booting"} },
		func(o *platformstate.OperationRecord) { o.Input["operatorMove"] = "move-1" },
		func(o *platformstate.OperationRecord) { o.Input["leaseId"] = "operator-1" },
		func(o *platformstate.OperationRecord) { o.Input["operatorReturn"] = "ret-1" },
		func(o *platformstate.OperationRecord) { o.Input["mode"] = "other" },
	} {
		op := base
		op.Input = map[string]any{"mode": "guest-release", "environmentRollout": true}
		mutate(&op)
		if UntouchedBackgroundPrewarm(op, gw) {
			t.Fatalf("misclassified non-untouched prewarm: %+v", op)
		}
	}
}

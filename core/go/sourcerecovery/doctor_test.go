package sourcerecovery

import (
	"errors"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"strings"
	"testing"
)

func TestDoctorRechecksCustodyAndAcknowledgesExactlyOnce(t *testing.T) {
	gw, slug, epoch := "shared-a", "alice", 7
	row := platformstate.GatewayAssignment{GatewayID: gw, UID: "u", Slug: slug, Epoch: epoch, State: "serving"}
	u := platformstate.PlatformUserRecord{UID: "u", Slug: &slug, Gateway: &platformstate.IsolatedGatewayMirror{GatewayID: gw}, OpenClaw: platformstate.UserOpenClawState{Status: "complete"}}
	stores := []platformstate.AgentStoreRecord{{Kind: "agent", AgentID: "octogee-alice-coach", GatewayID: &gw, AssignmentEpoch: &epoch, StoreID: "abcd1234-0000-0000-0000-000000000001", Schema: "alice"}}
	a := Authority{Root: Object{"gatewayId": gw}}
	if err := a.addOwner(gw, row, u, stores, nil); err != nil {
		t.Fatal(err)
	}
	for _, change := range []string{"missing project", "transfer", "stale epoch", "wrong agent"} {
		b := Authority{}
		usr, s := u, stores[0]
		var projects []platformstate.WorkspaceProject
		switch change {
		case "missing project":
			projects = []platformstate.WorkspaceProject{{ProjectSlug: "work", Agent: Object{}}}
		case "transfer":
			usr.Fences.Migration = Object{}
		case "stale epoch":
			old := 6
			s.AssignmentEpoch = &old
		case "wrong agent":
			s.AgentID = "octogee-bob-coach"
		}
		if err := b.addOwner(gw, row, usr, []platformstate.AgentStoreRecord{s}, projects); !errors.Is(err, ErrConflict) {
			t.Errorf("accepted %s", change)
		}
	}
	digest := "sha256:" + strings.Repeat("a", 64)
	images := Object{"gateway": "reg/gateway@" + digest, "gateway-edge": "reg/edge@" + digest}
	sha := strings.Repeat("b", 40)
	input := Object{"images": images, "sourceSha": sha, "root": a.Root, "assignments": a.Assignments, "postgresAgentStores": a.Stores, "schedulerStateRecovery": true}
	target := Object{"podName": "pod", "podUid": "uid", "sourceSha": sha, "images": images, "agents": a.Agents, "postgresAgentStores": a.Stores, "schedulerStateRecovery": true}
	fence := Object{"gatewayId": gw, "kind": "source-recovery", "attemptId": "op", "auditId": "op", "phase": "dispatched", "startedAt": 10, "doctor": Object{"requestId": "op"}, "target": target}
	b := Boot{Gateway: gw, Pod: "pod", UID: "uid", Release: "release", Request: "op", Now: 20}
	step := func(action, want string, write bool) {
		t.Helper()
		b.Action = action
		res, next, err := a.Doctor(fence, input, b)
		if want == "conflict" {
			if !errors.Is(err, ErrConflict) || next != nil {
				t.Fatalf("accepted %s", action)
			}
			return
		}
		if err != nil || want != "" && res["action"] != want || (next != nil) != write {
			t.Fatalf("%s %v %v write=%t", action, res, err, next != nil)
		}
		if write {
			if Same(fence, next) {
				t.Fatal("mutated original fence")
			}
			fence = next
		}
	}
	step("claim", "wait", false)
	proof := Object{"podUid": "uid", "gatewayImageId": "wrong", "verifiedAt": 15}
	fence["installedImage"] = proof
	step("claim", "conflict", false)
	proof["gatewayImageId"] = "reg/gateway@" + digest
	step("claim", "doctor", true)
	step("claim", "conflict", false)
	step("healthy", "conflict", false)
	b.UID = "different"
	step("doctor-current", "conflict", false)
	b.UID = "uid"
	step("doctor-current", "", false)
	started, completed := int64(9), int64(25)
	reason := "source repair is not ready; outcome remains fenced"
	prior := &platformstate.OperationRecord{ID: "op", Status: "failed", Kind: "restart-gateway", StartedAt: &started, CompletedAt: &completed, Error: &reason, Input: Object{"gatewayId": gw, "sourceRecovery": input}}
	assertPrior := func(want bool) {
		t.Helper()
		_, err := a.Predecessor(prior, fence, func(any) string { return "checksum" })
		if (err == nil) != want {
			t.Fatalf("predecessor acceptance want %v, got %v", want, err)
		}
	}
	assertPrior(true)
	completed = 19
	assertPrior(false)
	completed = 25
	proof["gatewayImageId"] = "reg/gateway@sha256:" + strings.Repeat("c", 64)
	assertPrior(false)
	proof["gatewayImageId"] = "reg/gateway@" + digest
	b.Verified = []any{"octogee-bob-coach"}
	step("doctor-complete", "conflict", false)
	b.Verified = []any{"octogee-alice-coach"}
	step("doctor-complete", "", true)
	step("doctor-complete", "", false)
	step("claim", "start", false)
	step("healthy", "", false)
	assertPrior(true)
	prior.CancellationRequestedAt = &completed
	assertPrior(false)
	b.Release = "different"
	step("healthy", "conflict", false)
}

func TestOnlyPristineOrCapabilityBlockedPairedDrainCanWait(t *testing.T) {
	row := platformstate.GatewayAssignment{UID: "u", Slug: "alice", GatewayID: "shared-a", Epoch: 8}
	target := "shared-b"
	origin, actor := "automatic", "glm-controller-placement-policy"
	op := platformstate.OperationRecord{ID: placementID(row, target), Origin: &origin, CreatedBy: &actor, Kind: "migrate-user", Status: "pending", Input: Object{"source": "continuous-placement-policy", "fromGatewayId": row.GatewayID, "toGatewayId": target, "uid": row.UID, "userSlug": row.Slug}}
	if !recoverable(op, row, target) {
		t.Fatal("pristine drain")
	}
	at, attempts, problem := int64(10), 1, "attempt 1 failed (transient): "+capabilityFailure
	op.Attempts, op.Error, op.FirstStartedAt, op.LastProgressAt = &attempts, &problem, &at, &at
	op.AttemptHistory = []any{Object{"attempt": 1, "startedAt": 10, "completedAt": 12, "steps": []any{}, "classification": "transient", "error": capabilityFailure}}
	if !recoverable(op, row, target) {
		t.Fatal("blocked drain")
	}
	if recoverable(op, row, "shared-c") {
		t.Fatal("changed pair")
	}
	op.SchedulerHandoff = Object{}
	if recoverable(op, row, target) {
		t.Fatal("held migration")
	}
	op.SchedulerHandoff = nil
	object(op.AttemptHistory[0])["error"] = "interrupted"
	if recoverable(op, row, target) {
		t.Fatal("different failure")
	}
}

func TestPairedDrainGoPreflightHistory(t *testing.T) {
	row := platformstate.GatewayAssignment{UID: "u", Slug: "alice", GatewayID: "shared-a", Epoch: 8}
	target, origin, actor := "shared-b", "automatic", "glm-controller-placement-policy"
	fixture := func() platformstate.OperationRecord {
		attempts, next := 2, int64(150030)
		return platformstate.OperationRecord{
			ID: placementID(row, target), Kind: "migrate-user", Status: "pending", Origin: &origin, CreatedBy: &actor,
			CreatedAt: 1, InputUID: &row.UID, GatewayID: &target, Attempts: &attempts, NextAttemptAt: &next,
			Input: Object{"source": "continuous-placement-policy", "fromGatewayId": row.GatewayID, "toGatewayId": target, "uid": row.UID, "userSlug": row.Slug},
			AttemptHistory: []any{
				Object{"attempt": 1, "startedAt": 10, "completedAt": 20, "steps": []any{}, "classification": "transient", "error": rejectedConfigPreflight},
				Object{"attempt": 2, "startedAt": 30021, "completedAt": 30030, "steps": []any{}, "classification": "transient", "error": rejectedConfigPreflight},
			},
		}
	}
	if !recoverable(fixture(), row, target) {
		t.Fatal("complete Go history refused")
	}
	for field, change := range map[string]func(*platformstate.OperationRecord){
		"owner":     func(o *platformstate.OperationRecord) { o.InputUID = nil },
		"target":    func(o *platformstate.OperationRecord) { o.GatewayID = &row.GatewayID },
		"mixed":     func(o *platformstate.OperationRecord) { object(o.AttemptHistory[0])["error"] = "interrupted" },
		"truncated": func(o *platformstate.OperationRecord) { o.AttemptHistory = o.AttemptHistory[1:] },
		"early":     func(o *platformstate.OperationRecord) { object(o.AttemptHistory[1])["startedAt"] = 30019 },
		"deadline":  func(o *platformstate.OperationRecord) { o.NextAttemptAt = nil },
		"step":      func(o *platformstate.OperationRecord) { object(o.AttemptHistory[0])["steps"] = []any{"claimed"} },
		"unknown":   func(o *platformstate.OperationRecord) { object(o.AttemptHistory[0])["receipt"] = true },
		"parked":    func(o *platformstate.OperationRecord) { o.StallPark = Object{} },
		"started":   func(o *platformstate.OperationRecord) { o.FirstStartedAt = &o.CreatedAt },
		"handoff":   func(o *platformstate.OperationRecord) { o.SchedulerHandoff = Object{} },
		"transfer":  func(o *platformstate.OperationRecord) { o.SourceTransferExecution = Object{} },
		"cutover":   func(o *platformstate.OperationRecord) { o.CutoverCommittedAt = &o.CreatedAt },
	} {
		o := fixture()
		change(&o)
		if recoverable(o, row, target) {
			t.Errorf("accepted changed %s", field)
		}
	}
}

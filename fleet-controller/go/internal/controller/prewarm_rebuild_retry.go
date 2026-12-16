package controller

import (
	"context"
	"reflect"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/vmhealth"
)

// A timed-out prewarm may have parked the original VM after its last report
// marked recovery unavailable. Only a committed Shared rebuild from that
// exact lease's serving epoch can carry this proof across the relocation.
func prewarmRebuildRetry(ctx context.Context, tx *platformstate.Store, op platformstate.OperationRecord, s parkedGuest, now int64) (map[string]any, error) {
	r, rt, u, a := s.root, s.runtime, s.owner, s.assignment
	id, vm := r.GatewayID, rt.VM
	home := rt.VMHome
	last := nestedMap(home, "lastCheckpoint")
	if op.Input["environmentRollout"] != true || op.Input["operatorMove"] != nil || u.OpenClaw.ManagedBy == "operator" ||
		strings.HasPrefix(r.Allocation.LeaseID, "operator-") || u.ActivationLease["status"] != "parked" || u.ActivationLease["pendingDemand"] != nil ||
		checkVMStorage(r, &u) != nil || vm["status"] != "SUSPENDED" || vm["stopReason"] != nil || number(rt.VMInstance["replicas"]) != 0 ||
		home["returnOperationId"] != nil || home["checkpointRequestedAt"] != nil || home["parkRequestedAt"] != nil || home["checkpointAcknowledgedAt"] != nil ||
		home["durableRebuildCandidate"] != nil || home["durableRebuildRetiredHome"] != nil || last["instanceId"] != vm["instanceId"] ||
		number(last["completedAt"]) <= 0 || number(last["completedAt"]) > number(vm["startedAt"]) || !vmhealth.RollbackSample(&rt) ||
		a.SharedSurgeForwardRecovery != nil || a.State != "serving" || a.Epoch < 1 || value(a.UpdatedByOperationID) == "" {
		return nil, nil
	}
	priorID := r.UpdatedBy
	if op.Status == "running" {
		priorID = textField(nestedMap(op.Output, "rebuildRetry"), "rollbackId")
	}
	if priorID == "" || priorID == op.ID {
		return nil, nil
	}
	prior, err := tx.Journal.GetOperation(ctx, priorID)
	if err != nil || prior == nil {
		return nil, err
	}
	p, o := prior.Input, prior.Output
	disks := nestedMap(o, "guestDisks")
	observed := number(rt.VMBootRecovery["observedAt"])
	if prior.Kind != "prewarm-gateway" || prior.Status != "failed" || prior.RolledBack == nil || !*prior.RolledBack ||
		prior.CancellationRequestedAt != nil || prior.SupersededBy != nil || value(prior.GatewayID) != id || value(prior.InputUID) != u.UID ||
		p["uid"] != u.UID || p["gatewayId"] != id || p["mode"] != "guest-release" || p["environmentRollout"] != true || p["operatorMove"] != nil ||
		p["sourceSha"] != op.Input["sourceSha"] || p["generation"] != op.Input["generation"] || !reflect.DeepEqual(p["payload"], op.Input["payload"]) ||
		prior.StartedAt == nil || prior.CompletedAt == nil || *prior.StartedAt > number(vm["startedAt"]) || observed > *prior.CompletedAt ||
		*prior.CompletedAt > now || o["rollbackReason"] != errGuestReportOverdue.Error() || o["prewarmState"] != "parked" || o["retainedVersion"] != "1" ||
		o["instanceId"] != vm["instanceId"] || o["previousInstanceId"] != vm["instanceId"] || number(o["previousRelease"]) != int64(rt.Release) ||
		number(o["release"]) <= int64(rt.Release) || disks["homeDiskId"] != u.Home.HomeDisk["id"] || !guestID.MatchString(textField(disks, "bootDiskId")) ||
		!guestID.MatchString(textField(disks, "bootImageId")) || number(o["sourceAssignmentEpoch"])+1 != int64(a.Epoch) {
		return nil, nil
	}
	if op.Status == "pending" {
		if r.LatestRelease != int(number(o["release"])) || o["rollbackBundleHash"] != helm.CanonicalFingerprint(s.bundle) {
			return nil, nil
		}
		live, err := tx.Gateways.GetRelease(ctx, id, rt.Release)
		if err != nil || live == nil || live.PayloadHash != helm.CanonicalFingerprint(live.Payload) || !adminapi.GuestInstalled(r, &rt, live.Payload, now) {
			return nil, err
		}
	}
	move, err := tx.Journal.GetOperation(ctx, *a.UpdatedByOperationID)
	if err != nil || move == nil {
		return nil, err
	}
	i, ack := move.Input, move.RestoreAttempt
	old := textField(o, "sourceGatewayId")
	oldAssignment := a
	oldAssignment.GatewayID, oldAssignment.Epoch = old, a.Epoch-1
	if old == "" || old == a.GatewayID || move.ID != adminapi.SharedDrainMove(oldAssignment, a.GatewayID, 0).ID ||
		move.Kind != "migrate-user" || move.Status != "succeeded" || value(move.Origin) != "automatic" || value(move.InputUID) != u.UID ||
		move.CancellationRequestedAt != nil || move.SupersededBy != nil || move.StartedAt == nil || move.CutoverCommittedAt == nil || move.CompletedAt == nil ||
		*move.StartedAt < *prior.CompletedAt || *move.CutoverCommittedAt < *move.StartedAt || *move.CompletedAt < *move.CutoverCommittedAt ||
		*move.CompletedAt > op.CreatedAt || move.SchedulerHandoffReleased == nil || !*move.SchedulerHandoffReleased ||
		i["source"] != "continuous-placement-policy" || i["durableRebuild"] != true || i["uid"] != u.UID || i["userSlug"] != a.Slug ||
		i["fromGatewayId"] != old || i["toGatewayId"] != a.GatewayID || number(i["expectedSourceEpoch"]) != int64(oldAssignment.Epoch) ||
		move.Output["sharedRebuildVersion"] != "1" || move.Output["phase"] != "complete" || ack["phase"] != "acknowledged" ||
		ack["operationId"] != move.ID || ack["uid"] != u.UID || ack["slug"] != a.Slug || ack["freshRuntimeStores"] != true ||
		ack["fromGatewayId"] != old || ack["gatewayId"] != a.GatewayID || number(ack["assignmentEpoch"]) != int64(a.Epoch) ||
		number(ack["claimStartedAt"]) != *move.StartedAt {
		return nil, nil
	}
	proof := map[string]any{"rollbackId": prior.ID, "rebuildId": move.ID, "disks": disks, "boot": helm.CanonicalFingerprint(rt.VMBootRecovery), "images": helm.CanonicalFingerprint(rt.VMImages)}
	if op.Status == "running" && !reflect.DeepEqual(op.Output["rebuildRetry"], proof) {
		return nil, nil
	}
	return proof, nil
}

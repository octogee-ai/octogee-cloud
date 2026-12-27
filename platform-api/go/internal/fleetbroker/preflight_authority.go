package fleetbroker

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func sameRecoveryValue(a, b any) bool {
	left, err := json.Marshal(a)
	right, err2 := json.Marshal(b)
	return err == nil && err2 == nil && string(left) == string(right)
}

func currentRecoveryPod(root *platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, now int64, source bool) recoveryObject {
	if root == nil || rt == nil || root.GatewayClass != "shared" || root.LiveRelease == nil || root.RetirementClaim != nil || root.RuntimeRestartFence != nil || str(rt.Runtime) != "cluster" || rt.Release != *root.LiveRelease || !source && rt.Release != root.DesiredRelease {
		return nil
	}
	if root.DesiredStatus != "running" && !(source && root.DesiredStatus == "draining") {
		return nil
	}
	obs := rt.Kubernetes
	pods, _ := obs["pods"].([]any)
	at, ok := integer(obs["observedAt"])
	if !ok || at > now || now-at > 180000 || obs["status"] != "ready" || !sameInt(obs["totalPods"], 1) || !sameInt(obs["readyPods"], 1) || len(pods) != 1 {
		return nil
	}
	pod := asObject(pods[0])
	if stringField(pod, "uid") == "" || stringField(pod, "name") == "" {
		return nil
	}
	if writer := root.EphemeralWriter; writer != nil && (writer["exclusion"] != nil || writer["podUid"] != pod["uid"] || writer["podName"] != pod["name"]) {
		return nil
	}
	return pod
}
func ownerUnfenced(f platformstate.UserFences) bool {
	return f.RestoreFence == nil && f.ComputerRecovery == nil && f.Migration == nil && f.PendingNativeSchedulerRetirement == nil && !f.RuntimeResetPending()
}

func (s preflightScope) authorized(ctx context.Context, tx recoveryStore) (bool, error) {
	b := s.bound
	u, err := tx.GetUser(ctx, s.uid)
	if err != nil || u == nil || str(u.Slug) != s.slug || u.Gateway == nil || u.Gateway.GatewayID != s.source {
		return false, err
	}
	assignment, err := tx.GetAssignment(ctx, s.source, s.uid)
	if err != nil || assignment == nil || assignment.Slug != s.slug {
		return false, err
	}
	from, err := tx.GetFleetRegistry(ctx, s.source)
	if err != nil || from == nil {
		return false, err
	}
	root, err := tx.GetGatewayRoot(ctx, b.GatewayID)
	if err != nil || root == nil || root.LiveRelease == nil || root.DesiredRelease != *root.LiveRelease || !sameInt(s.pin["release"], int64(root.DesiredRelease)) || root.RuntimeRestartFence != nil || root.RetirementClaim != nil {
		return false, err
	}
	rt, err := tx.GetFleetRegistry(ctx, b.GatewayID)
	if err != nil || rt == nil || rt.Release != root.DesiredRelease {
		return false, err
	}
	if ok, err := pinMatches(ctx, tx, b.GatewayID, s.pin, s.kind == "plannedSharedConfigPreflight"); !ok || err != nil {
		return false, err
	}
	if s.kind == "isolatedConfigPreflight" {
		if assignment.State != "serving" || int64(assignment.Epoch) != s.epoch || !ownerUnfenced(u.Fences) {
			return false, nil
		}
		config := asObject(from.Heartbeat["configStatus"])
		if str(from.Runtime) != "cluster" && !(str(from.Runtime) == "gce-vm" && config["state"] == "clean" && config["acceptedCommit"] == s.commit) {
			return false, nil
		}
		if root.GatewayClass != "isolated" || str(root.OwnerUID) != s.uid || str(root.BuilderSlug) != s.slug || root.Allocation == nil || root.Allocation.ClaimedByUID != s.uid {
			return false, nil
		}
		list, err := tx.ListAssignments(ctx, b.GatewayID)
		if err != nil || len(list) != 0 {
			return false, err
		}
		candidate := asObject(rt.VMHome["durableRebuildCandidate"])
		process := asObject(rt.Heartbeat["openclawProcess"])
		migration, known := process["migrationId"]
		mounted, present := rt.Heartbeat["mountedCustomers"].([]any)
		return str(rt.Runtime) == "gce-vm" && rt.VM["instanceId"] == b.PodUID && process["state"] == "held" && known && migration == nil && present && len(mounted) == 0 && candidate["phase"] == "preparing" && candidate["uid"] == s.uid && candidate["instanceId"] == b.PodUID && candidate["sourceGatewayId"] == s.source && sameInt(candidate["sourceAssignmentEpoch"], s.epoch) && sameRecoveryValue(candidate["targetRelease"], s.pin), nil
	}
	pod := currentRecoveryPod(root, rt, s.now, false)
	if pod["uid"] != b.PodUID || pod["name"] != b.PodName || rt.OpenClawHealthyBuild != s.pin["openclawSourceSha"] {
		return false, nil
	}
	if target, err := tx.GetAssignment(ctx, b.GatewayID, s.uid); err != nil || target != nil {
		return false, err
	}
	source, err := tx.GetGatewayRoot(ctx, s.source)
	if err != nil || source == nil {
		return false, err
	}
	op, err := tx.GetOperation(ctx, s.migration[4:])
	if err != nil || op == nil || op.ID != s.migration[4:] || op.Kind != "migrate-user" || op.Status != "running" || op.StartedAt == nil || *op.StartedAt != s.started || op.CutoverCommittedAt != nil || op.CancellationRequestedAt != nil {
		return false, err
	}
	input := op.Input
	if input["uid"] != s.uid || input["userSlug"] != s.slug || input["fromGatewayId"] != s.source || input["toGatewayId"] != b.GatewayID {
		return false, nil
	}
	if s.kind == "disklessConfigPreflight" {
		if str(op.Origin) != "automatic" {
			return false, nil
		}
	} else if !sharedRebuildAuthority(op, "saved") || input["durableRebuild"] != true {
		return false, nil
	}
	transfer, err := tx.recoverySchedule(ctx, s.uid, s.migration)
	if err != nil {
		return false, err
	}
	if s.kind == "disklessConfigPreflight" {
		return s.diskless(ctx, tx, u, assignment, source, from, rt, op, transfer)
	}
	if !sameRecoveryValue(input["plannedSharedRestore"], recoveryObject{"targetPodUid": b.PodUID, "targetPodName": b.PodName}) || !sameRecoveryValue(input["targetRelease"], s.pin) {
		return false, nil
	}
	saved := op.SourceRuntimeRecovery
	epoch := int64(assignment.Epoch)
	savedAt, ok := integer(saved["savedAt"])
	if !ok || savedAt < op.CreatedAt || savedAt > s.now || saved["kind"] != "durable-rebuild" || saved["expectedSystemConfigCommit"] != s.commit || saved["sharedSourceRollback"] != nil || !sameInt(saved["sourceEpoch"], epoch) || !sameInt(input["expectedSourceEpoch"], epoch) {
		return false, nil
	}
	srcPin := asObject(input["sourceRelease"])
	if srcPin["payloadHash"] == s.pin["payloadHash"] {
		return false, nil
	}
	if saved["sharedSourceExclusionStarted"] != nil || saved["sharedSourceExclusionConfirmed"] != nil {
		if !retargetedRecovery(op) {
			return false, nil
		}
	} else {
		srcPod := currentRecoveryPod(source, from, s.now, true)
		if srcPod == nil || srcPod["uid"] != input["sourcePodUid"] || srcPod["name"] != input["sourcePodName"] || !sameInt(srcPin["release"], int64(from.Release)) || from.OpenClawHealthyBuild != srcPin["openclawSourceSha"] {
			return false, nil
		}
	}
	if ok, err := pinMatches(ctx, tx, s.source, srcPin, true); !ok || err != nil {
		return false, err
	}
	if u.Fences.Migration["operationId"] != op.ID || assignment.State != "quiescing" || str(assignment.UpdatedByOperationID) != op.ID {
		return false, nil
	}
	if fenced, err := checkpointFenced(ctx, tx, u, false); err != nil || fenced {
		return false, err
	}
	cp := u.WorkspaceCheckpoint
	observed, ok := integer(cp["observedAt"])
	flush, started := integer(saved["flushStartedAt"])
	if !ok || !started || observed < flush || observed > s.now || cp["gatewayId"] != s.source || !sameInt(cp["assignmentEpoch"], epoch) || cp["commits"] == nil || !sameRecoveryValue(saved["workspaceCommits"], cp["commits"]) {
		return false, nil
	}
	return transfer["migrationId"] == s.migration && transfer["slug"] == s.slug && transfer["sourceGatewayId"] == s.source && transfer["targetGatewayId"] == b.GatewayID && transfer["nativeExport"] != nil && sameInt(transfer["snapshotAt"], savedAt), nil
}

// Operator moves have no placement-policy source. Require the journal identity
// written by the admin API and the matching controller step in addition to
// the same checkpoint, custody and pod checks as an automatic rebuild.
func sharedRebuildAuthority(op *platformstate.OperationRecord, phase string) bool {
	in := op.Input
	if str(op.Origin) == "automatic" {
		return in["source"] == "continuous-placement-policy"
	}
	return str(op.Origin) == "operator" && strings.TrimSpace(str(op.CreatedBy)) != "" &&
		op.CompletedAt == nil && op.Output["sharedRebuildVersion"] == "1" && op.Output["phase"] == phase &&
		str(op.InputUID) == in["uid"] && str(op.GatewayID) == in["toGatewayId"] &&
		in["source"] == nil && in["builderLease"] == nil && in["returnLease"] == nil &&
		in["durableRecovery"] == nil && in["sharedRebuildRetryOf"] == nil && in["sharedRebuildRetryAuditId"] == nil
}

func retargetedRecovery(op *platformstate.OperationRecord) bool {
	input, saved := op.Input, op.SourceRuntimeRecovery
	a := asObject(saved["sharedSourceExclusionStarted"])
	ids, _ := a["excludedAgentIds"].([]any)
	old := asObject(input["retargetedFrom"])
	when, ok := integer(old["at"])
	return op.RestoreAttempt == nil && op.CutoverCommittedAt == nil && saved["kind"] == "durable-rebuild" && saved["sharedSourceRollback"] == nil && len(ids) > 0 && stringField(input, "sourcePodUid") != "" && stringField(input, "sourcePodName") != "" && a["podUid"] == input["sourcePodUid"] && sameRecoveryValue(a, saved["sharedSourceExclusionConfirmed"]) && ok && when > 0 && stringField(old, "auditId") != "" && stringField(old, "toGatewayId") != "" && old["toGatewayId"] != input["toGatewayId"] && old["toGatewayId"] != input["fromGatewayId"]
}

func (s preflightScope) diskless(ctx context.Context, tx recoveryStore, u *platformstate.PlatformUserRecord, a *platformstate.GatewayAssignment, source *platformstate.GatewayRoot, from, rt *platformstate.FleetRegistryRecord, op *platformstate.OperationRecord, transfer recoveryObject) (bool, error) {
	if op.Input["durableRecovery"] != true || transfer != nil || !ownerUnfenced(u.Fences) || u.OpenClaw.Status != "complete" || u.OpenClaw.ManagedBy == "operator" || u.AccountLifecycle != nil && u.AccountLifecycle.Status != "active" || a.State != "serving" {
		return false, nil
	}
	lease, alloc := u.ActivationLease, source.Allocation
	if source.GatewayClass != "isolated" || str(source.OwnerUID) != s.uid || str(source.BuilderSlug) != s.slug || source.DesiredStatus != "running" || source.RetirementClaim != nil || source.RuntimeRestartFence != nil || alloc == nil || alloc.ClaimedByUID != s.uid || alloc.EphemeralHomeGiB == nil || source.EphemeralWriter["exclusion"] == nil {
		return false, nil
	}
	if lease["targetGatewayId"] != s.source || lease["leaseId"] != alloc.LeaseID || !sameInt(lease["generation"], int64(alloc.Generation)) || alloc.Generation < 1 || op.ID != fmt.Sprintf("builder-return-%s-g%d", s.source, alloc.Generation) {
		return false, nil
	}
	switch lease["status"] {
	case "active", "returning", "activating":
	default:
		return false, nil
	}
	if source.LiveRelease != nil {
		rel, err := tx.recoveryRelease(ctx, s.source, *source.LiveRelease)
		if err != nil || rel != nil && artifactDigest(rel.Payload) == s.pin["payloadHash"] {
			return false, err
		}
	}
	beat, ok := integer(rt.Heartbeat["lastHeartbeatAt"])
	if !ok || beat > s.now || s.now-beat > 180000 || rt.Lifecycle != "serving" || rt.Heartbeat["status"] != "ready" {
		return false, nil
	}
	accepted := asObject(asObject(from.Heartbeat["configStatus"])["acceptedCheckpoint"])
	at, ok := integer(accepted["observedAt"])
	return ok && at <= s.now && accepted["uid"] == s.uid && sameInt(accepted["assignmentEpoch"], int64(a.Epoch)) && stringField(source.EphemeralWriter, "podUid") != "" && accepted["podUid"] == source.EphemeralWriter["podUid"] && accepted["commit"] == s.commit, nil
}

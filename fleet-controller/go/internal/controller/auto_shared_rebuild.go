package controller

import (
	"context"
	"maps"
	"reflect"
	"slices"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
)

func (r *rebuildRun) automaticGuest(ctx context.Context, tx *platformstate.Store, source bool) error {
	i := r.op.Input
	plan := nestedMap(i, "plannedSharedRestore")
	id, pod, name, pin := r.to, textField(plan, "targetPodUid"), textField(plan, "targetPodName"), nestedMap(i, "targetRelease")
	if source {
		id, pod, name, pin = r.from, r.sourcePodUID, textField(i, "sourcePodName"), nestedMap(i, "sourceRelease")
	}
	root, err := tx.Gateways.GetRoot(ctx, id)
	if err != nil {
		return err
	}
	if root == nil || root.GatewayClass != "shared" || root.OwnerUID != nil || root.BuilderSlug != nil || root.Allocation != nil || root.RetirementClaim != nil || root.RuntimeRestartFence != nil || root.DesiredStatus != "running" && !(source && root.DesiredStatus == "draining") || root.LiveRelease == nil || int64(*root.LiveRelease) != number(pin["release"]) || !source && root.DesiredRelease != *root.LiveRelease {
		return errRebuildOwner
	}
	rt, err := tx.FleetRegistry.Get(ctx, id)
	if err != nil {
		return err
	}
	if rt == nil || value(rt.Runtime) != "cluster" || rt.Release != *root.LiveRelease || rt.OpenClawHealthyBuild != pin["openclawSourceSha"] || name == "" || pod == "" {
		return errRebuildOwner
	}
	if writer := root.EphemeralWriter; writer != nil && (writer["exclusion"] != nil || writer["podUid"] != pod || writer["podName"] != name) {
		return errRebuildOwner
	}
	k := rt.Kubernetes
	pods, _ := k["pods"].([]any)
	now, seen := r.d.now().UnixMilli(), number(k["observedAt"])
	if len(pods) != 1 || k["status"] != "ready" || number(k["totalPods"]) != 1 || number(k["readyPods"]) != 1 || seen > now || now-seen > 180000 {
		return errRebuildOwner
	}
	current, _ := pods[0].(map[string]any)
	if current["uid"] != pod || current["name"] != name {
		return errRebuildOwner
	}
	release, err := tx.Gateways.GetRelease(ctx, id, rt.Release)
	if err != nil {
		return err
	}
	if release == nil || release.PayloadHash != pin["payloadHash"] || release.PayloadHash != helm.CanonicalFingerprint(release.Payload) || release.Payload["openclawSourceSha"] != pin["openclawSourceSha"] {
		return errRebuildOwner
	}
	if source {
		r.src, r.sr = root, rt
	} else {
		r.dst, r.dr, r.payload = root, rt, release.Payload
	}
	return nil
}
func (r *rebuildRun) loadAutomatic(ctx context.Context, tx *platformstate.Store, op *platformstate.OperationRecord) error {
	if op == nil || op.Kind != "migrate-user" || op.Status != "running" || op.StartedAt == nil || *op.StartedAt != r.claim || r.claim <= 0 || op.CancellationRequestedAt != nil || value(op.Origin) != "automatic" || op.Output["sharedRebuildVersion"] != "1" || op.Output["phase"] != r.phase || r.epoch < 0 || r.epoch >= 9007199254740991 || r.to == r.from {
		return errRebuildOwner
	}
	i := op.Input
	plan := nestedMap(i, "plannedSharedRestore")
	if i["source"] != "continuous-placement-policy" || i["durableRebuild"] != true || i["uid"] != r.uid || i["userSlug"] != r.slug || i["fromGatewayId"] != r.from || i["toGatewayId"] != r.to || number(i["expectedSourceEpoch"]) != int64(r.epoch) || i["sourcePodUid"] != r.sourcePodUID || r.sourcePodUID == "" || plan["targetPodUid"] == r.sourcePodUID || i["sourceInstanceId"] != nil || i["targetInstanceId"] != nil {
		return errRebuildOwner
	}
	committed := op.CutoverCommittedAt != nil
	saved := op.SourceRuntimeRecovery
	dispatch := op.RestoreAttempt
	if r.compensating {
		if dispatch != nil || committed || saved["sharedSourceExclusionStarted"] != nil || saved["sharedSourceExclusionConfirmed"] != nil || (saved["sharedSourceRollback"] == "started") != slices.Contains([]string{"resume-source-scheduler", "resume-source-ingress"}, r.phase) {
			return errRebuildOwner
		}
	} else if (saved == nil) != (r.phase == "quiescing") || (dispatch == nil) != slices.Contains([]string{"quiescing", "saved", "prepared", "excluding", "excluded"}, r.phase) || committed != slices.Contains([]string{"acknowledged", "activated", "serving"}, r.phase) {
		return errRebuildOwner
	}
	r.op = op
	if !r.compensating {
		if err := r.automaticGuest(ctx, tx, false); err != nil {
			return err
		}
	}
	if saved["sharedSourceExclusionConfirmed"] == nil {
		if err := r.automaticGuest(ctx, tx, true); err != nil {
			return err
		}
	}
	u, err := tx.Users.Get(ctx, r.uid)
	if err != nil {
		return err
	}
	if u == nil || value(u.Slug) != r.slug || u.Gateway == nil || u.OpenClaw.Status != "complete" || u.OpenClaw.ManagedBy == "operator" || !adminapi.AccountAllowsInteractiveAccess(u) || u.Fences.ComputerRecovery != nil || u.Fences.SourceTransferFence != nil || u.Fences.RuntimeReset != nil {
		return errRebuildOwner
	}
	r.u = u
	if !committed {
		confirmed, err := adminapi.ConfirmedSchedulerRetirement(ctx, tx, *u)
		if err != nil {
			return err
		}
		if !confirmed {
			return errRebuildOwner
		}
	}
	rows, err := tx.Gateways.ListAssignmentsForUID(ctx, r.uid)
	if err != nil {
		return err
	}
	r.prior, r.next = nil, nil
	for _, a := range rows {
		if a.Slug != r.slug || a.SharedSurgeForwardRecovery != nil || value(a.UpdatedByOperationID) != op.ID {
			return errRebuildOwner
		}
		switch a.GatewayID {
		case r.from:
			r.prior = &a
		case r.to:
			r.next = &a
		default:
			return errRebuildOwner
		}
	}
	if committed {
		if r.prior != nil || r.next == nil || r.next.State != "serving" || u.Gateway.GatewayID != r.to || u.Fences.Migration != nil || u.Fences.RestoreFence != nil || dispatch["phase"] != "acknowledged" {
			return errRebuildOwner
		}
	} else {
		if r.prior == nil || r.prior.State != "quiescing" || r.prior.Epoch != r.epoch || u.Gateway.GatewayID != r.from || u.Fences.Migration["operationId"] != r.id {
			return errRebuildOwner
		}
		if dispatch == nil {
			if r.next != nil || u.Fences.RestoreFence != nil {
				return errRebuildOwner
			}
		} else if r.next == nil || r.next.State != "migrating" || dispatch["phase"] != "dispatched" || !sameDispatch(dispatch, u.Fences.RestoreFence) || !reflect.DeepEqual(dispatch["rebuildActivationScope"], activationScope(u)) {
			return errRebuildOwner
		}
	}
	if dispatch != nil {
		if r.next.Epoch != r.epoch+1 || dispatch["operationId"] != op.ID || dispatch["uid"] != r.uid || dispatch["slug"] != r.slug || dispatch["gatewayId"] != r.to || dispatch["fromGatewayId"] != r.from || number(dispatch["assignmentEpoch"]) != int64(r.epoch+1) || number(dispatch["claimStartedAt"]) != r.claim || dispatch["freshRuntimeStores"] != true || dispatch["durableRebuildHomePromotion"] != nil || dispatch["expectedSystemConfigCommit"] != saved["expectedSystemConfigCommit"] || !reflect.DeepEqual(dispatch["workspaceCommits"], saved["workspaceCommits"]) || !reflect.DeepEqual(dispatch["sharedSourceExclusion"], saved["sharedSourceExclusionConfirmed"]) || !reflect.DeepEqual(dispatch["plannedSharedRestore"], plan) || !reflect.DeepEqual(dispatch["targetRelease"], i["targetRelease"]) {
			return errRebuildOwner
		}
	}
	if r.compensating {
		return r.compensationCustody(ctx, tx)
	}
	r.transfer, err = tx.ScheduleTransfers.Get(ctx, r.uid, r.mig)
	if err != nil {
		return err
	}
	r.approval = map[string]any{}
	if saved == nil {
		if r.transfer != nil {
			return errRebuildOwner
		}
		return nil
	}
	if saved["kind"] != "durable-rebuild" || number(saved["sourceEpoch"]) != int64(r.epoch) || saved["sharedSourceRollback"] != nil || r.transfer == nil || r.transfer.Slug != r.slug || r.transfer.TargetGatewayID != r.to || r.transfer.SourceGatewayID != r.from || nestedMap(r.transfer.NativeExport, "snapshot")["operationId"] != r.mig {
		return errRebuildOwner
	}
	preflight := nestedMap(saved, "targetPreflight")
	if r.phase != "saved" && (preflight["targetPodUid"] != plan["targetPodUid"] || preflight["configRevision"] != saved["expectedSystemConfigCommit"] || preflight["skippedSettings"] == nil) {
		return errRebuildOwner
	}
	r.approval = map[string]any{"configRevision": saved["expectedSystemConfigCommit"], "configOmissions": preflight["skippedSettings"]}
	if r.phase == "prepared" && saved["sharedSourceExclusionStarted"] != nil || r.phase == "saved" && saved["sharedSourceExclusionStarted"] != nil && !validRetarget(*op) {
		return errRebuildOwner
	}
	if !slices.Contains([]string{"saved", "prepared"}, r.phase) || saved["sharedSourceExclusionConfirmed"] != nil {
		exclusion := nestedMap(saved, "sharedSourceExclusionStarted")
		if exclusion["podUid"] != r.sourcePodUID || r.phase != "excluding" && !reflect.DeepEqual(exclusion, saved["sharedSourceExclusionConfirmed"]) {
			return errRebuildOwner
		}
		if dispatch == nil {
			agents, err := r.sharedAgents(ctx, tx)
			if err != nil {
				return err
			}
			if helm.CanonicalFingerprint(agents) != helm.CanonicalFingerprint(exclusion["excludedAgentIds"]) {
				return errRebuildOwner
			}
		}
	}
	return nil
}
func (r *rebuildRun) automaticTarget(ctx context.Context) error {
	if r.d.k8s == nil {
		return errRebuildOwner
	}
	pod, err := r.d.movePod(ctx, r.to)
	if err != nil {
		return err
	}
	plan := nestedMap(r.op.Input, "plannedSharedRestore")
	if pod.UID != plan["targetPodUid"] || pod.Name != plan["targetPodName"] || r.targetPod.PodIP != "" && pod.PodIP != r.targetPod.PodIP {
		return errRebuildOwner
	}
	if _, err = r.d.moveBuild(ctx, *r.dst, pod); err != nil {
		return err
	}
	r.targetPod = pod
	return nil
}
func (r *rebuildRun) automaticPreflight(ctx context.Context) error {
	saved := r.op.SourceRuntimeRecovery
	plan := nestedMap(r.op.Input, "plannedSharedRestore")
	scope := map[string]any{"fromGatewayId": r.from, "claimStartedAt": r.claim, "targetPodUid": plan["targetPodUid"], "targetRelease": r.op.Input["targetRelease"]}
	body := map[string]any{"migrationId": r.mig, "gatewayId": r.to, "uid": r.uid, "slug": r.slug, "expectedSystemConfigCommit": saved["expectedSystemConfigCommit"], "targetOpenClawSourceSha": r.payload["openclawSourceSha"], "plannedShared": scope}
	report, err := r.d.surge.RebuildPreflight(ctx, r.targetPod.PodIP, r.to, body)
	if err != nil {
		return err
	}
	omissions, ok := adminapi.RebuildOmissions(report["skippedSettings"])
	if !ok || report["configRevision"] != saved["expectedSystemConfigCommit"] {
		return errRebuildAck
	}
	if err = r.automaticTarget(ctx); err != nil {
		return err
	}
	return r.tx(ctx, func(tx *platformstate.Store) error {
		if !reflect.DeepEqual(saved, r.op.SourceRuntimeRecovery) || saved["targetPreflight"] != nil {
			return errRebuildOwner
		}
		next := maps.Clone(saved)
		next["targetPreflight"] = map[string]any{"configRevision": report["configRevision"], "targetPodUid": r.targetPod.UID, "skippedSettings": omissions}
		phase := "prepared"
		if validRetarget(*r.op) {
			phase = "excluded"
		}
		return r.patch(ctx, tx, phase, map[string]any{"sourceRuntimeRecovery": next})
	})
}
func (r *rebuildRun) automaticExclusion(ctx context.Context) error {
	var excluded []string
	if r.phase == "excluding" {
		var err error
		excluded, err = r.excludeShared(ctx)
		if err != nil {
			return err
		}
	}
	return r.tx(ctx, func(tx *platformstate.Store) error {
		roster, err := r.sharedAgents(ctx, tx)
		if err != nil {
			return err
		}
		saved := maps.Clone(r.op.SourceRuntimeRecovery)
		phase, key := "excluding", "sharedSourceExclusionStarted"
		if r.phase == "excluding" {
			if !slices.Equal(excluded, roster) {
				return errRebuildOwner
			}
			phase, key = "excluded", "sharedSourceExclusionConfirmed"
		}
		saved[key] = map[string]any{"podUid": r.sourcePodUID, "excludedAgentIds": roster}
		return r.patch(ctx, tx, phase, map[string]any{"sourceRuntimeRecovery": saved})
	})
}

func validRetarget(op platformstate.OperationRecord) bool {
	prior := nestedMap(op.Input, "retargetedFrom")
	old := textField(prior, "toGatewayId")
	saved := op.SourceRuntimeRecovery
	started := nestedMap(saved, "sharedSourceExclusionStarted")
	ids, _ := started["excludedAgentIds"].([]any)
	return old != "" && old != op.Input["fromGatewayId"] && old != op.Input["toGatewayId"] && textField(prior, "auditId") != "" && prior["auditId"] == op.StallPark["resumeAuditId"] && number(prior["at"]) > 0 && prior["at"] == op.StallPark["resumedAt"] && op.RestoreAttempt == nil && op.CutoverCommittedAt == nil && saved["kind"] == "durable-rebuild" && saved["sharedSourceRollback"] == nil && len(ids) > 0 && started["podUid"] == op.Input["sourcePodUid"] && reflect.DeepEqual(started, saved["sharedSourceExclusionConfirmed"])
}

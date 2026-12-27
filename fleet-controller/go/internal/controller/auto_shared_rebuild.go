package controller

import (
	"context"
	"errors"
	"io"
	"maps"
	"net"
	"net/http"
	"reflect"
	"slices"
	"syscall"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

const (
	maxPreflightTransientRetries = 2
	preflightTransientBackoffMs  = int64(15 * time.Second / time.Millisecond)
)

func isTransientPreflightError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNREFUSED) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	var se *surge.SchedulerError
	if errors.As(err, &se) {
		switch se.Status {
		case http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			return true
		case http.StatusConflict:
			return se.Code == "durable_config_preflight_transient" || se.Code == "durable_config_preflight_busy"
		}
	}
	return false
}

func (d *deploymentReconciler) retryAutomaticPreflight(ctx context.Context, op platformstate.OperationRecord, cause error) (bool, error) {
	retries := number(op.Output["preflightRetries"])
	if retries >= maxPreflightTransientRetries {
		return false, nil
	}
	now := d.now().UnixMilli()
	out := maps.Clone(op.Output)
	out["preflightRetries"] = retries + 1
	out["lastPreflightError"] = cause.Error()
	patch := map[string]any{
		"output":        out,
		"nextAttemptAt": now + preflightTransientBackoffMs,
	}
	if err := d.store.Journal.PatchOperation(ctx, op.ID, patch, opFence(op)); err != nil {
		return false, err
	}
	return true, nil
}

func (r *rebuildRun) rebindAutomaticPods(ctx context.Context) error {
	if !r.automatic || r.d.k8s == nil {
		return nil
	}
	op, err := r.d.store.Journal.GetOperation(ctx, r.id)
	if err != nil {
		return err
	}
	if op == nil || op.Kind != "migrate-user" || op.Status != "running" || op.StartedAt == nil || *op.StartedAt != r.claim || op.CutoverCommittedAt != nil || op.CancellationRequestedAt != nil || op.Output["sharedRebuildVersion"] != "1" || op.Output["phase"] != r.phase {
		return nil
	}
	r.op = op
	if !r.compensating && op.RestoreAttempt["freshRuntimeStoreReceipt"] == nil {
		if err := r.maybeRebindAutomaticPod(ctx, false); err != nil {
			return err
		}
	}
	if r.op.SourceRuntimeRecovery["sharedSourceExclusionStarted"] == nil && r.op.SourceRuntimeRecovery["sharedSourceExclusionConfirmed"] == nil && r.op.RestoreAttempt == nil {
		if err := r.maybeRebindAutomaticPod(ctx, true); err != nil {
			return err
		}
	}
	return nil
}

func (r *rebuildRun) maybeRebindAutomaticPod(ctx context.Context, source bool) error {
	op := r.op
	plan := nestedMap(op.Input, "plannedSharedRestore")
	id, pinnedUID, pinnedName, pin := r.to, textField(plan, "targetPodUid"), textField(plan, "targetPodName"), nestedMap(op.Input, "targetRelease")
	otherUID := r.sourcePodUID
	if source {
		id, pinnedUID, pinnedName, pin = r.from, r.sourcePodUID, textField(op.Input, "sourcePodName"), nestedMap(op.Input, "sourceRelease")
		otherUID = textField(plan, "targetPodUid")
	}
	if id == "" || pinnedUID == "" || pinnedName == "" || pin == nil {
		return nil
	}
	rt, err := r.d.store.FleetRegistry.Get(ctx, id)
	if err != nil {
		return err
	}
	if rt == nil || value(rt.Runtime) != "cluster" {
		return nil
	}
	pods, _ := rt.Kubernetes["pods"].([]any)
	if len(pods) != 1 {
		return nil
	}
	observed, _ := pods[0].(map[string]any)
	obsUID, obsName := textField(observed, "uid"), textField(observed, "name")
	if obsUID == "" || obsName == "" || obsUID == pinnedUID && obsName == pinnedName {
		return nil
	}
	return r.rebindAutomaticPod(ctx, source, id, obsUID, obsName, otherUID, pin)
}

func (r *rebuildRun) rebindAutomaticPod(ctx context.Context, source bool, id, obsUID, obsName, otherUID string, pin map[string]any) error {
	pod, err := r.d.movePod(ctx, id)
	if err != nil {
		return err
	}
	if pod.UID == "" || pod.Name == "" || pod.UID != obsUID || pod.Name != obsName || pod.UID == otherUID {
		return errRebuildOwner
	}
	var root *platformstate.GatewayRoot
	var release *platformstate.GatewayRelease
	if err := r.d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "durable-rebuild.rebind-verify", ReadOnly: true}, func(tx *platformstate.Store) error {
		var readErr error
		root, _, release, readErr = adminapi.ReadSharedWriter(ctx, tx, id, pod.UID, pod.Name, pin, source, r.d.now().UnixMilli())
		return readErr
	}); err != nil {
		return err
	}
	checkRoot := *root
	if source {
		checkRoot.DesiredRelease = *checkRoot.LiveRelease
	}
	if _, err := r.d.moveBuild(ctx, checkRoot, pod); err != nil {
		return err
	}
	var rebindOmissions []map[string]any
	op := r.op
	if !source && op.SourceRuntimeRecovery["targetPreflight"] != nil {
		saved := op.SourceRuntimeRecovery
		scope := map[string]any{"fromGatewayId": r.from, "claimStartedAt": r.claim, "targetPodUid": pod.UID, "targetRelease": op.Input["targetRelease"]}
		body := map[string]any{"migrationId": r.mig, "gatewayId": r.to, "uid": r.uid, "slug": r.slug, "expectedSystemConfigCommit": saved["expectedSystemConfigCommit"], "targetOpenClawSourceSha": release.Payload["openclawSourceSha"], "plannedShared": scope}
		report, err := r.d.surge.RebuildPreflight(ctx, pod.PodIP, r.to, body)
		if err != nil {
			return err
		}
		omissions, ok := adminapi.RebuildOmissions(report["skippedSettings"])
		if !ok || report["configRevision"] != saved["expectedSystemConfigCommit"] {
			return rebuildAck("target preflight")
		}
		existingPreflight := nestedMap(saved, "targetPreflight")
		expectedOmissions, valid := adminapi.RebuildOmissions(existingPreflight["skippedSettings"])
		if !valid || !reflect.DeepEqual(omissions, expectedOmissions) {
			return errRebuildApproval
		}
		again, err := r.d.movePod(ctx, id)
		if err != nil {
			return err
		}
		if again.UID != pod.UID || again.Name != pod.Name || again.PodIP != pod.PodIP {
			return errRebuildOwner
		}
		rebindOmissions = omissions
	}
	if err := r.d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "durable-rebuild.rebind"}, func(tx *platformstate.Store) error {
		cur, err := tx.Journal.GetOperation(ctx, r.id)
		if err != nil {
			return err
		}
		if cur == nil || cur.Revision != op.Revision || cur.Status != "running" || cur.StartedAt == nil || *cur.StartedAt != r.claim || cur.CutoverCommittedAt != nil || cur.CancellationRequestedAt != nil || cur.Output["sharedRebuildVersion"] != "1" {
			return errRebuildOwner
		}
		now := r.d.now().UnixMilli()
		if _, _, _, err := adminapi.ReadSharedWriter(ctx, tx, id, pod.UID, pod.Name, pin, source, now); err != nil {
			return err
		}
		input := maps.Clone(cur.Input)
		patch := map[string]any{"input": input, "lastProgressAt": now}
		if source {
			if cur.SourceRuntimeRecovery["sharedSourceExclusionStarted"] != nil || cur.SourceRuntimeRecovery["sharedSourceExclusionConfirmed"] != nil || cur.RestoreAttempt != nil || pod.UID == textField(nestedMap(cur.Input, "plannedSharedRestore"), "targetPodUid") {
				return errRebuildOwner
			}
			input["sourcePodUid"], input["sourcePodName"] = pod.UID, pod.Name
		} else {
			if cur.RestoreAttempt["freshRuntimeStoreReceipt"] != nil || pod.UID == textField(cur.Input, "sourcePodUid") {
				return errRebuildOwner
			}
			nextPlan := map[string]any{"targetPodUid": pod.UID, "targetPodName": pod.Name}
			input["plannedSharedRestore"] = nextPlan
			if rebindOmissions != nil {
				saved := maps.Clone(cur.SourceRuntimeRecovery)
				saved["targetPreflight"] = map[string]any{"configRevision": saved["expectedSystemConfigCommit"], "targetPodUid": pod.UID, "skippedSettings": rebindOmissions}
				patch["sourceRuntimeRecovery"] = saved
			}
			if cur.RestoreAttempt != nil {
				u, err := tx.Users.Get(ctx, r.uid)
				if err != nil {
					return err
				}
				if u == nil || !sameDispatch(cur.RestoreAttempt, u.Fences.RestoreFence) {
					return errRebuildOwner
				}
				attempt := maps.Clone(cur.RestoreAttempt)
				attempt["plannedSharedRestore"] = nextPlan
				if err := tx.Users.SetFence(ctx, r.uid, "restoreFence", attempt, u.Fences.RestoreFence); err != nil {
					return err
				}
				patch["restoreAttempt"] = attempt
			}
		}
		return tx.Journal.PatchOperation(ctx, r.id, patch, opFence(*cur))
	}); err != nil {
		return err
	}
	updated, err := r.d.store.Journal.GetOperation(ctx, r.id)
	if err != nil {
		return err
	}
	if updated == nil {
		return errRebuildOwner
	}
	r.op = updated
	if source {
		r.sourcePodUID = pod.UID
		r.pod = pod
	} else {
		r.targetPod = pod
	}
	return nil
}

func (r *rebuildRun) automaticGuest(ctx context.Context, tx *platformstate.Store, source bool) error {
	i := r.op.Input
	plan := nestedMap(i, "plannedSharedRestore")
	id, pod, name, pin := r.to, textField(plan, "targetPodUid"), textField(plan, "targetPodName"), nestedMap(i, "targetRelease")
	if source {
		id, pod, name, pin = r.from, r.sourcePodUID, textField(i, "sourcePodName"), nestedMap(i, "sourceRelease")
	}
	root, rt, release, err := adminapi.ReadSharedWriter(ctx, tx, id, pod, name, pin, source, r.d.now().UnixMilli())
	if err != nil {
		return err
	}
	if source {
		r.src, r.sr = root, rt
	} else {
		r.dst, r.dr, r.payload = root, rt, release.Payload
	}
	return nil
}
func isOperatorSharedRebuildOp(op platformstate.OperationRecord) bool {
	return op.Kind == "migrate-user" && value(op.Origin) == "operator" && value(op.CreatedBy) != "" &&
		op.Input["source"] == nil && op.Input["builderLease"] == nil && op.Input["returnLease"] == nil &&
		op.Input["durableRecovery"] == nil && op.Input["sharedRebuildRetryOf"] == nil && op.Input["sharedRebuildRetryAuditId"] == nil
}

func (r *rebuildRun) loadAutomatic(ctx context.Context, tx *platformstate.Store, op *platformstate.OperationRecord) error {
	if op == nil {
		return errRebuildOwner
	}
	operatorShared := isOperatorSharedRebuildOp(*op)
	if op.Kind != "migrate-user" || op.Status != "running" || op.StartedAt == nil || *op.StartedAt != r.claim || r.claim <= 0 || op.CancellationRequestedAt != nil || (value(op.Origin) != "automatic" && !operatorShared) || op.Output["sharedRebuildVersion"] != "1" || op.Output["phase"] != r.phase || r.epoch < 0 || r.epoch >= 9007199254740991 || r.to == r.from {
		return errRebuildOwner
	}
	i := op.Input
	plan := nestedMap(i, "plannedSharedRestore")
	sourceOK := (value(op.Origin) == "automatic" && i["source"] == "continuous-placement-policy") || operatorShared
	if !sourceOK || i["durableRebuild"] != true || i["uid"] != r.uid || i["userSlug"] != r.slug || i["fromGatewayId"] != r.from || i["toGatewayId"] != r.to || number(i["expectedSourceEpoch"]) != int64(r.epoch) || i["sourcePodUid"] != r.sourcePodUID || r.sourcePodUID == "" || plan["targetPodUid"] == r.sourcePodUID || i["sourceInstanceId"] != nil || i["targetInstanceId"] != nil {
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
	if u == nil || value(u.Slug) != r.slug || u.Gateway == nil || u.OpenClaw.Status != "complete" || (!operatorShared && u.OpenClaw.ManagedBy == "operator") || !adminapi.AccountAllowsInteractiveAccess(u) || u.Fences.ComputerRecovery != nil || u.Fences.RuntimeResetPending() {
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
		if u.ActivationLease["status"] == "failed" {
			// Exclusion and compensation can skip the normal writer reads.
			src, e := tx.Gateways.GetRoot(ctx, r.from)
			if e != nil {
				return e
			}
			dst, e := tx.Gateways.GetRoot(ctx, r.to)
			if e != nil {
				return e
			}
			if src == nil || dst == nil {
				return errRebuildOwner
			}
			ok, e := migration.ConfirmedFailedDrain(ctx, tx, *src, *dst, *u, *r.prior, *op)
			if e != nil {
				return e
			}
			if !ok {
				return errRebuildOwner
			}
		} else if !migration.SharedLeaseAllowsSharedMove(u.ActivationLease, r.from, r.epoch) {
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
		return rebuildAck("target preflight")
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
	replay, err := r.bindLegacyDepartures(ctx)
	if err != nil {
		return err
	}
	var excluded, checked []string
	if r.phase == "excluding" {
		excluded, err = r.excludeShared(ctx, replay)
	} else {
		// Check all agents before making exclusion irreversible, then compare
		// against the exact roster under the journal transaction below.
		err = r.tx(ctx, func(tx *platformstate.Store) error {
			agents, err := r.sharedAgents(ctx, tx)
			if err != nil {
				return err
			}
			checked, err = r.withDeparted(agents)
			return err
		})
		if err == nil {
			err = r.checkProjectOwners(ctx, checked, false)
		}
	}
	if err != nil {
		return err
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
		} else if err := r.admitExclusion(ctx, tx, roster, checked); err != nil {
			return err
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

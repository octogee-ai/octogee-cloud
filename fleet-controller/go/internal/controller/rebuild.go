package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/vmhealth"
)

var errRebuildOwner = errors.New("durable rebuild owner or VM changed")
var errRebuildApproval = errors.New("durable rebuild input changed since preview")

type rebuildRun struct {
	compensating                              bool
	automatic                                 bool
	targetPod                                 surge.SurgePod
	sourcePodUID                              string
	pod                                       surge.SurgePod
	d                                         *deploymentReconciler
	id, uid, slug, from, to, mig, phase       string
	epoch                                     int
	claim                                     int64
	op                                        *platformstate.OperationRecord
	u                                         *platformstate.PlatformUserRecord
	src, dst                                  *platformstate.GatewayRoot
	sr, dr                                    *platformstate.FleetRegistryRecord
	prior, next                               *platformstate.GatewayAssignment
	payload, sourceHome, targetHome, approval map[string]any
	transfer                                  *platformstate.ScheduleTransfer
}

func (r *rebuildRun) candidateRecoveryBlocked(rt *platformstate.FleetRegistryRecord) bool {
	if r.op != nil && r.op.CutoverCommittedAt != nil {
		return vmhealth.PromotedCandidateBootRecoveryBlocked(rt, r.op)
	}
	return vmhealth.HeldCandidateBootRecoveryBlocked(rt)
}

func (r *rebuildRun) load(ctx context.Context, tx *platformstate.Store) error {
	op, err := tx.Journal.GetOperation(ctx, r.id)
	if err != nil {
		return err
	}
	if r.automatic {
		return r.loadAutomatic(ctx, tx, op)
	}
	if op == nil || op.Kind != "migrate-user" || op.Input["durableRebuild"] != true || op.Input["source"] != "operator-durable-rebuild" || op.CancellationRequestedAt != nil || op.Input["uid"] != r.uid || value(op.InputUID) != r.uid || op.Input["fromGatewayId"] != r.from || op.Input["toGatewayId"] != r.to || op.Input["userSlug"] != r.slug || int(number(op.Input["expectedSourceEpoch"])) != r.epoch || r.epoch < 0 || r.epoch >= 9007199254740991 {
		return fmt.Errorf("%w (journal input)", errRebuildOwner)
	}
	if r.phase == "" {
		if op.Status != "pending" || op.StartedAt != nil || op.RestoreAttempt != nil || op.SourceRuntimeRecovery != nil {
			return fmt.Errorf("%w (pending claim)", errRebuildOwner)
		}
	} else if op.Status != "running" || op.StartedAt == nil || *op.StartedAt != r.claim || op.Output["rebuildVersion"] != "1" || op.Output["phase"] != r.phase {
		return fmt.Errorf("%w (running claim)", errRebuildOwner)
	}
	u, err := tx.Users.Get(ctx, r.uid)
	if err != nil {
		return err
	}
	if u == nil || u.Gateway == nil || value(u.Slug) != r.slug || u.OpenClaw.Status != "complete" || !adminapi.AccountAllowsInteractiveAccess(u) || u.Fences.RuntimeResetPending() {
		return fmt.Errorf("%w (account access)", errRebuildOwner)
	}
	r.op, r.u = op, u
	r.approval = nestedMap(op.Input, "approvedDurableInputs")
	if r.approval == nil || textField(r.approval, "configRevision") == "" {
		return errRebuildApproval
	}
	r.src, err = tx.Gateways.GetRoot(ctx, r.from)
	if err != nil {
		return err
	}
	r.dst, err = tx.Gateways.GetRoot(ctx, r.to)
	if err != nil {
		return err
	}
	r.sr, err = tx.FleetRegistry.Get(ctx, r.from)
	if err != nil {
		return err
	}
	r.dr, err = tx.FleetRegistry.Get(ctx, r.to)
	if err != nil {
		return err
	}
	if r.src == nil || r.dst == nil || r.sr == nil || r.dr == nil || r.src.GatewayID == r.dst.GatewayID || r.sourcePodUID == "" && (r.sr.VM["instanceId"] != op.Input["sourceInstanceId"] || op.Input["sourcePodUid"] != nil || op.Input["wakeLease"] != nil) || r.dr.VM["instanceId"] != op.Input["targetInstanceId"] || r.sr.VM["instanceId"] == r.dr.VM["instanceId"] || r.dst.DesiredStatus != "running" {
		return fmt.Errorf("%w (guest identity)", errRebuildOwner)
	}
	committed := op.CutoverCommittedAt != nil
	saved := op.SourceRuntimeRecovery != nil
	native := r.sourcePodUID == ""
	if r.phase == resumeAfterFlushRefusal && (!native || saved || committed || op.RestoreAttempt != nil ||
		!guestID.MatchString(textField(op.Input, "sourceInstanceId")) || number(op.Output["sourceFlushRefusals"]) != maxSourceFlushRefusals) {
		return fmt.Errorf("%w (source flush refusal evidence)", errRebuildOwner)
	}
	if !native {
		if err := r.validateSharedSource(r.d.now().UnixMilli()); err != nil {
			return err
		}
	} else if saved != (r.src.DesiredStatus == "paused") || !saved && r.src.DesiredStatus != "running" {
		return fmt.Errorf("%w (source operation)", errRebuildOwner)
	}
	for _, root := range []*platformstate.GatewayRoot{r.src, r.dst} {
		if !native && root == r.src {
			continue
		}
		if root.GatewayClass != "isolated" || value(root.OwnerUID) != r.uid || value(root.BuilderSlug) != r.slug || root.Allocation == nil || root.Allocation.EphemeralHomeGiB != nil || root.RetirementClaim != nil || root.RuntimeRestartFence != nil || root.LiveRelease == nil || *root.LiveRelease != root.DesiredRelease {
			return fmt.Errorf("%w (gateway allocation)", errRebuildOwner)
		}
		if l := u.ActivationLease; len(l) > 0 && (l["leaseId"] != root.Allocation.LeaseID || number(l["generation"]) != int64(root.Allocation.Generation) || l["returnRequestedAt"] != nil || l["returnOperationId"] != nil) {
			return fmt.Errorf("%w (activation lease)", errRebuildOwner)
		}
	}
	for _, rt := range []*platformstate.FleetRegistryRecord{r.sr, r.dr} {
		if !native && rt == r.sr {
			continue
		}
		blocked := vmhealth.BootRecoveryBlocked(rt)
		if rt == r.dr {
			blocked = r.candidateRecoveryBlocked(rt)
		}
		if value(rt.Runtime) != "gce-vm" || !rt.VMOwnedBy(r.uid, r.slug) || blocked || rt.VMStopOnPark != nil || rt.VMHome["returnOperationId"] != nil || rt.VMHome["parkRequestedAt"] != nil {
			return fmt.Errorf("%w (guest custody)", errRebuildOwner)
		}
	}
	now := r.d.now().UnixMilli()
	if native && !saved {
		rel, err := tx.Gateways.GetRelease(ctx, r.from, r.src.DesiredRelease)
		if err != nil {
			return err
		}
		if rel == nil || op.Input["sourcePayloadHash"] != nil && op.Input["sourcePayloadHash"] != rel.PayloadHash || !adminapi.GuestInstalled(*r.src, r.sr, rel.Payload, now) || rel.PayloadHash != helm.CanonicalFingerprint(rel.Payload) {
			return fmt.Errorf("%w (installed source image)", errRebuildOwner)
		}
	}
	rel, err := tx.Gateways.GetRelease(ctx, r.to, r.dst.DesiredRelease)
	if err != nil {
		return err
	}
	target := nestedMap(op.Input, "targetRelease")
	candidate := nestedMap(r.dr.VMHome, "durableRebuildCandidate")
	if rel == nil || rel.PayloadHash != target["payloadHash"] || rel.PayloadHash != helm.CanonicalFingerprint(rel.Payload) || rel.Payload["openclawSourceSha"] != target["openclawSourceSha"] || number(target["release"]) != int64(rel.Release) || !reflect.DeepEqual(candidate["targetRelease"], target) || candidate["uid"] != r.uid || candidate["sourceGatewayId"] != r.from || number(candidate["sourceAssignmentEpoch"]) != int64(r.epoch) || candidate["instanceId"] != op.Input["targetInstanceId"] || r.dr.VM["status"] != "RUNNING" {
		return fmt.Errorf("%w (candidate release)", errRebuildOwner)
	}
	r.payload = rel.Payload
	reservation := ""
	if r.phase != "" {
		reservation = r.mig
	}
	if op.RestoreAttempt == nil && !adminapi.ReservedRebuildGuest(*r.dst, r.dr, rel.Payload, now, reservation) {
		return fmt.Errorf("%w (held candidate)", errRebuildOwner)
	}
	r.sourceHome, r.targetHome = u.Home.HomeDisk, nestedMap(candidate, "home")
	if !native {
		if committed && !reflect.DeepEqual(u.Home.HomeDisk, r.targetHome) {
			return errRebuildOwner
		}
		r.sourceHome = nil
	} else if committed {
		retired := nestedMap(r.sr.VMHome, "durableRebuildRetiredHome")
		if !reflect.DeepEqual(u.Home.HomeDisk, r.targetHome) || retired["operationId"] != op.ID || retired["instanceId"] != op.Input["sourceInstanceId"] || retired["uid"] != r.uid {
			return fmt.Errorf("%w (original home retention)", errRebuildOwner)
		}
		r.sourceHome = nestedMap(retired, "home")
	}
	if native && !adminapi.ValidRebuildDisk(r.sourceHome) || !adminapi.ValidRebuildDisk(r.targetHome) || r.sourceHome["id"] == r.targetHome["id"] || r.sourceHome["source"] == r.targetHome["source"] {
		return fmt.Errorf("%w (separate home disks)", errRebuildOwner)
	}
	assignments, err := tx.Gateways.ListAssignmentsForUID(ctx, r.uid)
	if err != nil {
		return err
	}
	r.prior, r.next = nil, nil
	for _, a := range assignments {
		if a.Slug != r.slug || a.SharedSurgeForwardRecovery != nil {
			return fmt.Errorf("%w (assignment owner)", errRebuildOwner)
		}
		switch a.GatewayID {
		case r.from:
			r.prior = &a
		case r.to:
			r.next = &a
		default:
			return fmt.Errorf("%w (third assignment)", errRebuildOwner)
		}
	}
	if committed {
		if r.prior != nil || candidate["phase"] != "promoted" || r.next == nil || r.next.State != "serving" || u.Gateway.GatewayID != r.to || u.Fences.RestoreFence != nil || u.Fences.ComputerRecovery != nil || u.Fences.Migration != nil || op.RestoreAttempt["phase"] != "acknowledged" {
			return fmt.Errorf("%w (committed placement)", errRebuildOwner)
		}
	} else {
		if r.prior == nil || r.prior.Epoch != r.epoch || u.Gateway.GatewayID != r.from || candidate["phase"] != "preparing" || (native && saved) != (u.Fences.ComputerRecovery != nil) || native && saved && u.Fences.ComputerRecovery["operationId"] != r.id {
			return fmt.Errorf("%w (prior home custody)", errRebuildOwner)
		}
		if r.phase == "" {
			if u.Fences.Migration != nil || r.prior.State != "serving" || r.next != nil {
				return fmt.Errorf("%w (serving source)", errRebuildOwner)
			}
			if _, err := adminapi.RebuildCandidateOwner(ctx, tx, *r.dst, r.dr, now); err != nil {
				return err
			}
		} else if r.phase == "reserving" || r.phase == "releasing" {
			if u.Fences.Migration["operationId"] != op.ID || r.prior.State != "serving" || saved {
				return errRebuildOwner
			}
		} else if u.Fences.Migration["operationId"] != op.ID || r.prior.State != "quiescing" || value(r.prior.UpdatedByOperationID) != op.ID {
			return fmt.Errorf("%w (quiesced source)", errRebuildOwner)
		}
		if op.RestoreAttempt == nil {
			if u.Fences.RestoreFence != nil || r.next != nil {
				return fmt.Errorf("%w (unexpected destination)", errRebuildOwner)
			}
		} else if r.next == nil || r.next.State != "migrating" || op.RestoreAttempt["phase"] != "dispatched" || u.Fences.RestoreFence["operationId"] != op.ID || !sameDispatch(op.RestoreAttempt, u.Fences.RestoreFence) {
			return fmt.Errorf("%w (dispatched restore)", errRebuildOwner)
		}
	}
	if r.next != nil && (r.next.Epoch != r.epoch+1 || value(r.next.UpdatedByOperationID) != r.id) {
		return fmt.Errorf("%w (target assignment)", errRebuildOwner)
	}
	r.transfer, err = tx.ScheduleTransfers.Get(ctx, r.uid, r.mig)
	if err != nil {
		return err
	}
	if saved && (r.op.SourceRuntimeRecovery["kind"] != "durable-rebuild" || r.op.SourceRuntimeRecovery["expectedSystemConfigCommit"] != r.approval["configRevision"]) {
		return errRebuildApproval
	}
	if native && !committed && saved {
		recovery := u.Fences.ComputerRecovery
		if recovery["gatewayId"] != r.from || recovery["instanceId"] != r.sr.VM["instanceId"] || number(recovery["assignmentEpoch"]) != int64(r.epoch) {
			return errRebuildOwner
		}
	}
	if !committed && op.RestoreAttempt != nil {
		dispatch := op.RestoreAttempt
		if !reflect.DeepEqual(dispatch["rebuildActivationScope"], activationScope(u)) || dispatch["uid"] != r.uid || dispatch["gatewayId"] != r.to || dispatch["fromGatewayId"] != r.from || dispatch["slug"] != r.slug || number(dispatch["claimStartedAt"]) != r.claim || number(dispatch["assignmentEpoch"]) != int64(r.epoch+1) || dispatch["freshRuntimeStores"] != true || !reflect.DeepEqual(dispatch["targetRelease"], target) || !reflect.DeepEqual(dispatch["workspaceCommits"], op.SourceRuntimeRecovery["workspaceCommits"]) {
			return errRebuildOwner
		}
	}
	if saved && (r.transfer == nil || r.transfer.SourceGatewayID != r.from || r.transfer.TargetGatewayID != r.to || r.transfer.Slug != r.slug || r.transfer.MigrationID != r.mig) || !saved && r.transfer != nil {
		return fmt.Errorf("%w (scheduler custody)", errRebuildOwner)
	}
	if native && saved && !committed {
		return r.checkIsolatedDepartures(ctx, tx)
	}
	return nil
}
func sameDispatch(a, b map[string]any) bool {
	without := maps.Clone(a)
	delete(without, "freshRuntimeStoreReceipt")
	return reflect.DeepEqual(without, b)
}
func (r *rebuildRun) tx(ctx context.Context, apply func(*platformstate.Store) error) error {
	return r.d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "durable-rebuild." + r.phase, ReadOnly: apply == nil}, func(tx *platformstate.Store) error {
		if err := r.load(ctx, tx); err != nil {
			return err
		}
		if apply == nil {
			return nil
		}
		return apply(tx)
	})
}
func (r *rebuildRun) patch(ctx context.Context, tx *platformstate.Store, phase string, fields map[string]any) error {
	if fields == nil {
		fields = map[string]any{}
	}
	now := r.d.now().UnixMilli()
	fields["lastProgressAt"] = now
	if _, hasSteps := fields["steps"]; !hasSteps {
		stepAt := now
		if v, ok := fields["completedAt"].(int64); ok {
			stepAt = v
		} else if v, ok := fields["cutoverCommittedAt"].(int64); ok {
			stepAt = v
		} else if v, ok := fields["startedAt"].(int64); ok && phase == "reserving" {
			stepAt = v
		}
		if steps := rebuildTransitionSteps(r.op, r.phase, phase, r.automatic, stepAt); steps != nil {
			fields["steps"] = steps
		}
	}
	out, _ := fields["output"].(map[string]any)
	if out == nil {
		out = map[string]any{}
	}
	out["rebuildVersion"], out["phase"] = "1", phase
	if r.automatic {
		delete(out, "rebuildVersion")
		out["sharedRebuildVersion"] = "1"
	}
	if phase == "complete" {
		out["targetRelease"], out["configOmissions"] = r.op.Input["targetRelease"], r.approval["configOmissions"]
		switch held := r.approval["heldScheduleIds"].(type) {
		case []any:
			out["heldSchedules"] = len(held)
		case []string:
			out["heldSchedules"] = len(held)
		}
	}
	fields["output"] = out
	return tx.Journal.PatchOperation(ctx, r.id, fields, opFence(*r.op))
}
func rebuildStepName(phase string, automatic bool) string {
	switch phase {
	case "reserving", "dispatched":
		return "reserve-target"
	case "releasing":
		return "release-target"
	case "quiescing":
		return "quiesce-source"
	case "declined", resumeAfterFlushRefusal:
		return "resume-source"
	case "saved":
		if automatic {
			return "preflight-target"
		}
		return "exclude-source"
	case "prepared":
		return "prepare-source-exclusion"
	case "excluding":
		return "exclude-source"
	case "excluded":
		return "stage-target-restore"
	case "holding":
		return "restore-target"
	case "restored":
		return "stage-scheduler"
	case "staged":
		return "cutover-firestore"
	case "acknowledged":
		if automatic {
			return "activate-target"
		}
		return "activate-scheduler"
	case "activated":
		if automatic {
			return "activate-scheduler"
		}
		return "activate-target"
	case "serving":
		return "restore-durable-schedule-declarations"
	case "resume-source-scheduler":
		return "resume-source-scheduler"
	case "resume-source-ingress":
		return "resume-source-ingress"
	default:
		return ""
	}
}

func cloneOperationSteps(existing []any) []any {
	steps := make([]any, 0, len(existing)+1)
	for _, raw := range existing {
		if m, ok := raw.(map[string]any); ok {
			steps = append(steps, maps.Clone(m))
		} else {
			steps = append(steps, raw)
		}
	}
	return steps
}

func closeRunningStep(steps []any, status string, at int64) bool {
	if len(steps) == 0 {
		return false
	}
	last, _ := steps[len(steps)-1].(map[string]any)
	if last == nil || last["status"] != "running" {
		return false
	}
	last["status"] = status
	if last["startedAt"] == nil {
		last["startedAt"] = at
	}
	last["completedAt"] = at
	return true
}

func closeRunningRebuildStep(existing []any, status string, at int64) []any {
	steps := cloneOperationSteps(existing)
	if !closeRunningStep(steps, status, at) {
		return nil
	}
	return steps
}

func rebuildResumeSteps(existing []any, nextName string, at int64) []any {
	if nextName == "" {
		return nil
	}
	steps := cloneOperationSteps(existing)
	if len(steps) > 0 {
		if last, _ := steps[len(steps)-1].(map[string]any); last != nil && last["name"] == nextName && last["status"] == "running" {
			return nil
		}
		closeRunningStep(steps, "failed", at)
	}
	return append(steps, map[string]any{"name": nextName, "status": "running", "startedAt": at})
}

func stepTransition(existing []any, prevName, nextName string, failPrev, terminal, terminalDone bool, at int64) []any {
	steps := cloneOperationSteps(existing)
	prevStatus := "done"
	if failPrev {
		prevStatus = "failed"
	}
	if terminal {
		status := prevStatus
		if terminalDone {
			status = "done"
		}
		if closeRunningStep(steps, status, at) {
			return steps
		}
		if prevName == "" {
			return nil
		}
		return append(steps, map[string]any{"name": prevName, "status": status, "startedAt": at, "completedAt": at})
	}
	if nextName == "" {
		return nil
	}
	if len(steps) > 0 {
		if last, _ := steps[len(steps)-1].(map[string]any); last != nil && last["name"] == nextName && last["status"] == "running" {
			return nil
		}
		closeRunningStep(steps, prevStatus, at)
	} else if prevName != "" {
		steps = append(steps, map[string]any{"name": prevName, "status": prevStatus, "startedAt": at, "completedAt": at})
	}
	return append(steps, map[string]any{"name": nextName, "status": "running", "startedAt": at})
}

func rebuildTransitionSteps(op *platformstate.OperationRecord, fromPhase, toPhase string, automatic bool, at int64) []any {
	var existing []any
	if op != nil {
		existing = op.Steps
	}
	prevName := rebuildStepName(fromPhase, automatic)
	if toPhase == "complete" {
		return stepTransition(existing, prevName, "", false, true, true, at)
	}
	if toPhase == "failed" {
		if fromPhase == "" {
			prevName = "initialized"
		}
		terminalDone := fromPhase == "releasing" || fromPhase == "declined" || fromPhase == resumeAfterFlushRefusal
		return stepTransition(existing, prevName, "", !terminalDone, true, terminalDone, at)
	}
	failPrev := toPhase == "releasing" || toPhase == "declined" || toPhase == resumeAfterFlushRefusal || toPhase == "resume-source-scheduler"
	return stepTransition(existing, prevName, rebuildStepName(toPhase, automatic), failPrev, false, false, at)
}

func (r *rebuildRun) plan(ctx context.Context, tx *platformstate.Store, snapshot map[string]any) (*adminapi.RebuildPlan, error) {
	u := *r.u
	revision := textField(r.approval, "configRevision")
	if snapshot != nil {
		if snapshot["operationId"] != r.mig {
			return nil, errRebuildApproval
		}
		u.ScheduleCheckpoint = map[string]any{"snapshot": snapshot, "gatewayId": r.from, "assignmentEpoch": r.epoch}
	} else if r.sourcePodUID == "" {
		status := nestedMap(r.sr.Heartbeat, "configStatus")
		if status["state"] != "clean" || status["acceptedCommit"] != revision {
			return nil, errRebuildApproval
		}
	}
	plan, err := adminapi.ReadRebuildPlan(ctx, tx, &u, r.from, r.epoch, revision)
	if err != nil {
		return nil, err
	}
	if plan == nil || !r.automatic && !plan.Approved(r.approval) {
		return nil, errRebuildApproval
	}
	if r.automatic {
		r.approval["heldScheduleIds"] = plan.HeldIDs()
	}
	return plan, nil
}
func (r *rebuildRun) endpoint(src bool) surge.MoveEndpoint {
	if r.automatic && !src {
		return surge.MoveEndpoint{GatewayID: r.to, Slug: r.slug, MigrationID: r.mig, Pod: r.targetPod}
	}
	rt := r.dr
	if src {
		if r.sourcePodUID != "" {
			return surge.MoveEndpoint{GatewayID: r.from, Slug: r.slug, MigrationID: r.mig, Pod: r.pod}
		}
		rt = r.sr
	}
	return surge.MoveEndpoint{GatewayID: rt.GatewayID, Slug: r.slug, MigrationID: r.mig, Pod: surge.SurgePod{PodIP: textField(rt.VM, "internalIp"), UID: textField(rt.VM, "instanceId")}}
}
func (r *rebuildRun) proof(ctx context.Context, stopping bool) (map[string]any, error) {
	if r.automatic {
		if err := r.automaticTarget(ctx); err != nil {
			return nil, err
		}
		if r.op.SourceRuntimeRecovery["sharedSourceExclusionConfirmed"] == nil {
			if err := r.observeSource(ctx); err != nil {
				return nil, err
			}
			if r.pod.PodIP == r.targetPod.PodIP || r.pod.UID == r.targetPod.UID {
				return nil, errRebuildOwner
			}
		}
		return nil, nil
	}
	verify, ok := r.d.vm.(diskVerifier)
	if !ok {
		return nil, fmt.Errorf("%w (disk verifier)", errRebuildOwner)
	}
	observe := func(name string) (compute.GuestDisks, error) {
		root, rt, home := r.dst, r.dr, r.targetHome
		if name == "source" {
			root, rt, home = r.src, r.sr, r.sourceHome
		}
		vm, err := operateVM(ctx, r.d.vm, *root, *rt, "observe", nil)
		if err != nil {
			return compute.GuestDisks{}, err
		}
		if name == "target" || r.op.SourceRuntimeRecovery == nil {
			okVM := currentOwnerVM(*root, rt, vm)
			if name == "target" {
				okVM = !r.candidateRecoveryBlocked(rt) && currentOwnerVMIdentity(*root, rt, vm)
			}
			if !okVM || !net.ParseIP(vm.InternalIP).IsPrivate() || rt.Lifecycle != "serving" && !(name == "target" && r.op.CutoverCommittedAt == nil && rt.Lifecycle == "provisioning") {
				return compute.GuestDisks{}, errRebuildOwner
			}
		} else if vm.Status != "TERMINATED" && (!stopping || vm.Status != "RUNNING") {
			return compute.GuestDisks{}, fmt.Errorf("%w (original writer exclusion)", errRebuildOwner)
		}
		d, err := verify.VerifiedGuestDisks(ctx, *vm, r.uid, root.GatewayID)
		if err != nil {
			return compute.GuestDisks{}, err
		}
		if d.Home["id"] != home["id"] || d.Home["source"] != home["source"] {
			return compute.GuestDisks{}, fmt.Errorf("%w (disk attachment)", errRebuildOwner)
		}
		return d, nil
	}
	var target, source compute.GuestDisks
	var targetErr, sourceErr error
	// Overlap only read-only checks before the checkpoint. Once a recovery
	// receipt exists, observe writer exclusion last, immediately before use.
	if r.sourcePodUID == "" && r.op.SourceRuntimeRecovery == nil {
		var wg sync.WaitGroup
		wg.Go(func() { target, targetErr = observe("target") })
		source, sourceErr = observe("source")
		wg.Wait()
	} else {
		target, targetErr = observe("target")
		if targetErr == nil && r.sourcePodUID == "" {
			source, sourceErr = observe("source")
		}
	}
	if targetErr != nil {
		return nil, targetErr
	}
	if sourceErr != nil {
		return nil, sourceErr
	}
	disks := map[string]any{}
	unique := map[string]bool{}
	for _, name := range []string{"target", "source"} {
		d := target
		if name == "source" {
			if r.sourcePodUID != "" {
				if r.op.RestoreAttempt == nil {
					if err := r.observeSource(ctx); err != nil {
						return nil, err
					}
				}
				continue
			}
			d = source
		}
		for key, id := range map[string]string{"HomeDiskId": textField(d.Home, "id"), "BootDiskId": d.BootDiskID} {
			if !guestID.MatchString(id) || unique[id] {
				return nil, fmt.Errorf("%w (distinct physical disks)", errRebuildOwner)
			}
			unique[id] = true
			disks[name+key] = id
		}
	}
	if saved := r.op.SourceRuntimeRecovery; saved != nil && (!reflect.DeepEqual(disks, saved["disks"]) || !reflect.DeepEqual(saved["source"], r.sourceWriter()) || !reflect.DeepEqual(saved["target"], rebuildWriter(r.dr))) {
		return nil, fmt.Errorf("%w (original disk receipt)", errRebuildOwner)
	}
	return disks, nil
}
func rebuildWriter(rt *platformstate.FleetRegistryRecord) map[string]any {
	return map[string]any{"name": rt.VM["instanceName"], "zone": rt.VM["zone"], "instanceId": rt.VM["instanceId"]}
}
func (d *deploymentReconciler) rebuildRun(op platformstate.OperationRecord) *rebuildRun {
	i := op.Input
	r := &rebuildRun{automatic: op.Output["sharedRebuildVersion"] == "1", sourcePodUID: textField(i, "sourcePodUid"), d: d, id: op.ID, uid: textField(i, "uid"), slug: textField(i, "userSlug"), from: textField(i, "fromGatewayId"), to: textField(i, "toGatewayId"), mig: "mig-" + op.ID, epoch: int(number(i["expectedSourceEpoch"])), phase: textField(op.Output, "phase")}
	if op.StartedAt != nil {
		r.claim = *op.StartedAt
	}
	return r
}

const maxRebuildPhases = 16

func runBoundedPhases(
	ctx context.Context,
	op platformstate.OperationRecord,
	now func() time.Time,
	maxPhases int,
	step func(context.Context, platformstate.OperationRecord) error,
	reload func(context.Context, string) (*platformstate.OperationRecord, error),
	lostErr error,
	limitErr error,
	stopOnCancel func(platformstate.OperationRecord) bool,
	onPhase func(platformstate.OperationRecord, string, int64),
) error {
	for range maxPhases {
		if err := ctx.Err(); err != nil {
			return err
		}
		if op.NextAttemptAt != nil && *op.NextAttemptAt > now().UnixMilli() {
			return nil
		}
		phaseStart := now()
		if err := step(ctx, op); err != nil {
			if onPhase != nil {
				onPhase(op, "failed", max(int64(0), now().Sub(phaseStart).Milliseconds()))
			}
			return err
		}
		if onPhase != nil {
			onPhase(op, "done", max(int64(0), now().Sub(phaseStart).Milliseconds()))
		}
		current, err := reload(ctx, op.ID)
		if err != nil {
			return err
		}
		if current == nil {
			return lostErr
		}
		if current.Status != "running" || current.Revision == op.Revision {
			return nil
		}
		if stopOnCancel(*current) || current.StallPark != nil && current.StallPark["resumedAt"] == nil {
			return nil
		}
		op = *current
	}
	return limitErr
}

func (d *deploymentReconciler) durableRebuild(ctx context.Context, op platformstate.OperationRecord) error {
	return runBoundedPhases(
		ctx,
		op,
		d.now,
		maxRebuildPhases,
		d.durableRebuildStep,
		d.store.Journal.GetOperation,
		fmt.Errorf("%w (operation lost)", errRebuildOwner),
		errors.New("durable rebuild step limit reached"),
		func(cur platformstate.OperationRecord) bool { return cur.CancellationRequestedAt != nil },
		func(cur platformstate.OperationRecord, status string, durationMs int64) {
			d.recordMigrationPhase(cur, normalizeRebuildPhase(textField(cur.Output, "phase")), status, durationMs)
		},
	)
}

func (d *deploymentReconciler) durableRebuildStep(ctx context.Context, op platformstate.OperationRecord) error {
	r := d.rebuildRun(op)
	i := op.Input
	if d.surge == nil || r.id == "" || r.uid == "" || !r.automatic && !strings.HasPrefix(r.id, "rebuild-") || (i["sourceInstanceId"] == nil) == (r.sourcePodUID == "") {
		return fmt.Errorf("%w (unsupported operation)", errRebuildOwner)
	}
	if r.automatic && op.SourceRuntimeRecovery["sharedSourceRollback"] == "started" {
		r.compensating = true
		return r.resumeAutomaticSource(ctx)
	}
	if r.automatic {
		if err := r.rebindAutomaticPods(ctx); err != nil {
			return err
		}
	}
	if err := r.tx(ctx, nil); err != nil {
		return err
	}
	// An older controller could quiesce the assignment without updating
	// session state. Revalidate the claim and assignment in the repair
	// transaction before continuing the interrupted move.
	if !r.automatic && r.prior != nil && r.prior.State == "quiescing" && r.u.Fences.Migration["state"] == "preparing" {
		if err := r.tx(ctx, func(tx *platformstate.Store) error {
			return r.markMoving(ctx, tx)
		}); err != nil {
			return err
		}
	}
	disks, err := r.proof(ctx, r.phase == "saved")
	if err != nil {
		return err
	}
	if r.automatic {
		switch r.phase {
		case "saved":
			return r.automaticPreflight(ctx)
		case "prepared", "excluding":
			return r.automaticExclusion(ctx)
		case "excluded":
			return r.exclude(ctx)
		case "quiescing", "holding", "restored", "staged", "acknowledged", "activated", "serving":
		default:
			return errRebuildOwner
		}
	}
	switch r.phase {
	case "":
		return r.begin(ctx)
	case "reserving":
		return r.reserve(ctx)
	case "quiescing":
		return r.checkpoint(ctx, disks)
	case "saved":
		return r.exclude(ctx)
	case "declined", resumeAfterFlushRefusal, "releasing":
		return r.decline(ctx)
	case "dispatched", "holding", "restored", "staged", "acknowledged", "activated", "serving":
		return r.restore(ctx)
	default:
		return fmt.Errorf("unrecognized rebuild phase %q", r.phase)
	}
}

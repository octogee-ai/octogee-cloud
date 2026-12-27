package migration

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/vmhealth"
)

type MoveState struct {
	retirement *retirementPlan
	warm       *operatorGuest
	first      *operatorGuest
	// Set only for the final check following an acknowledged cluster source
	// unmount. Never persisted or inferred from an in-progress cleanup step.
	UnmountedSourcePodUID string

	QueuedRetry     bool
	TargetPodBacked bool
	Request         HandoffRequest
	User            platformstate.PlatformUserRecord
	Assignment      platformstate.GatewayAssignment
	Operation       platformstate.OperationRecord
	Transfer        *platformstate.ScheduleTransfer
	Source, Target  platformstate.GatewayRoot
}

func ReadMove(ctx context.Context, tx *platformstate.Store, expected platformstate.OperationRecord) (MoveState, error) {
	return readMove(ctx, tx, expected, false)
}

// ReadLostMove also reads an uncommitted move whose target writer was proven
// gone. ReadMove refuses it, because the move may only return to the source.
func ReadLostMove(ctx context.Context, tx *platformstate.Store, expected platformstate.OperationRecord) (MoveState, error) {
	return readMove(ctx, tx, expected, true)
}

func readMove(ctx context.Context, tx *platformstate.Store, expected platformstate.OperationRecord, targetLost bool) (MoveState, error) {
	var state MoveState
	errScope := errors.New("migration scope changed")
	op, err := tx.Journal.GetOperation(ctx, expected.ID)
	if err != nil {
		return state, err
	}
	if op == nil || op.Kind != "migrate-user" || op.Revision != expected.Revision || op.Status != "pending" && op.Status != "running" || op.SupersededBy != nil || op.CancellationRequestedAt != nil || op.SourceTransferExecution != nil || op.RestoreAttempt != nil || op.UserMigrationV2 != nil || op.SchedulerHandoffLost != nil || op.SourceRuntimeRecovery != nil {
		return state, errScope
	}
	state.Operation = *op
	req := HandoffRequest{OperationID: op.ID, MigrationID: "mig-" + op.ID}
	req.UID, _ = op.Input["uid"].(string)
	req.Slug, _ = op.Input["userSlug"].(string)
	req.From, _ = op.Input["fromGatewayId"].(string)
	req.To, _ = op.Input["toGatewayId"].(string)
	if req.UID == "" || !namePattern.MatchString(req.Slug) || req.From == req.To || op.InputUID != nil && *op.InputUID != req.UID || op.GatewayID != nil && *op.GatewayID != req.To {
		return state, errScope
	}
	if op.Status == "pending" {
		state.QueuedRetry = op.SchedulerHandoffReleased != nil && *op.SchedulerHandoffReleased && op.SchedulerHandoffReleasedAt != nil
		if op.StartedAt != nil || op.CutoverCommittedAt != nil || op.Output != nil || len(op.Steps) > 0 || !state.QueuedRetry && (op.FirstStartedAt != nil || op.SchedulerHandoff != nil || op.SchedulerHandoffReleased != nil || op.SchedulerHandoffReleasedAt != nil) {
			return state, errScope
		}
	} else {
		if op.SchedulerHandoffReleasedAt != nil || op.SchedulerHandoffReleased != nil && *op.SchedulerHandoffReleased || op.StartedAt == nil || *op.StartedAt < 1 || op.SchedulerHandoff == nil || op.Output["sharedMoveVersion"] != "1" {
			return state, errScope
		}
		req.ClaimStartedAt = *op.StartedAt
	}
	user, err := tx.Users.Get(ctx, req.UID)
	if err != nil {
		return state, err
	}
	if user == nil || user.Slug == nil || *user.Slug != req.Slug || user.Gateway == nil || user.OpenClaw.Status != "complete" || user.Fences.RestoreFence != nil || user.Fences.ComputerRecovery != nil || user.Fences.RuntimeResetPending() || user.AccountLifecycle != nil && user.AccountLifecycle.Status != "active" {
		return state, errScope
	}
	state.User = *user
	rows, err := tx.Gateways.ListAssignmentsForUID(ctx, req.UID)
	if err != nil {
		return state, err
	}
	if len(rows) != 1 || rows[0].Slug != req.Slug || rows[0].SharedSurgeForwardRecovery != nil {
		return state, errScope
	}
	state.Assignment = rows[0]
	if state.QueuedRetry {
		if user.Gateway.GatewayID != req.From || rows[0].State != "serving" || !queuedBeforeTransport(*op, *user, rows[0]) {
			return state, errScope
		}
		user.Fences.Migration = nil
	}
	for _, id := range []string{req.From, req.To} {
		root, err := tx.Gateways.GetRoot(ctx, id)
		if err != nil {
			return state, err
		}
		if targetLost && id == req.To && op.Status == "running" && op.CutoverCommittedAt == nil {
			root = recordedWriter(root)
		}
		if root == nil || !moveGateway(*root, req) || root.RuntimeRestartFence != nil || root.RetirementClaim != nil || root.LiveRelease == nil || *root.LiveRelease != root.DesiredRelease || !sameShard(root.AgentStoreShardID, user.AgentStoreShardID) {
			return state, errScope
		}
		if diskless(*root) {
			if err := CheckDisklessWriter(ctx, tx, *root); err != nil {
				return state, err
			}
			req.Diskless = true
		}
		if id == req.From {
			state.Source = *root
			req.FromRelease = root.DesiredRelease
		} else {
			state.Target = *root
			req.ToRelease = root.DesiredRelease
		}
	}
	var targetRuntime *platformstate.FleetRegistryRecord
	if state.Target.GatewayClass == "isolated" {
		req.BuilderLease = state.Target.Allocation.LeaseID
		rt, e := tx.FleetRegistry.Get(ctx, req.To)
		if e != nil {
			return state, e
		}
		state.TargetPodBacked = currentPodTarget(rt)
		targetRuntime = rt
	}
	if state.Source.GatewayClass == "isolated" {
		req.ReturnLease = state.Source.Allocation.LeaseID
		rt, e := tx.FleetRegistry.Get(ctx, req.From)
		if e != nil {
			return state, e
		}
		if rt == nil || rt.Runtime == nil || rt.VMStopOnPark != nil ||
			vmhealth.ReturnCheckpointBlocked(rt, op) && (state.Source.DesiredStatus != "running" || !observedNativePark(rt, op)) {
			return state, errScope
		}
		switch *rt.Runtime {
		case "cluster":
			if !currentPodSource(rt, req, *op) {
				return state, errScope
			}
		case "gce-vm":
			if pinned, exists := op.Output["nativeCleanupSource"]; exists && (!vmhealth.ReleasedReturnCheckpoint(rt, op) || !reflect.DeepEqual(pinned, nativeSourceIdentity(rt, user))) {
				return state, errScope
			}
			if rt.VMInstance["ownerUid"] != req.UID || rt.VMInstance["builderSlug"] != req.Slug {
				return state, errScope
			}
			req.ReturnInstance, _ = rt.VM["instanceId"].(string)
			if req.ReturnInstance == "" || op.Status == "running" && op.Output["returnInstance"] != req.ReturnInstance {
				return state, errScope
			}
		default:
			return state, errScope
		}
	}
	if !validDisklessMove(state.Source, state.Target, *op, req) || req.Diskless && user.Fences.PendingNativeSchedulerRetirement != nil {
		return state, errDisklessWriter
	}
	parked := req.ReturnInstance != "" && op.CutoverCommittedAt != nil && state.Source.DesiredStatus == "paused" && state.Source.UpdatedBy == op.ID
	if !parked && state.Source.DesiredStatus != "draining" && state.Source.DesiredStatus != "running" || state.Target.DesiredStatus != "running" {
		return state, errScope
	}
	if op.CutoverCommittedAt == nil {
		if err := checkTargetCapacity(ctx, tx, req, *op); err != nil {
			return state, err
		}
	}
	owner := state.Source
	a := rows[0]
	req.Epoch = a.Epoch
	if op.CutoverCommittedAt != nil {
		if a.State != "serving" || a.Source != "migrate-user" || a.Epoch < 1 || user.Fences.Migration != nil {
			return state, errScope
		}
		req.Epoch--
		owner = state.Target
	} else if op.Status == "running" {
		if user.Fences.Migration["operationId"] != op.ID {
			return state, errScope
		}
		switch a.State {
		case "serving":
			if user.Fences.Migration["state"] != "preparing" {
				return state, errScope
			}
		case "quiescing":
			if a.UpdatedByOperationID == nil || *a.UpdatedByOperationID != op.ID || user.Fences.Migration["state"] != "moving" {
				return state, errScope
			}
		default:
			return state, errScope
		}
		user.Fences.Migration = nil
		a.State = "serving"
	}
	state.retirement, err = checkedRetirement(ctx, tx, *user, *op, req)
	if err != nil {
		return state, err
	}
	if !validMoveOwner(req, state.Source, state.Target, *user, *op, state.retirement) {
		if req.BuilderLease != "" || req.ReturnLease != "" {
			return state, errScope
		}
		ok, e := ConfirmedFailedDrain(ctx, tx, state.Source, state.Target, *user, a, *op)
		if e != nil {
			return state, e
		}
		if !ok {
			return state, errScope
		}
	}
	if state.retirement != nil && op.Input["source"] == "operator-isolated-gateway" {
		boot := retirementText(retirementObject(user.Home.HomeMigration, "preparedFor"), "bootDiskId")
		if !instanceNumber.MatchString(boot) {
			return state, errRetirement
		}
		state.retirement.operatorBootDiskID = boot
	}
	if op.CutoverCommittedAt == nil && op.Input["source"] == "operator-isolated-gateway" && op.Input["awaitGuestRelease"] != nil {
		state.warm, err = readOperatorGuest(ctx, tx, *op, req, state.Target, *user)
		if err != nil {
			return state, err
		}
	} else if targetRuntime != nil && op.CutoverCommittedAt == nil && state.retirement == nil &&
		op.Input["source"] == "operator-isolated-gateway" && state.Target.Allocation.Generation == 1 &&
		targetRuntime.VMInstance["firstOperatorHome"] != nil {
		state.first, err = firstOperatorGuest(targetRuntime, *op, req, state.Target, *user)
		if err != nil {
			return state, err
		}
	}
	if req.BuilderLease != "" && user.ActivationLease["status"] == "active" {
		// This assignment must still be the one created by this committed transfer.
		if op.CutoverCommittedAt == nil || a.CreatedAt != *op.CutoverCommittedAt || user.Gateway.GatewayAssignedAt == nil || *user.Gateway.GatewayAssignedAt != a.CreatedAt {
			return state, errScope
		}
		pod, _ := op.Output["targetPodUid"].(string)
		if err := VerifyBuilderDelivery(ctx, tx, *op, req, pod); err != nil {
			return state, err
		}
	}
	projects, err := tx.Workspaces.ListProjects(ctx, req.Slug)
	if err != nil {
		return state, err
	}
	stores, err := tx.AgentStores.List(ctx, req.UID)
	if err != nil {
		return state, err
	}
	auth := SourceAuthority{Root: owner, Assignments: []platformstate.GatewayAssignment{a}, Users: map[string]platformstate.PlatformUserRecord{req.UID: *user}, Projects: map[string][]platformstate.WorkspaceProject{req.UID: projects}, Stores: map[string][]platformstate.AgentStoreRecord{req.UID: stores}}
	anchors, err := auth.assignmentAnchors(state.Source.GatewayClass != "shared")
	if err != nil {
		return state, err
	}
	if raw, pinned := op.Output["transferAgentIds"]; pinned && op.CutoverCommittedAt != nil {
		// The serving target may have registered new projects during schedule
		// restore. Check custody of every row above, then reconstruct the original
		// ordered roster for the move identity (including each store and schema).
		ids, ok := raw.([]any)
		if !ok || len(ids) == 0 || len(ids) > len(anchors) {
			return state, errScope
		}
		transferred := anchors[:0]
		for _, anchor := range anchors {
			if len(transferred) < len(ids) && ids[len(transferred)] == anchor.AgentID {
				transferred = append(transferred, anchor)
			}
		}
		if len(transferred) != len(ids) {
			return state, errScope
		}
		anchors = transferred
	}
	for i := range anchors {
		anchors[i].Epoch = req.Epoch
	}
	req.Anchors = anchors
	state.Request = req
	tr, err := tx.ScheduleTransfers.Get(ctx, req.UID, req.MigrationID)
	if err != nil {
		return state, err
	}
	if tr != nil {
		if op.Status == "pending" || tr.SourceGatewayID != req.From || tr.TargetGatewayID != req.To || tr.Slug != req.Slug || tr.SnapshotAt < req.ClaimStartedAt || req.ReturnInstance != "" && len(tr.Skipped) != 0 || (tr.NativeExport != nil) != (req.ReturnInstance != "") || req.ReturnInstance != "" && tr.NativeExport["operationId"] != op.SchedulerHandoff["migrationId"] || tr.RestoredTo != "" && tr.RestoredTo != owner.GatewayID {
			return state, errScope
		}
		ids, err := JobIDs(req, tr.Records)
		if err != nil {
			return state, err
		}
		if err := scheduleSkipError(ids, tr.Skipped); err != nil && !snapshotRollback(*op) {
			return state, err
		}
	} else if op.CutoverCommittedAt != nil {
		return state, errScope
	}
	state.Transfer = tr
	return state, nil
}
func currentPodTarget(rt *platformstate.FleetRegistryRecord) bool {
	return rt != nil && rt.Runtime != nil && *rt.Runtime == "cluster" && rt.VM == nil && rt.VMInstance == nil
}

func currentPodSource(rt *platformstate.FleetRegistryRecord, in HandoffRequest, op platformstate.OperationRecord) bool {
	return rt != nil && rt.Runtime != nil && *rt.Runtime == "cluster" && rt.Release == in.FromRelease && rt.VM == nil && rt.VMInstance == nil && rt.VMHome == nil && rt.VMBootRecovery == nil && rt.VMStopOnPark == nil && op.Output["returnInstance"] == nil
}

// ActivationLeaseSettled reports whether a user has no computer request on file,
// or only a parked one that nothing is waiting for.
func ActivationLeaseSettled(l platformstate.UserActivationLease) bool {
	return len(l) == 0 || l["status"] == "parked" && l["pendingDemand"] == nil
}

func requestedLeaseReady(l platformstate.UserActivationLease, from string, epoch int) bool {
	if l["status"] != "requested" || l["targetGatewayId"] != nil {
		return false
	}
	if src, ok := l["sourceGatewayId"]; ok && src != nil && src != from {
		return false
	}
	if raw, ok := l["sourceAssignmentEpoch"]; ok && raw != nil {
		e, valid := jsonNonNegativeInt64(raw)
		if !valid || e != int64(epoch) {
			return false
		}
	}
	return true
}

// SharedLeaseAllowsSharedMove reports whether a user's activation lease permits
// a Shared-to-Shared move before cutover (excluding failed leases, which require
// ConfirmedFailedDrain).
func SharedLeaseAllowsSharedMove(l platformstate.UserActivationLease, from string, epoch int) bool {
	return ActivationLeaseSettled(l) || requestedLeaseReady(l, from, epoch)
}

// An omitted pin selects the first cell, just as it does during assignment
// and gateway credential provisioning.
func sameShard(a, b *string) bool {
	cell := func(pin *string) string {
		if pin == nil {
			return "agent_store_01"
		}
		return *pin
	}
	return cell(a) == cell(b)
}

func automaticSharedDrainOp(op platformstate.OperationRecord, in HandoffRequest) bool {
	return in.BuilderLease == "" && in.ReturnLease == "" &&
		op.Kind == "migrate-user" &&
		op.Origin != nil && *op.Origin == "automatic" &&
		op.CreatedBy != nil && *op.CreatedBy == "glm-controller-placement-policy" &&
		op.Input["source"] == "continuous-placement-policy" &&
		op.Input["durableRecovery"] == nil
}

func verifiedMigratingPeer(ctx context.Context, tx *platformstate.Store, a platformstate.GatewayAssignment, in HandoffRequest) (bool, error) {
	if a.State != "migrating" || a.UID == in.UID || a.Source != "migrate-user" || a.Epoch < 1 || a.SharedSurgeForwardRecovery != nil || a.UpdatedByOperationID == nil || *a.UpdatedByOperationID == "" {
		return false, nil
	}
	peer, err := tx.Journal.GetOperation(ctx, *a.UpdatedByOperationID)
	if err != nil || peer == nil {
		return false, err
	}
	ok := peer.Kind == "migrate-user" && peer.Status == "running" &&
		peer.Origin != nil && *peer.Origin == "automatic" &&
		peer.CreatedBy != nil && *peer.CreatedBy == "glm-controller-placement-policy" &&
		peer.Input["source"] == "continuous-placement-policy" &&
		peer.Input["durableRecovery"] == nil &&
		peer.Input["durableRebuild"] == true &&
		peer.Input["fromGatewayId"] == in.From && peer.Input["toGatewayId"] == in.To &&
		peer.Input["uid"] == a.UID && peer.Input["userSlug"] == a.Slug &&
		(peer.InputUID == nil || *peer.InputUID == a.UID) &&
		(peer.RolledBack == nil || !*peer.RolledBack) &&
		peer.SourceRuntimeRecovery["sharedSourceRollback"] == nil &&
		peer.Output["sharedRebuildVersion"] == "1"
	return ok, nil
}

func checkTargetCapacity(ctx context.Context, tx *platformstate.Store, in HandoffRequest, op platformstate.OperationRecord) error {
	cfg, err := tx.Config.GetOrchestrator(ctx)
	if err != nil {
		return err
	}
	limit := 10
	if cfg != nil {
		limit = cfg.SharedGatewayAutoscaling.BuildersPerGateway
	}
	rows, err := tx.Gateways.ListAssignments(ctx, in.To, 0)
	if err != nil {
		return err
	}
	if in.BuilderLease != "" {
		limit = 1
	}
	if len(rows) >= limit {
		return errors.New("shared target unavailable")
	}
	allowMigrating := automaticSharedDrainOp(op, in)
	for _, a := range rows {
		if a.Slug == in.Slug {
			return errors.New("shared target unavailable")
		}
		if a.State == "serving" {
			continue
		}
		if !allowMigrating {
			return errors.New("shared target unavailable")
		}
		ok, err := verifiedMigratingPeer(ctx, tx, a, in)
		if err != nil {
			return err
		}
		if !ok {
			return errors.New("shared target unavailable")
		}
	}
	return nil
}

// A rejected snapshot can only be read by the rollback that immediately
// follows its failed capture. It never authorizes removal or cutover.
func snapshotRollback(op platformstate.OperationRecord) bool {
	n := len(op.Steps)
	if n < 2 || op.CutoverCommittedAt != nil || op.SchedulerHandoff["forwardRecovery"] != nil {
		return false
	}
	prev, _ := op.Steps[n-2].(map[string]any)
	last, _ := op.Steps[n-1].(map[string]any)
	return prev["name"] == stopStep && prev["status"] == "failed" && prev["completedAt"] != nil &&
		last["name"] == revertStep && last["status"] == "running"
}

// Only declarations recreated on the target are safe to omit. Keep exact
// diagnostics in the transfer, but never put job data or upstream errors in logs.
func scheduleSkipError(ids []string, skipped []any) error {
	if skipped == nil {
		return errors.New("incomplete schedule snapshot: missing skip list")
	}
	if len(skipped) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(ids)+len(skipped))
	for _, id := range ids {
		seen[id] = true
	}
	for _, raw := range skipped {
		row, _ := raw.(map[string]any)
		id, _ := row["jobId"].(string)
		_, named := row["name"].(string)
		reason, _ := row["reason"].(string)
		if strings.TrimSpace(id) == "" || !named || reason == "" || seen[id] {
			return errors.New("incomplete schedule snapshot: invalid skip receipt")
		}
		seen[id] = true
		switch reason {
		case "declared job; the platform recreates it on the target":
		case "plugin command job":
			return errors.New("incomplete schedule snapshot: plugin command")
		case "host-bound process schedule":
			return errors.New("incomplete schedule snapshot: host-bound process")
		case "host exec payload":
			return errors.New("incomplete schedule snapshot: host execution")
		case "dormant tool policy cannot be restored by this OpenClaw build":
			return errors.New("incomplete schedule snapshot: dormant tool policy")
		default:
			return errors.New("incomplete schedule snapshot: capture failure")
		}
	}
	return nil
}

func JobIDs(in HandoffRequest, records []any) ([]string, error) {
	if records == nil {
		return nil, errors.New("missing schedule records")
	}
	jobs := map[string]bool{}
	var ids []string
	for _, item := range records {
		m, _ := item.(map[string]any)
		id, _ := m["sourceJobId"].(string)
		agent, _ := m["agentId"].(string)
		job, _ := m["job"].(map[string]any)
		if id == "" || jobs[id] || job == nil || !slices.ContainsFunc(in.Anchors, func(a SourceAnchor) bool { return a.AgentID == agent }) || job["agentId"] != nil && job["agentId"] != agent {
			return nil, errors.New("invalid scheduler snapshot")
		}
		jobs[id] = true
		ids = append(ids, id)
	}
	return ids, nil
}

// SameGateway reports whether a gateway still has everything a move read from
// it. Any of its users can add an error report, and a stopping pod adds a
// shutdown report. Neither changes what the move relies on, so both are left
// out. Every other field counts, including fields added later.
func SameGateway(a, b platformstate.GatewayRoot) bool {
	for _, r := range []*platformstate.GatewayRoot{&a, &b} {
		r.Revision, r.LastError, r.LastPreStopFlush = "", nil, nil
	}
	return reflect.DeepEqual(a, b)
}

func moveGateway(r platformstate.GatewayRoot, in HandoffRequest) bool {
	switch r.GatewayClass {
	case "shared":
		return r.OwnerUID == nil && r.BuilderSlug == nil && r.Allocation == nil
	case "isolated":
		a := r.Allocation
		return r.OwnerUID != nil && *r.OwnerUID == in.UID && r.BuilderSlug != nil && *r.BuilderSlug == in.Slug && a != nil && a.ClaimedByUID == in.UID && a.LeaseID != "" && (!diskless(r) || claimedWriter(r))
	}
	return false
}
func validMoveOwner(in HandoffRequest, source, target platformstate.GatewayRoot, u platformstate.PlatformUserRecord, op platformstate.OperationRecord, proof *retirementPlan) bool {
	l := u.ActivationLease
	manual := op.Origin != nil && *op.Origin == "operator" && op.Input["source"] == nil && u.OpenClaw.ManagedBy == "operator" && ActivationLeaseSettled(l) && u.Admitted && u.Fences.PendingNativeSchedulerRetirement == nil
	if in.ReturnLease != "" {
		a := source.Allocation
		if manual {
			return in.BuilderLease == "" && target.GatewayClass == "shared" && a != nil && a.LeaseID == in.ReturnLease && strings.HasPrefix(a.LeaseID, "operator-")
		}
		return in.BuilderLease == "" && target.GatewayClass == "shared" && a != nil && a.LeaseID == in.ReturnLease && op.ID == fmt.Sprintf("builder-return-%s-g%d", in.From, a.Generation) && u.Admitted && u.OpenClaw.ManagedBy != "operator" && u.Fences.PendingNativeSchedulerRetirement == nil && op.Input["source"] == "builder-activation-lease" && l["status"] == "returning" && l["generation"] == float64(a.Generation) && l["targetGatewayId"] == in.From && l["returnOperationId"] == op.ID && l["leaseId"] == in.ReturnLease
	}
	if source.GatewayClass != "shared" {
		return false
	}
	if in.BuilderLease == "" {
		return target.GatewayClass == "shared" && (op.CutoverCommittedAt != nil || SharedLeaseAllowsSharedMove(l, in.From, in.Epoch))
	}
	a := target.Allocation
	if a == nil || a.LeaseID != in.BuilderLease || !u.Admitted {
		return false
	}
	if manual {
		return strings.HasPrefix(a.LeaseID, "operator-")
	}
	if op.Input["source"] == "operator-isolated-gateway" {
		if u.OpenClaw.ManagedBy != "operator" || !ActivationLeaseSettled(l) {
			return false
		}
		if u.Fences.PendingNativeSchedulerRetirement == nil {
			return true
		}
		// A retained home can be rebound to a fresh operator allocation.
		// Bind the independently verified return to this exact preparation.
		// A later Shared rebuild may have changed the original return gateway.
		p := retirementObject(u.Home.HomeMigration, "preparedFor")
		return proof != nil && proof.Target == in.To && reflect.DeepEqual(proof.Receipt, u.Fences.PendingNativeSchedulerRetirement) &&
			target.GatewayClass == "isolated" && a.Generation == 1 && a.EphemeralHomeGiB == nil && strings.HasPrefix(a.LeaseID, "operator-") &&
			u.Home.HomeMigration["phase"] == "complete" && op.ID == in.OperationID && p["operatorMoveId"] == op.ID &&
			p["sourceGatewayId"] == in.From && in.Epoch >= 0 && p["sourceAssignmentEpoch"] == float64(in.Epoch) &&
			p["leaseId"] == a.LeaseID && retirementTime(p, "generation") == int64(a.Generation) &&
			target.SizingProfile != nil && *target.SizingProfile != "" && p["sizingKey"] == *target.SizingProfile
	}
	// A lost target resume reply can leave the lease active while the move
	// still owns retirement, schedule restoration and source cleanup.
	activeResume := l["status"] == "active" && op.Status == "running" && op.CutoverCommittedAt != nil && *op.CutoverCommittedAt >= in.ClaimStartedAt &&
		retirementTime(l, "activeAt") >= *op.CutoverCommittedAt && u.Gateway != nil && u.Gateway.GatewayID == in.To && l["activationOperationId"] == op.ID && l["returnOperationId"] == nil
	return op.Input["source"] == "builder-activation-lease" && u.OpenClaw.ManagedBy != "operator" &&
		op.ID == fmt.Sprintf("builder-activate-%s-g%d", in.To, a.Generation) && l["leaseId"] == in.BuilderLease && l["generation"] == float64(a.Generation) &&
		(activeResume || l["status"] == "activating" || l["status"] == "provisioning") && (l["activationOperationId"] == nil || l["activationOperationId"] == op.ID) && l["sourceGatewayId"] == in.From && l["sourceAssignmentEpoch"] == float64(in.Epoch) && l["targetGatewayId"] == in.To
}

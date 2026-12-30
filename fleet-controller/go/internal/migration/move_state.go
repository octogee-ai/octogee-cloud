package migration

import (
	"cmp"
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
	stores []platformstate.AgentStoreRecord // same snapshot as Request.Anchors, for cutover only
	jobIDs []string                         // validated against this snapshot and its authorized agents
	// Native transitions consume the registry revision read in their write transaction.
	sourceRuntime *platformstate.FleetRegistryRecord
	retirement    *retirementPlan
	warm          *operatorGuest
	first         *operatorGuest
	// Set only for the final check following an acknowledged cluster source
	// unmount. Never persisted or inferred from an in-progress cleanup step.
	UnmountedSourcePodUID string

	TargetExcluded  bool // original diskless writer may only be used for rollback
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

func moveRequest(op *platformstate.OperationRecord) HandoffRequest {
	req := HandoffRequest{OperationID: op.ID, MigrationID: "mig-" + op.ID}
	req.UID, _ = op.Input["uid"].(string)
	req.Slug, _ = op.Input["userSlug"].(string)
	req.From, _ = op.Input["fromGatewayId"].(string)
	req.To, _ = op.Input["toGatewayId"].(string)
	return req
}

func unclaimedMove(op *platformstate.OperationRecord) bool {
	return op.StartedAt == nil && op.Output == nil && len(op.Steps) == 0
}

func separateRecovery(op *platformstate.OperationRecord) bool {
	return op.SupersededBy != nil || op.CancellationRequestedAt != nil || op.SourceTransferExecution != nil ||
		op.RestoreAttempt != nil || op.UserMigrationV2 != nil || op.SchedulerHandoffLost != nil || op.SourceRuntimeRecovery != nil
}

func readMove(ctx context.Context, tx *platformstate.Store, expected platformstate.OperationRecord, targetLost bool) (MoveState, error) {
	op, err := tx.Journal.GetOperation(ctx, expected.ID)
	if err != nil {
		return MoveState{}, err
	}
	if op == nil || op.Revision != expected.Revision {
		return MoveState{}, errMoveScope
	}
	return ReadMoveState(ctx, tx, op, targetLost)
}

var errMoveScope = errors.New("migration scope changed")

// ReadMoveState completes a move read using the journal row just fetched
// in this transaction. Callers holding a previous revision must use ReadMove.
func ReadMoveState(ctx context.Context, tx *platformstate.Store, op *platformstate.OperationRecord, targetLost bool) (MoveState, error) {
	return readPlacement(ctx, tx, op, placementRead{targetLost: targetLost})
}

// A handoff consumes a previously admitted move. Rollback only needs
// identity and shard on the abandoned target, never a live release.
type placementRead struct {
	targetLost, handoff bool
}

func handoffGateway(r platformstate.GatewayRoot, in HandoffRequest, shard *string, requireLive bool) bool {
	return (sharedGateway(r) || isolatedOwner(r, in.UID, in.Slug) && (!diskless(r) || claimedWriter(r))) &&
		sameShard(r.AgentStoreShardID, shard) && (!requireLive || liveRelease(r) && r.RuntimeRestartFence == nil)
}

func quiescedBy(a platformstate.GatewayAssignment, id string) bool {
	return a.State == "quiescing" && a.UpdatedByOperationID != nil && *a.UpdatedByOperationID == id
}

func readPlacement(ctx context.Context, tx *platformstate.Store, op *platformstate.OperationRecord, read placementRead) (MoveState, error) {
	var state MoveState
	rollback := read.handoff && read.targetLost
	if op == nil || op.Kind != "migrate-user" || op.Status != "pending" && op.Status != "running" || separateRecovery(op) {
		return state, errMoveScope
	}
	state.Operation = *op
	req := moveRequest(op)
	if req.UID == "" || !namePattern.MatchString(req.Slug) || req.From == req.To || op.InputUID != nil && *op.InputUID != req.UID || op.GatewayID != nil && *op.GatewayID != req.To {
		return state, errMoveScope
	}
	if op.Status == "pending" {
		state.QueuedRetry = op.SchedulerHandoffReleased != nil && *op.SchedulerHandoffReleased && op.SchedulerHandoffReleasedAt != nil
		if !unclaimedMove(op) || op.CutoverCommittedAt != nil || !state.QueuedRetry && (op.FirstStartedAt != nil || op.SchedulerHandoff != nil || op.SchedulerHandoffReleased != nil || op.SchedulerHandoffReleasedAt != nil) {
			return state, errMoveScope
		}
	} else {
		if op.SchedulerHandoffReleasedAt != nil || op.SchedulerHandoffReleased != nil && *op.SchedulerHandoffReleased || op.StartedAt == nil || *op.StartedAt < 1 || op.SchedulerHandoff == nil || op.Output["sharedMoveVersion"] != "1" {
			return state, errMoveScope
		}
		req.ClaimStartedAt = *op.StartedAt
	}
	user, err := tx.Users.Get(ctx, req.UID)
	if err != nil {
		return state, err
	}
	if !assignedUser(user, req.Slug) || user.Fences.ComputerRecovery != nil || user.Fences.RuntimeResetPending() || user.AccountLifecycle != nil && user.AccountLifecycle.Status != "active" {
		return state, errMoveScope
	}
	state.User = *user
	rows, err := tx.Gateways.ListAssignmentsForUID(ctx, req.UID)
	if err != nil {
		return state, err
	}
	if len(rows) != 1 || rows[0].Slug != req.Slug || rows[0].SharedSurgeForwardRecovery != nil {
		return state, errMoveScope
	}
	state.Assignment = rows[0]
	state.Source, state.Target, err = req.readGateways(ctx, tx)
	if err != nil {
		return state, err
	}
	if read.targetLost && op.Status == "running" && op.CutoverCommittedAt == nil {
		recorded := recordedWriter(&state.Target)
		state.TargetExcluded, state.Target = recorded != &state.Target, *recorded
	}
	// Missing roots have no class and fail handoffGateway. Only the isolated
	// side can have an allocation and require a runtime record.
	src, dst := state.Source, state.Target
	if !handoffGateway(src, req, user.AgentStoreShardID, true) || !handoffGateway(dst, req, user.AgentStoreShardID, !rollback) || src.Allocation != nil && dst.Allocation != nil {
		return state, errMoveScope
	}
	req.FromRelease, req.ToRelease = src.DesiredRelease, dst.DesiredRelease
	var rt *platformstate.FleetRegistryRecord
	root := dst
	if src.Allocation != nil {
		root, req.ReturnLease = src, src.Allocation.LeaseID
	}
	if root.Allocation != nil {
		rt, err = tx.FleetRegistry.Get(ctx, root.GatewayID)
		if err != nil {
			return state, err
		}
		req.Diskless = diskless(root)
		if req.Diskless && (root.DesiredStatus != "running" || !currentWriterPod(rt, root.DesiredRelease)) {
			return state, errDisklessWriter
		}
		if dst.Allocation != nil {
			req.BuilderLease, state.TargetPodBacked = root.Allocation.LeaseID, currentPodTarget(rt)
		}
	}
	if req.ReturnLease != "" && !currentPodSource(rt, req, *op) {
		if rt == nil || rt.Runtime == nil || *rt.Runtime != "gce-vm" || rt.VMStopOnPark != nil ||
			vmhealth.ReturnCheckpointBlocked(rt, op) && (state.Source.DesiredStatus != "running" || !observedNativePark(rt, op)) {
			return state, errMoveScope
		}
		state.sourceRuntime = rt
		if pinned, exists := op.Output["nativeCleanupSource"]; exists && (!vmhealth.ReleasedReturnCheckpoint(rt, op) || !reflect.DeepEqual(pinned, nativeSourceIdentity(rt, user))) {
			return state, errMoveScope
		}
		req.ReturnInstance, _ = rt.VM["instanceId"].(string)
		if !rt.VMOwnedBy(req.UID, req.Slug) ||
			req.ReturnInstance == "" || op.Status == "running" && op.Output["returnInstance"] != req.ReturnInstance {
			return state, errMoveScope
		}
	}
	if !req.validWriter(state.Source, state.Target, *op, user) {
		return state, errDisklessWriter
	}
	parked := req.ReturnInstance != "" && op.CutoverCommittedAt != nil && state.Source.DesiredStatus == "paused" && state.Source.UpdatedBy == op.ID
	if !parked && state.Source.DesiredStatus != "draining" && state.Source.DesiredStatus != "running" || !rollback && state.Target.DesiredStatus != "running" {
		return state, errMoveScope
	}
	// Shared capacity is admission policy. Isolated moves still need an
	// exclusive destination at cutover. Reclaiming stores takes no slot.
	if op.CutoverCommittedAt == nil && (!read.handoff || !rollback && root.Allocation != nil) {
		if err := checkTargetCapacity(ctx, tx, req, *op); err != nil {
			return state, err
		}
	}

	// Ownership follows the move graph: serving source -> quiescing source
	// -> serving target. Only commit changes the owner and advances the epoch.
	// Keep the persisted assignment and fence intact for every consumer.
	a, fence, owner := state.Assignment, user.Fences.Migration, src
	req.Epoch = a.Epoch
	switch {
	case op.CutoverCommittedAt != nil:
		if a.State != "serving" || a.Source != "migrate-user" || a.Epoch < 1 || fence != nil {
			return state, errMoveScope
		}
		req.Epoch--
		owner = dst
	case op.Status == "running":
		preparing := a.State == "serving" && fence["state"] == "preparing"
		moving := quiescedBy(a, op.ID) && fence["state"] == "moving"
		if fence["operationId"] != op.ID || !(preparing || moving) {
			return state, errMoveScope
		}
	case state.QueuedRetry:
		if a.State != "serving" || !sharedHandoffScope(*op) || !queuedBeforeTransport(*op, *user, a) {
			return state, errMoveScope
		}
	default:
		if a.State != "serving" || fence != nil {
			return state, errMoveScope
		}
	}
	state.retirement, err = checkedRetirement(ctx, tx, *user, *op, req)
	if err != nil {
		return state, err
	}
	if !validMoveOwner(req, state.Source, state.Target, *user, *op, state.retirement) {
		// ConfirmedFailedDrain itself requires two shared endpoints.
		ok, e := ConfirmedFailedDrain(ctx, tx, state.Source, state.Target, *user, a, *op)
		if e != nil {
			return state, e
		}
		if !ok {
			return state, errMoveScope
		}
	}
	if op.Input["source"] == "operator-isolated-gateway" {
		if state.retirement != nil {
			boot := retirementText(retirementObject(user.Home.HomeMigration, "preparedFor"), "bootDiskId")
			if !instanceNumber.MatchString(boot) {
				return state, errRetirement
			}
			state.retirement.operatorBootDiskID = boot
		}
		if op.CutoverCommittedAt == nil {
			if op.Input["awaitGuestRelease"] != nil {
				state.warm, err = readOperatorGuest(ctx, tx, *op, req, state.Target, *user, rt)
			} else if req.BuilderLease != "" && rt != nil && state.retirement == nil && state.Target.Allocation.Generation == 1 && rt.VMInstance["firstOperatorHome"] != nil {
				state.first, err = firstOperatorGuest(rt, *op, req, state.Target, *user)
			}
			if err != nil {
				return state, err
			}
		}
	}
	if req.BuilderLease != "" && user.ActivationLease["status"] == "active" {
		// validMoveOwner admits an active Builder only after commit. Bind its assignment.
		if a.CreatedAt != *op.CutoverCommittedAt || user.Gateway.GatewayAssignedAt == nil || *user.Gateway.GatewayAssignedAt != a.CreatedAt {
			return state, errMoveScope
		}
		pod, _ := op.Output["targetPodUid"].(string)
		if err := VerifyBuilderDelivery(ctx, tx, *op, req, pod); err != nil {
			return state, err
		}
	}
	// Only returns require the complete project roster. Archived store
	// exceptions require a returning lease, impossible on an activation.
	var projects []platformstate.WorkspaceProject
	if src.Allocation != nil {
		projects, err = tx.Workspaces.ListProjects(ctx, req.Slug)
		if err != nil {
			return state, err
		}
	}
	stores, err := tx.AgentStores.List(ctx, req.UID)
	if err != nil {
		return state, err
	}
	stores = slices.DeleteFunc(stores, gatewayLocalStore)
	if read.handoff {
		state.stores = stores
	}
	auth := SourceAuthority{Root: owner, Assignment: a, User: *user, Projects: projects, Stores: stores}
	anchors, err := auth.assignmentAnchors()
	if err != nil {
		return state, err
	}
	if raw, pinned := op.Output["transferAgentIds"]; pinned && op.CutoverCommittedAt != nil {
		// The serving target may have registered new projects during schedule
		// restore. Check custody of every row above, then reconstruct the original
		// ordered roster for the move identity (including each store and schema).
		ids, _ := raw.([]any)
		transferred := anchors[:0]
		for _, anchor := range anchors {
			if len(transferred) < len(ids) && ids[len(transferred)] == anchor.AgentID {
				transferred = append(transferred, anchor)
			}
		}
		if len(ids) == 0 || len(transferred) != len(ids) {
			return state, errMoveScope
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
		if op.Status == "pending" || !req.matchesSchedule(tr, *op) || tr.SnapshotAt < req.ClaimStartedAt || tr.RestoredTo != "" && tr.RestoredTo != owner.GatewayID {
			return state, errMoveScope
		}
		if state.jobIDs, err = req.checkJobs(tr, snapshotRollback(*op)); err != nil {
			return state, err
		}
	} else if op.CutoverCommittedAt != nil {
		return state, errMoveScope
	}
	state.Transfer = tr
	return state, nil
}

func (in HandoffRequest) checkJobs(tr *platformstate.ScheduleTransfer, rollback bool) ([]string, error) {
	ids, captured, err := in.captureJobs(tr.Records)
	if err == nil && !rollback {
		err = scheduleSkipError(captured, tr.Skipped)
	}
	return ids, err
}

func (in HandoffRequest) matchesSchedule(tr *platformstate.ScheduleTransfer, op platformstate.OperationRecord) bool {
	return tr.SourceGatewayID == in.From && tr.TargetGatewayID == in.To && tr.Slug == in.Slug &&
		(tr.NativeExport != nil) == (in.ReturnInstance != "") &&
		(in.ReturnInstance == "" || len(tr.Skipped) == 0 && tr.NativeExport["operationId"] == op.SchedulerHandoff["migrationId"])
}

func currentPodTarget(rt *platformstate.FleetRegistryRecord) bool {
	return rt != nil && rt.Runtime != nil && *rt.Runtime == "cluster" && rt.VM == nil && rt.VMInstance == nil
}

func currentWriterPod(rt *platformstate.FleetRegistryRecord, release int) bool {
	return currentPodTarget(rt) && rt.Release == release && rt.VMHome == nil && rt.VMBootRecovery == nil && rt.VMStopOnPark == nil
}

func currentPodSource(rt *platformstate.FleetRegistryRecord, in HandoffRequest, op platformstate.OperationRecord) bool {
	return currentWriterPod(rt, in.FromRelease) && op.Output["returnInstance"] == nil
}

// ActivationLeaseSettled reports whether a user has no computer request on file,
// or only a parked one that nothing is waiting for.
func ActivationLeaseSettled(l platformstate.UserActivationLease) bool {
	return len(l) == 0 || l["status"] == "parked" && l["pendingDemand"] == nil
}

func requestedLeaseReady(l platformstate.UserActivationLease, from string, epoch int) bool {
	src, raw := l["sourceGatewayId"], l["sourceAssignmentEpoch"]
	e, valid := jsonNonNegativeInt64(raw)
	return l["status"] == "requested" && l["targetGatewayId"] == nil &&
		(src == nil || src == from) && (raw == nil || valid && e == int64(epoch))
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
	first := "agent_store_01"
	return *cmp.Or(a, &first) == *cmp.Or(b, &first)
}

func automaticSharedDrain(op *platformstate.OperationRecord) bool {
	return op.Kind == "migrate-user" &&
		op.Origin != nil && *op.Origin == "automatic" &&
		op.CreatedBy != nil && *op.CreatedBy == "glm-controller-placement-policy" &&
		op.Input["source"] == "continuous-placement-policy" &&
		op.Input["durableRecovery"] == nil
}

var errTargetFull = errors.New("shared target unavailable")

func checkTargetCapacity(ctx context.Context, tx *platformstate.Store, in HandoffRequest, op platformstate.OperationRecord) error {
	// An isolated target has exactly one slot. Its admission is independent
	// of the Shared autoscaling policy and needs no assignment details.
	if in.BuilderLease != "" {
		empty, err := tx.Gateways.IsEmpty(ctx, in.To)
		if err != nil || empty {
			return err
		}
		return errTargetFull
	}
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
	if len(rows) >= limit {
		return errTargetFull
	}
	allowMigrating := in.ReturnLease == "" && automaticSharedDrain(&op)
	for _, a := range rows {
		if a.Slug == in.Slug {
			return errTargetFull
		}
		if a.State == "serving" {
			continue
		}
		if !allowMigrating || a.State != "migrating" || a.UID == in.UID || a.Source != "migrate-user" || a.Epoch < 1 || a.SharedSurgeForwardRecovery != nil || a.UpdatedByOperationID == nil || *a.UpdatedByOperationID == "" {
			return errTargetFull
		}
		peer, err := tx.Journal.GetOperation(ctx, *a.UpdatedByOperationID)
		if err != nil {
			return err
		}
		if peer == nil || !automaticSharedDrain(peer) || peer.Status != "running" || peer.Input["durableRebuild"] != true ||
			peer.Input["fromGatewayId"] != in.From || peer.Input["toGatewayId"] != in.To || peer.Input["uid"] != a.UID || peer.Input["userSlug"] != a.Slug ||
			peer.InputUID != nil && *peer.InputUID != a.UID || peer.RolledBack != nil && *peer.RolledBack ||
			peer.SourceRuntimeRecovery["sharedSourceRollback"] != nil || peer.Output["sharedRebuildVersion"] != "1" {
			return errTargetFull
		}
	}
	return nil
}

// A rejected snapshot can only be read by the rollback that immediately
// follows its failed capture. It never authorizes removal or cutover.
func snapshotRollback(op platformstate.OperationRecord) bool {
	prev := stepFromEnd(op.Steps, 2)
	return RollingBack(op) && prev["name"] == stopStep && prev["status"] == "failed" && prev["completedAt"] != nil
}

// Only declarations recreated on the target are safe to omit. Keep exact
// diagnostics in the transfer, but never put job data or upstream errors in logs.
func scheduleSkipError(seen map[string]bool, skipped []any) error {
	if skipped == nil {
		return errors.New("incomplete schedule snapshot: missing skip list")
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
		if reason != "declared job; the platform recreates it on the target" {
			return errors.New("incomplete schedule snapshot: " + cmp.Or(skipFailures[reason], "capture failure"))
		}
	}
	return nil
}

var skipFailures = map[string]string{
	"plugin command job":          "plugin command",
	"host-bound process schedule": "host-bound process",
	"host exec payload":           "host execution",
	"dormant tool policy cannot be restored by this OpenClaw build": "dormant tool policy",
}

func (in HandoffRequest) captureJobs(records []any) ([]string, map[string]bool, error) {
	if records == nil {
		return nil, nil, errors.New("missing schedule records")
	}
	jobs := map[string]bool{}
	var ids []string
	for _, item := range records {
		m, _ := item.(map[string]any)
		id, _ := m["sourceJobId"].(string)
		agent, _ := m["agentId"].(string)
		job, _ := m["job"].(map[string]any)
		if id == "" || jobs[id] || job == nil || !slices.ContainsFunc(in.Anchors, func(a SourceAnchor) bool { return a.AgentID == agent }) || job["agentId"] != nil && job["agentId"] != agent {
			return nil, nil, errors.New("invalid scheduler snapshot")
		}
		jobs[id] = true
		ids = append(ids, id)
	}
	return ids, jobs, nil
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

func validMoveOwner(in HandoffRequest, source, target platformstate.GatewayRoot, u platformstate.PlatformUserRecord, op platformstate.OperationRecord, proof *retirementPlan) bool {
	l := u.ActivationLease
	returning := in.ReturnLease != ""
	if !returning && in.BuilderLease == "" {
		return source.GatewayClass == "shared" && target.GatewayClass == "shared" && (op.CutoverCommittedAt != nil || SharedLeaseAllowsSharedMove(l, in.From, in.Epoch))
	}
	// Exactly one allocation and one Shared peer. Validate the common lease
	// identity before checking the direction-specific receipts.
	a, lease, peer := target.Allocation, in.BuilderLease, source.GatewayClass
	if returning {
		if in.BuilderLease != "" || u.Fences.PendingNativeSchedulerRetirement != nil {
			return false
		}
		a, lease, peer = source.Allocation, in.ReturnLease, target.GatewayClass
	}
	if peer != "shared" || a == nil || a.LeaseID != lease || !u.Admitted {
		return false
	}
	operator := u.OpenClaw.ManagedBy == "operator" && ActivationLeaseSettled(l)
	if operator && op.Origin != nil && *op.Origin == "operator" && op.Input["source"] == nil && u.Fences.PendingNativeSchedulerRetirement == nil {
		return strings.HasPrefix(lease, "operator-")
	}
	if !returning && op.Input["source"] == "operator-isolated-gateway" {
		if !operator {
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
	if op.Input["source"] != "builder-activation-lease" || u.OpenClaw.ManagedBy == "operator" ||
		l["leaseId"] != lease || l["generation"] != float64(a.Generation) {
		return false
	}
	if returning {
		return op.ID == fmt.Sprintf("builder-return-%s-g%d", in.From, a.Generation) && l["status"] == "returning" &&
			l["targetGatewayId"] == in.From && l["returnOperationId"] == op.ID
	}
	if op.ID != fmt.Sprintf("builder-activate-%s-g%d", in.To, a.Generation) || l["sourceGatewayId"] != in.From ||
		l["sourceAssignmentEpoch"] != float64(in.Epoch) || l["targetGatewayId"] != in.To {
		return false
	}
	if l["status"] != "active" {
		return (l["status"] == "activating" || l["status"] == "provisioning") &&
			(l["activationOperationId"] == nil || l["activationOperationId"] == op.ID)
	}
	// A lost target resume reply can leave the lease active while the move
	// still owns retirement, schedule restoration and source cleanup.
	return op.Status == "running" && op.CutoverCommittedAt != nil && *op.CutoverCommittedAt >= in.ClaimStartedAt &&
		retirementTime(l, "activeAt") >= *op.CutoverCommittedAt && u.Gateway != nil && u.Gateway.GatewayID == in.To &&
		l["activationOperationId"] == op.ID && l["returnOperationId"] == nil
}

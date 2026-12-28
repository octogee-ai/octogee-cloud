package migration

import (
	"context"
	"errors"
	"maps"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

type CutoverState struct {
	retirement       *retirementPlan
	Source, Target   platformstate.GatewayRoot
	User             platformstate.PlatformUserRecord
	Op               platformstate.OperationRecord
	SourceAssignment platformstate.GatewayAssignment
	TargetAssignment *platformstate.GatewayAssignment
	Stores           []platformstate.AgentStoreRecord
	Projects         []platformstate.WorkspaceProject
	Transfer         platformstate.ScheduleTransfer

	confirmedFailedDrain bool
}

func PlanSharedCutover(in HandoffRequest, s CutoverState, now int64) (platformstate.GatewayAssignment, []platformstate.AgentStoreRecord, error) {
	if in.Diskless && in.ReturnLease != "" && !verifiedDisklessCutover(s.Op) {
		return platformstate.GatewayAssignment{}, nil, errDisklessWriter
	}
	return planHandoff(in, s, now)
}

// CheckStoreHandoff checks ownership before the dry run and again during final
// import. Target verification depends on that import and is required only by
// PlanSharedCutover. This check never returns an assignment to commit.
func CheckStoreHandoff(in HandoffRequest, s CutoverState, now int64) error {
	if in.Diskless && in.ReturnLease != "" {
		steps := s.Op.Steps
		if len(steps) == 0 {
			return errors.New("missing diskless return step")
		}
		step, _ := steps[len(steps)-1].(map[string]any)
		if step["status"] != "running" || (step["name"] != removeStep && step["name"] != finalStep) {
			return errors.New("unexpected diskless return step for store handoff")
		}
	}
	_, _, err := planHandoff(in, s, now)
	return err
}

// CheckRollbackStoreHandoff validates ownership during rollback:unmount-target
// after an uncommitted final transfer may have transferred PostgreSQL schema
// ownership to the target, and returns the source-owned anchors to revert.
func CheckRollbackStoreHandoff(in HandoffRequest, s CutoverState, now int64) ([]SourceAnchor, error) {
	a, u, op := s.SourceAssignment, s.User, s.Op
	if !RollingBack(op) || in.MigrationID == "" || in.ClaimStartedAt > now || op.StartedAt == nil || *op.StartedAt != in.ClaimStartedAt || op.CutoverCommittedAt != nil || op.Input["uid"] != in.UID || op.Input["userSlug"] != in.Slug || op.Input["fromGatewayId"] != in.From || op.Input["toGatewayId"] != in.To {
		return nil, errors.New("migration claim changed")
	}
	if !moveGateway(s.Source, in) || s.Source.RetirementClaim != nil || s.Source.RuntimeRestartFence != nil || s.Source.LiveRelease == nil || *s.Source.LiveRelease != s.Source.DesiredRelease || s.Source.DesiredRelease < 1 || !sameShard(s.Source.AgentStoreShardID, u.AgentStoreShardID) ||
		!moveGateway(s.Target, in) || !sameShard(s.Target.AgentStoreShardID, u.AgentStoreShardID) {
		return nil, errors.New("shared release or shard changed")
	}
	if s.Source.DesiredStatus != "draining" && s.Source.DesiredStatus != "running" || s.Source.DesiredRelease != in.FromRelease {
		return nil, errors.New("gateway unavailable for rollback")
	}
	if a.State != "quiescing" || a.Slug != in.Slug || a.Epoch != in.Epoch || a.UpdatedByOperationID == nil || *a.UpdatedByOperationID != in.OperationID || s.TargetAssignment != nil {
		return nil, errors.New("assignment custody changed")
	}
	failedSourceAllowed := s.Source.DesiredStatus == "draining" || (s.Source.DesiredStatus == "running" && op.Origin != nil && *op.Origin == "operator" && op.Input["source"] == nil)
	ownerOK := validMoveOwner(in, s.Source, s.Target, u, op, s.retirement) ||
		s.confirmedFailedDrain && in.BuilderLease == "" && in.ReturnLease == "" && failedSourceAllowed && u.ActivationLease["status"] == "failed"
	if u.Slug == nil || *u.Slug != in.Slug || u.Gateway == nil || u.Gateway.GatewayID != in.From || u.Fences.RestoreFence != nil || u.Fences.Migration["operationId"] != op.ID || u.Fences.Migration["state"] != "moving" || !ownerOK {
		return nil, errors.New("user migration ownership changed")
	}
	var anchors []SourceAnchor
	for _, v := range s.Stores {
		if gatewayLocalStore(v) {
			continue
		}
		if !sourceStoreCurrent(s.Source, u, a, s.Projects, v) {
			return nil, errors.New("PostgreSQL anchor custody changed")
		}
		anchors = append(anchors, SourceAnchor{UID: in.UID, Slug: in.Slug, Epoch: a.Epoch, AgentID: v.AgentID, StoreID: v.StoreID, Schema: v.Schema})
	}
	if len(anchors) == 0 {
		return nil, errors.New("PostgreSQL anchor missing")
	}
	return anchors, nil
}

func planHandoff(in HandoffRequest, s CutoverState, now int64) (platformstate.GatewayAssignment, []platformstate.AgentStoreRecord, error) {
	var empty platformstate.GatewayAssignment
	a, u, op := s.SourceAssignment, s.User, s.Op
	if in.MigrationID == "" || len(in.Anchors) == 0 || in.ClaimStartedAt > now || op.Status != "running" || op.StartedAt == nil || *op.StartedAt != in.ClaimStartedAt || op.CutoverCommittedAt != nil || op.Input["uid"] != in.UID || op.Input["userSlug"] != in.Slug || op.Input["fromGatewayId"] != in.From || op.Input["toGatewayId"] != in.To {
		return empty, nil, errors.New("migration claim changed")
	}
	for _, r := range []platformstate.GatewayRoot{s.Source, s.Target} {
		if !moveGateway(r, in) || r.RetirementClaim != nil || r.RuntimeRestartFence != nil || r.LiveRelease == nil || *r.LiveRelease != r.DesiredRelease || r.DesiredRelease < 1 || !sameShard(r.AgentStoreShardID, u.AgentStoreShardID) {
			return empty, nil, errors.New("shared release or shard changed")
		}
	}
	if !validDisklessMove(s.Source, s.Target, op, in) || in.Diskless && u.Fences.PendingNativeSchedulerRetirement != nil {
		return empty, nil, errDisklessWriter
	}
	if s.Source.DesiredStatus != "draining" && s.Source.DesiredStatus != "running" || s.Target.DesiredStatus != "running" || s.Source.DesiredRelease != in.FromRelease || s.Target.DesiredRelease != in.ToRelease {
		return empty, nil, errors.New("gateway unavailable for cutover")
	}
	if a.State != "quiescing" || a.Slug != in.Slug || a.Epoch != in.Epoch || a.UpdatedByOperationID == nil || *a.UpdatedByOperationID != in.OperationID || s.TargetAssignment != nil {
		return empty, nil, errors.New("assignment custody changed")
	}
	failedSourceAllowed := s.Source.DesiredStatus == "draining" || (s.Source.DesiredStatus == "running" && op.Origin != nil && *op.Origin == "operator" && op.Input["source"] == nil)
	ownerOK := validMoveOwner(in, s.Source, s.Target, u, op, s.retirement) ||
		s.confirmedFailedDrain && in.BuilderLease == "" && in.ReturnLease == "" && failedSourceAllowed && u.ActivationLease["status"] == "failed"
	if u.Slug == nil || *u.Slug != in.Slug || u.Gateway == nil || u.Gateway.GatewayID != in.From || u.Fences.RestoreFence != nil || u.Fences.Migration["operationId"] != op.ID || u.Fences.Migration["state"] != "moving" || !ownerOK {
		return empty, nil, errors.New("user migration ownership changed")
	}
	tr := s.Transfer
	ids, err := JobIDs(in, tr.Records)
	if err != nil {
		return empty, nil, err
	}
	if err := scheduleSkipError(ids, tr.Skipped); err != nil {
		return empty, nil, err
	}
	if tr.SourceGatewayID != in.From || tr.TargetGatewayID != in.To || tr.Slug != in.Slug || tr.RestoredTo != "" || tr.SnapshotAt < 1 || snapshotRollback(op) || in.ReturnInstance != "" && len(tr.Skipped) != 0 || (tr.NativeExport != nil) != (in.ReturnInstance != "") || in.ReturnInstance != "" && tr.NativeExport["operationId"] != op.SchedulerHandoff["migrationId"] {
		return empty, nil, errors.New("durable scheduler snapshot required")
	}
	anchors := map[string]SourceAnchor{}
	for _, ref := range in.Anchors {
		anchors[ref.AgentID] = ref
	}
	epoch := a.Epoch + 1
	var stores []platformstate.AgentStoreRecord
	for _, v := range s.Stores {
		if gatewayLocalStore(v) {
			continue
		}
		ref, ok := anchors[v.AgentID]
		if !ok || ref.StoreID != v.StoreID || ref.Schema != v.Schema || !sourceStoreCurrent(s.Source, u, a, s.Projects, v) {
			return empty, nil, errors.New("PostgreSQL anchor custody changed")
		}
		delete(anchors, v.AgentID)
		v.GatewayID = &in.To
		v.AssignmentEpoch = &epoch
		v.Generation = nil
		if alloc := s.Target.Allocation; alloc != nil {
			v.Generation = &alloc.Generation
			v.AssignmentEpoch = nil
		}
		v.Revision = ""
		stores = append(stores, v)
	}
	if len(anchors) > 0 {
		return empty, nil, errors.New("PostgreSQL anchor missing")
	}
	next := platformstate.GatewayAssignment{UID: in.UID, Slug: in.Slug, GatewayID: in.To, Source: "migrate-user", Epoch: epoch, State: "serving", CreatedAt: now, UpdatedAt: now}
	// Retained guests need the committed placement receipt after a Shared
	// drain, just as they do after a planned Shared rebuild.
	if s.Source.GatewayClass == "shared" && s.Target.GatewayClass == "shared" && op.Input["source"] == "continuous-placement-policy" {
		next.UpdatedByOperationID = &op.ID
	}
	return next, stores, nil
}

func ReadSharedCutover(ctx context.Context, tx *platformstate.Store, in HandoffRequest) (CutoverState, error) {
	op, err := tx.Journal.GetOperation(ctx, in.OperationID)
	if err != nil {
		return CutoverState{}, err
	}
	user, err := tx.Users.Get(ctx, in.UID)
	if err != nil {
		return CutoverState{}, err
	}
	source, err := tx.Gateways.GetRoot(ctx, in.From)
	if err != nil {
		return CutoverState{}, err
	}
	target, err := tx.Gateways.GetRoot(ctx, in.To)
	if err != nil {
		return CutoverState{}, err
	}
	prior, err := tx.Gateways.GetAssignment(ctx, in.From, in.UID)
	if err != nil {
		return CutoverState{}, err
	}
	dst, err := tx.Gateways.GetAssignment(ctx, in.To, in.UID)
	if err != nil {
		return CutoverState{}, err
	}
	stores, err := tx.AgentStores.List(ctx, in.UID)
	if err != nil {
		return CutoverState{}, err
	}
	transfer, err := tx.ScheduleTransfers.Get(ctx, in.UID, in.MigrationID)
	if err != nil {
		return CutoverState{}, err
	}
	if op == nil || user == nil || source == nil || target == nil || prior == nil || transfer == nil {
		return CutoverState{}, errors.New("incomplete cutover state")
	}
	if RollingBack(*op) {
		target = recordedWriter(target)
	}
	if in.Diskless {
		for _, r := range []*platformstate.GatewayRoot{source, target} {
			if err := CheckDisklessWriter(ctx, tx, *r); err != nil {
				return CutoverState{}, err
			}
		}
	}
	var projects []platformstate.WorkspaceProject
	if source.Allocation != nil {
		projects, err = tx.Workspaces.ListProjects(ctx, in.Slug)
		if err != nil {
			return CutoverState{}, err
		}
	}
	proof, err := checkedRetirement(ctx, tx, *user, *op, in)
	if err != nil {
		return CutoverState{}, err
	}
	failedDrain, err := ConfirmedFailedDrain(ctx, tx, *source, *target, *user, *prior, *op)
	if err != nil {
		return CutoverState{}, err
	}
	return CutoverState{confirmedFailedDrain: failedDrain, retirement: proof, Source: *source, Target: *target, User: *user, Op: *op, SourceAssignment: *prior, TargetAssignment: dst, Stores: stores, Projects: projects, Transfer: *transfer}, nil
}

func completedTask(task *platformstate.MigrationTransferTask, in HandoffRequest) bool {
	// The task key is a normalized lookup key. Validate the persisted
	// receipt as well, including rows written by a previous controller.
	return task != nil && task.Kind == "gateway-rsync-transfer" && task.Status == "succeeded" &&
		task.MigrationID == in.MigrationID && task.Slug == in.Slug &&
		task.SourceGatewayID == in.From && task.TargetGatewayID == in.To &&
		task.CompletedAt != nil && task.StartedAt >= in.ClaimStartedAt &&
		*task.CompletedAt >= task.StartedAt && task.Error == nil
}

var ErrWakePending = errors.New("waiting for isolated gateway wake to finish")

// The target can be reachable before its restored Mattermost accounts finish
// replay. Never let that checkpoint cross a change of serving assignment.
func checkReplayBoundary(ctx context.Context, tx *platformstate.Store, in HandoffRequest) (*platformstate.GatewaySleepState, error) {
	var id string
	switch {
	case in.BuilderLease != "":
		id = in.To
	case in.ReturnLease != "":
		id = in.From
	default:
		return nil, nil
	}
	rt, err := tx.FleetRegistry.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if rt != nil && rt.VMHome["idleSleep"] != nil {
		return nil, ErrWakePending
	}
	row, err := tx.SleepState.Get(ctx, id)
	if err == nil && row != nil && row.SleepState != platformstate.SleepStateAwake {
		return nil, ErrWakePending
	}
	return row, err
}

func CommitSharedCutover(ctx context.Context, db *platformstate.Store, in HandoffRequest, now int64) error {
	return commitSharedCutover(ctx, db, in, now, "")
}
func commitSharedCutover(ctx context.Context, db *platformstate.Store, in HandoffRequest, now int64, revision string) error {
	return db.Transaction(ctx, platformstate.TransactionOptions{Label: "fleet-state.commitCutoverAtomic"}, func(tx *platformstate.Store) error {
		state, err := ReadSharedCutover(ctx, tx, in)
		if err != nil {
			return err
		}
		user, prior, op := state.User, state.SourceAssignment, state.Op
		if revision != "" && revision != op.Revision {
			return errors.New("migration checkpoint changed")
		}
		for _, mode := range []string{"keys", "pre", "final"} {
			if in.ReturnInstance != "" && mode == "pre" {
				continue
			}
			task, err := tx.MigrationTasks.Get(ctx, platformstate.MigrationTransferTaskID(in.MigrationID, mode))
			if err != nil {
				return err
			}
			if in.BuilderLease != "" && mode == "final" {
				ack, _ := op.SchedulerHandoff["builderAcknowledgment"].(map[string]any)
				pod, _ := op.Output["targetPodUid"].(string)
				if task == nil || !validBuilderAck(ack, in, pod, task.AttemptID) {
					return errors.New("builder handoff acknowledgment missing")
				}
			}
			if !completedTask(task, in) {
				return errors.New("missing completed transfer proof")
			}
		}
		next, rebound, err := PlanSharedCutover(in, state, now)
		if err != nil {
			return err
		}
		sleep, err := checkReplayBoundary(ctx, tx, in)
		if err != nil {
			return err
		}
		if in.ReturnLease != "" {
			if err := checkTargetCapacity(ctx, tx, in, op); err != nil {
				return err
			}
			if in.ReturnInstance == "" {
				rt, err := tx.FleetRegistry.Get(ctx, in.From)
				if err != nil {
					return err
				}
				if !currentPodSource(rt, in, op) {
					return errors.New("isolated pod return identity changed")
				}
			} else if err := requestCheckpoint(ctx, tx, in, now); err != nil {
				return err
			}
		}
		mirror := map[string]any{"gatewayId": in.To, "gatewayAssignedAt": now, "gatewayProfile": "standard", "controlUiEnabled": false}
		if in.BuilderLease != "" {
			mirror["gatewayProfile"] = "isolated"
			mirror["controlUiEnabled"] = state.Target.BuilderAccess["controlUiEnabled"] == true
			if err := checkTargetCapacity(ctx, tx, in, op); err != nil {
				return err
			}
		}
		if sleep != nil {
			if err := tx.SleepState.ResetAssignmentCursor(ctx, sleep.GatewayID, sleep.SleepEpoch, now); err != nil {
				return err
			}
		}
		patch := map[string]any{"gateway": mirror}
		if in.BuilderLease != "" && diskless(state.Target) {
			maps.Copy(patch, carriedCheckpoints(user, prior, next, state.Target.EphemeralWriter["podUid"]))
		}
		if err := tx.Users.Patch(ctx, in.UID, patch, &platformstate.UserFence{Revision: user.Revision, HasGatewayID: true, GatewayID: &in.From}); err != nil {
			return err
		}
		if err := tx.Users.SetFence(ctx, in.UID, "migration", platformstate.Clear, user.Fences.Migration); err != nil {
			return err
		}
		if in.BuilderLease == "" && in.ReturnLease == "" {
			if nextLease, leaseFence, ok := ReboundRequestedLease(user, in.From, in.To, prior.Epoch, next.Epoch); ok {
				if err := tx.Users.SetActivationLease(ctx, in.UID, nextLease, leaseFence); err != nil {
					return err
				}
			}
		}
		if err := tx.Gateways.CreateAssignment(ctx, next); err != nil {
			return err
		}
		if err := tx.Gateways.DeleteAssignment(ctx, in.From, in.UID, &platformstate.GatewayAssignmentFence{Revision: prior.Revision, Epoch: &prior.Epoch, States: []string{"quiescing"}}); err != nil {
			return err
		}
		for _, v := range rebound {
			if err := tx.AgentStores.Put(ctx, in.UID, v); err != nil {
				return err
			}
		}
		return tx.Journal.PatchOperation(ctx, op.ID, map[string]any{"cutoverCommittedAt": now, "lastProgressAt": now}, &platformstate.OperationFence{Revision: op.Revision, Statuses: []string{"running"}, HasStartedAt: true, StartedAt: op.StartedAt})
	})
}

// carriedCheckpoints keeps the source's last checkpoints usable for recovery
// until the target reports its own. A gateway without a disk has no other copy.
func carriedCheckpoints(u platformstate.PlatformUserRecord, prior, next platformstate.GatewayAssignment, pod any) map[string]any {
	out := map[string]any{}
	for field, last := range map[string]map[string]any{"workspaceCheckpoint": u.WorkspaceCheckpoint, "scheduleCheckpoint": u.ScheduleCheckpoint} {
		epoch, ok := jsonNonNegativeInt64(last["assignmentEpoch"])
		if !ok || epoch != int64(prior.Epoch) || last["gatewayId"] != prior.GatewayID {
			continue
		}
		carried := maps.Clone(last)
		carried["gatewayId"], carried["assignmentEpoch"] = next.GatewayID, next.Epoch
		if field == "scheduleCheckpoint" {
			carried["podUid"] = pod
		}
		out[field] = carried
	}
	return out
}

func jsonNonNegativeInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case float64:
		if n >= 0 && n <= 9007199254740991 && float64(int64(n)) == n {
			return int64(n), true
		}
	case int64:
		if n >= 0 && n <= 9007199254740991 {
			return n, true
		}
	case int:
		if n >= 0 && int64(n) <= 9007199254740991 {
			return int64(n), true
		}
	}
	return 0, false
}

// ReboundRequestedLease advances sourceGatewayId and sourceAssignmentEpoch on a
// pending Builder wake request when a Shared-to-Shared cutover moves the owner.
func ReboundRequestedLease(u platformstate.PlatformUserRecord, from, to string, priorEpoch, nextEpoch int) (map[string]any, platformstate.ActivationLeaseFence, bool) {
	l := u.ActivationLease
	if l["status"] != "requested" || l["targetGatewayId"] != nil || l["sourceGatewayId"] != from {
		return nil, platformstate.ActivationLeaseFence{}, false
	}
	epoch, ok := jsonNonNegativeInt64(l["sourceAssignmentEpoch"])
	if !ok || epoch != int64(priorEpoch) {
		return nil, platformstate.ActivationLeaseFence{}, false
	}
	leaseID := retirementText(l, "leaseId")
	gen, genOK := jsonNonNegativeInt64(l["generation"])
	if leaseID == "" || !genOK || gen < 1 || gen > int64(^uint32(0)>>1) {
		return nil, platformstate.ActivationLeaseFence{}, false
	}
	g := int(gen)
	next := maps.Clone(l)
	next["sourceGatewayId"] = to
	next["sourceAssignmentEpoch"] = nextEpoch
	return next, platformstate.ActivationLeaseFence{HasLeaseID: true, LeaseID: &leaseID, HasGeneration: true, Generation: &g, Statuses: []string{"requested"}}, true
}

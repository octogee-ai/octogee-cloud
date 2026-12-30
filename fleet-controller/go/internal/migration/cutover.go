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
		if len(s.Op.Steps) == 0 {
			return errors.New("missing diskless return step")
		}
		step := currentStep(s.Op)
		if step["status"] != "running" || (step["name"] != removeStep && step["name"] != finalStep) {
			return errors.New("unexpected diskless return step for store handoff")
		}
	}
	_, _, err := planHandoff(in, s, now)
	return err
}

func (in HandoffRequest) matchesClaim(op *platformstate.OperationRecord) bool {
	return op.Status == "running" &&
		op.StartedAt != nil && *op.StartedAt == in.ClaimStartedAt && op.CutoverCommittedAt == nil &&
		op.Input["uid"] == in.UID && op.Input["userSlug"] == in.Slug &&
		op.Input["fromGatewayId"] == in.From && op.Input["toGatewayId"] == in.To
}

func handoffGateway(r platformstate.GatewayRoot, in HandoffRequest, shard *string, requireLive bool) bool {
	return moveGateway(r, in) && sameShard(r.AgentStoreShardID, shard) &&
		(!requireLive || r.RetirementClaim == nil && r.RuntimeRestartFence == nil && r.LiveRelease != nil && *r.LiveRelease == r.DesiredRelease && r.DesiredRelease >= 1)
}

func quiescedBy(a platformstate.GatewayAssignment, id string) bool {
	return a.State == "quiescing" && a.UpdatedByOperationID != nil && *a.UpdatedByOperationID == id
}

func (s *CutoverState) checkCustody(in HandoffRequest, now int64, rollback bool) error {
	a, u, op := s.SourceAssignment, s.User, s.Op
	if in.MigrationID == "" || in.ClaimStartedAt > now || !in.matchesClaim(&op) ||
		rollback && !RollingBack(op) || !rollback && len(in.Anchors) == 0 {
		return errors.New("migration claim changed")
	}
	// A replaced rollback target need only retain its identity and shard.
	target := s.Target
	if !handoffGateway(s.Source, in, u.AgentStoreShardID, true) || !handoffGateway(target, in, u.AgentStoreShardID, !rollback) {
		return errors.New("shared release or shard changed")
	}
	if !rollback && !in.validWriter(s.Source, target, op, &u) {
		return errDisklessWriter
	}
	if s.Source.DesiredStatus != "running" && s.Source.DesiredStatus != "draining" || s.Source.DesiredRelease != in.FromRelease ||
		!rollback && (target.DesiredStatus != "running" || target.DesiredRelease != in.ToRelease) {
		if rollback {
			return errors.New("gateway unavailable for rollback")
		}
		return errors.New("gateway unavailable for cutover")
	}
	if !quiescedBy(a, in.OperationID) || a.Slug != in.Slug || a.Epoch != in.Epoch || s.TargetAssignment != nil {
		return errors.New("assignment custody changed")
	}
	failedSourceAllowed := s.Source.DesiredStatus == "draining" || op.Origin != nil && *op.Origin == "operator" && op.Input["source"] == nil
	ownerOK := validMoveOwner(in, s.Source, s.Target, u, op, s.retirement) ||
		s.confirmedFailedDrain && in.BuilderLease == "" && in.ReturnLease == "" && failedSourceAllowed && u.ActivationLease["status"] == "failed"
	if u.Slug == nil || *u.Slug != in.Slug || u.Gateway == nil || u.Gateway.GatewayID != in.From ||
		u.Fences.RestoreFence != nil || u.Fences.Migration["operationId"] != op.ID || u.Fences.Migration["state"] != "moving" || !ownerOK {
		return errors.New("user migration ownership changed")
	}
	return nil
}

// CheckRollbackStoreHandoff validates ownership during rollback:unmount-target
// after an uncommitted final transfer may have transferred PostgreSQL schema
// ownership to the target, and returns the source-owned anchors to revert.
func CheckRollbackStoreHandoff(in HandoffRequest, s CutoverState, now int64) ([]SourceAnchor, error) {
	if err := s.checkCustody(in, now, true); err != nil {
		return nil, err
	}
	a, u := s.SourceAssignment, s.User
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
	if err := s.checkCustody(in, now, false); err != nil {
		return empty, nil, err
	}
	tr := s.Transfer
	if _, err := in.checkJobs(&tr, false); err != nil {
		return empty, nil, err
	}
	if !in.matchesSchedule(&tr, op) || tr.RestoredTo != "" || tr.SnapshotAt < 1 || snapshotRollback(op) {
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

func (in HandoffRequest) readGateways(ctx context.Context, tx *platformstate.Store) (platformstate.GatewayRoot, platformstate.GatewayRoot, error) {
	roots, err := tx.Gateways.GetRoots(ctx, []string{in.From, in.To})
	return roots[in.From], roots[in.To], err
}

func moveProjects(ctx context.Context, tx *platformstate.Store, slug string, source platformstate.GatewayRoot) ([]platformstate.WorkspaceProject, error) {
	if source.Allocation == nil {
		return nil, nil
	}
	return tx.Workspaces.ListProjects(ctx, slug)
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
	source, target, err := in.readGateways(ctx, tx)
	if err != nil {
		return CutoverState{}, err
	}
	rows, err := tx.Gateways.ListAssignmentsForUID(ctx, in.UID)
	if err != nil {
		return CutoverState{}, err
	}
	byGateway := make(map[string]*platformstate.GatewayAssignment, len(rows))
	for i := range rows {
		byGateway[rows[i].GatewayID] = &rows[i]
	}
	prior, dst := byGateway[in.From], byGateway[in.To]
	stores, err := tx.AgentStores.List(ctx, in.UID)
	if err != nil {
		return CutoverState{}, err
	}
	transfer, err := tx.ScheduleTransfers.Get(ctx, in.UID, in.MigrationID)
	if err != nil {
		return CutoverState{}, err
	}
	if op == nil || user == nil || source.GatewayID == "" || target.GatewayID == "" || prior == nil || transfer == nil {
		return CutoverState{}, errors.New("incomplete cutover state")
	}
	if RollingBack(*op) {
		target = *recordedWriter(&target)
	}
	if in.Diskless {
		for _, r := range []platformstate.GatewayRoot{source, target} {
			if err := CheckDisklessWriter(ctx, tx, r); err != nil {
				return CutoverState{}, err
			}
		}
	}
	projects, err := moveProjects(ctx, tx, in.Slug, source)
	if err != nil {
		return CutoverState{}, err
	}
	proof, err := checkedRetirement(ctx, tx, *user, *op, in)
	if err != nil {
		return CutoverState{}, err
	}
	failedDrain, err := ConfirmedFailedDrain(ctx, tx, source, target, *user, *prior, *op)
	if err != nil {
		return CutoverState{}, err
	}
	return CutoverState{confirmedFailedDrain: failedDrain, retirement: proof, Source: source, Target: target, User: *user, Op: *op, SourceAssignment: *prior, TargetAssignment: dst, Stores: stores, Projects: projects, Transfer: *transfer}, nil
}

// matchesTransfer checks the persisted receipt, since a normalized task key
// alone does not establish the endpoints or the attempt's claim time.
func (in HandoffRequest) matchesTransfer(task *platformstate.MigrationTransferTask) bool {
	return task != nil && task.Kind == "gateway-rsync-transfer" && task.MigrationID == in.MigrationID &&
		task.Slug == in.Slug && task.SourceGatewayID == in.From && task.TargetGatewayID == in.To &&
		task.StartedAt >= in.ClaimStartedAt
}

func completedTask(task *platformstate.MigrationTransferTask, in HandoffRequest) bool {
	return in.matchesTransfer(task) && task.Status == "succeeded" &&
		task.CompletedAt != nil && *task.CompletedAt >= task.StartedAt && task.Error == nil
}

// A drain needs the completed prefix. Cutover additionally needs final
// delivery and the Builder's receipt for that exact attempt.
func (in HandoffRequest) verifyTransfers(ctx context.Context, tx *platformstate.Store, op platformstate.OperationRecord, final bool) error {
	modes := in.transferModes()
	missing := "missing completed transfer proof"
	if !final {
		modes = modes[:len(modes)-1]
		missing = "source drain lost transfer evidence"
	}
	tasks, err := tx.MigrationTasks.GetModes(ctx, in.MigrationID, modes)
	if err != nil {
		return err
	}
	for _, mode := range modes {
		task := tasks[mode]
		if in.BuilderLease != "" && mode == "final" {
			ack := retirementObject(op.SchedulerHandoff, "builderAcknowledgment")
			pod := retirementText(op.Output, "targetPodUid")
			if task == nil || !ValidBuilderAck(ack, in, pod, task.AttemptID) {
				return errors.New("builder handoff acknowledgment missing")
			}
		}
		if !completedTask(task, in) {
			return errors.New(missing)
		}
	}
	return nil
}

type replayBoundary struct {
	runtime *platformstate.FleetRegistryRecord
	sleep   *platformstate.GatewaySleepState
}

var ErrWakePending = errors.New("waiting for isolated gateway wake to finish")

// The target can be reachable before its restored Mattermost accounts finish
// replay. Never let that checkpoint cross a change of serving assignment.
func checkReplayBoundary(ctx context.Context, tx *platformstate.Store, in HandoffRequest) (replayBoundary, error) {
	var id string
	switch {
	case in.BuilderLease != "":
		id = in.To
	case in.ReturnLease != "":
		id = in.From
	default:
		return replayBoundary{}, nil
	}
	rt, err := tx.FleetRegistry.Get(ctx, id)
	if err != nil {
		return replayBoundary{}, err
	}
	if rt != nil && rt.VMHome["idleSleep"] != nil {
		return replayBoundary{}, ErrWakePending
	}
	row, err := tx.SleepState.Get(ctx, id)
	if err == nil && row != nil && row.SleepState != platformstate.SleepStateAwake {
		return replayBoundary{}, ErrWakePending
	}
	return replayBoundary{rt, row}, err
}

// CommitSharedCutover requires the operation revision observed before the final handoff.
func CommitSharedCutover(ctx context.Context, db *platformstate.Store, in HandoffRequest, now int64, revision string) error {
	return db.Transaction(ctx, platformstate.TransactionOptions{Label: "fleet-state.commitCutoverAtomic"}, func(tx *platformstate.Store) error {
		state, err := ReadSharedCutover(ctx, tx, in)
		if err != nil {
			return err
		}
		user, prior, op := state.User, state.SourceAssignment, state.Op
		if revision != op.Revision {
			return errors.New("migration checkpoint changed")
		}
		if err := in.verifyTransfers(ctx, tx, op, true); err != nil {
			return err
		}
		next, rebound, err := PlanSharedCutover(in, state, now)
		if err != nil {
			return err
		}
		boundary, err := checkReplayBoundary(ctx, tx, in)
		if err != nil {
			return err
		}
		if in.ReturnLease != "" || in.BuilderLease != "" {
			if err := checkTargetCapacity(ctx, tx, in, op); err != nil {
				return err
			}
		}
		if in.ReturnLease != "" {
			// The replay check read the same source in this serializable transaction.
			if in.ReturnInstance == "" {
				if !currentPodSource(boundary.runtime, in, op) {
					return errors.New("isolated pod return identity changed")
				}
			} else if err := requestCheckpoint(ctx, tx, in, now, boundary.runtime); err != nil {
				return err
			}
		}
		mirror := map[string]any{"gatewayId": in.To, "gatewayAssignedAt": now, "gatewayProfile": "standard", "controlUiEnabled": false}
		if in.BuilderLease != "" {
			mirror["gatewayProfile"] = "isolated"
			mirror["controlUiEnabled"] = state.Target.BuilderAccess["controlUiEnabled"] == true
		}
		if sleep := boundary.sleep; sleep != nil {
			if err := tx.SleepState.ResetAssignmentCursor(ctx, sleep.GatewayID, sleep.SleepEpoch, now); err != nil {
				return err
			}
		}
		patch := map[string]any{"gateway": mirror}
		if diskless(state.Target) {
			maps.Copy(patch, carriedCheckpoints(user, prior, next, state.Target.EphemeralWriter["podUid"]))
		}
		if err := tx.Users.Patch(ctx, in.UID, patch, &platformstate.UserFence{Revision: user.Revision, HasGatewayID: true, GatewayID: &in.From}); err != nil {
			return err
		}
		if err := tx.Users.SetFence(ctx, in.UID, "migration", platformstate.Clear, user.Fences.Migration); err != nil {
			return err
		}
		// Only Shared moves admit a requested lease.
		if nextLease, leaseFence, ok := ReboundRequestedLease(user, in.From, in.To, prior.Epoch, next.Epoch); ok {
			if err := tx.Users.SetActivationLease(ctx, in.UID, nextLease, leaseFence); err != nil {
				return err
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
		return tx.Journal.PatchOperation(ctx, op.ID, map[string]any{"cutoverCommittedAt": now, "lastProgressAt": now}, runningMoveFence(op))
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
	var n float64
	switch raw := v.(type) {
	case float64:
		n = raw
	case int64:
		n = float64(raw)
	case int:
		n = float64(raw)
	default:
		return 0, false
	}
	if n >= 0 && n < 1<<53 && float64(int64(n)) == n {
		return int64(n), true
	}
	return 0, false
}

// ReboundRequestedLease advances sourceGatewayId and sourceAssignmentEpoch on a
// pending Builder wake request when a Shared-to-Shared cutover moves the owner.
func ReboundRequestedLease(u platformstate.PlatformUserRecord, from, to string, priorEpoch, nextEpoch int) (map[string]any, platformstate.ActivationLeaseFence, bool) {
	l := u.ActivationLease
	if l["sourceGatewayId"] != from || l["sourceAssignmentEpoch"] == nil || !requestedLeaseReady(l, from, priorEpoch) {
		return nil, platformstate.ActivationLeaseFence{}, false
	}
	leaseID := retirementText(l, "leaseId")
	gen, _ := jsonNonNegativeInt64(l["generation"])
	if leaseID == "" || gen < 1 || gen > int64(^uint32(0)>>1) {
		return nil, platformstate.ActivationLeaseFence{}, false
	}
	g := int(gen)
	next := maps.Clone(l)
	next["sourceGatewayId"] = to
	next["sourceAssignmentEpoch"] = nextEpoch
	return next, platformstate.ActivationLeaseFence{HasLeaseID: true, LeaseID: &leaseID, HasGeneration: true, Generation: &g, Statuses: []string{"requested"}}, true
}
